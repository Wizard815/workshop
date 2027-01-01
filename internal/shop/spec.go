package shop

import (
	"encoding/base64"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
)

// Spec is what a caller asks for. A test preset (tests/<name>.yaml in the
// tests repo) fills in what the request leaves out.
type Spec struct {
	Test     string  `json:"test,omitempty" yaml:"-"`
	Title    string  `json:"title,omitempty" yaml:"title"`
	Image    string  `json:"image,omitempty" yaml:"image"`
	CPUs     float64 `json:"cpus,omitempty" yaml:"cpus"`
	MemoryMB int64   `json:"memory_mb,omitempty" yaml:"memory_mb"`
	GPU      string  `json:"gpu,omitempty" yaml:"gpu"` // a kind, node/kind, auto (the first free), none
	// The GPU picker: places to try in order (overrides WORKSHOP_GPU_ORDER),
	// and the VRAM the run needs free (default WORKSHOP_GPU_NEED_MB).
	GPUOrder []string `json:"gpu_order,omitempty" yaml:"gpu_order"`
	VRAMMB   int64    `json:"vram_mb,omitempty" yaml:"vram_mb"`
	// Models mounts WORKSHOP_MODELS read-only at /models: owner only, local only.
	Models bool `json:"models,omitempty" yaml:"models"`
	// Where a CPU run goes: nodes in order (overrides WORKSHOP_CPU_ORDER);
	// CPUNode is one node, short for a CPUOrder of one.
	CPUOrder []string          `json:"cpu_order,omitempty" yaml:"cpu_order"`
	CPUNode  string            `json:"cpu_node,omitempty" yaml:"cpu_node"`
	Packages []string          `json:"packages,omitempty" yaml:"packages"`
	Setup    string            `json:"setup,omitempty" yaml:"setup"`
	Command  string            `json:"command,omitempty" yaml:"command"`
	Env      map[string]string `json:"env,omitempty" yaml:"env"`
	Repo     string            `json:"repo,omitempty" yaml:"repo"`
	Ref      string            `json:"ref,omitempty" yaml:"ref"`
	Dir      string            `json:"dir,omitempty" yaml:"dir"`
	Files    map[string]string `json:"files,omitempty" yaml:"files"`
	FilesB64 map[string]string `json:"files_b64,omitempty" yaml:"files_b64"` // binary files, base64
	ShmMB    int64             `json:"shm_mb,omitempty" yaml:"shm_mb"`
	Session  string            `json:"session,omitempty" yaml:"-"` // a workspace's name: the same caller + session gets the same workspace back
	Minutes  int               `json:"minutes,omitempty" yaml:"minutes"`
	Network  *bool             `json:"network,omitempty" yaml:"network"`
	Backend  string            `json:"backend,omitempty" yaml:"backend"`
	// Node picks the PC: "" or "auto" (most room), "here" (this Workshop), or a node's name.
	Node  string  `json:"node,omitempty" yaml:"node"`
	Keep  bool    `json:"keep,omitempty" yaml:"keep"`
	Hours float64 `json:"hours,omitempty" yaml:"hours"`
	// Ports a workspace serves (an app's own API, a browser view): the
	// caller reaches them through Workshop at /api/runs/{id}/port/{port}/,
	// with its own key. Workspaces only, and only with ports=on in its limits.
	Ports []int `json:"ports,omitempty" yaml:"ports"`

	// Stations: Build is a Dockerfile in Repo; Workshop builds it and the run
	// uses that image. Preview is one of Ports, also served on a port of its
	// own so an app's web page and login work. Settings names a file of
	// variables the owner saved (<data>/settings/<name>.env).
	Build    string `json:"build,omitempty" yaml:"build"`
	Preview  int    `json:"preview,omitempty" yaml:"preview"`
	Settings string `json:"settings,omitempty" yaml:"settings"`

	// Held in the queue: Hold waits for a release (POST /api/runs/{id}/release),
	// StartAt (unix seconds) waits for that time. Neither is kept in the run's spec.
	// Set by Workshop while it starts a station: the app's start command,
	// and what the request left to the image.
	start string

	Hold    bool  `json:"hold,omitempty" yaml:"-"`
	StartAt int64 `json:"start_at,omitempty" yaml:"-"`
}

// HasNetwork is the network switch with its default (off): a run gets a
// network only when the request asks for it (and the caller may have one).
func (s Spec) HasNetwork() bool { return s.Network != nil && *s.Network }

// merge fills empty fields of s from preset p.
func (s Spec) merge(p Spec) Spec {
	if s.Title == "" {
		s.Title = p.Title
	}
	if s.Image == "" {
		s.Image = p.Image
	}
	if s.CPUs == 0 {
		s.CPUs = p.CPUs
	}
	if s.MemoryMB == 0 {
		s.MemoryMB = p.MemoryMB
	}
	if s.GPU == "" {
		s.GPU = p.GPU
	}
	if len(s.GPUOrder) == 0 {
		s.GPUOrder = p.GPUOrder
	}
	if s.VRAMMB == 0 {
		s.VRAMMB = p.VRAMMB
	}
	if len(s.CPUOrder) == 0 && s.CPUNode == "" {
		s.CPUOrder, s.CPUNode = p.CPUOrder, p.CPUNode
	}
	if len(s.Packages) == 0 {
		s.Packages = p.Packages
	}
	if s.Setup == "" {
		s.Setup = p.Setup
	}
	if s.Command == "" {
		s.Command = p.Command
	}
	if len(p.Env) > 0 {
		env := map[string]string{}
		for k, v := range p.Env {
			env[k] = v
		}
		for k, v := range s.Env {
			env[k] = v
		}
		s.Env = env
	}
	if s.Repo == "" {
		s.Repo, s.Ref = p.Repo, p.Ref
		if s.Dir == "" {
			s.Dir = p.Dir
		}
	}
	if len(p.Files) > 0 {
		files := map[string]string{}
		for k, v := range p.Files {
			files[k] = v
		}
		for k, v := range s.Files {
			files[k] = v
		}
		s.Files = files
	}
	if len(p.FilesB64) > 0 {
		files := map[string]string{}
		for k, v := range p.FilesB64 {
			files[k] = v
		}
		for k, v := range s.FilesB64 {
			files[k] = v
		}
		s.FilesB64 = files
	}
	if s.ShmMB == 0 {
		s.ShmMB = p.ShmMB
	}
	if s.Minutes == 0 {
		s.Minutes = p.Minutes
	}
	if s.Network == nil {
		s.Network = p.Network
	}
	if s.Backend == "" {
		s.Backend = p.Backend
	}
	if !s.Keep {
		s.Keep = p.Keep
	}
	if s.Hours == 0 {
		s.Hours = p.Hours
	}
	if len(s.Ports) == 0 {
		s.Ports = p.Ports
	}
	if s.Build == "" {
		s.Build = p.Build
	}
	if s.Preview == 0 {
		s.Preview = p.Preview
	}
	if s.Settings == "" {
		s.Settings = p.Settings
	}
	if s.Repo == "" {
		s.Repo, s.Ref = p.Repo, p.Ref
	}
	return s
}

// Limits is what one caller may ask for. The owner has none but the lab's.
type Limits struct {
	CPUs       float64  `json:"cpus"`
	MemoryMB   int64    `json:"memory_mb"`
	GPUs       []string `json:"gpus"`     // kinds it may use; "*" = any
	Runs       int      `json:"runs"`     // at once, jobs and workspaces together
	PerHour    int      `json:"per_hour"` // started in any hour; 0 = no limit
	Minutes    int      `json:"minutes"`
	Workspaces int      `json:"workspaces"` // at once; 0 = none
	Schedules  int      `json:"schedules"`  // repeating jobs it may keep; 0 = none
	Hours      float64  `json:"hours"`      // longest workspace
	Images     []string `json:"images"`     // globs, e.g. debian:*, python:3.*
	Network    bool     `json:"network"`
	Backends   []string `json:"backends"` // local, forge
	Nodes      []string `json:"nodes"`    // places it may run: here, node names, * = all
	Ports      bool     `json:"ports"`    // workspaces may serve ports through Workshop
	Build      bool     `json:"build"`    // may build images from forge repos
	Preview    bool     `json:"preview"`  // may give a workspace its own web port
	Settings   []string `json:"settings"` // saved settings it may use; * = all
}

// Caller is an app or person with a key.
type Caller struct {
	Name   string   `json:"name"`
	Hash   [32]byte `json:"-"` // sha256 of the key; the key itself is not kept
	Owner  bool     `json:"owner"`
	Limits Limits   `json:"limits"`
	// Defaults is what a request from this caller gets when it leaves a
	// size out (WORKSHOP_DEFAULTS_<NAME>); zero fields fall back to the
	// Workshop-wide defaults.
	Defaults Defaults `json:"defaults"`
}

// Defaults is a default worker size: used only for what a request leaves out.
type Defaults struct {
	Image    string  `json:"image,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
	MemoryMB int64   `json:"memory_mb,omitempty"`
	GPU      string  `json:"gpu,omitempty"` // "none" = no GPU even if Workshop's default has one
	Minutes  int     `json:"minutes,omitempty"`
}

// maxPorts is how many ports one workspace may serve.
const maxPorts = 4

// maxFiles is how much a request may carry in files and files_b64.
const maxFiles = 32 << 20

var (
	reImage = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:@-]{0,254}$`)
	rePkg   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_:=@~/<>-]{0,127}$`)
	reEnv   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	reRepo  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	reRef   = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,200}$`)
	reName  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	reRunID = regexp.MustCompile(`^[0-9]{4}-[0-9]{6}-[0-9a-f]{6}$`)
)

// cleanRel checks a path inside the work folder: relative, no "..".
func cleanRel(p string) (string, error) {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return "", fmt.Errorf("file path %q: give a path relative to the work folder", p)
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, ".workshop") {
		return "", fmt.Errorf("file path %q: it must stay inside the work folder (and not in .workshop)", p)
	}
	return c, nil
}

// globAny matches image globs; * matches anything, slashes too, so
// "mirror.gcr.io/*" covers every image there and "python:3.*" every 3.x tag.
func globAny(globs []string, s string) bool {
	for _, g := range globs {
		if g == "*" || g == s {
			return true
		}
		re := "^" + strings.ReplaceAll(regexp.QuoteMeta(g), `\*`, ".*") + "$"
		if ok, _ := regexp.MatchString(re, s); ok {
			return true
		}
	}
	return false
}

func has(list []string, s string) bool {
	for _, v := range list {
		if v == "*" || v == s {
			return true
		}
	}
	return false
}

// check tests the shape of a spec (after defaults) and the caller's limits.
// gpus is the set of GPU kinds the lab knows.
func (s Spec) check(c Caller, gpus map[string]bool, maxMinutes int) error {
	if !reImage.MatchString(s.Image) {
		return fmt.Errorf("image %q doesn't look like a Docker image name (e.g. debian:bookworm-slim)", s.Image)
	}
	if s.CPUs <= 0 || s.CPUs > 256 {
		return fmt.Errorf("cpus %v: give a number above 0", s.CPUs)
	}
	if s.MemoryMB < 64 || s.MemoryMB > 1<<20 {
		return fmt.Errorf("memory_mb %d: give at least 64", s.MemoryMB)
	}
	if s.VRAMMB < 0 || s.VRAMMB > 1<<20 {
		return fmt.Errorf("vram_mb %d: give 0 or more", s.VRAMMB)
	}
	if s.GPU != "" && !gpus[s.GPU] {
		return fmt.Errorf("gpu %q: this Workshop knows %s", s.GPU, known(gpus))
	}
	for _, p := range s.Packages {
		if !rePkg.MatchString(p) {
			return fmt.Errorf("package %q: only package names (letters, digits, . + _ : = @ ~ / -)", p)
		}
	}
	if len(s.Packages) > 0 && !s.HasNetwork() {
		return fmt.Errorf("packages are downloaded, so they need network: true (runs have no network unless they ask)")
	}
	if len(s.Packages) > 200 {
		return fmt.Errorf("%d packages: 200 at most", len(s.Packages))
	}
	if !s.Keep && strings.TrimSpace(s.Command) == "" && s.Build == "" {
		return fmt.Errorf("command is empty: say what to run (or keep: true for a workspace)")
	}
	for k := range s.Env {
		if !reEnv.MatchString(k) {
			return fmt.Errorf("env name %q: letters, digits and _ only", k)
		}
	}
	if s.Repo != "" && !reRepo.MatchString(s.Repo) {
		return fmt.Errorf("repo %q: write it as owner/name (a repo on the forge)", s.Repo)
	}
	if s.Ref != "" && (!reRef.MatchString(s.Ref) || strings.Contains(s.Ref, "..")) {
		return fmt.Errorf("ref %q: a branch, tag or commit", s.Ref)
	}
	if s.Dir != "" {
		if _, err := cleanRel(s.Dir); err != nil {
			return fmt.Errorf("dir: %w", err)
		}
	}
	total := 0
	for p, v := range s.Files {
		if _, err := cleanRel(p); err != nil {
			return err
		}
		total += len(v)
	}
	for p, v := range s.FilesB64 {
		if _, err := cleanRel(p); err != nil {
			return err
		}
		if _, ok := s.Files[p]; ok {
			return fmt.Errorf("file %q is in both files and files_b64", p)
		}
		if _, err := base64.StdEncoding.DecodeString(v); err != nil {
			return fmt.Errorf("files_b64 %q: not base64", p)
		}
		total += len(v) * 3 / 4
	}
	if total > maxFiles {
		return fmt.Errorf("files add up to %d MB: %d MB at most here; put bigger data in a repo", total>>20, maxFiles>>20)
	}
	if s.ShmMB < 0 || s.ShmMB > s.MemoryMB {
		return fmt.Errorf("shm_mb %d: between 0 and memory_mb (%d)", s.ShmMB, s.MemoryMB)
	}
	if s.Session != "" && (!reName.MatchString(s.Session) || !s.Keep) {
		return fmt.Errorf("session %q: lower-case letters, digits, - and _, and only for workspaces (keep: true)", s.Session)
	}
	if s.Minutes <= 0 || s.Minutes > maxMinutes {
		return fmt.Errorf("minutes %d: between 1 and %d", s.Minutes, maxMinutes)
	}
	if s.Keep && (s.Hours <= 0 || s.Hours > 24*14) {
		return fmt.Errorf("hours %v: a workspace lives between a few minutes and 14 days", s.Hours)
	}
	if len(s.Ports) > 0 {
		if !s.Keep {
			return fmt.Errorf("ports are for workspaces (keep: true): a job can't be reached while it runs")
		}
		if len(s.Ports) > maxPorts {
			return fmt.Errorf("%d ports: %d at most", len(s.Ports), maxPorts)
		}
		seen := map[int]bool{}
		for _, p := range s.Ports {
			if p < 1024 || p > 65535 || seen[p] {
				return fmt.Errorf("port %d: give each port once, from 1024 to 65535", p)
			}
			seen[p] = true
		}
	}
	if err := s.checkStation(c); err != nil {
		return err
	}
	if c.Owner {
		return nil
	}
	l := c.Limits
	if len(s.Ports) > 0 && !l.Ports {
		return fmt.Errorf("%s may not serve ports from workspaces (ports=on in WORKSHOP_LIMITS_%s)", c.Name, strings.ToUpper(c.Name))
	}
	if s.CPUs > l.CPUs {
		return fmt.Errorf("%s may use %v CPUs at most, asked for %v", c.Name, l.CPUs, s.CPUs)
	}
	if s.MemoryMB > l.MemoryMB {
		return fmt.Errorf("%s may use %d MB at most, asked for %d", c.Name, l.MemoryMB, s.MemoryMB)
	}
	if s.GPU != "" && !has(l.GPUs, s.GPU) {
		return fmt.Errorf("%s may not use the %s GPU", c.Name, s.GPU)
	}
	if s.Minutes > l.Minutes {
		return fmt.Errorf("%s may run %d minutes at most, asked for %d", c.Name, l.Minutes, s.Minutes)
	}
	if s.Build == "" && !globAny(l.Images, s.Image) {
		return fmt.Errorf("%s may not use image %s (allowed: %s)", c.Name, s.Image, strings.Join(l.Images, ", "))
	}
	if s.HasNetwork() && !l.Network {
		return fmt.Errorf("%s may not turn the network on (network=on in WORKSHOP_LIMITS_%s): leave network out or set it false", c.Name, strings.ToUpper(c.Name))
	}
	if s.Keep {
		if l.Workspaces <= 0 {
			return fmt.Errorf("%s may not keep workspaces, only run jobs", c.Name)
		}
		if s.Hours > l.Hours {
			return fmt.Errorf("%s may keep a workspace %v hours at most, asked for %v", c.Name, l.Hours, s.Hours)
		}
	}
	return nil
}

func known(m map[string]bool) string {
	if len(m) == 0 {
		return "no GPUs (none set in WORKSHOP_GPUS)"
	}
	var k []string
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return strings.Join(k, ", ")
}
