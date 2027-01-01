package shop

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// GPU is how one GPU kind reaches a container on Workshop's own Docker.
type GPU struct {
	Devices []string `json:"devices,omitempty"` // e.g. /dev/kfd, /dev/dri (AMD)
	NVIDIA  bool     `json:"nvidia,omitempty"`  // the NVIDIA runtime's GPUs
	Seccomp bool     `json:"seccomp,omitempty"` // seccomp=unconfined (HIP often needs it)
	GIDs    []string `json:"gids,omitempty"`    // groups the run joins (video, render): numbers
}

// Config is everything Workshop is told at start (from WORKSHOP_* vars).
type Config struct {
	Addr      string
	PublicURL string // how runners and the dashboard reach Workshop
	DataDir   string
	Token     string // the owner (Wizard): everything, and the dashboard login
	ReadToken string // read-only (Overseer)
	Open      bool   // no login: local demo only
	Callers   []Caller
	Nodes     []NodeKey // other PCs that may join as nodes (WORKSHOP_NODEKEY_<NAME>)

	// Node mode (workshop-node on another PC): the hub to dial and this node's key.
	HubURL   string
	NodeName string
	NodeKey  string

	DockerHost string // Workshop's own Docker; "" = no local backend
	// Models is a folder in Workshop's container that owner runs may get
	// read-only at /models ("models": true); "" = none.
	Models        string
	TotalCPUs     float64
	TotalMemoryMB int64
	MaxCPUs       float64 // the most one run may ask for, anyone included; 0 = only the total
	MaxMemoryMB   int64
	BusyLoad      float64         // load per core above which local runs wait; 0 = off
	GPUs          map[string]GPU  // how each GPU kind is passed in (both backends)
	LocalGPUs     map[string]bool // kinds Workshop's own Docker has

	// The GPU picker (gpu "auto"): places in order, how each is read, and
	// what counts as free. A place is "kind" (this machine) or "node/kind".
	GPUOrder        []string            // WORKSHOP_GPU_ORDER
	GPUOrderSet     bool                // WORKSHOP_GPU_ORDER was given: connected nodes' GPUs aren't added
	CPUOrder        []string            // WORKSHOP_CPU_ORDER: nodes, "local" = this machine; none = most room
	GPUProbes       map[string]GPUProbe // WORKSHOP_GPU_PROBE, by place
	GPUStatusURL    string              // the JSON status service for status:<id> probes
	GPUFreeUtil     float64             // free = util at or below this (percent)
	GPUNeedMB       int64               // VRAM a run needs free when it doesn't say (vram_mb)
	GPUStatusMaxMiB int64               // status probes have no totals: free = this much in use or less
	GPUMaxTemp      float64             // free = cooler than this (C); 0 = no check
	GPUSlots        int                 // Workshop's own live runs per card; 0 = no limit (cards are shared)

	ForgeURL     string
	ForgeToken   string
	TestsRepo    string // owner/name: presets in tests/, and the workflow
	TestsRef     string
	Workflow     string            // file name in .forgejo/workflows of TestsRepo
	ForgeRunners map[string]string // "cpu", a GPU kind, "node/cpu" or "node/kind" -> runs-on label

	DefaultImage    string
	DefaultCPUs     float64
	DefaultMemoryMB int64
	DefaultMinutes  int
	MaxMinutes      int
	DefaultHours    float64
	// The GPU worker: what a request gets when it looks like it needs a GPU,
	// or when a CPU job failed with a GPU error and is tried again.
	DefaultGPU  string // GPU kind ("" = no GPU worker)
	GPUCPUs     float64
	GPUMemoryMB int64
	GPUShmMB    int64
	GPURetry    bool          // try a failed CPU job again on the GPU worker
	QueueWait   time.Duration // how long a forge job may wait for a runner
	IdlePause   time.Duration // a quiet workspace is paused after this
	RelayBin    string        // static binary copied into workspaces with ports ("" = Workshop's own)
	MaxInMB     int64         // repo + files sent into a run
	MaxOutMB    int64         // /work/out brought back
	KeepRuns    int           // finished runs kept on disk
	// Ports of their own for workspaces' web pages (preview.go); none = off.
	PreviewPorts []int
}

// ParseLimits reads "cpus=2,memory_mb=4096,gpus=mi50|p4,runs=2,minutes=30,
// per_hour=10,workspaces=1,hours=8,images=debian:*|python:*,network=on,backends=local|forge,ports=on".
// Anything left out is the safe default: 1 CPU, 1 GB, no GPU, 1 run,
// 15 minutes, no workspaces, any image, network allowed when a request asks
// for it (runs have none by default), both backends, no ports.
func ParseLimits(s string) (Limits, error) {
	l := Limits{CPUs: 1, MemoryMB: 1024, Schedules: 2, Runs: 1, PerHour: 0, Minutes: 15, Hours: 0, Images: []string{"*"}, Network: true, Backends: []string{"local", "forge"}, Nodes: []string{"*"}}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return l, fmt.Errorf("%q: write key=value", part)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		list := func() []string {
			var out []string
			for _, x := range strings.Split(v, "|") {
				if x = strings.TrimSpace(x); x != "" && x != "none" {
					out = append(out, x)
				}
			}
			return out
		}
		var err error
		switch k {
		case "cpus":
			l.CPUs, err = strconv.ParseFloat(v, 64)
		case "memory_mb":
			l.MemoryMB, err = strconv.ParseInt(v, 10, 64)
		case "gpus", "gpu":
			l.GPUs = list()
		case "runs":
			l.Runs, err = strconv.Atoi(v)
		case "per_hour":
			l.PerHour, err = strconv.Atoi(v)
		case "minutes":
			l.Minutes, err = strconv.Atoi(v)
		case "workspaces":
			l.Workspaces, err = strconv.Atoi(v)
		case "schedules":
			l.Schedules, err = strconv.Atoi(v)
		case "hours":
			l.Hours, err = strconv.ParseFloat(v, 64)
		case "images":
			l.Images = list()
		case "network":
			l.Network = v == "on" || v == "1" || v == "true" || v == "yes"
		case "backends":
			l.Backends = list()
		case "nodes":
			l.Nodes = list()
		case "ports":
			l.Ports = v == "on" || v == "1" || v == "true" || v == "yes"
		case "build":
			l.Build = v == "on" || v == "1" || v == "true" || v == "yes"
		case "preview":
			l.Preview = v == "on" || v == "1" || v == "true" || v == "yes"
		case "settings":
			l.Settings = list()
		default:
			return l, fmt.Errorf("%q: unknown limit (cpus, memory_mb, gpus, runs, per_hour, minutes, workspaces, schedules, hours, images, network, backends, ports, build, preview, settings)", k)
		}
		if err != nil {
			return l, fmt.Errorf("%s=%s: %v", k, v, err)
		}
	}
	if l.Workspaces > 0 && l.Hours == 0 {
		l.Hours = 8
	}
	return l, nil
}

// NodeKey is a node the hub accepts, by the hash of its key.
type NodeKey struct {
	Name string
	Hash [32]byte
}

// ParseDefaults reads "cpus=2,memory_mb=4096,gpu=p4,minutes=10,image=python:3.12".
func ParseDefaults(s string) (Defaults, error) {
	var d Defaults
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			return d, fmt.Errorf("%q: write key=value", part)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		var err error
		switch k {
		case "cpus":
			d.CPUs, err = strconv.ParseFloat(v, 64)
		case "memory_mb":
			d.MemoryMB, err = strconv.ParseInt(v, 10, 64)
		case "gpu", "gpus":
			d.GPU = v
		case "minutes":
			d.Minutes, err = strconv.Atoi(v)
		case "image":
			d.Image = v
		default:
			return d, fmt.Errorf("%q: unknown default (cpus, memory_mb, gpu, minutes, image)", k)
		}
		if err != nil {
			return d, fmt.Errorf("%s=%s: %v", k, v, err)
		}
	}
	return d, nil
}

// fits says why a caller's defaults go past its own limits, or "".
func (d Defaults) fits(l Limits, gpus map[string]bool) string {
	switch {
	case d.CPUs > 0 && l.CPUs > 0 && d.CPUs > l.CPUs:
		return fmt.Sprintf("cpus=%g is more than its limit of %g", d.CPUs, l.CPUs)
	case d.MemoryMB > 0 && l.MemoryMB > 0 && d.MemoryMB > l.MemoryMB:
		return fmt.Sprintf("memory_mb=%d is more than its limit of %d", d.MemoryMB, l.MemoryMB)
	case d.Minutes > 0 && l.Minutes > 0 && d.Minutes > l.Minutes:
		return fmt.Sprintf("minutes=%d is more than its limit of %d", d.Minutes, l.Minutes)
	case d.GPU == "auto":
		if len(l.GPUs) == 0 {
			return "gpu=auto, but its limits give it no GPU (gpus=...)"
		}
	case d.GPU != "" && d.GPU != "none" && !gpus[d.GPU]:
		return fmt.Sprintf("gpu=%s is not in WORKSHOP_GPUS", d.GPU)
	case d.GPU != "" && d.GPU != "none" && !has(l.GPUs, d.GPU):
		return fmt.Sprintf("gpu=%s is not in its limits (gpus=...)", d.GPU)
	case d.Image != "" && !globAny(l.Images, d.Image):
		return fmt.Sprintf("image=%s is not one of its images", d.Image)
	}
	return ""
}

// ParseGPUs reads "mi50=/dev/kfd+/dev/dri+seccomp+gid:44+gid:109,p4=nvidia".
func ParseGPUs(s string) (map[string]GPU, error) {
	out := map[string]GPU{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, v, ok := strings.Cut(part, "=")
		name = strings.TrimSpace(name)
		if !ok || !reName.MatchString(name) {
			return nil, fmt.Errorf("%q: write name=/dev/a+/dev/b or name=nvidia", part)
		}
		var g GPU
		for _, d := range strings.Split(v, "+") {
			d = strings.TrimSpace(d)
			switch {
			case d == "nvidia":
				g.NVIDIA = true
			case d == "seccomp":
				g.Seccomp = true
			case strings.HasPrefix(d, "gid:"):
				if _, err := strconv.Atoi(d[4:]); err != nil {
					return nil, fmt.Errorf("%s: %q: a group is gid:<number>", name, d)
				}
				g.GIDs = append(g.GIDs, d[4:])
			case strings.HasPrefix(d, "/dev/") && !strings.Contains(d, ".."):
				g.Devices = append(g.Devices, d)
			case d == "":
			default:
				return nil, fmt.Errorf("%s: %q is not a /dev path or nvidia", name, d)
			}
		}
		out[name] = g
	}
	return out, nil
}

// GPUProbe is how the picker reads one place: sysfs (an AMD card's PCI
// address, this machine only) or status (an id in a JSON status service).
type GPUProbe struct {
	Type string `json:"type"`          // sysfs, status
	Ref  string `json:"ref"`           // PCI address, or the GPU's id in the status JSON
	URL  string `json:"url,omitempty"` // status: its own URL ("" = WORKSHOP_GPU_STATUS_URL)
}

func (p GPUProbe) String() string {
	if p.URL != "" {
		return p.Type + ":" + p.URL + "#" + p.Ref
	}
	return p.Type + ":" + p.Ref
}

var rePCI = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// ParseGPUProbes reads "mi50=sysfs:0000:b1:00.0,p4=status:nvidia,
// codebox/mi50=status:http://host:8071/gpu.json#amd0".
func ParseGPUProbes(s string, gpus map[string]GPU) (map[string]GPUProbe, error) {
	out := map[string]GPUProbe{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, v, ok := strings.Cut(part, "=")
		name, v = strings.TrimSpace(name), strings.TrimSpace(v)
		if !ok {
			return nil, fmt.Errorf("%q: write place=sysfs:<pci address> or place=status:<id>", part)
		}
		node, kind, err := parsePlace(name, gpus)
		if err != nil {
			return nil, err
		}
		typ, ref, _ := strings.Cut(v, ":")
		var p GPUProbe
		switch typ {
		case "sysfs":
			if node != localNode {
				return nil, fmt.Errorf("%s: sysfs reads this machine only; use status:<url>#<id> for another node", name)
			}
			if !rePCI.MatchString(ref) {
				return nil, fmt.Errorf("%s: %q is not a PCI address like 0000:b1:00.0", name, ref)
			}
			p = GPUProbe{Type: "sysfs", Ref: ref}
		case "status":
			p = GPUProbe{Type: "status", Ref: ref}
			if u, id, ok := strings.Cut(ref, "#"); ok {
				p.URL, p.Ref = u, id
				if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
					return nil, fmt.Errorf("%s: %q is not an http(s) URL", name, u)
				}
			}
			if p.Ref == "" {
				return nil, fmt.Errorf("%s: say which GPU in the status: status:<id>", name)
			}
		default:
			return nil, fmt.Errorf("%s: %q: a probe is sysfs:<pci address> or status:<id>", name, v)
		}
		out[placeName(node, kind)] = p
	}
	return out, nil
}

// localNode is this machine: Workshop's own Docker, and runner labels with
// no node in front.
const localNode = "local"

// splitPlace reads "kind" or "node/kind".
func splitPlace(s string) (node, kind string) {
	if n, k, ok := strings.Cut(s, "/"); ok {
		if n == "" {
			n = localNode
		}
		return n, k
	}
	return localNode, s
}

// placeName writes a place back: "kind" on this machine, else "node/kind".
func placeName(node, kind string) string {
	if node == "" || node == localNode {
		return kind
	}
	return node + "/" + kind
}

// parsePlace reads a GPU place and checks the kind: in WORKSHOP_GPUS on
// this machine; on another node any name (a connected node says its kinds).
func parsePlace(s string, gpus map[string]GPU) (string, string, error) {
	node, kind := splitPlace(strings.TrimSpace(s))
	if !reName.MatchString(node) {
		return "", "", fmt.Errorf("%q: a node name is lower-case letters, digits, - and _", s)
	}
	if _, ok := gpus[kind]; !ok && (node == localNode || !reName.MatchString(kind)) {
		return "", "", fmt.Errorf("%q: %s is not a GPU kind in WORKSHOP_GPUS (%s)", s, kind, known(kindSet(gpus)))
	}
	return node, kind, nil
}

func kindSet(gpus map[string]GPU) map[string]bool {
	m := map[string]bool{}
	for k := range gpus {
		m[k] = true
	}
	return m
}

// gpuNames are the kinds in "mi50=...,p4=..." in the order written.
func gpuNames(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if n, _, ok := strings.Cut(part, "="); ok && strings.TrimSpace(n) != "" {
			out = append(out, strings.TrimSpace(n))
		}
	}
	return out
}

// splitList reads "a,b c|d" into its parts.
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == '|' })
}

// runnerFor is the runs-on label for kind ("" = CPU) on node, or "".
func (c Config) runnerFor(node, kind string) string {
	if kind == "" {
		kind = "cpu"
	}
	return c.ForgeRunners[placeName(node, kind)]
}

// nodes is every node the settings name: this machine, hub nodes
// (WORKSHOP_NODEKEY_<NAME>) and nodes in runner labels, probes and orders.
func (c Config) nodes() map[string]bool {
	m := map[string]bool{localNode: true}
	for _, n := range c.Nodes {
		m[n.Name] = true
	}
	add := func(place string) {
		if n, _ := splitPlace(place); n != "" {
			m[n] = true
		}
	}
	for k := range c.ForgeRunners {
		add(k)
	}
	for k := range c.GPUProbes {
		add(k)
	}
	for _, k := range c.GPUOrder {
		add(k)
	}
	for _, n := range c.CPUOrder {
		add(n + "/cpu")
	}
	return m
}

// ParseMap reads "a=b,c=d".
func ParseMap(s string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(part, "="); ok && strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

// gpuKinds is every GPU kind known on either backend, on any node, from the
// settings alone. Shop.gpuKinds adds connected nodes' kinds: use that one.
func (c Config) gpuKinds() map[string]bool {
	m := map[string]bool{}
	for k := range c.GPUs {
		if c.LocalGPUs[k] || c.ForgeRunners[k] != "" {
			m[k] = true
		}
	}
	for p := range c.ForgeRunners {
		if _, k := splitPlace(p); k != "cpu" {
			if _, ok := c.GPUs[k]; ok {
				m[k] = true
			}
		}
	}
	return m
}

func (c Config) forgeOn() bool { return c.ForgeURL != "" && c.TestsRepo != "" && c.Workflow != "" }
