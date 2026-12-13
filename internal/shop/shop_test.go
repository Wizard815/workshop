package shop

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wizard815/workshop/internal/docker"
	"github.com/wizard815/workshop/internal/forge"
	"github.com/wizard815/workshop/internal/gateway"
	"github.com/wizard815/workshop/internal/store"
)

const (
	ownerKey = "owner-key-0123456789abcdef0123"
	titanKey = "titan-key-0123456789abcdef0123"
	faithKey = "faith-key-0123456789abcdef0123"
	readKey  = "read-key-0123456789abcdef01234"
)

// fakeForge is a stand-in Forgejo: it records dispatches, serves one
// preset and an archive, and answers run status.
type fakeForge struct {
	mu         sync.Mutex
	dispatches []map[string]any
	status     string
	cancelled  bool
	srv        *httptest.Server
}

func newFakeForge(t *testing.T) *fakeForge {
	f := &fakeForge{status: "waiting"}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/repos/wizard/workshop-tests/actions/workflows/workshop-run.yml/dispatches", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token forge-tok" {
			http.Error(w, "no", 401)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.dispatches = append(f.dispatches, body)
		f.mu.Unlock()
		w.WriteHeader(201)
		_, _ = w.Write([]byte(`{"id": 77, "run_number": 3, "jobs": ["run"]}`))
	})
	mux.HandleFunc("GET /api/v1/repos/wizard/workshop-tests/actions/runs/77", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 77, "status": f.status, "html_url": "http://forge/wizard/workshop-tests/actions/runs/77"})
	})
	mux.HandleFunc("POST /api/v1/repos/wizard/workshop-tests/actions/runs/77/cancel", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.cancelled = true
		f.status = "cancelled"
		f.mu.Unlock()
		w.WriteHeader(204)
	})
	mux.HandleFunc("GET /api/v1/repos/wizard/workshop-tests/actions/runs/77/jobs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id": 501, "name": "run", "status": "success"}]`))
	})
	mux.HandleFunc("GET /api/v1/repos/wizard/workshop-tests/actions/jobs/501/logs", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("runner log: fetched http://workshop/job/abc/0123456789abcdef0123456789abcdef/in.tar\n"))
	})
	mux.HandleFunc("GET /api/v1/repos/wizard/workshop-tests/raw/tests/smoke.yaml", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("title: smoke test\nimage: alpine:3.20\ncpus: 1\nmemory_mb: 256\ncommand: ./check.sh\nminutes: 5\n"))
	})
	mux.HandleFunc("GET /api/v1/repos/wizard/workshop-tests/contents/tests", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"name": "smoke.yaml", "path": "tests/smoke.yaml", "type": "file"}, {"name": "smoke", "path": "tests/smoke", "type": "dir"}]`))
	})
	mux.HandleFunc("GET /api/v1/repos/wizard/workshop-tests/archive/{ref}", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(repoArchive(t, map[string]string{
			"workshop-tests/tests/smoke/check.sh": "#!/bin/sh\necho checked\n",
			"workshop-tests/README.md":            "tests\n",
			"workshop-tests/../evil":              "no",
		}))
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func repoArchive(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte(body))
	}
	tw.Close()
	zw.Close()
	return buf.Bytes()
}

func lim(t *testing.T, s string) Limits {
	l, err := ParseLimits(s)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func testConfig(t *testing.T, ff *fakeForge) Config {
	cfg := Config{
		PublicURL: "http://workshop.test", DataDir: t.TempDir(), Token: ownerKey, ReadToken: readKey,
		TotalCPUs: 4, TotalMemoryMB: 8192, GPUs: map[string]GPU{"mi50": {Devices: []string{"/dev/kfd", "/dev/dri"}, Seccomp: true, GIDs: []string{"44"}}},
		LocalGPUs: map[string]bool{}, TestsRepo: "wizard/workshop-tests", TestsRef: "main", Workflow: "workshop-run.yml",
		ForgeRunners: map[string]string{"cpu": "ubuntu-latest", "mi50": "gpu"}, DefaultImage: "debian:bookworm-slim", DefaultCPUs: 1,
		DefaultMemoryMB: 512, DefaultMinutes: 10, MaxMinutes: 120, DefaultHours: 2, QueueWait: time.Hour, IdlePause: time.Minute,
		MaxInMB: 64, MaxOutMB: 64, KeepRuns: 50,
		Callers: []Caller{
			{Name: "titan", Hash: sha256.Sum256([]byte(titanKey)), Limits: lim(t, "cpus=1,memory_mb=1024,minutes=10,runs=1,network=off,images=alpine:*|debian:*")},
			{Name: "faith", Hash: sha256.Sum256([]byte(faithKey)), Limits: lim(t, "cpus=1,memory_mb=1024,minutes=5,runs=2,per_hour=3,network=off")},
		},
	}
	if ff != nil {
		cfg.ForgeURL = ff.srv.URL
		cfg.ForgeToken = "forge-tok"
	}
	return cfg
}

func newShop(t *testing.T, cfg Config, dk *docker.Client) *Shop {
	var fj *forge.Client
	if cfg.ForgeURL != "" {
		fj = &forge.Client{URL: cfg.ForgeURL, Token: cfg.ForgeToken}
	}
	s, err := New(cfg, dk, fj)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestConfig_FromEnv(t *testing.T) {
	cfg, err := ConfigFromEnv([]string{
		"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=unix:///run/x.sock",
		"WORKSHOP_KEY_TITAN=" + titanKey, "WORKSHOP_LIMITS_TITAN=cpus=1,memory_mb=1024,network=off",
		"WORKSHOP_KEY_FAITH_KID=" + faithKey, "WORKSHOP_LIMITS_FAITH_KID=images=alpine:*,per_hour=2",
		"WORKSHOP_GPUS=mi50=/dev/kfd+/dev/dri+seccomp+gid:44,p4=nvidia", "WORKSHOP_LOCAL_GPUS=mi50",
		"WORKSHOP_FORGE_RUNNERS=cpu=ubuntu-latest,p4=gpu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Callers) != 2 || cfg.Callers[0].Name != "faith_kid" || cfg.Callers[1].Name != "titan" {
		t.Fatalf("callers %+v", cfg.Callers)
	}
	if cfg.Callers[1].Limits.Network || cfg.Callers[0].Limits.PerHour != 2 {
		t.Fatalf("limits %+v", cfg.Callers)
	}
	if g := cfg.GPUs["mi50"]; !g.Seccomp || len(g.Devices) != 2 || g.GIDs[0] != "44" || !cfg.GPUs["p4"].NVIDIA {
		t.Fatalf("gpus %+v", cfg.GPUs)
	}
	if k := cfg.gpuKinds(); !k["mi50"] || !k["p4"] {
		t.Fatalf("kinds %v", k)
	}
}

func TestConfig_RefusesWeakOrSharedKeys(t *testing.T) {
	for name, env := range map[string][]string{
		"short":    {"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=x", "WORKSHOP_KEY_TITAN=short"},
		"shared":   {"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=x", "WORKSHOP_KEY_A=" + titanKey, "WORKSHOP_KEY_B=" + titanKey},
		"owner":    {"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=x", "WORKSHOP_KEY_A=" + ownerKey},
		"no token": {"WORKSHOP_DOCKER_HOST=x"},
		"nothing":  {"WORKSHOP_TOKEN=" + ownerKey},
		"limits":   {"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=x", "WORKSHOP_KEY_A=" + titanKey, "WORKSHOP_LIMITS_A=cpu=2"},
		"gpu":      {"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=x", "WORKSHOP_LOCAL_GPUS=mi50"},
	} {
		if _, err := ConfigFromEnv(env); err == nil {
			t.Errorf("%s: started anyway", name)
		}
	}
}

func init() { lateReport = 50 * time.Millisecond }

func TestShop_CountCPUs(t *testing.T) {
	for in, want := range map[string]int{"0-87": 88, "32-43,76-87": 24, "5": 1, "0-3,8": 5, "": 0, "x": 0, "3-1": 0} {
		if got := countCPUs(in); got != want {
			t.Errorf("countCPUs(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestShop_MaxPerRun(t *testing.T) {
	cfg := testConfig(t, newFakeForge(t))
	cfg.TotalCPUs, cfg.TotalMemoryMB, cfg.MaxCPUs, cfg.MaxMemoryMB = 23, 47*1024, 8, 24*1024
	s := newShop(t, cfg, nil)
	owner := Caller{Name: "owner", Owner: true}
	for name, sp := range map[string]Spec{
		"cpus":   {Command: "true", Image: "alpine:3.20", CPUs: 9, MemoryMB: 1024, Network: netOn()},
		"memory": {Command: "true", Image: "alpine:3.20", CPUs: 1, MemoryMB: 24*1024 + 1, Network: netOn()},
	} {
		if _, err := s.Submit(context.Background(), owner, sp); err == nil || !strings.Contains(err.Error(), "one run may have at most") {
			t.Errorf("%s: want the per-run cap even for the owner, got %v", name, err)
		}
	}
	if _, err := s.Submit(context.Background(), owner, Spec{Command: "true", Image: "alpine:3.20", CPUs: 8, MemoryMB: 24 * 1024, Network: netOn()}); err != nil {
		t.Fatalf("a run at the cap was refused: %v", err)
	}
}

func TestShop_LimitsPerCaller(t *testing.T) {
	s := newShop(t, testConfig(t, newFakeForge(t)), nil)
	titan, _ := s.Caller(titanKey)
	off, on := false, true
	cases := map[string]Spec{
		"too many cpus":  {Command: "true", CPUs: 2, Network: &off},
		"network":        {Command: "true", Image: "alpine:3.20", Network: &on},
		"image":          {Command: "true", Image: "python:3.12", Network: &off},
		"gpu":            {Command: "true", Image: "alpine:3.20", GPU: "mi50", Network: &off},
		"workspace":      {Image: "alpine:3.20", Keep: true, Network: &off},
		"too long":       {Command: "true", Image: "alpine:3.20", Minutes: 11, Network: &off},
		"bad package":    {Command: "true", Image: "alpine:3.20", Packages: []string{"curl; rm -rf /"}, Network: &off},
		"escaping file":  {Command: "true", Image: "alpine:3.20", Files: map[string]string{"../x": "y"}, Network: &off},
		"workshop files": {Command: "true", Image: "alpine:3.20", Files: map[string]string{".workshop/run.sh": "y"}, Network: &off},
		"no command":     {Image: "alpine:3.20", Network: &off},
	}
	for name, sp := range cases {
		if _, err := s.Submit(context.Background(), titan, sp); err == nil {
			t.Errorf("%s: titan was allowed", name)
		}
	}
	// No Docker of its own here, so even a fine request goes to Forgejo,
	// which needs the network: refused, and said so.
	if _, err := s.Submit(context.Background(), titan, Spec{Command: "true", Image: "alpine:3.20", Network: &off}); err == nil || !strings.Contains(err.Error(), "no backend") {
		t.Fatalf("want a no-backend refusal, got %v", err)
	}
	// The owner may turn the network on, so it is told how.
	if _, err := s.Submit(context.Background(), Caller{Name: "owner", Owner: true}, Spec{Command: "true", Image: "alpine:3.20"}); err == nil || !strings.Contains(err.Error(), "network: true") {
		t.Fatalf("want a network hint, got %v", err)
	}
	if _, ok := s.Caller("nope-nope-nope-nope-nope-nope"); ok {
		t.Fatal("unknown key accepted")
	}
}

func TestShop_RateAndConcurrencyLimits(t *testing.T) {
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	cfg.Callers[1].Limits = lim(t, "cpus=1,memory_mb=1024,minutes=5,runs=2,per_hour=3,network=on")
	s := newShop(t, cfg, nil)
	faith, _ := s.Caller(faithKey)
	sp := Spec{Command: "true", Image: "alpine:3.20", Network: netOn()}
	for i := 0; i < 2; i++ {
		if _, err := s.Submit(context.Background(), faith, sp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Submit(context.Background(), faith, sp); err == nil || !strings.Contains(err.Error(), "runs going") {
		t.Fatalf("third at once: %v", err)
	}
	for _, r := range s.List("faith", 0, 0) {
		s.Cancel(r.ID, "test")
	}
	if _, err := s.Submit(context.Background(), faith, sp); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Submit(context.Background(), faith, sp); err == nil || !strings.Contains(err.Error(), "last hour") {
		t.Fatalf("fourth in an hour: %v", err)
	}
}

func TestRunner_ScriptsAndFiles(t *testing.T) {
	sp := Spec{Image: "alpine:3.20", Packages: []string{"curl", "jq"}, Setup: "echo setup", Command: "echo hi > /work/out/x",
		Env: map[string]string{"QUOTE": "it's \"here\" $HOME"}, Repo: "wizard/r", Dir: "tests/smoke",
		Files: map[string]string{"data/a.txt": "hello", "go.sh": "echo"}, FilesB64: map[string]string{"bin/b": "AAEC"}}
	in, err := buildIn("run1", sp, bytes.NewReader(repoArchive(t, map[string]string{"r-main/tests/smoke/check.sh": "x", "r-main/.workshop/run.sh": "evil"})), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(in))
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	for _, want := range []string{"work/.workshop/run.sh", "work/.workshop/env.sh", "work/repo/tests/smoke/check.sh", "work/repo/data/a.txt", "work/repo/bin/b", "work/out/"} {
		if _, ok := got[want]; !ok {
			t.Errorf("missing %s (have %v)", want, keys(got))
		}
	}
	if got["work/.workshop/run.sh"] != runScript {
		t.Error("a repo file replaced Workshop's run script")
	}
	if got["work/repo/bin/b"] != "\x00\x01\x02" {
		t.Errorf("binary file %q", got["work/repo/bin/b"])
	}
	if !strings.Contains(got["work/.workshop/env.sh"], `export QUOTE='it'\''s "here" $HOME'`) {
		t.Errorf("env not quoted: %s", got["work/.workshop/env.sh"])
	}
	if got["work/.workshop/packages"] != "curl jq" {
		t.Errorf("packages %q", got["work/.workshop/packages"])
	}
	// Too big is refused.
	if _, err := buildIn("run1", Spec{Command: "x", Files: map[string]string{"big": strings.Repeat("x", 2<<20)}}, nil, 1<<20); err == nil {
		t.Error("an oversized run was built")
	}
	opts := dockerOptions(Spec{CPUs: 2, MemoryMB: 4096, ShmMB: 1024, GPU: "mi50"}, GPU{Devices: []string{"/dev/kfd", "/dev/dri"}, Seccomp: true, GIDs: []string{"44"}})
	for _, want := range []string{"--cpus 2", "--memory 4096m", "--shm-size 1024m", "--device /dev/kfd", "--device /dev/dri", "--group-add 44", "--security-opt seccomp=unconfined"} {
		if !strings.Contains(opts, want) {
			t.Errorf("options %q lack %q", opts, want)
		}
	}
}

func keys(m map[string]string) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestRunner_RedactsLinks(t *testing.T) {
	in := "GET http://board/scene/x?jt=abc123&fps=30 and http://w/job/0102-x/0123456789abcdef0123456789abcdef/in.tar token=keep?token=zzz"
	out := Redact(in)
	for _, bad := range []string{"abc123", "0123456789abcdef0123456789abcdef", "zzz"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q still in %q", bad, out)
		}
	}
	if !strings.Contains(out, "fps=30") {
		t.Errorf("redacted too much: %q", out)
	}
}

// The whole Forgejo round trip: preset from the tests repo, dispatch, the
// runner fetching its files and reporting back, the result with its files.
func TestRunner_ForgeRoundTrip(t *testing.T) {
	forgePoll = 50 * time.Millisecond
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	s := newShop(t, cfg, nil)
	web := &Web{S: s}
	srv := httptest.NewServer(web.Handler())
	defer srv.Close()
	s.cfg.PublicURL = srv.URL

	owner, _ := s.Caller(ownerKey)
	r, err := s.Submit(context.Background(), owner, Spec{Test: "smoke", Network: netOn(), Env: map[string]string{"SECRET": "s3cret"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Backend != "forge" || r.Spec.Image != "alpine:3.20" || r.Spec.Dir != "tests/smoke" || r.Spec.Repo != "wizard/workshop-tests" {
		t.Fatalf("preset not applied: %+v", r)
	}
	if r.Spec.Env["SECRET"] != "(set)" {
		t.Fatalf("env value shown to callers: %v", r.Spec.Env)
	}
	var in map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ff.mu.Lock()
		if len(ff.dispatches) > 0 {
			in = ff.dispatches[0]["inputs"].(map[string]any)
		}
		ff.mu.Unlock()
		if in != nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if in == nil {
		t.Fatal("nothing was dispatched")
	}
	if in["runner"] != "ubuntu-latest" || in["image"] != "alpine:3.20" || !strings.Contains(in["options"].(string), "--cpus 1") {
		t.Fatalf("inputs %v", in)
	}
	job := in["job_url"].(string)
	if !strings.HasPrefix(job, srv.URL+"/job/"+r.ID+"/") {
		t.Fatalf("job url %s", job)
	}
	// Wrong key: refused.
	if resp, _ := http.Get(srv.URL + "/job/" + r.ID + "/" + strings.Repeat("0", 48) + "/in.tar"); resp.StatusCode != 403 {
		t.Fatalf("wrong job key: %d", resp.StatusCode)
	}
	// Play the runner.
	resp, err := http.Get(job + "/run.sh")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("run.sh: %v %v", err, resp.StatusCode)
	}
	resp, _ = http.Get(job + "/in.tar")
	tarBody, _ := io.ReadAll(resp.Body)
	if !bytes.Contains(tarBody, []byte("echo checked")) || !bytes.Contains(tarBody, []byte("s3cret")) {
		t.Fatal("the runner didn't get the test's files and env")
	}
	if bytes.Contains(tarBody, []byte("evil")) {
		t.Fatal("a path outside the repo got in")
	}
	if g, _ := s.Get(r.ID); g.State != Running {
		t.Fatalf("after the runner fetched: %s", g.State)
	}
	post := func(part, q string, body []byte) int {
		resp, err := http.Post(job+"/report?part="+part+q, "application/octet-stream", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}
	if c := post("log", "", []byte("== workshop: command\nchecked\nsee http://x/?token=abcdef\n")); c != 204 {
		t.Fatalf("log: %d", c)
	}
	out := repoArchive(t, map[string]string{"out/result.json": `{"ok":true}`})
	if c := post("out", "", out); c != 204 {
		t.Fatalf("out: %d", c)
	}
	if c := post("done", "&exit=0", nil); c != 204 {
		t.Fatalf("done: %d", c)
	}
	if c := post("done", "&exit=0", nil); c != 403 {
		t.Fatalf("the job link still works after done: %d", c)
	}
	ff.mu.Lock()
	ff.status = "success"
	ff.mu.Unlock()
	got := s.Wait(context.Background(), r.ID, 2*time.Second)
	if got.State != Passed || got.ExitCode == nil || *got.ExitCode != 0 {
		t.Fatalf("result %+v", got)
	}
	log, _, _ := s.ReadLog(r.ID, 0, 1<<20)
	if !strings.Contains(string(log), "checked") || strings.Contains(string(log), "abcdef") {
		t.Fatalf("log %q", log)
	}
	res := s.ResultOf(got)
	if !res.Passed || res.OutURL == "" || res.ForgeURL == "" || res.Summary != "test smoke passed in "+res.summaryTook() {
		t.Fatalf("result %+v", res)
	}
	// The out link works without a key, and only until it expires.
	resp, _ = http.Get(res.OutURL)
	if resp.StatusCode != 200 {
		t.Fatalf("out link: %d", resp.StatusCode)
	}
	if resp, _ := http.Get(strings.Replace(res.OutURL, "sig=", "sig=0", 1)); resp.StatusCode != 403 {
		t.Fatal("a changed link worked")
	}
	// The runner's own log is kept, without the job key.
	time.Sleep(200 * time.Millisecond)
	b, err := os.ReadFile(filepath.Join(cfg.DataDir, "runs", r.ID, "forge.log"))
	if err != nil || strings.Contains(string(b), "0123456789abcdef0123456789abcdef") {
		t.Fatalf("forge log %q %v", b, err)
	}
}

func (r Result) summaryTook() string {
	return (time.Duration(r.Seconds) * time.Second).String()
}

func TestRunner_ForgeJobEndsWithoutReport(t *testing.T) {
	forgePoll = 50 * time.Millisecond
	ff := newFakeForge(t)
	s := newShop(t, testConfig(t, ff), nil)
	owner, _ := s.Caller(ownerKey)
	r, err := s.Submit(context.Background(), owner, Spec{Command: "true", Backend: "forge", Network: netOn()})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	ff.mu.Lock()
	ff.status = "failure"
	ff.mu.Unlock()
	got := s.Wait(context.Background(), r.ID, 10*time.Second)
	if got.State != Failed || !strings.Contains(got.Note, "without reporting back") {
		t.Fatalf("%+v", got)
	}
}

func TestHTTP_KeysAndOwnership(t *testing.T) {
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	cfg.Callers[0].Limits = lim(t, "cpus=1,memory_mb=1024,minutes=10,runs=3,network=on")
	s := newShop(t, cfg, nil)
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	do := func(method, path, key, body string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp, m
	}
	if resp, _ := do("GET", "/api/runs", "", ""); resp.StatusCode != 401 {
		t.Fatalf("no key: %d", resp.StatusCode)
	}
	resp, m := do("POST", "/api/runs", titanKey, `{"command": "true", "image": "alpine:3.20", "network": true}`)
	if resp.StatusCode != 200 {
		t.Fatalf("titan run: %d %v", resp.StatusCode, m)
	}
	id := m["run"].(map[string]any)["id"].(string)
	if resp, _ := do("POST", "/api/runs", readKey, `{"command": "true"}`); resp.StatusCode != 403 {
		t.Fatalf("read key started a run: %d", resp.StatusCode)
	}
	if resp, _ := do("GET", "/api/runs/"+id, faithKey, ""); resp.StatusCode != 404 {
		t.Fatalf("faith saw titan's run: %d", resp.StatusCode)
	}
	if resp, _ := do("POST", "/api/runs/"+id+"/cancel", faithKey, ""); resp.StatusCode != 404 {
		t.Fatalf("faith cancelled titan's run: %d", resp.StatusCode)
	}
	if resp, _ := do("GET", "/api/runs/"+id, readKey, ""); resp.StatusCode != 200 {
		t.Fatalf("read key can't read: %d", resp.StatusCode)
	}
	_, m = do("GET", "/api/runs", faithKey, "")
	if n := len(m["runs"].([]any)); n != 0 {
		t.Fatalf("faith lists %d runs of others", n)
	}
	_, m = do("GET", "/api/runs?since=1", readKey, "")
	runs := m["runs"].([]any)
	if len(runs) != 1 || runs[0].(map[string]any)["summary"] == "" {
		t.Fatalf("overseer list %v", m)
	}
	if _, ok := runs[0].(map[string]any)["log_tail"]; ok {
		t.Fatal("listing carries logs")
	}
	if resp, _ := do("POST", "/api/runs/"+id+"/cancel", titanKey, ""); resp.StatusCode != 200 {
		t.Fatalf("titan can't cancel its own: %d", resp.StatusCode)
	}
	// MCP: list tools, and a caller sees only its own runs.
	resp, m = do("POST", "/mcp", faithKey, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	if resp.StatusCode != 200 || len(m["result"].(map[string]any)["tools"].([]any)) < 10 {
		t.Fatalf("tools/list %v", m)
	}
	_, m = do("POST", "/mcp", faithKey, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"get_run","arguments":{"id":"`+id+`"}}}`)
	if res := m["result"].(map[string]any); res["isError"] != true {
		t.Fatalf("faith read titan's run over MCP: %v", res)
	}
	if resp, _ := do("POST", "/mcp", readKey, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); resp.StatusCode != 403 {
		t.Fatalf("read key on MCP: %d", resp.StatusCode)
	}
}

func TestGateway_JobOverRunGateway(t *testing.T) {
	forgePoll = 50 * time.Millisecond
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	cfg.Callers[0].Limits = lim(t, "cpus=1,memory_mb=1024,minutes=10,runs=2,network=on")
	s := newShop(t, cfg, nil)
	gw := gateway.New(gateway.Options{App: "workshop"}, s.GatewayKeys(), &GatewayBackend{S: s})
	web := &Web{S: s, GW: gw}
	srv := httptest.NewServer(web.Handler())
	defer srv.Close()
	s.cfg.PublicURL = srv.URL
	cl := &gateway.Client{BaseURL: srv.URL, Key: titanKey}
	ctx := context.Background()
	// Over its limits: refused before a run exists.
	if _, err := cl.Start(ctx, gateway.Request{Op: "job", Args: map[string]string{"command": "true", "cpus": "3"}}, ""); err == nil {
		t.Fatal("titan got 3 CPUs over the gateway")
	}
	run, err := cl.Start(ctx, gateway.Request{Op: "job", Args: map[string]string{"command": "echo hi", "image": "alpine:3.20", "network": "on"}, Note: "try the new image"}, "idem-1")
	if err != nil {
		t.Fatal(err)
	}
	// Play the runner once it is dispatched.
	var job string
	for i := 0; i < 100 && job == ""; i++ {
		ff.mu.Lock()
		if len(ff.dispatches) > 0 {
			job = ff.dispatches[0]["inputs"].(map[string]any)["job_url"].(string)
		}
		ff.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}
	if job == "" {
		t.Fatal("not dispatched")
	}
	http.Post(job+"/report?part=log", "application/octet-stream", strings.NewReader("hi\n"))
	http.Post(job+"/report?part=done&exit=3", "application/octet-stream", nil)
	var final gateway.Run
	for i := 0; i < 100; i++ {
		final, err = cl.Get(ctx, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gateway.Terminal(final.Status) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if final.Status != gateway.Failed {
		t.Fatalf("status %s", final.Status)
	}
	var res Result
	if err := json.Unmarshal([]byte(final.Output), &res); err != nil {
		t.Fatalf("output %q", final.Output)
	}
	if res.Passed || res.ExitCode == nil || *res.ExitCode != 3 || !strings.Contains(res.LogTail, "hi") || res.Link == "" {
		t.Fatalf("result %+v", res)
	}
	if s.List("titan", 0, 0)[0].Spec.Title != "try the new image" {
		t.Fatal("the note didn't become the title")
	}
}

func TestShop_ImageGlobs(t *testing.T) {
	for _, c := range []struct {
		glob, image string
		ok          bool
	}{
		{"mirror.gcr.io/*", "mirror.gcr.io/library/alpine:3.20", true},
		{"python:3.*", "python:3.12-slim", true},
		{"python:3.*", "python:2.7", false},
		{"debian:*", "evil/debian:12", false},
		{"*", "anything/at:all", true},
	} {
		if got := globAny([]string{c.glob}, c.image); got != c.ok {
			t.Errorf("%s vs %s: %v", c.glob, c.image, got)
		}
	}
}

func gpuTestShop(t *testing.T) (*Shop, Config) {
	cfg := testConfig(t, newFakeForge(t))
	cfg.DefaultGPU, cfg.GPUCPUs, cfg.GPUMemoryMB, cfg.GPUShmMB, cfg.GPURetry = "mi50", 2, 2048, 1024, true
	cfg.Callers[0].Defaults = Defaults{CPUs: 0.5, MemoryMB: 768, Image: "alpine:3.20"}
	cfg.Callers = append(cfg.Callers, Caller{Name: "bench", Limits: lim(t, "cpus=1,memory_mb=4096,gpus=mi50,runs=3")})
	return newShop(t, cfg, nil), cfg
}

func TestShop_DefaultWorkerSize(t *testing.T) {
	s, cfg := gpuTestShop(t)
	owner := Caller{Name: "owner", Owner: true}

	// Asks for nothing: the CPU worker.
	got := s.defaultsFor(owner, Spec{Command: "make test"})
	if got.CPUs != 1 || got.MemoryMB != 512 || got.GPU != "" || got.Image != "debian:bookworm-slim" {
		t.Fatalf("cpu worker: %+v", got)
	}
	// Looks like it needs a GPU: the GPU worker and its size.
	got, why := s.sizeFor(owner, Spec{Command: "python -c 'import torch; print(torch.cuda.is_available())'"})
	if got.GPU != "mi50" || got.CPUs != 2 || got.MemoryMB != 2048 || got.ShmMB != 1024 || why == "" {
		t.Fatalf("gpu worker: %+v %q", got, why)
	}
	// "none" keeps it on the CPU worker; sizes the request names win.
	got = s.defaultsFor(owner, Spec{Command: "nvidia-smi", GPU: "none", CPUs: 3})
	if got.GPU != "" || got.CPUs != 3 {
		t.Fatalf("opt-out: %+v", got)
	}
	// titan's own worker size wins; it may not use the GPU, so it never gets one.
	got = s.defaultsFor(cfg.Callers[0], Spec{Command: "rocm-smi"})
	if got.CPUs != 0.5 || got.MemoryMB != 768 || got.Image != "alpine:3.20" || got.GPU != "" {
		t.Fatalf("titan: %+v", got)
	}
	// bench may use mi50: it gets the GPU worker, cut down to its own limits.
	got = s.defaultsFor(cfg.Callers[2], Spec{Command: "llama-bench -ngl 99"})
	if got.GPU != "mi50" || got.CPUs != 1 || got.MemoryMB != 2048 {
		t.Fatalf("bench: %+v", got)
	}
	for _, cmd := range []string{"echo hipster", "cudahy", "pip install requests"} {
		if why := needsGPU(Spec{Command: cmd}); why != "" {
			t.Errorf("%q: guessed a GPU (%s)", cmd, why)
		}
	}

	// A caller's defaults must fit inside its limits.
	_, err := ConfigFromEnv([]string{
		"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=unix:///run/x.sock",
		"WORKSHOP_KEY_TITAN=" + titanKey, "WORKSHOP_LIMITS_TITAN=cpus=1,memory_mb=1024",
		"WORKSHOP_DEFAULTS_TITAN=cpus=2",
	})
	if err == nil || !strings.Contains(err.Error(), "WORKSHOP_DEFAULTS_TITAN") {
		t.Fatalf("want a defaults error, got %v", err)
	}
	c, err := ConfigFromEnv([]string{
		"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=unix:///run/x.sock",
		"WORKSHOP_GPUS=p4=nvidia", "WORKSHOP_LOCAL_GPUS=p4", "WORKSHOP_GPU=p4", "WORKSHOP_GPU_CPUS=6",
		"WORKSHOP_KEY_TITAN=" + titanKey, "WORKSHOP_LIMITS_TITAN=cpus=2,memory_mb=2048,gpus=p4",
		"WORKSHOP_DEFAULTS_TITAN=cpus=2,memory_mb=2048,gpu=none",
	})
	if err != nil || c.DefaultGPU != "p4" || c.GPUCPUs != 6 || !c.GPURetry || c.Callers[0].Defaults.GPU != "none" {
		t.Fatalf("parse: %v %+v", err, c)
	}
	if _, err := ConfigFromEnv([]string{"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=unix:///x", "WORKSHOP_GPU=mi50"}); err == nil {
		t.Fatal("an unknown WORKSHOP_GPU was accepted")
	}
}

func TestRunner_GPURetryAfterGPUError(t *testing.T) {
	s, cfg := gpuTestShop(t)
	one := 1
	fail := func(c Caller, sp Spec, log string) Run {
		t.Helper()
		r, err := s.Submit(context.Background(), c, sp)
		if err != nil {
			t.Fatal(err)
		}
		s.appendLog(r.ID, log)
		s.end(r.ID, Failed, "exit 1", &one)
		got, _ := s.Get(r.ID)
		return got
	}
	bench := cfg.Callers[2]
	r := fail(bench, Spec{Command: "python train.py", Image: "python:3.12", Network: netOn()}, "RuntimeError: No CUDA GPUs are available\n")
	if r.RetriedAs == "" || r.RetriedAs == retryPending {
		t.Fatalf("no retry: %+v", r)
	}
	n, _ := s.Get(r.RetriedAs)
	if n.RetryOf != r.ID || n.Spec.GPU != "mi50" || n.Spec.CPUs != 1 || n.Spec.MemoryMB != 2048 || n.Caller != "bench" {
		t.Fatalf("retry: %+v", n)
	}
	// Waiting on the first run gives the retry's answer.
	if w := s.Wait(context.Background(), r.ID, 50*time.Millisecond); w.ID != n.ID {
		t.Fatalf("wait gave %s, want %s", w.ID, n.ID)
	}
	// A retry that fails again isn't tried a third time.
	s.appendLog(n.ID, "no CUDA-capable device is detected\n")
	s.end(n.ID, Failed, "exit 1", &one)
	if n, _ = s.Get(n.ID); n.RetriedAs != "" {
		t.Fatalf("retried twice: %+v", n)
	}
	// Not for: an ordinary failure, gpu "none", or a caller without the GPU.
	if r := fail(bench, Spec{Command: "false", Network: netOn()}, "assert 1 == 2\n"); r.RetriedAs != "" {
		t.Fatal("retried an ordinary failure")
	}
	if r := fail(bench, Spec{Command: "python x.py", GPU: "none", Network: netOn()}, "No CUDA GPUs are available\n"); r.RetriedAs != "" {
		t.Fatal("retried a gpu none run")
	}
	nogpu := Caller{Name: "faith", Limits: lim(t, "cpus=1,memory_mb=1024,runs=3,network=on")}
	if r := fail(nogpu, Spec{Command: "python x.py", Image: "alpine:3.20", Network: netOn()}, "No CUDA GPUs are available\n"); r.RetriedAs != "" {
		t.Fatal("retried for a caller with no GPU")
	}
}

func TestHTTP_HistoryDatabase(t *testing.T) {
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	cfg.Callers[0].Limits = lim(t, "cpus=1,memory_mb=1024,minutes=10,runs=3,network=on")
	cfg.KeepRuns = 1
	s := newShop(t, cfg, nil)
	titan, _ := s.Caller(titanKey)
	one := 1
	var ids []string
	for i, msg := range []string{"token=abc123 assert failed in parser", "all good"} {
		r, err := s.Submit(context.Background(), titan, Spec{Command: "make test-" + strconv.Itoa(i), Image: "alpine:3.20", Network: netOn(), Env: map[string]string{"K": "secret-env"}})
		if err != nil {
			t.Fatal(err)
		}
		s.appendLog(r.ID, msg+"\n")
		s.end(r.ID, Failed, "exit 1", &one)
		ids = append(ids, r.ID)
	}
	s.prune() // keeps 1 folder; the history keeps both
	if _, ok := s.Get(ids[0]); ok {
		ids[0], ids[1] = ids[1], ids[0] // same second: either may go
	}
	if _, ok := s.Get(ids[0]); ok {
		t.Fatal("prune kept both runs")
	}
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	get := func(path, key string) (int, map[string]any, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return resp.StatusCode, m, string(b)
	}
	word := "parser" // a word only in the pruned run's log
	if t0, _ := s.db.Log(ids[0]); !strings.Contains(t0, word) {
		word = "good"
	}
	code, m, _ := get("/api/history?log="+word, titanKey)
	if runs, _ := m["runs"].([]any); code != 200 || len(runs) != 1 || runs[0].(map[string]any)["id"] != ids[0] {
		t.Fatalf("titan log search: %d %v", code, m)
	}
	code, m, body := get("/api/history/"+ids[0], titanKey)
	if code != 200 || m["kept"] != false || !strings.Contains(m["log_tail"].(string), word) {
		t.Fatalf("pruned run from history: %d %v", code, m)
	}
	if strings.Contains(body, "abc123") || strings.Contains(body, "secret-env") {
		t.Fatalf("history leaked a secret: %s", body)
	}
	// Other callers see nothing of titan's; the read key sees rows but no logs.
	if code, m, _ := get("/api/history", faithKey); code != 200 || len(m["runs"].([]any)) != 0 {
		t.Fatalf("faith saw titan's history: %v", m)
	}
	if code, _, _ := get("/api/history/"+ids[0], faithKey); code != 404 {
		t.Fatalf("faith read titan's run: %d", code)
	}
	if code, _, _ := get("/api/history?log=parser", readKey); code != 403 {
		t.Fatalf("read key searched logs: %d", code)
	}
	if code, m, _ := get("/api/history/"+ids[0], readKey); code != 200 || m["log_tail"] != nil {
		t.Fatalf("read key got a log: %v", m)
	}
	code, m, _ = get("/api/stats", readKey)
	if st, _ := m["callers"].([]any); code != 200 || len(st) != 1 || st[0].(map[string]any)["runs"].(float64) != 2 {
		t.Fatalf("stats: %v", m)
	}
	// A restart rebuilds nothing it already has and keeps the rest.
	s.Close()
	s2 := newShop(t, cfg, nil)
	if rows, _ := s2.History(store.Query{}); len(rows) != 2 {
		t.Fatalf("after restart: %d rows", len(rows))
	}
}

func TestHTTP_HeldRuns(t *testing.T) {
	ff := newFakeForge(t)
	cfg := testConfig(t, ff)
	cfg.Callers[0].Limits = lim(t, "cpus=1,memory_mb=1024,minutes=10,runs=2,network=on")
	s := newShop(t, cfg, nil)
	clock := time.Unix(1_800_000_000, 0)
	var cmu sync.Mutex
	s.now = func() time.Time { cmu.Lock(); defer cmu.Unlock(); return clock }
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	do := func(method, path, key, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&m)
		return resp.StatusCode, m
	}
	runOf := func(m map[string]any) map[string]any { r, _ := m["run"].(map[string]any); return r }
	dispatched := func() int { ff.mu.Lock(); defer ff.mu.Unlock(); return len(ff.dispatches) }

	// Held: in the queue, not sent.
	code, m := do("POST", "/api/runs", titanKey, `{"command": "true", "image": "alpine:3.20", "network": true, "hold": true}`)
	if code != 200 || runOf(m)["state"] != Held || runOf(m)["hold"] != true {
		t.Fatalf("held run: %d %v", code, m)
	}
	held := runOf(m)["id"].(string)
	if sp := runOf(m)["spec"].(map[string]any); sp["hold"] != nil {
		t.Fatalf("hold stayed in the spec: %v", sp)
	}
	time.Sleep(100 * time.Millisecond)
	if n := dispatched(); n != 0 {
		t.Fatalf("a held run was sent to Forgejo (%d dispatches)", n)
	}
	// Scheduled: waits for its time.
	at := clock.Add(time.Hour).Unix()
	code, m = do("POST", "/api/runs", titanKey, fmt.Sprintf(`{"command": "true", "image": "alpine:3.20", "network": true, "start_at": %d}`, at))
	if code != 200 || runOf(m)["state"] != Held || runOf(m)["hold"] == true {
		t.Fatalf("scheduled run: %d %v", code, m)
	}
	timed := runOf(m)["id"].(string)
	// Held runs count toward the caller's limit of runs going.
	if code, m = do("POST", "/api/runs", titanKey, `{"command": "true", "image": "alpine:3.20", "network": true, "hold": true}`); code != 400 {
		t.Fatalf("third run past runs=2: %d %v", code, m)
	}
	if code, _ = do("POST", "/api/runs", titanKey, fmt.Sprintf(`{"command": "true", "image": "alpine:3.20", "network": true, "start_at": %d}`, clock.Add(40*24*time.Hour).Unix())); code != 400 {
		t.Fatalf("start_at 40 days ahead: %d", code)
	}
	// Only the run's caller (or the owner) releases it; never the read key.
	if code, _ = do("POST", "/api/runs/"+held+"/release", faithKey, ""); code != 404 {
		t.Fatalf("faith released titan's run: %d", code)
	}
	if code, _ = do("POST", "/api/runs/"+held+"/release", readKey, ""); code != 403 {
		t.Fatalf("read key released a run: %d", code)
	}
	s.releaseDue()
	if r, _ := s.Get(timed); r.State != Held {
		t.Fatalf("released before its time: %s", r.State)
	}
	cmu.Lock()
	clock = clock.Add(61 * time.Minute)
	cmu.Unlock()
	s.releaseDue()
	if r, _ := s.Get(held); r.State != Held {
		t.Fatalf("a run held for a release went at another run's time: %s", r.State)
	}
	code, m = do("POST", "/api/runs/"+held+"/release", titanKey, "")
	if code != 200 {
		t.Fatalf("release: %d %v", code, m)
	}
	deadline := time.Now().Add(5 * time.Second)
	for dispatched() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := dispatched(); n != 2 {
		t.Fatalf("want both runs sent once released, got %d dispatches", n)
	}
	if code, _ = do("POST", "/api/runs/"+held+"/release", titanKey, ""); code != 409 {
		t.Fatalf("releasing a sent run: %d", code)
	}
	// A run already sent to Forgejo can't be held again.
	if code, _ = do("POST", "/api/runs/"+held+"/hold", ownerKey, ""); code != 409 {
		t.Fatalf("holding a sent run: %d", code)
	}
	// A held run can be cancelled and is no longer active.
	code, m = do("POST", "/api/runs", ownerKey, `{"command": "true", "image": "alpine:3.20", "network": true, "hold": true}`)
	id := runOf(m)["id"].(string)
	if code, m = do("POST", "/api/runs/"+id+"/cancel", ownerKey, ""); code != 200 || runOf(m)["state"] != Cancelled {
		t.Fatalf("cancel held: %d %v", code, m)
	}
	// The gateway runs jobs now: no hold there.
	if _, err := specFromArgs(map[string]string{"command": "true", "spec": `{"hold": true}`}); err == nil {
		t.Fatal("gateway took a held job")
	}
}

func TestShop_HoldQueuedLocalRun(t *testing.T) {
	cfg := testConfig(t, nil)
	cfg.DockerHost = "unix:///nonexistent.sock"
	dk, _ := docker.New(cfg.DockerHost)
	s := newShop(t, cfg, dk)
	owner, _ := s.Caller(ownerKey)
	// Not running the loop, so the run stays queued.
	r, err := s.Submit(context.Background(), owner, Spec{Command: "true", Image: "alpine:3.20", Backend: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if r.State != Queued {
		t.Fatalf("state %s", r.State)
	}
	if r, err = s.Hold(r.ID, "wizard"); err != nil || r.State != Held || !r.Hold {
		t.Fatalf("hold: %v %+v", err, r)
	}
	if b := s.Budget(); b.Queued != 0 {
		t.Fatalf("a held run counts as queued for room: %+v", b)
	}
	s.mu.Lock()
	s.runs[r.ID].State = Held // and it survives a restart held
	s.mu.Unlock()
	s.Recover(context.Background())
	if g, _ := s.Get(r.ID); g.State != Held {
		t.Fatalf("after restart: %s", g.State)
	}
	if r, err = s.Release(r.ID, "wizard"); err != nil || r.State != Queued {
		t.Fatalf("release: %v %+v", err, r)
	}
}

func TestHTTP_InfoShowsCallersToTheOwnerOnly(t *testing.T) {
	s := newShop(t, testConfig(t, nil), nil)
	owner, _ := s.Caller(ownerKey)
	titan, _ := s.Caller(titanKey)
	b, _ := json.Marshal(s.Info(owner))
	if !strings.Contains(string(b), `"callers":[{"name":"titan"`) || strings.Contains(string(b), "Hash") {
		t.Fatalf("owner info: %s", b)
	}
	if _, ok := s.Info(titan)["callers"]; ok {
		t.Fatal("a caller saw the other callers' limits")
	}
}

func TestShop_ScheduleTimes(t *testing.T) {
	loc := time.FixedZone("EST", -5*3600)
	now := time.Date(2026, 12, 12, 19, 30, 0, 0, loc) // Saturday
	daily := store.Schedule{At: "03:00"}
	if got := nextAfter(daily, now, loc); !got.Equal(time.Date(2026, 12, 13, 3, 0, 0, 0, loc)) {
		t.Fatalf("daily: %v", got)
	}
	weekdays := store.Schedule{At: "03:00", Days: "mon,fri"}
	if got := nextAfter(weekdays, now, loc); !got.Equal(time.Date(2026, 12, 14, 3, 0, 0, 0, loc)) {
		t.Fatalf("mon,fri: %v", got)
	}
	later := store.Schedule{At: "20:00"}
	if got := nextAfter(later, now, loc); !got.Equal(time.Date(2026, 12, 12, 20, 0, 0, 0, loc)) {
		t.Fatalf("later today: %v", got)
	}
	// Every 6h keeps its beat after a late turn.
	beat := store.Schedule{Every: 6 * 3600, NextAt: time.Date(2026, 12, 12, 18, 0, 0, 0, loc).Unix()}
	if got := nextAfter(beat, now, loc); !got.Equal(time.Date(2026, 12, 13, 0, 0, 0, 0, loc)) {
		t.Fatalf("every 6h: %v", got)
	}
	if got := nextAfter(store.Schedule{Every: 3600}, now, loc); !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("new every: %v", got)
	}
}

func TestShop_Schedules(t *testing.T) {
	forgePoll = 50 * time.Millisecond
	cfg := testConfig(t, newFakeForge(t))
	cfg.Callers[1].Limits = lim(t, "cpus=1,memory_mb=1024,minutes=5,runs=3,network=on,schedules=1")
	s := newShop(t, cfg, nil)
	clock := time.Now()
	var mu sync.Mutex
	s.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	step := func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	faith, _ := s.Caller(faithKey)
	titan, _ := s.Caller(titanKey)
	job := Spec{Command: "true", Image: "alpine:3.20", Title: "nightly", Network: netOn()}

	bad := map[string]ScheduleIn{
		"no when":     {Spec: job},
		"both":        {Spec: job, At: "03:00", Every: "6h"},
		"too often":   {Spec: job, Every: "1m"},
		"bad time":    {Spec: job, At: "25:00"},
		"bad day":     {Spec: job, At: "03:00", Days: "funday"},
		"workspace":   {Spec: Spec{Image: "alpine:3.20", Keep: true}, Every: "1h"},
		"held":        {Spec: Spec{Command: "true", Image: "alpine:3.20", Hold: true}, Every: "1h"},
		"over limits": {Spec: Spec{Command: "true", Image: "alpine:3.20", CPUs: 4}, Every: "1h"},
	}
	for name, in := range bad {
		if _, err := s.AddSchedule(context.Background(), faith, in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	x, err := s.AddSchedule(context.Background(), faith, ScheduleIn{Spec: job, Every: "1h"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddSchedule(context.Background(), faith, ScheduleIn{Spec: job, Every: "2h"}); err == nil || !strings.Contains(err.Error(), "its limit") {
		t.Fatalf("second schedule: %v", err)
	}
	// Not due yet: nothing runs.
	s.runSchedules()
	if n := len(s.List("faith", 0, 0)); n != 0 {
		t.Fatalf("ran early: %d", n)
	}
	// Due: one run, as faith, and the next time moves on.
	step(time.Hour + time.Second)
	s.runSchedules()
	s.runSchedules()
	runs := s.List("faith", 0, 0)
	if len(runs) != 1 || runs[0].Caller != "faith" || runs[0].Spec.Title != "nightly" {
		t.Fatalf("runs: %+v", runs)
	}
	got, _ := s.db.Schedule(x.ID)
	if got.LastRun != runs[0].ID || got.Runs != 1 || got.NextAt <= unix(s.now()) {
		t.Fatalf("after a turn: %+v", got)
	}
	// Due again while the last run still goes: skipped, said why.
	step(time.Hour)
	s.runSchedules()
	got, _ = s.db.Schedule(x.ID)
	if len(s.List("faith", 0, 0)) != 1 || !strings.Contains(got.LastError, "still going") {
		t.Fatalf("not skipped: %+v", got)
	}
	// Paused: never runs; others can't touch it.
	if _, err := s.PauseSchedule(titan, x.ID, true); err == nil {
		t.Fatal("titan paused faith's schedule")
	}
	if err := s.DeleteSchedule(titan, x.ID); err == nil {
		t.Fatal("titan deleted faith's schedule")
	}
	if _, err := s.PauseSchedule(faith, x.ID, true); err != nil {
		t.Fatal(err)
	}
	s.Cancel(runs[0].ID, "test")
	step(3 * time.Hour)
	s.runSchedules()
	if len(s.List("faith", 0, 0)) != 1 {
		t.Fatal("a paused schedule ran")
	}
	// Run now works while paused, and doesn't move the next time.
	if r, err := s.RunScheduleNow(context.Background(), faith, x.ID); err != nil || r.Caller != "faith" {
		t.Fatalf("run now: %v", err)
	}
	if xs, _ := s.Schedules(titan, false); len(xs) != 0 {
		t.Fatal("titan sees faith's schedules")
	}
	if xs, _ := s.Schedules(Caller{Name: "reader"}, true); len(xs) != 1 || xs[0].Spec.Command != "true" {
		t.Fatalf("read key: %+v", xs)
	}
	if err := s.DeleteSchedule(faith, x.ID); err != nil {
		t.Fatal(err)
	}
}

func TestShop_PortsNeedWorkspaceAndLimit(t *testing.T) {
	cfg := testConfig(t, nil)
	cfg.Callers = append(cfg.Callers,
		Caller{Name: "bmo", Hash: sha256.Sum256([]byte("bmo-key-0123456789abcdef012345")), Limits: lim(t, "cpus=2,memory_mb=4096,runs=3,workspaces=3,hours=2,network=on,ports=on,images=bmo-runner:*")},
		Caller{Name: "plain", Hash: sha256.Sum256([]byte("plain-key-0123456789abcdef0123")), Limits: lim(t, "cpus=2,memory_mb=4096,workspaces=1,network=on")})
	s := newShop(t, cfg, nil)
	ctx := context.Background()
	bmo, _ := s.Caller("bmo-key-0123456789abcdef012345")
	plain, _ := s.Caller("plain-key-0123456789abcdef0123")
	on, off := true, false
	ws := func(ports []int, net *bool) Spec {
		return Spec{Image: "bmo-runner:4.7.2", CPUs: 1, MemoryMB: 1024, Keep: true, Hours: 1, Ports: ports, Network: net}
	}
	for _, c := range []struct {
		name string
		who  Caller
		sp   Spec
		want string
	}{
		{"a job", bmo, Spec{Image: "bmo-runner:4.7.2", Command: "true", Ports: []int{7070}, Network: &on}, "for workspaces"},
		{"low port", bmo, ws([]int{80}, &on), "1024 to 65535"},
		{"twice", bmo, ws([]int{7070, 7070}, &on), "each port once"},
		{"too many", bmo, ws([]int{7070, 7071, 7072, 7073, 7074}, &on), "at most"},
		{"not in its limits", plain, ws([]int{7070}, &on), "ports=on"},
	} {
		if _, err := s.Submit(ctx, c.who, c.sp); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	for _, n := range []*bool{&on, &off} { // the relay needs no network
		sp := ws([]int{7070, 6080}, n)
		sp.Minutes = 10
		if err := sp.check(bmo, nil, 120); err != nil {
			t.Fatalf("bmo workspace with ports (network %v): %v", *n, err)
		}
	}
	if l := lim(t, "ports=on"); !l.Ports {
		t.Fatal("ports=on not read")
	}
	if l := lim(t, ""); l.Ports {
		t.Fatal("ports on by default")
	}
}

func TestHTTP_PortProxy(t *testing.T) {
	// The workspace's own server: it must never see the caller's key.
	var gotAuth, gotCookie, gotPath string
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotCookie, gotPath = r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.URL.RequestURI()
		_, _ = w.Write([]byte("hello from the workspace"))
	}))
	defer app.Close()
	_, appPort, _ := strings.Cut(strings.TrimPrefix(app.URL, "http://"), ":")

	const bmoKey = "bmo-key-0123456789abcdef012345"
	cfg := testConfig(t, nil)
	cfg.Callers = append(cfg.Callers, Caller{Name: "bmo", Hash: sha256.Sum256([]byte(bmoKey)), Limits: lim(t, "workspaces=2,hours=2,ports=on")})
	s := newShop(t, cfg, nil)
	now := unix(s.now())
	s.mu.Lock()
	s.runs["ws1"] = &Run{ID: "ws1", Caller: "bmo", Kind: "workspace", State: Ready, Spec: Spec{Keep: true, Ports: []int{7070}},
		LastUsed: now - 100, Container: "c1"}
	s.runs["job1"] = &Run{ID: "job1", Caller: "bmo", Kind: "job", State: Running}
	s.mu.Unlock()
	_ = os.MkdirAll(s.dir("ws1"), 0o700)
	// Stands in for the exec relay: straight to the app's port.
	s.portDial = func(ctx context.Context, r Run, port int) (net.Conn, error) {
		return net.Dial("tcp", "127.0.0.1:"+appPort)
	}
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	get := func(path, key string) (int, string) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		req.Header.Set("Cookie", "workshop_session=nope")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	code, body := get("/api/runs/ws1/port/7070/logs?after=5", bmoKey)
	if code != 200 || body != "hello from the workspace" {
		t.Fatalf("own workspace: %d %s", code, body)
	}
	if gotAuth != "" || gotCookie != "" || gotPath != "/logs?after=5" {
		t.Fatalf("the workspace saw auth %q cookie %q path %q", gotAuth, gotCookie, gotPath)
	}
	if r, _ := s.get("ws1"); r.LastUsed < now {
		t.Fatal("use through the proxy didn't count as use")
	}
	for _, c := range []struct {
		path, key string
		want      int
	}{
		{"/api/runs/ws1/port/7070/", "", 401},
		{"/api/runs/ws1/port/7070/", readKey, 403},
		{"/api/runs/ws1/port/7070/", titanKey, 404}, // someone else's workspace
		{"/api/runs/ws1/port/6080/", bmoKey, 409},   // a port it didn't ask for
		{"/api/runs/job1/port/7070/", bmoKey, 409},  // a job
		{"/api/runs/ws1/port/7070/", ownerKey, 200},
	} {
		if code, body := get(c.path, c.key); code != c.want {
			t.Errorf("%s with %q: %d %s, want %d", c.path, c.key, code, body, c.want)
		}
	}
	// Once the workspace ends, its ports go.
	s.end("ws1", Ended, "closed", nil)
	if code, _ := get("/api/runs/ws1/port/7070/", bmoKey); code != 409 {
		t.Fatalf("ended workspace still proxied: %d", code)
	}
}

func TestRunner_RelayMustBeStatic(t *testing.T) {
	dir := t.TempDir()
	for name, env := range map[string]string{"static": "0", "dynamic": "1"} {
		out := filepath.Join(dir, name)
		cmd := exec.Command("go", "build", "-o", out, "../../cmd/workshop")
		cmd.Env = append(os.Environ(), "CGO_ENABLED="+env)
		if b, err := cmd.CombinedOutput(); err != nil {
			if name == "dynamic" {
				t.Logf("no cgo here (%v), skipping the dynamic build", err)
				continue
			}
			t.Fatalf("%v\n%s", err, b)
		}
		b, _ := os.ReadFile(out)
		if got := static(b); got != (name == "static") {
			t.Errorf("%s build: static = %v", name, got)
		}
	}
	if static([]byte("#!/bin/sh\n")) {
		t.Error("a script is not a static binary")
	}
}

func TestShop_NetworkOffUnlessAsked(t *testing.T) {
	cfg := testConfig(t, nil)
	cfg.Callers = append(cfg.Callers, Caller{Name: "net", Hash: sha256.Sum256([]byte("net-key-0123456789abcdef0123456")), Limits: lim(t, "network=on")})
	s := newShop(t, cfg, nil)
	netc, _ := s.Caller("net-key-0123456789abcdef0123456")
	titan, _ := s.Caller(titanKey)
	on := true
	base := Spec{Image: "alpine:3.20", CPUs: 1, MemoryMB: 256, Minutes: 5, Command: "true"}
	if base.HasNetwork() {
		t.Fatal("a request that says nothing has a network")
	}
	withNet := base
	withNet.Network = &on
	if err := withNet.check(netc, nil, 60); err != nil {
		t.Fatalf("a caller allowed the network can turn it on: %v", err)
	}
	if err := withNet.check(titan, nil, 60); err == nil || !strings.Contains(err.Error(), "may not turn the network on") {
		t.Fatalf("titan (network=off) turned it on: %v", err)
	}
	pk := base
	pk.Packages = []string{"curl"}
	if err := pk.check(netc, nil, 60); err == nil || !strings.Contains(err.Error(), "need network: true") {
		t.Fatalf("packages with no network: %v", err)
	}
	pk.Network = &on
	if err := pk.check(netc, nil, 60); err != nil {
		t.Fatalf("packages with network: %v", err)
	}
}

// netOn is network: true, for runs meant for Forgejo runners (they fetch
// their files over the network; runs have none unless they ask).
func netOn() *bool { t := true; return &t }
