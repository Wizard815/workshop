package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wizard815/workshop/internal/docker"
)

// fakeGPUs answers probes by the probe's Ref.
type fakeGPUs struct {
	mu sync.Mutex
	rd map[string]GPUReading
	n  int
}

func (f *fakeGPUs) set(ref string, rd GPUReading) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rd[ref] = rd
}

func (f *fakeGPUs) probe(ctx context.Context, p GPUProbe) (GPUReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	rd, ok := f.rd[p.Ref]
	if !ok {
		return rd, errors.New("no answer")
	}
	return rd, nil
}

var (
	gpuFree = GPUReading{Util: 0, UsedMiB: 300, TotalMiB: 32752, TempC: 30}
	p4Free  = GPUReading{Util: 2, UsedMiB: 200, AgeS: 5}
	p4Busy  = GPUReading{Util: 100, UsedMiB: 1426, AgeS: 5, Busy: true}
)

// pickShop: mi50 (MI50 #2) and p4 on this machine, mi50 also on codebox
// through a runner label, and a node "laptop" with nothing to reach it.
func pickShop(t *testing.T) (*Shop, *fakeGPUs) {
	cfg := testConfig(t, newFakeForge(t))
	cfg.GPUs = map[string]GPU{
		"mi50": {Devices: []string{"/dev/kfd", "/dev/dri/card3", "/dev/dri/renderD130"}, Seccomp: true},
		"p4":   {NVIDIA: true},
	}
	cfg.LocalGPUs = map[string]bool{"mi50": true, "p4": true}
	cfg.ForgeRunners = map[string]string{"cpu": "ubuntu-latest", "codebox/mi50": "codebox-gpu-1", "codebox/cpu": "codebox-cpu"}
	cfg.GPUOrder = []string{"p4", "mi50", "codebox/mi50", "laptop/mi50"}
	cfg.CPUOrder = []string{"local"}
	cfg.GPUProbes = map[string]GPUProbe{
		"mi50":         {Type: "sysfs", Ref: "0000:b1:00.0"},
		"p4":           {Type: "status", Ref: "nvidia"},
		"codebox/mi50": {Type: "status", Ref: "amd0", URL: "http://codebox:8071/gpu.json"},
	}
	cfg.GPUFreeUtil, cfg.GPUNeedMB, cfg.GPUStatusMaxMiB, cfg.GPUMaxTemp, cfg.GPUSlots = 10, 2048, 1024, 80, 1
	cfg.Callers = append(cfg.Callers,
		Caller{Name: "bmo", Limits: lim(t, "cpus=2,memory_mb=4096,gpus=mi50|p4,runs=5,workspaces=3,network=on")},
		Caller{Name: "plexish", Limits: lim(t, "cpus=2,memory_mb=4096,gpus=p4,runs=5,network=on")})
	dk, err := docker.New("unix:///nonexistent/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	s := newShop(t, cfg, dk)
	f := &fakeGPUs{rd: map[string]GPUReading{"0000:b1:00.0": gpuFree, "nvidia": p4Free, "amd0": gpuFree}}
	s.probe = f.probe
	return s, f
}

func callerOf(t *testing.T, s *Shop, name string) Caller {
	c, ok := s.callerNamed(name)
	if !ok {
		t.Fatal("no caller " + name)
	}
	return c
}

func TestConfig_GPUPicker(t *testing.T) {
	base := []string{"WORKSHOP_TOKEN=" + ownerKey, "WORKSHOP_DOCKER_HOST=unix:///x",
		"WORKSHOP_GPUS=mi50=/dev/kfd+/dev/dri/card3+/dev/dri/renderD130+seccomp,p4=nvidia", "WORKSHOP_LOCAL_GPUS=mi50,p4",
		"WORKSHOP_FORGE_RUNNERS=cpu=ubuntu-latest,codebox/mi50=codebox-gpu-1,codebox/cpu=codebox-cpu"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }

	c, err := ConfigFromEnv(with("WORKSHOP_GPU=auto",
		"WORKSHOP_GPU_PROBE=mi50=sysfs:0000:b1:00.0,p4=status:nvidia,codebox/mi50=status:http://192.168.20.7:8071/gpu.json#amd0"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.GPUOrder, ","); got != "mi50,p4,codebox/mi50" {
		t.Fatalf("default order %s", got)
	}
	if c.GPUFreeUtil != 10 || c.GPUNeedMB != 2048 || c.GPUStatusMaxMiB != 1024 || c.GPUMaxTemp != 80 || c.GPUSlots != 0 || c.GPUStatusURL != "" {
		t.Fatalf("defaults %+v", c)
	}
	if strings.Join(c.CPUOrder, ",") != "local" || c.DefaultGPU != "auto" {
		t.Fatalf("cpu order %v, gpu %s", c.CPUOrder, c.DefaultGPU)
	}
	if p := c.GPUProbes["codebox/mi50"]; p.Type != "status" || p.Ref != "amd0" || p.URL != "http://192.168.20.7:8071/gpu.json" {
		t.Fatalf("probe %+v", p)
	}
	if p := c.GPUProbes["mi50"]; p.String() != "sysfs:0000:b1:00.0" {
		t.Fatalf("probe %+v", p)
	}
	// Only MI50 #2's files go in, not all of /dev/dri.
	if d := c.GPUs["mi50"].Devices; strings.Join(d, " ") != "/dev/kfd /dev/dri/card3 /dev/dri/renderD130" {
		t.Fatalf("devices %v", d)
	}
	if c.runnerFor("codebox", "mi50") != "codebox-gpu-1" || c.runnerFor("codebox", "") != "codebox-cpu" || c.runnerFor("local", "mi50") != "" {
		t.Fatal("runner labels per node")
	}

	c, err = ConfigFromEnv(with("WORKSHOP_GPU_ORDER=p4,mi50,codebox/mi50", "WORKSHOP_CPU_ORDER=local,codebox/cpu",
		"WORKSHOP_GPU_FREE_UTIL=5", "WORKSHOP_GPU_NEED_MB=4096", "WORKSHOP_GPU_STATUS_MAX_MIB=512", "WORKSHOP_GPU_MAX_TEMP=75",
		"WORKSHOP_GPU_SLOTS=2", "WORKSHOP_GPU_STATUS_URL=http://192.168.20.5:8071/gpu.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.GPUOrder, ",") != "p4,mi50,codebox/mi50" || strings.Join(c.CPUOrder, ",") != "local,codebox" ||
		c.GPUFreeUtil != 5 || c.GPUNeedMB != 4096 || c.GPUStatusMaxMiB != 512 || c.GPUMaxTemp != 75 || c.GPUSlots != 2 {
		t.Fatalf("parse %+v", c)
	}

	for _, bad := range []struct{ env, want string }{
		{"WORKSHOP_GPU_ORDER=p4,rtx", "WORKSHOP_GPU_ORDER"},
		{"WORKSHOP_GPU_PROBE=mi50=sysfs:b1", "PCI address"},
		{"WORKSHOP_GPU_PROBE=codebox/mi50=sysfs:0000:b1:00.0", "this machine only"},
		{"WORKSHOP_GPU_PROBE=p4=smi:0", "sysfs:<pci address> or status"},
		{"WORKSHOP_GPU_PROBE=rtx=status:x", "not a GPU kind"},
		{"WORKSHOP_GPU_SLOTS=-1", "WORKSHOP_GPU_SLOTS"},
		{"WORKSHOP_GPU_FREE_UTIL=200", "WORKSHOP_GPU_FREE_UTIL"},
		{"WORKSHOP_CPU_ORDER=codebox/mi50", "WORKSHOP_CPU_ORDER"},
		{"WORKSHOP_GPU_STATUS_URL=ftp://x", "WORKSHOP_GPU_STATUS_URL"},
		{"WORKSHOP_GPU=rtx", "WORKSHOP_GPU=rtx"},
	} {
		if _, err := ConfigFromEnv(with(bad.env)); err == nil || !strings.Contains(err.Error(), bad.want) {
			t.Errorf("%s: want an error about %s, got %v", bad.env, bad.want, err)
		}
	}
	if _, err := ConfigFromEnv(with("WORKSHOP_KEY_BMO="+titanKey, "WORKSHOP_LIMITS_BMO=gpus=mi50", "WORKSHOP_DEFAULTS_BMO=gpu=auto")); err != nil {
		t.Fatalf("defaults gpu=auto: %v", err)
	}
}

func TestShop_GPUPickOrder(t *testing.T) {
	s, f := pickShop(t)
	owner := Caller{Name: "owner", Owner: true}

	// Both free: the first in order (p4).
	r, err := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Spec.GPU != "p4" || r.Node != "local" || r.Backend != "local" || !r.GPUPicked || !strings.HasPrefix(r.GPUReason, "auto: p4 free (util 2%, 200 MiB in use)") {
		t.Fatalf("first free: %+v %q", r.Spec.GPU, r.GPUReason)
	}
	s.Cancel(r.ID, "test")

	// The request's own order wins; "gpu" is the same as "auto".
	r, err = s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "gpu", GPUOrder: []string{"mi50", "p4"}})
	if err != nil {
		t.Fatal(err)
	}
	if r.Spec.GPU != "mi50" || r.GPUReason != "auto: mi50 free (util 0%, 31.7 GiB free, 30 C)" {
		t.Fatalf("own order: %s %q", r.Spec.GPU, r.GPUReason)
	}
	s.Cancel(r.ID, "test")

	// P4 busy (Plex): the next one, and the reason says why.
	f.set("nvidia", p4Busy)
	r, _ = s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if r.Spec.GPU != "mi50" || r.GPUReason != "auto: p4 busy: util 100%; mi50 free (util 0%, 31.7 GiB free, 30 C)" {
		t.Fatalf("p4 busy: %s %q", r.Spec.GPU, r.GPUReason)
	}
	s.Cancel(r.ID, "test")

	// Unknown names in a request are refused.
	for _, bad := range []Spec{{Command: "true", GPU: "auto", GPUOrder: []string{"rtx"}}, {Command: "true", GPU: "auto", GPUOrder: []string{"mars/mi50"}},
		{Command: "true", CPUOrder: []string{"mars"}}, {Command: "true", GPU: "mars/mi50"}} {
		if _, err := s.Submit(context.Background(), owner, bad); err == nil {
			t.Errorf("%+v: accepted", bad)
		}
	}
}

func TestShop_GPUPickNotFree(t *testing.T) {
	s, _ := pickShop(t)
	for _, c := range []struct {
		rd   GPUReading
		need int64
		want string
	}{
		{GPUReading{Util: 64, UsedMiB: 9000, TotalMiB: 32752}, 2048, "mi50 busy: util 64%"},
		{GPUReading{Util: 0, UsedMiB: 31500, TotalMiB: 32752}, 2048, "mi50: 1.2 GiB free, needs 2.0 GiB"},
		{GPUReading{Util: 0, UsedMiB: 20000, TotalMiB: 32752}, 16384, "mi50: 12.5 GiB free, needs 16.0 GiB"},
		{GPUReading{Util: 0, UsedMiB: 1426}, 2048, "mi50 busy: 1426 MiB in use (more than 1024)"},
		{GPUReading{Util: 0, UsedMiB: 10, Busy: true}, 2048, "mi50 busy: its status says so"},
		{GPUReading{Util: 0, UsedMiB: 10, TotalMiB: 32752, TempC: 85}, 2048, "mi50 too hot: 85 C (limit 80)"},
		{GPUReading{Util: 0, UsedMiB: 10, AgeS: 75}, 2048, "mi50: status is 75 s old"},
	} {
		free, why := s.judge("mi50", c.rd, c.need)
		if free || why != c.want {
			t.Errorf("%+v: %v %q, want %q", c.rd, free, why, c.want)
		}
	}
	// A temperature that can't be read is skipped.
	if free, _ := s.judge("mi50", GPUReading{UsedMiB: 10, TotalMiB: 32752}, 2048); !free {
		t.Error("no temperature counted as not free")
	}
}

func TestShop_GPUPickFallsBackToCPU(t *testing.T) {
	s, f := pickShop(t)
	owner := Caller{Name: "owner", Owner: true}
	f.set("nvidia", p4Busy)
	f.set("0000:b1:00.0", GPUReading{Util: 64, UsedMiB: 9000, TotalMiB: 32752, TempC: 50})
	delete(f.rd, "amd0") // codebox doesn't answer
	r, err := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto", Network: netOn()})
	if err != nil {
		t.Fatal(err)
	}
	want := "auto: no GPU free (p4 busy: util 100%; mi50 busy: util 64%; codebox/mi50: can't read it (no answer); laptop/mi50: node laptop: not connected), running on CPU"
	if r.Spec.GPU != "" || r.Node != "local" || r.GPUReason != want {
		t.Fatalf("cpu: %q %q\nwant %q", r.Spec.GPU, r.GPUReason, want)
	}
	// The CPU worker's size, not the GPU worker's.
	if r.Spec.CPUs != 1 || r.Spec.MemoryMB != 512 {
		t.Fatalf("size %+v", r.Spec)
	}
	// No probe for a place: not free for auto, but naming it still works.
	delete(s.cfg.GPUProbes, "p4")
	s.cfg.GPUOrder = []string{"p4"}
	r, _ = s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if r.Spec.GPU != "" || !strings.Contains(r.GPUReason, "p4: no probe (WORKSHOP_GPU_PROBE)") {
		t.Fatalf("no probe: %q", r.GPUReason)
	}
	r, err = s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "p4"})
	if err != nil || r.Spec.GPU != "p4" || r.GPUReason != "" {
		t.Fatalf("named: %v %+v", err, r)
	}
}

func TestShop_GPUPickCallerLimits(t *testing.T) {
	s, f := pickShop(t)
	f.set("nvidia", p4Busy)
	// plexish may use only p4: mi50 is free but never offered, nor named.
	r, err := s.Submit(context.Background(), callerOf(t, s, "plexish"), Spec{Command: "true", GPU: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Spec.GPU != "" || r.GPUReason != "auto: no GPU free (p4 busy: util 100%), running on CPU" {
		t.Fatalf("limits: %q %q", r.Spec.GPU, r.GPUReason)
	}
	// titan may use no GPU at all.
	r, err = s.Submit(context.Background(), callerOf(t, s, "titan"), Spec{Command: "true", Image: "alpine:3.20", GPU: "auto"})
	if err != nil || r.Spec.GPU != "" || r.GPUReason != "auto: no GPU this caller may use, running on CPU" {
		t.Fatalf("titan: %v %q", err, r.GPUReason)
	}
}

func TestShop_GPUPickNodes(t *testing.T) {
	s, f := pickShop(t)
	bmo := callerOf(t, s, "bmo")
	f.set("nvidia", p4Busy)
	f.set("0000:b1:00.0", GPUReading{Util: 90, UsedMiB: 9000, TotalMiB: 32752})

	// A job: this machine's GPUs are busy, codebox's is free, so the whole
	// run goes to codebox (its runner label).
	r, err := s.Submit(context.Background(), bmo, Spec{Command: "true", GPU: "auto", Network: netOn()})
	if err != nil {
		t.Fatal(err)
	}
	if r.Spec.GPU != "mi50" || r.Node != "codebox" || r.Backend != "forge" ||
		r.GPUReason != "auto: p4 busy: util 100%; mi50 busy: util 90%; codebox/mi50 free (util 0%, 31.7 GiB free, 30 C) → running on codebox" {
		t.Fatalf("node: %s %s %s %q", r.Spec.GPU, r.Node, r.Backend, r.GPUReason)
	}
	if got := s.cfg.runnerFor(r.Node, r.Spec.GPU); got != "codebox-gpu-1" {
		t.Fatalf("label %s", got)
	}

	// A workspace stays on this machine: CPU, and the reason says so.
	w, err := s.Submit(context.Background(), bmo, Spec{Keep: true, GPU: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if w.Spec.GPU != "" || w.Node != "local" || w.Backend != "local" ||
		!strings.Contains(w.GPUReason, "codebox/mi50: node codebox: workspaces run only on this machine for now") {
		t.Fatalf("workspace: %s %s %q", w.Spec.GPU, w.Node, w.GPUReason)
	}
	// A workspace takes a free local GPU, and only a local one.
	s.cfg.LocalGPUs = map[string]bool{"mi50": true}
	f.set("nvidia", p4Free)
	f.set("0000:b1:00.0", gpuFree)
	w, _ = s.Submit(context.Background(), bmo, Spec{Keep: true, GPU: "auto", Session: "godot"})
	if w.Spec.GPU != "mi50" || w.Node != "local" || w.GPUReason != "auto: p4: not on Workshop's own Docker (workspaces run only there); mi50 free (util 0%, 31.7 GiB free, 30 C)" {
		t.Fatalf("workspace gpu: %s %q", w.Spec.GPU, w.GPUReason)
	}

	// Naming a place on another node works without a probe.
	r, err = s.Submit(context.Background(), Caller{Name: "owner", Owner: true}, Spec{Command: "true", GPU: "codebox/mi50", Network: netOn()})
	if err != nil || r.Node != "codebox" || r.Spec.GPU != "mi50" || r.Backend != "forge" {
		t.Fatalf("named node: %v %+v", err, r)
	}
	// CPU order: codebox first takes CPU jobs there; offline jobs can't go, so local.
	r, _ = s.Submit(context.Background(), bmo, Spec{Command: "true", CPUNode: "codebox", Network: netOn()})
	if r.Node != "codebox" || r.Backend != "forge" || r.Runner != "" && r.Runner != "codebox-cpu" {
		t.Fatalf("cpu node: %+v", r)
	}
	r, _ = s.Submit(context.Background(), Caller{Name: "owner", Owner: true}, Spec{Command: "true", CPUOrder: []string{"codebox", "local"}})
	if r.Node != "local" || !strings.Contains(r.GPUReason, "cpu: codebox: ") || !strings.HasSuffix(r.GPUReason, "→ running on local") {
		t.Fatalf("cpu fallback: %+v %q", r.Node, r.GPUReason)
	}
}

func TestShop_GPUPickSlots(t *testing.T) {
	s, _ := pickShop(t)
	owner := Caller{Name: "owner", Owner: true}
	s.cfg.GPUOrder = []string{"mi50"}
	a, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	b, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if a.Spec.GPU != "mi50" || b.Spec.GPU != "" || b.GPUReason != "auto: no GPU free (mi50: 1 Workshop run on it (slots 1)), running on CPU" {
		t.Fatalf("slots: %s / %s %q", a.Spec.GPU, b.Spec.GPU, b.GPUReason)
	}
	s.cfg.GPUSlots = 2
	c, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if c.Spec.GPU != "mi50" {
		t.Fatalf("2 slots: %q", c.GPUReason)
	}
	// An ended run frees its slot.
	s.cfg.GPUSlots = 1
	s.Cancel(a.ID, "test")
	s.Cancel(c.ID, "test")
	d, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if d.Spec.GPU != "mi50" {
		t.Fatalf("after cancel: %q", d.GPUReason)
	}
}

func TestShop_GPUWorkerAuto(t *testing.T) {
	s, f := pickShop(t)
	s.cfg.DefaultGPU, s.cfg.GPUCPUs, s.cfg.GPUMemoryMB, s.cfg.GPURetry = "auto", 2, 2048, true
	bmo := callerOf(t, s, "bmo")
	s.cfg.GPUOrder = []string{"mi50"}

	// Doesn't look like it needs one: CPU, no probe.
	r, _ := s.Submit(context.Background(), bmo, Spec{Command: "make test"})
	if r.Spec.GPU != "" || r.GPUReason != "" || f.n != 0 {
		t.Fatalf("cpu: %+v %q (probes %d)", r.Spec.GPU, r.GPUReason, f.n)
	}
	// Looks like it: the first free GPU, with the GPU worker's size.
	r, _ = s.Submit(context.Background(), bmo, Spec{Command: "llama-bench -ngl 99"})
	if r.Spec.GPU != "mi50" || r.Spec.CPUs != 2 || r.Spec.MemoryMB != 2048 || !strings.HasPrefix(r.GPUReason, `GPU worker: its command mentions "-ngl"; auto: mi50 free`) {
		t.Fatalf("gpu worker: %+v %q", r.Spec, r.GPUReason)
	}
	s.Cancel(r.ID, "test")

	// The retry after a GPU error takes the first free GPU...
	one := 1
	fail := func(sp Spec) Run {
		t.Helper()
		r, err := s.Submit(context.Background(), bmo, sp)
		if err != nil {
			t.Fatal(err)
		}
		s.appendLog(r.ID, "RuntimeError: No CUDA GPUs are available\n")
		s.end(r.ID, Failed, "exit 1", &one)
		got, _ := s.Get(r.ID)
		return got
	}
	f.set("0000:b1:00.0", GPUReading{Util: 80, UsedMiB: 9000, TotalMiB: 32752})
	r = fail(Spec{Command: "python train.py", Image: "python:3.12"})
	if r.Spec.GPU != "" || r.RetriedAs != "" || !strings.Contains(r.Note, "no GPU retry: auto: no GPU free (mi50 busy: util 80%)") {
		t.Fatalf("no free gpu, no retry: %+v", r)
	}
	// ...when one is free.
	f.set("0000:b1:00.0", gpuFree)
	r = fail(Spec{Command: "python train.py", Image: "python:3.12", GPU: "none"})
	if r.RetriedAs != "" {
		t.Fatal("retried gpu none")
	}
	f.set("0000:b1:00.0", GPUReading{Util: 80, UsedMiB: 9000, TotalMiB: 32752})
	r, _ = s.Submit(context.Background(), bmo, Spec{Command: "python train.py", Image: "python:3.12", GPU: "auto"})
	f.set("0000:b1:00.0", gpuFree)
	s.appendLog(r.ID, "RuntimeError: No CUDA GPUs are available\n")
	s.end(r.ID, Failed, "exit 1", &one)
	r, _ = s.Get(r.ID)
	n, ok := s.Get(r.RetriedAs)
	if !ok || n.Spec.GPU != "mi50" || n.RetryOf != r.ID || !strings.Contains(n.GPUReason, "retry after: ") || !strings.Contains(n.GPUReason, "mi50 free") {
		t.Fatalf("retry: %+v / %+v", r, n)
	}
}

func TestShop_GPUProbes(t *testing.T) {
	// sysfs: the highest util of the samples, VRAM, temperature.
	root := t.TempDir()
	dir := filepath.Join(root, "bus/pci/devices/0000:b1:00.0")
	write := func(name, v string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(v+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("gpu_busy_percent", "3")
	write("mem_info_vram_total", fmt.Sprint(int64(32)<<30))
	write("mem_info_vram_used", fmt.Sprint(int64(1)<<30))
	write("hwmon/hwmon4/temp1_input", "31000")
	rd, err := readSysfs(context.Background(), root, "0000:b1:00.0", 3, time.Millisecond)
	if err != nil || rd.Util != 3 || rd.TotalMiB != 32768 || rd.UsedMiB != 1024 || rd.TempC != 31 {
		t.Fatalf("sysfs: %v %+v", err, rd)
	}
	if _, err := readSysfs(context.Background(), root, "0000:88:00.0", 1, 0); err == nil {
		t.Fatal("read a card that isn't there")
	}

	// status: by id, with its age; old time = old reading.
	now := time.Unix(1797131370, 0)
	var doc string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(doc)) }))
	defer srv.Close()
	doc = `{"time": 1797131368, "gpus": [{"id": "nvidia", "name": "Tesla P4", "util": 100, "vram_mib": 1426, "busy": true}, {"id": "amd1", "util": 0, "vram_mib": 10, "busy": false}], "age_s": 5.4}`
	rd, err = readStatus(context.Background(), srv.URL, "nvidia", now)
	if err != nil || rd.Util != 100 || rd.UsedMiB != 1426 || !rd.Busy || rd.AgeS != 5.4 || rd.TotalMiB != 0 {
		t.Fatalf("status: %v %+v", err, rd)
	}
	doc = `{"time": 1797131270, "gpus": [{"id": "amd1", "util": 0, "vram_mib": 10}], "age_s": 1}`
	rd, _ = readStatus(context.Background(), srv.URL, "amd1", now)
	s, _ := pickShop(t)
	if free, why := s.judge("p4", rd, 2048); free || why != "p4: status is 100 s old" {
		t.Fatalf("stale: %v %q", free, why)
	}
	if _, err := readStatus(context.Background(), srv.URL, "amd9", now); err == nil {
		t.Fatal("found a GPU the status doesn't have")
	}
	// No status URL: unknown, so not free.
	s.probe = s.readProbe
	if _, err := s.probe(context.Background(), GPUProbe{Type: "status", Ref: "nvidia"}); err == nil || !strings.Contains(err.Error(), "WORKSHOP_GPU_STATUS_URL") {
		t.Fatalf("no url: %v", err)
	}
}

func TestHTTP_GPUs(t *testing.T) {
	s, f := pickShop(t)
	f.set("nvidia", p4Busy)
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/gpus", nil)
	req.Header.Set("Authorization", "Bearer "+readKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%v %v", err, resp)
	}
	defer resp.Body.Close()
	var out struct {
		Order []string   `json:"order"`
		GPUs  []GPUPlace `json:"gpus"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if strings.Join(out.Order, ",") != "p4,mi50,codebox/mi50,laptop/mi50" || len(out.GPUs) != 4 {
		t.Fatalf("%+v", out)
	}
	by := map[string]GPUPlace{}
	for _, g := range out.GPUs {
		by[g.Place] = g
	}
	if g := by["p4"]; g.Free || g.Why != "p4 busy: util 100%" || g.Where != "local" || g.Probe != "status:nvidia" || g.Reading == nil {
		t.Fatalf("p4 %+v", g)
	}
	if g := by["mi50"]; !g.Free || g.Reading.TotalMiB != 32752 || g.Node != "local" {
		t.Fatalf("mi50 %+v", g)
	}
	if g := by["codebox/mi50"]; g.Node != "codebox" || g.Where != "forge:codebox-gpu-1" || g.Probe != "status:http://codebox:8071/gpu.json#amd0" {
		t.Fatalf("codebox %+v", g)
	}
	if g := by["laptop/mi50"]; g.Where != "" || g.Reach != "node laptop: not connected" || g.Free {
		t.Fatalf("laptop %+v", g)
	}
}

func TestSameCard_SharedDevice(t *testing.T) {
	c := Config{GPUs: map[string]GPU{
		"mi50":   {Devices: []string{"/dev/kfd", "/dev/dri/card3", "/dev/dri/renderD130"}},
		"mi50x2": {Devices: []string{"/dev/kfd", "/dev/dri/card1", "/dev/dri/renderD128", "/dev/dri/card3", "/dev/dri/renderD130"}},
		"p4":     {NVIDIA: true},
		"other":  {Devices: []string{"/dev/kfd", "/dev/dri/card1"}},
	}}
	for _, tc := range []struct {
		a, b string
		want bool
	}{{"mi50", "mi50x2", true}, {"mi50x2", "mi50", true}, {"mi50", "mi50", true}, {"mi50", "p4", false}, {"mi50", "other", false}, {"", "mi50", false}} {
		if got := c.sameCard(tc.a, tc.b); got != tc.want {
			t.Errorf("sameCard(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

// connect makes name a node of the hub that has just synced with info.
func connect(s *Shop, name string, info NodeInfo) {
	if !s.isNode(name) {
		s.cfg.Nodes = append(s.cfg.Nodes, NodeKey{Name: name})
	}
	s.nodes.mu.Lock()
	n := s.nodes.get(name)
	n.info, n.seen = info, s.now()
	s.nodes.mu.Unlock()
}

func TestShop_GPUPickConnectedNode(t *testing.T) {
	s, f := pickShop(t)
	bmo := callerOf(t, s, "bmo")
	owner := Caller{Name: "owner", Owner: true}
	f.set("nvidia", p4Busy)
	f.set("0000:b1:00.0", GPUReading{Util: 90, UsedMiB: 9000, TotalMiB: 32752})
	delete(s.cfg.GPUProbes, "codebox/mi50") // the node's own word counts
	s.cfg.GPUSlots = 0                      // shared cards, the default
	connect(s, "codebox", NodeInfo{CPUs: 8, MemoryMB: 16384, GPUs: []string{"mi50"}})

	// This machine's GPUs are busy, codebox (a connected node) isn't: the
	// whole run goes there as a node run, not through its runner label.
	r, err := s.Submit(context.Background(), bmo, Spec{Command: "true", GPU: "auto"})
	if err != nil {
		t.Fatal(err)
	}
	if r.Spec.GPU != "mi50" || r.Node != "codebox" || r.Backend != "node" || r.Runner != "codebox" ||
		r.GPUReason != "auto: p4 busy: util 100%; mi50 busy: util 90%; codebox/mi50 free (node reports not busy) → running on codebox" {
		t.Fatalf("node: %s %s %s %q", r.Spec.GPU, r.Node, r.Backend, r.GPUReason)
	}
	// Workspaces may go to a connected node too.
	w, err := s.Submit(context.Background(), bmo, Spec{Keep: true, GPU: "auto"})
	if err != nil || w.Backend != "node" || w.Node != "codebox" || w.Spec.GPU != "mi50" {
		t.Fatalf("workspace: %v %+v", err, w)
	}
	// A CPU place on the node: codebox/cpu, or node: codebox.
	for _, sp := range []Spec{{Command: "true", CPUOrder: []string{"codebox/cpu"}}, {Command: "true", Node: "codebox"}} {
		r, err = s.Submit(context.Background(), owner, sp)
		if err != nil || r.Backend != "node" || r.Node != "codebox" || r.Spec.GPU != "" {
			t.Fatalf("cpu on node %+v: %v %+v", sp, err, r)
		}
	}
	// The models folder stays here.
	s.cfg.Models = "/models"
	if _, err := s.Submit(context.Background(), owner, Spec{Command: "true", Models: true, Node: "codebox"}); err == nil || !strings.Contains(err.Error(), "models: only on Workshop's own Docker") {
		t.Fatalf("models on a node: %v", err)
	}
	// /api/gpus lists the node's place.
	var g GPUPlace
	for _, x := range s.GPUs(owner)["gpus"].([]GPUPlace) {
		if x.Place == "codebox/mi50" {
			g = x
		}
	}
	if g.Node != "codebox" || g.Where != "node:codebox" || !g.Free || g.Why != "codebox/mi50 free (node reports not busy)" || g.Runs != 2 {
		t.Fatalf("gpus: %+v", g)
	}
	// A busy node isn't free; its probe, when there is one, decides.
	connect(s, "codebox", NodeInfo{CPUs: 8, MemoryMB: 16384, GPUs: []string{"mi50"}, Busy: "load"})
	r, _ = s.Submit(context.Background(), bmo, Spec{Command: "true", GPU: "auto"})
	if r.Spec.GPU != "" || !strings.Contains(r.GPUReason, `codebox/mi50 busy: node codebox says "load"`) {
		t.Fatalf("busy node: %q", r.GPUReason)
	}
	connect(s, "codebox", NodeInfo{CPUs: 8, MemoryMB: 16384, GPUs: []string{"mi50"}})
	s.cfg.GPUProbes["codebox/mi50"] = GPUProbe{Type: "status", Ref: "amd0", URL: "http://codebox:8071/gpu.json"}
	f.set("amd0", GPUReading{Util: 99, UsedMiB: 9000, TotalMiB: 32752})
	r, _ = s.Submit(context.Background(), bmo, Spec{Command: "true", GPU: "auto"})
	if r.Spec.GPU != "" || !strings.Contains(r.GPUReason, "codebox/mi50 busy: util 99%") {
		t.Fatalf("probe on a node: %q", r.GPUReason)
	}
}

func TestShop_GPUSharedByDefault(t *testing.T) {
	s, _ := pickShop(t)
	owner := Caller{Name: "owner", Owner: true}
	s.cfg.GPUOrder, s.cfg.GPUSlots = []string{"mi50"}, 0
	a, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	b, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if a.Spec.GPU != "mi50" || b.Spec.GPU != "mi50" {
		t.Fatalf("shared: %q / %q", a.GPUReason, b.GPUReason)
	}
	// A positive slot count still caps, counting kinds that share the card.
	s.cfg.GPUs["mi50x2"] = GPU{Devices: []string{"/dev/kfd", "/dev/dri/card1", "/dev/dri/card3"}}
	s.cfg.LocalGPUs["mi50x2"] = true
	s.cfg.GPUSlots = 2
	s.Cancel(b.ID, "test")
	if _, err := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "mi50x2"}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Submit(context.Background(), owner, Spec{Command: "true", GPU: "auto"})
	if c.Spec.GPU != "" || !strings.Contains(c.GPUReason, "mi50: 2 Workshop run on it (slots 2)") {
		t.Fatalf("capped: %q", c.GPUReason)
	}
}
