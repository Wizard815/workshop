package shop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wizard815/workshop/internal/docker"
)

const nodeKey = "node-key-pc2-0123456789abcdef0123"

func hubConfig(t *testing.T) Config {
	cfg := testConfig(t, nil)
	cfg.Nodes = []NodeKey{{Name: "pc2", Hash: sha256.Sum256([]byte(nodeKey))}}
	return cfg
}

func TestConfig_Nodes(t *testing.T) {
	base := []string{"WORKSHOP_TOKEN=" + ownerKey}
	c, err := ConfigFromEnv(append(base, "WORKSHOP_NODEKEY_PC2="+nodeKey))
	if err != nil || len(c.Nodes) != 1 || c.Nodes[0].Name != "pc2" {
		t.Fatalf("hub with only a node: %v %+v", err, c.Nodes)
	}
	for name, env := range map[string][]string{
		"short key":    {"WORKSHOP_NODEKEY_PC2=short"},
		"owner's key":  {"WORKSHOP_NODEKEY_PC2=" + ownerKey},
		"reserved":     {"WORKSHOP_NODEKEY_HERE=" + nodeKey},
		"shared":       {"WORKSHOP_NODEKEY_PC2=" + nodeKey, "WORKSHOP_NODEKEY_PC3=" + nodeKey},
		"caller's key": {"WORKSHOP_NODEKEY_PC2=" + titanKey, "WORKSHOP_KEY_TITAN=" + titanKey},
	} {
		if _, err := ConfigFromEnv(append(base, env...)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Node mode: no owner token needed, a name, a key and its own Docker.
	n, err := ConfigFromEnv([]string{"WORKSHOP_HUB_URL=http://hub:8175/", "WORKSHOP_NODE_NAME=pc2", "WORKSHOP_NODE_KEY=" + nodeKey, "WORKSHOP_DOCKER_HOST=unix:///x"})
	if err != nil || n.HubURL != "http://hub:8175" || n.NodeName != "pc2" {
		t.Fatalf("node mode: %v %+v", err, n)
	}
	if _, err := ConfigFromEnv([]string{"WORKSHOP_HUB_URL=http://hub", "WORKSHOP_NODE_NAME=pc2", "WORKSHOP_NODE_KEY=" + nodeKey}); err == nil {
		t.Fatal("a node without Docker was accepted")
	}
}

// fakeNode plays a node over the real routes.
type fakeNode struct {
	t   *testing.T
	url string
	key string
}

func (f fakeNode) sync(info NodeInfo, runs []nodeReport) (int, nodeSyncOut) {
	b, _ := json.Marshal(nodeSyncIn{Info: info, Runs: runs})
	req, _ := http.NewRequest("POST", f.url+"/node/sync?wait=0", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out nodeSyncOut
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (f fakeNode) post(path string, body []byte) int {
	req, _ := http.NewRequest("POST", f.url+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestShop_NodePlacementAndProtocol(t *testing.T) {
	cfg := hubConfig(t)
	cfg.Callers[0].Limits = lim(t, "cpus=2,memory_mb=2048,minutes=10,runs=3,nodes=here")
	s := newShop(t, cfg, nil)
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	owner := Caller{Name: "owner", Owner: true}
	job := Spec{Command: "echo hi", Image: "alpine:3.20", Files: map[string]string{"a.txt": "secret file"}, Env: map[string]string{"K": "secret-env"}}

	// No node connected yet: nothing can run it.
	if _, err := s.Submit(context.Background(), owner, job); err == nil {
		t.Fatal("ran with no Docker and no node")
	}
	if code, _ := (fakeNode{t, srv.URL, "wrong-key-wrong-key-wrong-key"}).sync(NodeInfo{}, nil); code != 401 {
		t.Fatalf("wrong node key: %d", code)
	}
	node := fakeNode{t, srv.URL, nodeKey}
	info := NodeInfo{CPUs: 4, MemoryMB: 4096, GPUs: []string{"t400"}}
	node.sync(info, nil)
	if !s.gpuKinds()["t400"] {
		t.Fatal("the node's GPU isn't offered")
	}
	r, err := s.Submit(context.Background(), owner, job)
	if err != nil || r.Backend != "node" || r.Node != "pc2" {
		t.Fatalf("placement: %v %+v", err, r)
	}
	// titan may run only here, which has no Docker.
	titan, _ := s.Caller(titanKey)
	if _, err := s.Submit(context.Background(), titan, Spec{Command: "true", Image: "alpine:3.20", Node: "pc2"}); err == nil {
		t.Fatal("titan used a node it may not")
	}
	// Too big for the node: refused.
	if _, err := s.Submit(context.Background(), owner, Spec{Command: "true", Image: "alpine:3.20", Node: "pc2", CPUs: 8}); err == nil {
		t.Fatal("a run bigger than the node was placed there")
	}

	// The node gets a start with no files or env in the spec, then fetches in.tar.
	_, out := node.sync(info, nil)
	if len(out.Tasks) != 1 || out.Tasks[0].Kind != "start" || out.Tasks[0].Run != r.ID {
		t.Fatalf("tasks: %+v", out.Tasks)
	}
	if sp := out.Tasks[0].Spec; len(sp.Files) != 0 || len(sp.Env) != 0 {
		t.Fatalf("secrets in the start task: %+v", sp)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/node/runs/"+r.ID+"/in.tar", nil)
	req.Header.Set("Authorization", "Bearer "+nodeKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("in.tar: %v", err)
	}
	tarb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(tarb, []byte("secret file")) || !bytes.Contains(tarb, []byte("secret-env")) {
		t.Fatal("in.tar lacks the files or env")
	}
	// Not handed over twice in a row.
	if _, out := node.sync(info, nil); len(out.Tasks) != 0 {
		t.Fatalf("started twice: %+v", out.Tasks)
	}
	// It runs: the log comes back from the offset the hub asks for.
	_, out = node.sync(info, []nodeReport{{ID: r.ID, State: Running, LogSize: 6}})
	if from, ok := out.LogFrom[r.ID]; !ok || from != 0 {
		t.Fatalf("log_from: %v", out.LogFrom)
	}
	if code := node.post("/node/runs/"+r.ID+"/log?from=0", []byte("hello\n")); code != 200 {
		t.Fatalf("log push: %d", code)
	}
	node.post("/node/runs/"+r.ID+"/log?from=0", []byte("hello\n")) // a repeat is dropped
	if got, _ := s.Get(r.ID); got.State != Running || got.NodeLog != 6 {
		t.Fatalf("mirror: %+v", got)
	}
	// It ends: the hub ends it once the whole log is in, and acks.
	zero := 0
	_, out = node.sync(info, []nodeReport{{ID: r.ID, State: Passed, ExitCode: &zero, LogSize: 6}})
	if got, _ := s.Get(r.ID); got.State != Passed || *got.ExitCode != 0 || len(out.Acked) != 1 {
		t.Fatalf("end: %+v %+v", got, out)
	}
	if strings.Count(s.Tail(r.ID, 50), "hello") != 1 {
		t.Fatalf("log: %q", s.Tail(r.ID, 50))
	}
	// A run the hub doesn't know is stopped; a running one the node lost ends.
	r2, _ := s.Submit(context.Background(), owner, Spec{Command: "sleep 99", Image: "alpine:3.20"})
	node.sync(info, nil) // hands it over
	_, first := node.sync(info, []nodeReport{{ID: r2.ID, State: Running}, {ID: "1213-000000-abcdef", State: Running}})
	_, out = node.sync(info, nil)
	out.Tasks = append(first.Tasks, out.Tasks...)
	if got, _ := s.Get(r2.ID); got.State != Errored {
		t.Fatalf("lost run: %+v", got)
	}
	cancels := 0
	for _, x := range out.Tasks {
		if x.Kind == "cancel" && x.Run == "1213-000000-abcdef" {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("the unknown run wasn't stopped: %+v", out.Tasks)
	}
	// Another node's key can't touch pc2's runs (only one node here: a wrong key is 401 above).
	if v := s.Nodes(); len(v) != 1 || !v[0].Online || v[0].CPUs != 4 {
		t.Fatalf("nodes: %+v", v)
	}
}

func TestRunner_NodeOnRealDocker(t *testing.T) {
	host := os.Getenv("WORKSHOP_TEST_DOCKER")
	img := os.Getenv("WORKSHOP_TEST_IMAGE")
	if host == "" || img == "" {
		t.Skip("set WORKSHOP_TEST_DOCKER and WORKSHOP_TEST_IMAGE to run real containers")
	}
	// The hub has no Docker of its own: everything goes to the node.
	hub := newShop(t, hubConfig(t), nil)
	srv := httptest.NewServer((&Web{S: hub}).Handler())
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go hub.Loop(ctx)

	dk, err := docker.New(host)
	if err != nil {
		t.Fatal(err)
	}
	ncfg := testConfig(t, nil)
	ncfg.Callers, ncfg.ForgeURL, ncfg.TestsRepo = nil, "", ""
	ncfg.DockerHost, ncfg.BusyLoad, ncfg.TotalCPUs, ncfg.TotalMemoryMB = host, 0, 2, 1024
	ncfg.HubURL, ncfg.NodeName, ncfg.NodeKey = srv.URL, "pc2", nodeKey
	ncfg.IdlePause = time.Hour
	node := newShop(t, ncfg, dk)
	go node.Loop(ctx)
	go (&NodeAgent{S: node}).Run(ctx)

	owner := Caller{Name: "owner", Owner: true}
	deadline := time.Now().Add(10 * time.Second)
	for len(hub.Nodes()) == 0 || !hub.Nodes()[0].Online {
		if time.Now().After(deadline) {
			t.Fatal("the node never connected")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// A job: files and env in, /work/out and the exit code back.
	r, err := hub.Submit(ctx, owner, Spec{Image: img, CPUs: 1, MemoryMB: 256, Minutes: 2,
		Files:   map[string]string{"in.txt": "hello node"},
		Env:     map[string]string{"GREETING": "hi"},
		Command: "cat in.txt; echo $GREETING; cat in.txt | tr a-z A-Z > $WORKSHOP_OUT/up.txt; exit 3"})
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	got := hub.Wait(ctx, r.ID, 90*time.Second)
	t.Logf("job took %s", time.Since(t0))
	if got.State != Failed || got.ExitCode == nil || *got.ExitCode != 3 || got.Node != "pc2" {
		t.Fatalf("job: %+v\n%s", got, hub.Tail(r.ID, 40))
	}
	if tail := hub.Tail(r.ID, 40); !strings.Contains(tail, "hello node") || !strings.Contains(tail, "hi") {
		t.Fatalf("log didn't come back: %s", tail)
	}
	if st, err := os.Stat(hub.OutPath(r.ID)); err != nil || st.Size() == 0 || got.OutBytes == 0 {
		t.Fatalf("/work/out didn't come back: %v %+v", err, got)
	}

	// A workspace on the node: exec, put, get, close.
	w, err := hub.Submit(ctx, owner, Spec{Image: img, CPUs: 0.5, MemoryMB: 128, Keep: true, Hours: 1, Minutes: 2})
	if err != nil {
		t.Fatal(err)
	}
	t0 = time.Now()
	if got := hub.Wait(ctx, w.ID, 60*time.Second); got.State != Ready {
		t.Fatalf("workspace: %+v\n%s", got, hub.Tail(w.ID, 40))
	}
	t.Logf("workspace ready in %s", time.Since(t0))
	if err := hub.PutFile(ctx, w.ID, "notes/a.txt", []byte("from the hub")); err != nil {
		t.Fatal(err)
	}
	er, err := hub.Exec(ctx, w.ID, "cat notes/a.txt; hostname", 20*time.Second)
	if err != nil || er.ExitCode != 0 || !strings.Contains(er.Output, "from the hub") {
		t.Fatalf("exec: %v %+v", err, er)
	}
	b, err := hub.GetFile(ctx, w.ID, "notes/a.txt", 1<<20)
	if err != nil || string(b) != "from the hub" {
		t.Fatalf("get: %v %q", err, b)
	}
	if _, err := hub.Cancel(w.ID, "test"); err != nil {
		t.Fatal(err)
	}
	// The node closes it and removes the container.
	deadline = time.Now().Add(30 * time.Second)
	for {
		if nr, ok := node.Get(w.ID); ok && !nr.Active() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the node didn't close the workspace")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if ids, _ := dk.ListByLabel(ctx, "workshop.run", w.ID); len(ids) != 0 {
		t.Fatalf("container left behind: %v", ids)
	}
}
