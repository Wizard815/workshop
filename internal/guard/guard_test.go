package guard

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wizard815/workshop/internal/docker"
)

// upstream is a fake Docker that counts what reaches it.
func upstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/containers/create"):
			io.WriteString(w, `{"Id":"abc123"}`)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			io.WriteString(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/exec"):
			io.WriteString(w, `{"Id":"e1"}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func guarded(t *testing.T, p Policy) (*httptest.Server, *atomic.Int32) {
	up, n := upstream(t)
	g := newGuard(http.DefaultTransport, p)
	g.proxy.Director = func(r *http.Request) {
		r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(up.URL, "http://")
	}
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	return srv, n
}

func runSpec() docker.Spec {
	return docker.Spec{Name: "workshop-1", Image: "debian:bookworm-slim", Labels: map[string]string{"workshop.run": "1"},
		CPUs: 1, MemoryMB: 2048, PidsMax: 4096, Cmd: []string{"/bin/sh", "-c", "true"}, WorkDir: "/work",
		CapAdd: Caps, CPUShares: 256, OOMScoreAdj: 500, Network: "none"}
}

func TestGuard_PassesWhatWorkshopSends(t *testing.T) {
	srv, n := guarded(t, Policy{MaxCPUs: 8, MaxMemoryMB: 24 * 1024})
	dk := docker.NewWithHTTP(srv.URL, srv.Client())
	ctx := context.Background()
	if err := dk.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := dk.Create(ctx, runSpec())
	if err != nil || id != "abc123" {
		t.Fatalf("create: %q %v", id, err)
	}
	sp := runSpec()
	sp.Network, sp.Ports, sp.BindIP = "", []string{"8080/tcp"}, "127.0.0.1"
	if _, err := dk.Create(ctx, sp); err != nil {
		t.Fatalf("create with network and a port: %v", err)
	}
	for _, f := range []func() error{
		func() error { return dk.Start(ctx, id) },
		func() error { return dk.Pause(ctx, id) },
		func() error { return dk.Unpause(ctx, id) },
		func() error { return dk.Stop(ctx, id, 0) },
		func() error { return dk.Remove(ctx, id) },
		func() error { _, err := dk.Inspect(ctx, id); return err },
		func() error { _, err := dk.ListByLabel(ctx, "workshop.run", "1"); return err },
		func() error { return dk.PutArchive(ctx, id, "/work", strings.NewReader("")) },
	} {
		if err := f(); err != nil {
			t.Errorf("allowed call refused: %v", err)
		}
	}
	if n.Load() < 10 {
		t.Fatalf("only %d calls reached Docker", n.Load())
	}
}

func TestGuard_RefusesTheRest(t *testing.T) {
	srv, n := guarded(t, Policy{MaxCPUs: 8, MaxMemoryMB: 24 * 1024})
	hc := `"Memory":2147483648,"MemorySwap":2147483648,"NanoCpus":1000000000,"PidsLimit":4096,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges"]`
	cases := map[string]struct{ method, path, body string }{
		"privileged":       {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"Privileged":true}}`},
		"bind mount":       {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"Binds":["/:/host"]}}`},
		"mounts":           {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"Mounts":[{"Type":"bind","Source":"/"}]}}`},
		"host network":     {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"NetworkMode":"host"}}`},
		"other's network":  {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"NetworkMode":"container:abc"}}`},
		"host pid":         {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"PidMode":"host"}}`},
		"host userns":      {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"UsernsMode":"host"}}`},
		"sys_admin":        {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"CapAdd":["SYS_ADMIN"]}}`},
		"device":           {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `,"Devices":[{"PathOnHost":"/dev/sda","PathInContainer":"/dev/sda"}]}}`},
		"seccomp off":      {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{"Memory":1,"MemorySwap":1,"NanoCpus":1,"PidsLimit":1,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges","seccomp=unconfined"]}}`},
		"apparmor off":     {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{"Memory":1,"MemorySwap":1,"NanoCpus":1,"PidsLimit":1,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges","apparmor=unconfined"]}}`},
		"no limits":        {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges"]}}`},
		"no HostConfig":    {"POST", "/v1.43/containers/create", `{"Image":"x"}`},
		"caps kept":        {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{"Memory":1,"MemorySwap":1,"NanoCpus":1,"PidsLimit":1,"SecurityOpt":["no-new-privileges"]}}`},
		"swap":             {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{"Memory":1,"MemorySwap":-1,"NanoCpus":1,"PidsLimit":1,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges"]}}`},
		"over the cpu cap": {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{"Memory":1,"MemorySwap":1,"NanoCpus":9000000000,"PidsLimit":1,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges"]}}`},
		"user":             {"POST", "/v1.43/containers/create", `{"Image":"x","User":"0","HostConfig":{` + hc + `}}`},
		"volumes":          {"POST", "/v1.43/containers/create", `{"Image":"x","Volumes":{"/x":{}},"HostConfig":{` + hc + `}}`},
		"two objects":      {"POST", "/v1.43/containers/create", `{"Image":"x","HostConfig":{` + hc + `}}{"HostConfig":{"Privileged":true}}`},
		"create query":     {"POST", "/v1.43/containers/create?platform=x", `{"Image":"x","HostConfig":{` + hc + `}}`},
		"privileged exec":  {"POST", "/v1.43/containers/abc/exec", `{"Cmd":["sh"],"Privileged":true}`},
		"exec as user":     {"POST", "/v1.43/containers/abc/exec", `{"Cmd":["sh"],"User":"root"}`},
		"update limits":    {"POST", "/v1.43/containers/abc/update", `{"Memory":0}`},
		"attach":           {"POST", "/v1.43/containers/abc/attach", ``},
		"commit":           {"POST", "/v1.43/commit?container=abc", ``},
		"build":            {"POST", "/v1.43/build", ``},
		"image load":       {"POST", "/v1.43/images/load", ``},
		"image import":     {"POST", "/v1.43/images/create?fromSrc=-", ``},
		"volume":           {"POST", "/v1.43/volumes/create", `{}`},
		"network":          {"POST", "/v1.43/networks/create", `{}`},
		"plugin":           {"POST", "/v1.43/plugins/pull?remote=x", `[]`},
		"swarm":            {"POST", "/v1.43/swarm/init", `{}`},
		"info":             {"GET", "/v1.43/info", ``},
		"dot dot":          {"GET", "/v1.43/containers/../info/json", ``},
	}
	for name, c := range cases {
		req, _ := http.NewRequest(c.method, srv.URL+c.path, strings.NewReader(c.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s: got %d, want 403", name, resp.StatusCode)
		}
	}
	if n.Load() != 0 {
		t.Fatalf("%d refused calls reached Docker", n.Load())
	}
}

func TestGuard_LocalGPU(t *testing.T) {
	srv, _ := guarded(t, Policy{Devices: map[string]bool{"/dev/kfd": true, "/dev/dri": true}, GIDs: true, Seccomp: true})
	dk := docker.NewWithHTTP(srv.URL, srv.Client())
	sp := runSpec()
	sp.Devices, sp.Seccomp, sp.GroupAdd = []string{"/dev/kfd", "/dev/dri"}, true, []string{"44", "109"}
	if _, err := dk.Create(context.Background(), sp); err != nil {
		t.Fatalf("GPU run refused: %v", err)
	}
	sp.Devices = []string{"/dev/kfd", "/dev/mem"}
	if _, err := dk.Create(context.Background(), sp); err == nil {
		t.Fatal("/dev/mem allowed")
	}
}

func TestGuard_Binds(t *testing.T) {
	p := Policy{MaxCPUs: 4, MaxMemoryMB: 4096, Binds: map[string]bool{"/models-host:/models:ro": true}}
	mk := func(binds string) []byte {
		return []byte(`{"Image":"x","HostConfig":{"Memory":1048576,"MemorySwap":1048576,"NanoCpus":1000000000,"PidsLimit":10,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges"],"Binds":` + binds + `}}`)
	}
	if why := p.checkCreate(mk(`["/models-host:/models:ro"]`)); why != "" {
		t.Errorf("allowed bind refused: %s", why)
	}
	for _, b := range []string{`["/models-host:/models"]`, `["/models-host:/models:rw"]`, `["/:/host:ro"]`, `["/models-host:/models:ro","/etc:/e:ro"]`} {
		if why := p.checkCreate(mk(b)); why == "" {
			t.Errorf("bind %s allowed", b)
		}
	}
	if why := (Policy{MaxCPUs: 4, MaxMemoryMB: 4096}).checkCreate(mk(`["/models-host:/models:ro"]`)); why == "" {
		t.Error("bind allowed with no Binds policy")
	}
}
