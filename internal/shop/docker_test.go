package shop

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wizard815/workshop/internal/docker"
)

// TestRunner_LocalDocker runs real containers. It needs a Docker daemon:
// WORKSHOP_TEST_DOCKER=unix:///var/run/docker.sock, and WORKSHOP_TEST_IMAGE
// (an Alpine or Debian image already pulled).
func TestRunner_LocalDocker(t *testing.T) {
	host := os.Getenv("WORKSHOP_TEST_DOCKER")
	img := os.Getenv("WORKSHOP_TEST_IMAGE")
	if host == "" || img == "" {
		t.Skip("set WORKSHOP_TEST_DOCKER and WORKSHOP_TEST_IMAGE to run real containers")
	}
	dk, err := docker.New(host)
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig(t, nil)
	cfg.DockerHost = host
	cfg.BusyLoad = 0
	cfg.IdlePause = 2 * time.Second
	cfg.TotalCPUs, cfg.TotalMemoryMB = 2, 1024
	s := newShop(t, cfg, dk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Loop(ctx)
	owner, _ := s.Caller(ownerKey)
	off := false

	// A job: files in, a result out, the exit code back.
	r, err := s.Submit(ctx, owner, Spec{Image: img, CPUs: 1, MemoryMB: 256, Network: &off, Minutes: 2,
		Files:   map[string]string{"in.txt": "hello workshop"},
		Setup:   "echo setting up",
		Command: "cat in.txt; echo $GREETING; cat in.txt | tr a-z A-Z > $WORKSHOP_OUT/up.txt; exit 3",
		Env:     map[string]string{"GREETING": "hi 'there'"}})
	if err != nil {
		t.Fatal(err)
	}
	r = s.Wait(ctx, r.ID, 90*time.Second)
	log := s.Tail(r.ID, 50)
	if r.State != Failed || r.ExitCode == nil || *r.ExitCode != 3 {
		t.Fatalf("job: %s %v\n%s", r.State, r.ExitCode, log)
	}
	if !strings.Contains(log, "hello workshop") || !strings.Contains(log, "hi 'there'") || !strings.Contains(log, "setting up") {
		t.Fatalf("log:\n%s", log)
	}
	if r.OutBytes == 0 || r.ImageDigest == "" || r.Runner != "workshop" {
		t.Fatalf("out %d digest %q runner %q", r.OutBytes, r.ImageDigest, r.Runner)
	}
	if ids, _ := dk.ListByLabel(ctx, "workshop.run", r.ID); len(ids) != 0 {
		t.Fatal("the job's container was left behind")
	}

	// A job that runs too long is stopped.
	r, err = s.Submit(ctx, owner, Spec{Image: img, CPUs: 1, MemoryMB: 256, Network: &off, Minutes: 1, Command: "sleep 600"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	if _, err := s.Cancel(r.ID, "test"); err != nil {
		t.Fatal(err)
	}
	r = s.Wait(ctx, r.ID, 30*time.Second)
	if r.State != Cancelled {
		t.Fatalf("cancel: %s", r.State)
	}

	// A workspace: ready, exec, files, pause when quiet, wake on exec.
	w, err := s.Submit(ctx, owner, Spec{Image: img, CPUs: 1, MemoryMB: 256, Network: &off, Keep: true, Hours: 1, Session: "t1", Setup: "mkdir -p /work/proj"})
	if err != nil {
		t.Fatal(err)
	}
	w = s.Wait(ctx, w.ID, 60*time.Second)
	if w.State != Ready {
		t.Fatalf("workspace: %s %s\n%s", w.State, w.Error, s.Tail(w.ID, 30))
	}
	again, err := s.Submit(ctx, owner, Spec{Image: img, Keep: true, Session: "t1", Network: &off})
	if err != nil || again.ID != w.ID {
		t.Fatalf("same session gave %s, %v", again.ID, err)
	}
	if err := s.PutFile(ctx, w.ID, "proj/a.sh", []byte("echo from-file")); err != nil {
		t.Fatal(err)
	}
	res, err := s.Exec(ctx, w.ID, "sh proj/a.sh && pwd && echo x > out/x.txt", 30*time.Second)
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Output, "from-file") {
		t.Fatalf("exec %+v %v", res, err)
	}
	b, err := s.GetFile(ctx, w.ID, "out/x.txt", 1<<20)
	if err != nil || string(b) != "x\n" {
		t.Fatalf("get %q %v", b, err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		g, _ := s.Get(w.ID)
		if g.State == Paused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never paused: %s", g.State)
		}
		time.Sleep(500 * time.Millisecond)
	}
	res, err = s.Exec(ctx, w.ID, "exit 5", 30*time.Second)
	if err != nil || res.ExitCode != 5 {
		t.Fatalf("exec after pause %+v %v", res, err)
	}
	if _, err := s.Cancel(w.ID, "done"); err != nil {
		t.Fatal(err)
	}
	g, _ := s.Get(w.ID)
	if g.State != Ended || g.OutBytes == 0 {
		t.Fatalf("closed workspace %s out %d", g.State, g.OutBytes)
	}
	if ids, _ := dk.ListByLabel(ctx, "workshop.run", w.ID); len(ids) != 0 {
		t.Fatal("the workspace's container was left behind")
	}
}

// TestRunner_ForgeScriptInDocker plays a Forgejo runner for real: the job
// script from forgejo/workshop-run.yml runs in a container, fetches its
// files from Workshop, runs, and reports back.
func TestRunner_ForgeScriptInDocker(t *testing.T) {
	host := os.Getenv("WORKSHOP_TEST_DOCKER")
	img := os.Getenv("WORKSHOP_TEST_IMAGE")
	if host == "" || img == "" {
		t.Skip("set WORKSHOP_TEST_DOCKER and WORKSHOP_TEST_IMAGE to run real containers")
	}
	forgePoll = 50 * time.Millisecond
	dk, _ := docker.New(host)
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	s := newShop(t, cfg, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: (&Web{S: s}).Handler()}
	go srv.Serve(ln)
	defer srv.Close()
	s.cfg.PublicURL = "http://" + ln.Addr().String()
	owner, _ := s.Caller(ownerKey)
	r, err := s.Submit(context.Background(), owner, Spec{Test: "smoke", Image: img, Backend: "forge", Network: netOn(),
		Command: "./check.sh && echo made > $WORKSHOP_OUT/made.txt && exit 4"})
	if err != nil {
		t.Fatal(err)
	}
	var job string
	for i := 0; i < 200 && job == ""; i++ {
		ff.mu.Lock()
		if len(ff.dispatches) > 0 {
			job = ff.dispatches[0]["inputs"].(map[string]any)["job_url"].(string)
		}
		ff.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	wf, err := os.ReadFile("../../forgejo/workshop-run.yml")
	if err != nil {
		t.Fatal(err)
	}
	step := string(wf[strings.Index(string(wf), "run: |")+len("run: |"):])
	var lines []string
	for _, l := range strings.Split(step, "\n") {
		lines = append(lines, strings.TrimPrefix(l, "          "))
	}
	ctx := context.Background()
	cid, err := dk.Create(ctx, docker.Spec{Image: img, Network: "host", Cmd: []string{"/bin/sh", "-e", "-c", strings.Join(lines, "\n")},
		Env: []string{"JOB_URL=" + job}, MemoryMB: 256, CPUs: 1, CapAdd: caps})
	if err != nil {
		t.Fatal(err)
	}
	defer dk.Remove(ctx, cid)
	if err := dk.Start(ctx, cid); err != nil {
		t.Fatal(err)
	}
	code, _ := dk.Wait(ctx, cid)
	var out strings.Builder
	_ = dk.Logs(ctx, cid, false, &out)
	if code != 4 {
		t.Fatalf("job exit %d\n%s", code, out.String())
	}
	got := s.Wait(ctx, r.ID, 5*time.Second)
	if got.State != Failed || got.ExitCode == nil || *got.ExitCode != 4 || got.OutBytes == 0 {
		t.Fatalf("%+v\n%s", got, out.String())
	}
	if l := s.Tail(r.ID, 30); !strings.Contains(l, "checked") {
		t.Fatalf("log:\n%s", l)
	}
}

// TestRunner_WorkspacePortsInDocker reaches a port inside a real workspace
// that has no network, through the exec relay (Workshop's own binary).
func TestRunner_WorkspacePortsInDocker(t *testing.T) {
	host := os.Getenv("WORKSHOP_TEST_DOCKER")
	img := os.Getenv("WORKSHOP_TEST_IMAGE")
	if host == "" || img == "" || !strings.HasPrefix(img, "alpine") {
		t.Skip("set WORKSHOP_TEST_DOCKER and WORKSHOP_TEST_IMAGE=alpine:… (busybox httpd serves the port)")
	}
	dk, err := docker.New(host)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "workshop")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/workshop")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the relay: %v\n%s", err, out)
	}
	// A small server for inside the workspace: a file, and an upgraded
	// connection that echoes (like noVNC's websocket).
	appSrc := filepath.Join(t.TempDir(), "app.go")
	if err := os.WriteFile(appSrc, []byte(portApp), 0o644); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(t.TempDir(), "app")
	build = exec.Command("go", "build", "-o", app, appSrc)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the app: %v\n%s", err, out)
	}
	appBin, _ := os.ReadFile(app)
	cfg := testConfig(t, nil)
	cfg.DockerHost, cfg.BusyLoad, cfg.RelayBin = host, 0, bin
	cfg.IdlePause = 2 * time.Second
	s := newShop(t, cfg, dk)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Loop(ctx)
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	owner, _ := s.Caller(ownerKey)
	off := false
	w, err := s.Submit(ctx, owner, Spec{Image: img, CPUs: 1, MemoryMB: 256, Network: &off, Keep: true, Hours: 1, Ports: []int{8080}, Minutes: 2,
		FilesB64: map[string]string{"app": base64.StdEncoding.EncodeToString(appBin)},
		Setup:    "chmod +x /work/app && (/work/app &)"})
	if err != nil {
		t.Fatal(err)
	}
	if w = s.Wait(ctx, w.ID, 60*time.Second); w.State != Ready {
		t.Fatalf("workspace: %s %s\n%s", w.State, w.Error, s.Tail(w.ID, 30))
	}
	get := func() (int, string) {
		req, _ := http.NewRequest("GET", srv.URL+"/api/runs/"+w.ID+"/port/8080/hello.txt", nil)
		req.Header.Set("Authorization", "Bearer "+ownerKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for i := 0; i < 3; i++ { // the same relay connection is used again
		if code, body := get(); code != 200 || body != "hello from inside" {
			t.Fatalf("port: %d %q", code, body)
		}
	}
	// A paused workspace wakes for its port.
	deadline := time.Now().Add(20 * time.Second)
	for {
		g, _ := s.Get(w.ID)
		if g.State == Paused {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never paused: %s", g.State)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if code, body := get(); code != 200 || body != "hello from inside" {
		t.Fatalf("port after pause: %d %q", code, body)
	}
	// An upgraded connection goes both ways.
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /api/runs/%s/port/8080/echo HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n", w.ID, ownerKey)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != 101 {
		t.Fatalf("upgrade: %v %v", resp, err)
	}
	fmt.Fprint(conn, "ping\n")
	line, err := br.ReadString('\n')
	if err != nil || line != "ping\n" {
		t.Fatalf("echo %q %v", line, err)
	}
	// A ready workspace keeps being measured (B.M.O shows it live).
	for i := 0; i < 40; i++ {
		if x, _ := s.Get(w.ID); x.MemoryMBNow > 0 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if x, _ := s.Get(w.ID); x.MemoryMBNow <= 0 {
		t.Fatal("no live reading of a ready workspace")
	}
	_, _ = s.Cancel(w.ID, "done")
}

const portApp = `package main

import (
	"bufio"
	"io"
	"net/http"
)

func main() {
	http.HandleFunc("/hello.txt", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "a key got through", 500)
			return
		}
		io.WriteString(w, "hello from inside")
	})
	http.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		c, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		rw.Flush()
		br := bufio.NewReader(rw)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			c.Write([]byte(line))
		}
	})
	http.ListenAndServe("127.0.0.1:8080", nil)
}
`
