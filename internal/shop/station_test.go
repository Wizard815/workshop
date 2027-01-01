package shop

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestShop_StationLimits(t *testing.T) {
	c := Caller{Name: "titan", Limits: Limits{CPUs: 2, MemoryMB: 2048, Runs: 1, Minutes: 30, Workspaces: 1, Hours: 2, Images: []string{"alpine:*"}, Ports: true, Network: true}}
	base := Spec{Image: "alpine:3.20", CPUs: 1, MemoryMB: 512, Minutes: 5, Keep: true, Hours: 1, Ports: []int{8070}}
	for name, f := range map[string]func(*Spec){
		"build":    func(s *Spec) { s.Build, s.Repo = "Dockerfile", "a/b" },
		"preview":  func(s *Spec) { s.Preview = 8070 },
		"settings": func(s *Spec) { s.Settings = "bmo" },
		"built":    func(s *Spec) { s.Image = imagePrefix + "other/x:1" },
	} {
		sp := base
		f(&sp)
		if sp.checkStation(c) == nil {
			t.Errorf("%s: allowed without the limit", name)
		}
	}
	l, err := ParseLimits("build=on,preview=on,settings=bmo")
	if err != nil {
		t.Fatal(err)
	}
	c.Limits.Build, c.Limits.Preview, c.Limits.Settings = l.Build, l.Preview, l.Settings
	sp := base
	sp.Build, sp.Repo, sp.Preview, sp.Settings = "Dockerfile", "a/b", 8070, "bmo"
	if err := sp.checkStation(c); err != nil {
		t.Fatal(err)
	}
}

func TestShop_SettingsReachTheRunNotTheSpec(t *testing.T) {
	s := newShop(t, Config{DataDir: t.TempDir(), MaxInMB: 8}, nil)
	dir := filepath.Join(s.cfg.DataDir, "settings")
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "bmo.env"), []byte("# c\nKEY=saved value\nB=saved\n"), 0o600)
	r := &Run{ID: "x", Backend: "local", Spec: Spec{Keep: true, Settings: "bmo", Env: map[string]string{"B": "mine"}}}
	in, err := s.stationIn(context.Background(), r, "exec app")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(in))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
	}
	env := files["work/.workshop/env.sh"]
	if !strings.Contains(env, "KEY='saved value'") || !strings.Contains(env, "B='mine'") {
		t.Fatalf("env: %s", env)
	}
	if files["work/.workshop/start.sh"] != "exec app" {
		t.Fatalf("start: %q", files["work/.workshop/start.sh"])
	}
	if r.Spec.Env["KEY"] != "" {
		t.Fatal("saved settings ended up in the run")
	}
	if _, err := s.settings("nope"); err == nil {
		t.Fatal("missing settings weren't reported")
	}
}

func TestHTTP_PreviewKeepsTheLoginOut(t *testing.T) {
	var gotCookie, gotAuth string
	app := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		gotCookie, gotAuth = r.Header.Get("Cookie"), r.Header.Get("Authorization")
		http.SetCookie(rw, &http.Cookie{Name: cookieName, Value: "evil"})
		http.SetCookie(rw, &http.Cookie{Name: "app", Value: "1"})
		_, _ = io.WriteString(rw, r.URL.Path)
	}))
	defer app.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	free := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	s := newShop(t, Config{DataDir: t.TempDir(), PreviewPorts: []int{free}}, nil)
	s.mu.Lock()
	s.runs["w"] = &Run{ID: "w", Kind: "workspace", State: Ready, Container: "c", LastUsed: unix(s.now()), Spec: Spec{Keep: true, Ports: []int{8070}, Preview: 8070}}
	s.mu.Unlock()
	_ = os.MkdirAll(s.dir("w"), 0o700)
	s.portDial = func(ctx context.Context, r Run, port int) (net.Conn, error) {
		return net.Dial("tcp", app.Listener.Addr().String())
	}
	open := map[string]*http.Server{}
	s.syncPreviews(open)
	if r, _ := s.get("w"); r.PreviewPort != free {
		t.Fatalf("port %d", r.PreviewPort)
	}
	req, _ := http.NewRequest("GET", "http://127.0.0.1:"+strconv.Itoa(free)+"/api/x", nil)
	req.Header.Set("Cookie", cookieName+"=secret; app=0")
	req.Header.Set("Authorization", "Bearer apps-own")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != "/api/x" || gotCookie != "app=0" || gotAuth != "Bearer apps-own" {
		t.Fatalf("body %q cookie %q auth %q", b, gotCookie, gotAuth)
	}
	if c := resp.Cookies(); len(c) != 1 || c[0].Name != "app" {
		t.Fatalf("cookies %v", c)
	}
	s.set("w", func(x *Run) { x.State = Ended })
	s.syncPreviews(open)
	if r, _ := s.get("w"); r.PreviewPort != 0 || len(open) != 0 {
		t.Fatal("the port stayed open")
	}
}

func TestHTTP_LoginNotUsedByOtherOrigins(t *testing.T) {
	w := &Web{S: &Shop{cfg: Config{PublicURL: "https://shop.example"}}}
	for origin, want := range map[string]bool{"": true, "http://host:8175": true, "https://shop.example": true, "http://host:8720": false, "null": false} {
		r := httptest.NewRequest("POST", "http://host:8175/api/runs", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if got := w.sameOrigin(r); got != want {
			t.Errorf("origin %q: %v", origin, got)
		}
	}
}
