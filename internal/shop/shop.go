// Package shop is Workshop's core: runs (jobs and workspaces), limits per
// caller, the two backends (Workshop's own Docker and Forgejo runners),
// and the files each run keeps.
package shop

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http/httputil"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wizard815/workshop/internal/docker"
	"github.com/wizard815/workshop/internal/forge"
	"github.com/wizard815/workshop/internal/guard"
	"github.com/wizard815/workshop/internal/store"
	"gopkg.in/yaml.v3"
)

// Run states.
const (
	Held      = "held"      // in the queue but not sent: waits for a release or its start time
	Queued    = "queued"    // waiting for room on Workshop's Docker
	Starting  = "starting"  // pulling the image, copying files
	Waiting   = "waiting"   // sent to Forgejo, waiting for a runner
	Running   = "running"   // the job is going
	Ready     = "ready"     // a workspace is up and takes commands
	Paused    = "paused"    // a quiet workspace, frozen until its next command
	Passed    = "passed"    // the command exited 0
	Failed    = "failed"    // it exited non-zero
	Errored   = "error"     // Workshop couldn't run it
	Cancelled = "cancelled" // stopped by a caller
	TimedOut  = "timeout"   // ran out of time
	Ended     = "ended"     // a workspace that was closed or expired
)

// Run is one job or workspace.
type Run struct {
	ID       string `json:"id"`
	Caller   string `json:"caller"`
	Kind     string `json:"kind"`    // job, workspace
	Backend  string `json:"backend"` // local, forge
	State    string `json:"state"`
	Note     string `json:"note,omitempty"`
	Error    string `json:"error,omitempty"`
	Spec     Spec   `json:"spec"`
	Created  int64  `json:"created"`
	Started  int64  `json:"started,omitempty"`
	Finished int64  `json:"finished,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`

	ForgeRun int64  `json:"forge_run,omitempty"`
	ForgeURL string `json:"forge_url,omitempty"`

	ImageDigest string `json:"image_digest,omitempty"`
	Runner      string `json:"runner,omitempty"` // where it ran: workshop, or the runs-on label

	PeakMemoryMB float64 `json:"peak_memory_mb,omitempty"`
	PeakCores    float64 `json:"peak_cores,omitempty"`
	// The last reading (every 3 s) while a local run goes.
	CoresNow    float64 `json:"cores_now,omitempty"`
	MemoryMBNow float64 `json:"memory_mb_now,omitempty"`
	LogBytes    int64   `json:"log_bytes"`
	// Stations: the image Workshop built (removed when the run ends) and the
	// workspace's own web port while it is up.
	Built       string `json:"built,omitempty"`
	PreviewPort int    `json:"preview_port,omitempty"`
	// What a build may add from the image, and whether it may use a network.
	AutoPorts   bool  `json:"auto_ports,omitempty"`
	AutoPreview bool  `json:"auto_preview,omitempty"`
	NoBuildNet  bool  `json:"no_build_net,omitempty"`
	OutBytes    int64 `json:"out_bytes,omitempty"`

	// Held runs: Hold waits for a release, StartAt for that time (unix).
	Hold    bool  `json:"hold,omitempty"`
	StartAt int64 `json:"start_at,omitempty"`

	LastUsed int64 `json:"last_used,omitempty"` // workspaces
	Expires  int64 `json:"expires,omitempty"`

	// GPU worker: AutoGPU says the request left the GPU to Workshop (so a
	// failed CPU job may be tried again on the GPU worker), AutoSize that it
	// named no CPUs or memory. GPUPicked: the picker chose (gpu "auto", or
	// the auto GPU worker), GPUReason says why, Node is where it went.
	AutoGPU   bool   `json:"auto_gpu,omitempty"`
	AutoSize  bool   `json:"auto_size,omitempty"`
	GPUPicked bool   `json:"gpu_picked,omitempty"`
	GPUReason string `json:"gpu_reason,omitempty"`
	RetryOf   string `json:"retry_of,omitempty"`
	RetriedAs string `json:"retried_as,omitempty"`

	// Node is where it went: local (this machine) or another node's name
	// (backend node, or forge through that node's runner label). On a
	// node: how much of its log the hub has, when the start was last
	// handed over.
	Node     string `json:"node,omitempty"`
	NodeLog  int64  `json:"node_log,omitempty"`
	NodeSent int64  `json:"node_sent,omitempty"`

	Container string `json:"container,omitempty"`
	JT        string `json:"jt,omitempty"` // one-off key for the runner; never shown
}

// Active reports whether the run still holds (or waits for) a container.
func (r *Run) Active() bool {
	switch r.State {
	case Held, Queued, Starting, Waiting, Running, Ready, Paused:
		return true
	}
	return false
}

func (r *Run) view() Run {
	v := *r
	v.JT = ""
	v.Container = ""
	if len(v.Spec.Files) > 0 {
		files := map[string]string{}
		for k, val := range v.Spec.Files {
			files[k] = fmt.Sprintf("(%d bytes)", len(val))
		}
		v.Spec.Files = files
	}
	if len(v.Spec.FilesB64) > 0 {
		files := map[string]string{}
		for k, val := range v.Spec.FilesB64 {
			files[k] = fmt.Sprintf("(%d bytes, base64)", len(val))
		}
		v.Spec.FilesB64 = files
	}
	if len(v.Spec.Env) > 0 {
		env := map[string]string{}
		for k := range v.Spec.Env {
			env[k] = "(set)"
		}
		v.Spec.Env = env
	}
	return v
}

// Shop holds every run.
type Shop struct {
	cfg   Config
	dk    *docker.Client // nil = no local backend
	fj    *forge.Client
	mu    sync.Mutex
	runs  map[string]*Run
	stop  map[string]context.CancelFunc
	logMu sync.Mutex
	wake  chan struct{}
	now   func() time.Time
	key   []byte
	wg    sync.WaitGroup
	quit  chan struct{}

	// The port proxy (ports.go); portDial replaces the exec relay in tests.
	portOnce sync.Once
	portRP   *httputil.ReverseProxy
	portDial func(ctx context.Context, r Run, port int) (net.Conn, error)

	ak      *apiKeys     // the dashboard's API keys (apikey.go)
	nodes   *nodeHub     // other PCs in node mode
	db      *store.Store // run history (history.db)
	closeDB sync.Once

	// The GPU picker: probe reads a place (tests swap it), pickMu keeps
	// two picks from taking the same slot.
	probe  probeFunc
	pickMu sync.Mutex
}

// Close stops following Forgejo runs and waits for background work. Live
// containers and Forgejo jobs carry on; Recover picks them up next start.
func (s *Shop) Close() {
	select {
	case <-s.quit:
	default:
		close(s.quit)
	}
	s.wg.Wait()
	s.closeDB.Do(func() { _ = s.db.Close() })
}

func (s *Shop) goBG(f func()) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
}

// New loads finished and live runs from DataDir.
func New(cfg Config, dk *docker.Client, fj *forge.Client) (*Shop, error) {
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "runs"), 0o755); err != nil {
		return nil, err
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, "history.db"))
	if err != nil {
		return nil, err
	}
	s := &Shop{cfg: cfg, dk: dk, fj: fj, db: db, nodes: &nodeHub{m: map[string]*nodeState{}}, runs: map[string]*Run{}, stop: map[string]context.CancelFunc{}, wake: make(chan struct{}, 1), now: time.Now, quit: make(chan struct{})}
	s.probe = s.readProbe
	s.loadAPIKeys()
	dirs, _ := os.ReadDir(filepath.Join(cfg.DataDir, "runs"))
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(cfg.DataDir, "runs", d.Name(), "run.json"))
		if err != nil {
			continue
		}
		var r Run
		if json.Unmarshal(b, &r) == nil && r.ID == d.Name() {
			s.runs[r.ID] = &r
			// The folders are the truth: bring the history up to date.
			s.record(&r)
			if !r.Active() {
				if _, ok := s.db.Log(r.ID); !ok {
					_ = s.db.PutLog(r.ID, s.Tail(r.ID, historyLines))
				}
			}
		}
	}
	return s, nil
}

// Config returns the settings.
func (s *Shop) Config() Config { return s.cfg }

func unix(t time.Time) int64 { return t.Unix() }

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("0102-150405") + "-" + hex.EncodeToString(b)[:6]
}

func newKey() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *Shop) dir(id string) string { return filepath.Join(s.cfg.DataDir, "runs", id) }

// save writes run.json; call with s.mu held.
func (s *Shop) save(r *Run) {
	b, _ := json.MarshalIndent(r, "", "  ")
	tmp := filepath.Join(s.dir(r.ID), "run.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err == nil {
		_ = os.Rename(tmp, filepath.Join(s.dir(r.ID), "run.json"))
	}
	s.record(r)
}

// historyLines is how much of a finished run's log the history keeps.
const historyLines = 400

// record writes the run to the history database.
func (s *Shop) record(r *Run) {
	v := r.view()
	b, _ := json.Marshal(v)
	if err := s.db.Put(store.Row{
		ID: v.ID, Caller: v.Caller, Kind: v.Kind, Backend: v.Backend, State: v.State, Title: v.Spec.Title, Test: v.Spec.Test,
		Image: v.Spec.Image, GPU: v.Spec.GPU, CPUs: v.Spec.CPUs, MemoryMB: v.Spec.MemoryMB, Command: firstLine(v.Spec.Command, 500),
		Runner: v.Runner, Created: v.Created, Started: v.Started, Finished: v.Finished, ExitCode: v.ExitCode, Error: v.Error,
		Note: v.Note, RetryOf: v.RetryOf, RetriedAs: v.RetriedAs, PeakMemoryMB: v.PeakMemoryMB, PeakCores: v.PeakCores,
		LogBytes: v.LogBytes, OutBytes: v.OutBytes, JSON: string(b),
	}); err != nil {
		log.Printf("history: %s: %v", r.ID, err)
	}
}

func (s *Shop) set(id string, f func(r *Run)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.runs[id]; r != nil {
		f(r)
		s.save(r)
	}
}

func (s *Shop) get(id string) (*Run, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return nil, false
	}
	c := *r
	return &c, true
}

// end moves a run to a final state once; later calls do nothing.
func (s *Shop) end(id, state, msg string, exit *int) bool {
	done := false
	var retry *Run
	var retryCaller Caller
	retryWhy := ""
	if state == Failed {
		if r, ok := s.get(id); ok && r.Active() {
			r.State = state
			if c, why, ok := s.gpuRetryFor(*r); ok {
				retry, retryCaller, retryWhy = r, c, why
			}
		}
	}
	s.mu.Lock()
	if r := s.runs[id]; r != nil && r.Active() {
		r.State, r.Finished, r.JT = state, unix(s.now()), ""
		r.CoresNow, r.MemoryMBNow = 0, 0
		if retry != nil {
			r.RetriedAs = retryPending
		}
		if msg != "" {
			if state == Errored || state == TimedOut || state == Cancelled {
				r.Error = msg
			} else {
				r.Note = msg
			}
		}
		if exit != nil {
			r.ExitCode = exit
		}
		s.save(r)
		done = true
	}
	s.mu.Unlock()
	if done {
		s.appendLog(id, fmt.Sprintf("== workshop: %s %s\n", state, msg))
		if err := s.db.PutLog(id, s.Tail(id, historyLines)); err != nil {
			log.Printf("history: log of %s: %v", id, err)
		}
		if retry != nil {
			s.retryOnGPU(*retry, retryCaller, retryWhy)
		}
		s.kick()
	}
	return done
}

// poke wakes a node's long poll so it picks up new work at once.
func (s *Shop) poke(name string) {
	s.nodes.mu.Lock()
	n := s.nodes.get(name)
	s.nodes.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

func (s *Shop) kick() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// LogPath is the run's combined output.
func (s *Shop) LogPath(id string) string { return filepath.Join(s.dir(id), "output.log") }

// OutPath is /work/out as a .tar.gz.
func (s *Shop) OutPath(id string) string { return filepath.Join(s.dir(id), "out.tar.gz") }

const maxLog = 64 << 20

// Logs can carry one-off links; their keys never go to disk.
var (
	reSecretQuery = regexp.MustCompile(`(?i)((?:^|[?&\s"'])(?:jt|token|key|sig|secret|password|access_token|api_key)=)[^&\s"'<>]+`)
	reJobPath     = regexp.MustCompile(`(/job/[A-Za-z0-9-]+/)[a-f0-9]{16,}`)
)

// Redact hides keys in links.
func Redact(text string) string {
	text = reSecretQuery.ReplaceAllString(text, "${1}…")
	return reJobPath.ReplaceAllString(text, "${1}…")
}

func (s *Shop) appendLog(id, text string) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	f, err := os.OpenFile(s.LogPath(id), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	st, _ := f.Stat()
	if st != nil && st.Size() > maxLog {
		return
	}
	n, _ := f.WriteString(Redact(text))
	s.mu.Lock()
	if r := s.runs[id]; r != nil {
		r.LogBytes += int64(n)
	}
	s.mu.Unlock()
}

type logWriter struct {
	s  *Shop
	id string
	// ready is called once when the line "== workshop: ready" goes by.
	ready func()
	tail  []byte
}

func (w *logWriter) Write(p []byte) (int, error) {
	w.s.appendLog(w.id, string(p))
	if w.ready != nil {
		w.tail = append(w.tail, p...)
		if len(w.tail) > 4096 {
			w.tail = w.tail[len(w.tail)-4096:]
		}
		if bytes.Contains(w.tail, []byte("== workshop: ready\n")) {
			f := w.ready
			w.ready = nil
			f()
		}
	}
	return len(p), nil
}

// Caller finds who a key belongs to.
func (s *Shop) Caller(key string) (Caller, bool) {
	if key == "" {
		return Caller{}, false
	}
	if s.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(key), []byte(s.cfg.Token)) == 1 {
		return Caller{Name: "owner", Owner: true}, true
	}
	return s.callerByHash(sha256.Sum256([]byte(key)))
}

// Preset reads tests/<name>.yaml from the tests repo.
func (s *Shop) Preset(ctx context.Context, name string) (Spec, error) {
	if !reName.MatchString(name) {
		return Spec{}, fmt.Errorf("test %q: lower-case letters, digits, - and _", name)
	}
	if s.cfg.TestsRepo == "" || s.fj == nil {
		return Spec{}, errors.New("no tests repo: set WORKSHOP_TESTS_REPO (and FORGE_URL, FORGE_TOKEN) to use named tests")
	}
	b, err := s.fj.Raw(ctx, s.cfg.TestsRepo, s.cfg.TestsRef, "tests/"+name+".yaml", 1<<20)
	if forge.NotFound(err) {
		return Spec{}, fmt.Errorf("no test %q: add tests/%s.yaml to %s", name, name, s.cfg.TestsRepo)
	}
	if err != nil {
		return Spec{}, err
	}
	var p Spec
	if err := yaml.Unmarshal(b, &p); err != nil {
		return Spec{}, fmt.Errorf("tests/%s.yaml: %w", name, err)
	}
	if p.Repo == "" {
		// The test's own folder is its data: tests/<name>/ in the tests repo.
		p.Repo, p.Ref = s.cfg.TestsRepo, s.cfg.TestsRef
		if p.Dir == "" {
			p.Dir = "tests/" + name
		}
	}
	return p, nil
}

// TestInfo is one preset in a listing.
type TestInfo struct {
	Name  string `json:"name"`
	Title string `json:"title,omitempty"`
	Image string `json:"image,omitempty"`
	GPU   string `json:"gpu,omitempty"`
}

// Tests lists the presets in the tests repo.
func (s *Shop) Tests(ctx context.Context) ([]TestInfo, error) {
	if s.cfg.TestsRepo == "" || s.fj == nil {
		return []TestInfo{}, nil
	}
	es, err := s.fj.List(ctx, s.cfg.TestsRepo, s.cfg.TestsRef, "tests")
	if forge.NotFound(err) {
		return []TestInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []TestInfo{}
	for _, e := range es {
		name, ok := strings.CutSuffix(e.Name, ".yaml")
		if e.Type != "file" || !ok || !reName.MatchString(name) {
			continue
		}
		t := TestInfo{Name: name}
		if p, err := s.Preset(ctx, name); err == nil {
			t.Title, t.Image, t.GPU = p.Title, p.Image, p.GPU
		}
		out = append(out, t)
	}
	return out, nil
}

func (s *Shop) defaults(sp Spec) Spec {
	if sp.Image == "" {
		sp.Image = s.cfg.DefaultImage
	}
	if sp.CPUs == 0 {
		sp.CPUs = s.cfg.DefaultCPUs
	}
	if sp.MemoryMB == 0 {
		sp.MemoryMB = s.cfg.DefaultMemoryMB
	}
	if sp.Minutes == 0 {
		sp.Minutes = s.cfg.DefaultMinutes
	}
	if sp.Keep && sp.Hours == 0 {
		sp.Hours = s.cfg.DefaultHours
	}
	if sp.Repo != "" && sp.Ref == "" {
		sp.Ref = "main"
	}
	if sp.Title == "" {
		switch {
		case sp.Test != "":
			sp.Title = sp.Test
		case sp.Keep:
			sp.Title = "workspace"
		default:
			sp.Title = firstLine(sp.Command, 60)
		}
	}
	if sp.Backend == "" {
		sp.Backend = "auto"
	}
	return sp
}

// defaultsFor fills in defaults, kept within the caller's limits, so a
// caller that asks for nothing gets what it may have.
//
// Order: what the request (or its named test) says, then the caller's own
// worker size (WORKSHOP_DEFAULTS_<NAME>), then Workshop's. There are two
// worker sizes: the CPU worker (WORKSHOP_CPUS, WORKSHOP_MEMORY_MB) and the
// GPU worker (WORKSHOP_GPU, WORKSHOP_GPU_CPUS, ...). A request that names no
// GPU gets the GPU worker when it looks like it needs one and its caller may
// use that GPU; gpu "none" means the CPU worker, always.
func (s *Shop) defaultsFor(c Caller, sp Spec) Spec {
	sp, _ = s.sizeFor(c, sp)
	return sp
}

// sizeFor is defaultsFor, and also says why Workshop picked the GPU
// worker ("" when it didn't).
func (s *Shop) sizeFor(c Caller, sp Spec) (Spec, string) {
	d := c.Defaults
	askedCPUs, askedMem := sp.CPUs != 0, sp.MemoryMB != 0
	why := ""
	if sp.Image == "" {
		sp.Image = d.Image
	}
	if sp.Minutes == 0 {
		sp.Minutes = d.Minutes
	}
	if sp.GPU == "" {
		// An auto GPU worker is placeGPU's to pick, before sizes.
		if kind := s.gpuWorker(c); kind != "" && kind != "auto" {
			if why = needsGPU(sp); why != "" {
				sp.GPU = kind
			}
		}
	}
	if sp.GPU == "none" {
		sp.GPU = ""
	}
	if sp.GPU != "" {
		if sp.CPUs == 0 {
			sp.CPUs = s.cfg.GPUCPUs
		}
		if sp.MemoryMB == 0 {
			sp.MemoryMB = s.cfg.GPUMemoryMB
		}
		if sp.ShmMB == 0 {
			sp.ShmMB = s.cfg.GPUShmMB
		}
	} else {
		if sp.CPUs == 0 {
			sp.CPUs = d.CPUs
		}
		if sp.MemoryMB == 0 {
			sp.MemoryMB = d.MemoryMB
		}
	}
	if sp.CPUs == 0 {
		sp.CPUs = s.cfg.DefaultCPUs
	}
	if sp.MemoryMB == 0 {
		sp.MemoryMB = s.cfg.DefaultMemoryMB
	}
	if !c.Owner {
		// A worker size never goes past the caller's limits; only a size
		// the request named itself is refused for that.
		l := c.Limits
		if !askedCPUs && l.CPUs > 0 && sp.CPUs > l.CPUs {
			sp.CPUs = l.CPUs
		}
		if !askedMem && l.MemoryMB > 0 && sp.MemoryMB > l.MemoryMB {
			sp.MemoryMB = l.MemoryMB
		}
		if sp.Minutes == 0 && l.Minutes > 0 && s.cfg.DefaultMinutes > l.Minutes {
			sp.Minutes = l.Minutes
		}
		if sp.Keep && sp.Hours == 0 && l.Hours > 0 && s.cfg.DefaultHours > l.Hours {
			sp.Hours = l.Hours
		}
		if sp.Network == nil && !l.Network {
			off := false
			sp.Network = &off
		}
	}
	return s.defaults(sp), why
}

// gpuWorker is the GPU kind this caller's GPU worker uses, "auto" for the
// picker, or "".
func (s *Shop) gpuWorker(c Caller) string {
	kind := s.cfg.DefaultGPU
	if c.Defaults.GPU != "" {
		kind = c.Defaults.GPU
	}
	if kind == "auto" {
		if c.Owner || len(c.Limits.GPUs) > 0 {
			return "auto"
		}
		return ""
	}
	if kind == "" || kind == "none" || !s.gpuKinds()[kind] {
		return ""
	}
	if !c.Owner && !has(c.Limits.GPUs, kind) {
		return ""
	}
	return kind
}

func firstLine(s string, n int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " …"
	}
	if len(s) > n {
		s = s[:n] + "…"
	}
	return s
}

// wantNode reads Spec.Node: "" (or "auto") = any place, "here" (or
// "local") = this machine, else a node's name.
func wantNode(n string) string {
	switch n {
	case "", "auto":
		return ""
	case "here", localNode:
		return localNode
	}
	return n
}

// isNode says whether name is a node of this hub (WORKSHOP_NODEKEY_<NAME>).
func (s *Shop) isNode(name string) bool {
	for _, n := range s.cfg.Nodes {
		if n.Name == name {
			return true
		}
	}
	return false
}

// pickBackendOn chooses the backend for a spec on a node: "" = any place
// (this machine or the connected node with the most room), localNode =
// this machine, else that node. It returns local, forge or node:<name>.
// Another node is reached as a connected node (the node system), or else
// through a Forgejo runner label for it (node/kind).
func (s *Shop) pickBackendOn(sp Spec, c Caller, node string) (string, error) {
	allowed := func(b string) bool { return c.Owner || has(c.Limits.Backends, b) }
	hub := len(s.cfg.Nodes) > 0
	mayHere := !hub || c.Owner || has(c.Limits.Nodes, "here") || has(c.Limits.Nodes, "*")
	far := node != "" && node != localNode
	label := s.cfg.runnerFor(node, sp.GPU)
	if sp.Backend == "node" && !hub {
		return "", errors.New("this Workshop has no nodes (WORKSHOP_NODEKEY_<NAME>)")
	}
	if sp.Backend == "node" && node == localNode {
		return "", errors.New("backend node runs on another PC, not here: leave node out or name one")
	}
	toNode := func(want string) (string, error) {
		if !allowed("local") && !allowed("node") {
			return "", fmt.Errorf("%s may not use Workshop's Docker or its nodes", c.Name)
		}
		if want != "" && len(sp.Ports) > 0 {
			return "", errors.New("ports work only on this Workshop's own workspaces, not on nodes yet")
		}
		t := sp
		t.Node = want
		return s.pickPlace(t, c, want == "" && sp.Backend != "node" && s.dk != nil && (sp.GPU == "" || s.cfg.LocalGPUs[sp.GPU]) && allowed("local") && mayHere)
	}
	switch {
	case far && s.isNode(node) && sp.Backend != "forge":
		place, err := toNode(node)
		if err == nil || label == "" || sp.Backend != "auto" || sp.Keep {
			return place, err
		}
		// Not reachable now as a node, but it has a runner label: below.
	case far && sp.Backend == "node":
		return "", fmt.Errorf("no node named %q (WORKSHOP_NODEKEY_<NAME> on the hub)", node)
	case far && label == "":
		if s.cfg.nodes()[node] {
			return "", fmt.Errorf("node %s: not connected", node)
		}
		return "", fmt.Errorf("no node named %q (WORKSHOP_NODEKEY_<NAME> on the hub)", node)
	case node == "" && hub && sp.Backend != "forge" && sp.Backend != "local":
		// Nodes count as the local backend spread over more PCs.
		place, err := toNode("")
		if err != nil || place != "" {
			return place, err
		}
		if sp.Backend == "node" {
			return "", fmt.Errorf("no connected node can run it (%g CPUs, %d MB%s)", sp.CPUs, sp.MemoryMB, map[bool]string{true: ", GPU " + sp.GPU, false: ""}[sp.GPU != ""])
		}
	}
	if far {
		// A runner label for that node.
		if sp.Backend == "local" {
			return "", fmt.Errorf("backend local is this machine, not node %s", node)
		}
		if sp.Keep {
			return "", fmt.Errorf("node %s: workspaces run only on this machine for now, or on a connected node (it has only a runner label)", node)
		}
	}
	localOK := s.dk != nil && (sp.GPU == "" || s.cfg.LocalGPUs[sp.GPU]) && !far
	forgeOK := s.cfg.forgeOn() && s.fj != nil && label != "" && !sp.Keep && sp.HasNetwork()
	if localOK && !mayHere {
		if sp.Backend == "local" || !forgeOK {
			return "", fmt.Errorf("%s may not run here, only on nodes", c.Name)
		}
		localOK = false
	}
	switch sp.Backend {
	case "local":
		if !localOK {
			if s.dk == nil {
				return "", errors.New("this Workshop has no Docker of its own (WORKSHOP_DOCKER_HOST is empty): use backend forge")
			}
			return "", fmt.Errorf("Workshop's own Docker has no %s GPU (WORKSHOP_LOCAL_GPUS)", sp.GPU)
		}
		if !allowed("local") {
			return "", fmt.Errorf("%s may not use the local backend", c.Name)
		}
		return "local", nil
	case "forge":
		switch {
		case !s.cfg.forgeOn() || s.fj == nil:
			return "", errors.New("Forgejo isn't set up: set FORGE_URL, FORGE_TOKEN and WORKSHOP_TESTS_REPO")
		case sp.Keep:
			return "", errors.New("workspaces live on Workshop's own Docker only, not on Forgejo runners")
		case !sp.HasNetwork():
			return "", errors.New("Forgejo jobs need the network to fetch their files: set network: true, or use backend local (runs are offline by default)")
		case label == "":
			return "", fmt.Errorf("no Forgejo runner label for %q in WORKSHOP_FORGE_RUNNERS", placeName(node, map[bool]string{true: sp.GPU, false: "cpu"}[sp.GPU != ""]))
		}
		if !allowed("forge") {
			return "", fmt.Errorf("%s may not use Forgejo runners", c.Name)
		}
		return "forge", nil
	case "auto":
		if localOK && allowed("local") {
			return "local", nil
		}
		if forgeOK && allowed("forge") {
			return "forge", nil
		}
		if sp.GPU != "" {
			return "", fmt.Errorf("nothing here can run the %s GPU for %s: add it to WORKSHOP_LOCAL_GPUS or WORKSHOP_FORGE_RUNNERS", sp.GPU, c.Name)
		}
		if s.dk == nil && s.cfg.forgeOn() && !sp.Keep && !sp.HasNetwork() && (c.Owner || c.Limits.Network) {
			return "", errors.New("this Workshop runs jobs only on Forgejo runners, and they need the network to fetch their files: set network: true (runs are offline by default)")
		}
		return "", fmt.Errorf("no backend %s may use can run this (local Docker: %v, Forgejo: %v)", c.Name, s.dk != nil, s.cfg.forgeOn())
	}
	return "", fmt.Errorf("backend %q: use local, node, forge or auto", sp.Backend)
}

// Submit checks a request, then queues it. The run starts in the background.
func (s *Shop) Submit(ctx context.Context, c Caller, sp Spec) (Run, error) {
	return s.submit(ctx, c, sp, "", "")
}

func (s *Shop) submit(ctx context.Context, c Caller, sp Spec, retryOf, gpuWhy string) (Run, error) {
	if sp.Test != "" {
		p, err := s.Preset(ctx, sp.Test)
		if err != nil {
			return Run{}, err
		}
		sp = sp.merge(p)
	}
	hold, startAt := sp.Hold, sp.StartAt
	sp.Hold, sp.StartAt = false, 0
	if startAt != 0 && startAt <= unix(s.now()) {
		startAt = 0 // a time already past: send it now
	}
	if startAt > unix(s.now().Add(maxHoldAhead)) {
		return Run{}, fmt.Errorf("start_at is more than %d days ahead: pick a nearer time", int(maxHoldAhead.Hours()/24))
	}
	autoGPU := sp.GPU == "" || sp.GPU == "auto" || sp.GPU == "gpu"
	autoSize := sp.CPUs == 0 && sp.MemoryMB == 0
	sp, err := s.placeStation(sp)
	if err != nil {
		return Run{}, err
	}
	// One pick at a time, until the run is in s.runs, so two runs can't
	// both take the last slot on a GPU.
	s.pickMu.Lock()
	defer s.pickMu.Unlock()
	sp, node, why, picked, err := s.placeRun(c, sp, true)
	if err != nil {
		return Run{}, err
	}
	if retryOf != "" && sp.GPU == "" {
		return Run{}, errors.New(why)
	}
	if why != "" {
		gpuWhy = strings.TrimSpace(strings.TrimPrefix(gpuWhy+"; "+why, "; "))
	}
	if err := sp.check(c, s.gpuKinds(), s.cfg.MaxMinutes); err != nil {
		return Run{}, err
	}
	if (s.cfg.MaxCPUs > 0 && sp.CPUs > s.cfg.MaxCPUs+1e-9) || (s.cfg.MaxMemoryMB > 0 && sp.MemoryMB > s.cfg.MaxMemoryMB) {
		return Run{}, fmt.Errorf("asked for %v CPUs and %d MB, but one run may have at most %v CPUs and %d MB", sp.CPUs, sp.MemoryMB, s.cfg.MaxCPUs, s.cfg.MaxMemoryMB)
	}
	backend, err := s.pickBackendOn(sp, c, node)
	if err != nil {
		return Run{}, err
	}
	if name, ok := strings.CutPrefix(backend, "node:"); ok {
		backend, node = "node", name
	}
	if node == "" {
		node = localNode
	}
	if sp.Models {
		switch {
		case !c.Owner:
			return Run{}, fmt.Errorf("models: only the owner may mount the models folder")
		case s.cfg.Models == "":
			return Run{}, fmt.Errorf("models: WORKSHOP_MODELS isn't set")
		case backend != "local":
			return Run{}, fmt.Errorf("models: only on Workshop's own Docker (backend local)")
		}
	}
	if backend == "local" && (sp.CPUs > s.cfg.TotalCPUs || sp.MemoryMB > s.cfg.TotalMemoryMB) {
		return Run{}, fmt.Errorf("asked for %v CPUs and %d MB, but Workshop's Docker has %v CPUs and %d MB in all", sp.CPUs, sp.MemoryMB, s.cfg.TotalCPUs, s.cfg.TotalMemoryMB)
	}
	now := s.now()
	id := newID()
	if sp.Build != "" {
		sp.Image = stationImage(c.Name, sp.Repo, id)
	}
	r := &Run{ID: id, Caller: c.Name, Kind: "job", Backend: backend, State: Queued, Spec: sp, Created: unix(now),
		AutoGPU: autoGPU, AutoSize: autoSize, RetryOf: retryOf, GPUReason: gpuWhy, GPUPicked: picked, Node: node}
	if backend == "node" {
		r.Runner = node
	}
	if sp.Keep {
		r.Kind = "workspace"
	}
	if sp.Build != "" {
		r.AutoPorts = sp.Keep && (c.Owner || c.Limits.Ports)
		r.AutoPreview = r.AutoPorts && (c.Owner || c.Limits.Preview) && len(s.cfg.PreviewPorts) > 0
		r.NoBuildNet = !c.Owner && !c.Limits.Network
	}
	if hold || startAt > 0 {
		r.State, r.Hold, r.StartAt = Held, hold, startAt
		r.Note = heldNote(r)
	}
	s.mu.Lock()
	if sp.Session != "" {
		for _, o := range s.runs {
			if o.Caller == c.Name && o.Kind == "workspace" && o.Spec.Session == sp.Session && o.Active() {
				v := o.view()
				s.mu.Unlock()
				v.Note = strings.TrimSpace("the same workspace as before (session " + sp.Session + "). " + v.Note)
				return v, nil
			}
		}
	}
	if !c.Owner && c.Limits.PerHour > 0 {
		n, since := 0, unix(now.Add(-time.Hour))
		for _, o := range s.runs {
			if o.Caller == c.Name && o.Created >= since {
				n++
			}
		}
		if n >= c.Limits.PerHour {
			s.mu.Unlock()
			return Run{}, fmt.Errorf("%s started %d runs in the last hour (its limit): try again later", c.Name, n)
		}
	}
	if !c.Owner {
		live, spaces := 0, 0
		for _, o := range s.runs {
			if o.Caller == c.Name && o.Active() {
				live++
				if o.Kind == "workspace" {
					spaces++
				}
			}
		}
		if live >= c.Limits.Runs {
			s.mu.Unlock()
			return Run{}, fmt.Errorf("%s already has %d runs going (its limit): wait for one to end or cancel one", c.Name, live)
		}
		if sp.Keep && spaces >= c.Limits.Workspaces {
			s.mu.Unlock()
			return Run{}, fmt.Errorf("%s already has %d workspaces (its limit): end one first", c.Name, spaces)
		}
	}
	if err := os.MkdirAll(s.dir(r.ID), 0o700); err != nil {
		s.mu.Unlock()
		return Run{}, err
	}
	s.runs[r.ID] = r
	s.save(r)
	v := r.view()
	s.mu.Unlock()
	where := backend
	switch {
	case backend == "node":
		where = "node " + node
	case node != localNode:
		where += " (node " + node + ")"
	}
	s.appendLog(r.ID, fmt.Sprintf("== workshop: %s %s from %s on %s: %s, %g CPUs, %d MB%s\n", r.Kind, r.ID, c.Name, where, sp.Image, sp.CPUs, sp.MemoryMB,
		map[bool]string{true: ", GPU " + sp.GPU, false: ""}[sp.GPU != ""]))
	if gpuWhy != "" {
		s.appendLog(r.ID, "== workshop: "+gpuWhy+"\n")
	}
	if r.State == Held {
		s.appendLog(r.ID, "== workshop: "+r.Note+"\n")
		return v, nil
	}
	switch backend {
	case "forge":
		s.goBG(func() { s.runForge(r.ID) })
	case "node":
		s.poke(node)
	default:
		s.kick()
	}
	return v, nil
}

// Get returns a run as callers see it.
func (s *Shop) Get(id string) (Run, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return Run{}, false
	}
	return r.view(), true
}

// List returns runs, newest first. caller "" = everyone's.
func (s *Shop) List(caller string, limit int, since int64) []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Run{}
	for _, r := range s.runs {
		if (caller == "" || r.Caller == caller) && (since == 0 || r.Created >= since || r.Finished >= since) {
			out = append(out, r.view())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID > out[j].ID })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Wait blocks until the run is no longer queued/starting/running, or d passes.
func (s *Shop) Wait(ctx context.Context, id string, d time.Duration) Run {
	deadline := time.Now().Add(d)
	for {
		r, ok := s.Get(id)
		if !ok {
			return r
		}
		switch {
		case r.RetriedAs == retryPending:
		case r.RetriedAs != "":
			id = r.RetriedAs // the GPU retry gives the answer
			continue
		case r.State == Queued, r.State == Starting, r.State == Waiting, r.State == Running:
		default:
			return r
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return r
		}
		select {
		case <-ctx.Done():
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// Cancel stops a run.
func (s *Shop) Cancel(id, why string) (Run, error) {
	r, ok := s.get(id)
	if !ok {
		return Run{}, errors.New("no such run")
	}
	if !r.Active() {
		v, _ := s.Get(id)
		return v, nil
	}
	state := Cancelled
	if r.Kind == "workspace" {
		state = Ended
	}
	if r.Backend == "node" {
		s.enqueue(r.Node, nodeTask{ID: newKey()[:16], Kind: "cancel", Run: id})
	}
	if r.Backend == "forge" && r.ForgeRun > 0 && s.fj != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if err := s.fj.Cancel(ctx, s.cfg.TestsRepo, r.ForgeRun); err != nil {
			s.appendLog(id, "== workshop: Forgejo didn't cancel the job ("+err.Error()+"); it ends on its own time limit\n")
		}
		cancel()
	}
	s.mu.Lock()
	stop := s.stop[id]
	s.mu.Unlock()
	if r.Kind == "workspace" && r.Container != "" {
		s.collectAndRemove(id, r.Container)
	}
	s.end(id, state, why, nil)
	if stop != nil {
		stop()
	}
	v, _ := s.Get(id)
	return v, nil
}

// Budget is what local runs hold now.
type Budget struct {
	CPUs          float64 `json:"cpus"`
	MemoryMB      int64   `json:"memory_mb"`
	TotalCPUs     float64 `json:"total_cpus"`
	TotalMemoryMB int64   `json:"total_memory_mb"`
	Queued        int     `json:"queued"`
}

// Budget sums the local runs that hold a container.
func (s *Shop) Budget() Budget {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.budgetLocked()
}

func (s *Shop) budgetLocked() Budget {
	b := Budget{TotalCPUs: s.cfg.TotalCPUs, TotalMemoryMB: s.cfg.TotalMemoryMB}
	for _, r := range s.runs {
		if r.Backend != "local" {
			continue
		}
		switch r.State {
		case Starting, Running, Ready, Paused:
			b.CPUs += r.Spec.CPUs
			b.MemoryMB += r.Spec.MemoryMB
		case Queued:
			b.Queued++
		}
	}
	return b
}

// Loop starts queued local runs as room frees up and looks after
// workspaces (pause when quiet, end when expired). It returns when ctx ends.
func (s *Shop) Loop(ctx context.Context) {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		s.releaseDue()
		s.runSchedules()
		s.schedule()
		s.tend()
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-t.C:
		}
	}
}

func (s *Shop) schedule() {
	if s.dk == nil {
		return
	}
	s.mu.Lock()
	var queued []*Run
	for _, r := range s.runs {
		if r.Backend == "local" && r.State == Queued {
			queued = append(queued, r)
		}
	}
	sort.Slice(queued, func(i, j int) bool { return queued[i].ID < queued[j].ID })
	b := s.budgetLocked()
	var start []string
	if busy := s.busy(); busy != "" {
		for _, r := range queued {
			if r.Note != busy {
				r.Note = busy
				s.save(r)
			}
		}
		queued = nil
	}
	for _, r := range queued {
		// First in, first out: a big run at the front holds the line.
		if b.CPUs+r.Spec.CPUs > s.cfg.TotalCPUs+1e-9 || b.MemoryMB+r.Spec.MemoryMB > s.cfg.TotalMemoryMB {
			if r.Note == "" {
				r.Note = "waiting for room on Workshop's Docker"
				s.save(r)
			}
			break
		}
		b.CPUs += r.Spec.CPUs
		b.MemoryMB += r.Spec.MemoryMB
		r.State, r.Note = Starting, ""
		s.save(r)
		start = append(start, r.ID)
	}
	s.mu.Unlock()
	for _, id := range start {
		id := id
		s.goBG(func() { s.runLocal(id) })
	}
}

// hostCPUs is the machine's CPU count, which the load average is measured
// against. Not runtime.NumCPU: Workshop pins itself to its own few CPUs.
func hostCPUs() int {
	if b, err := os.ReadFile("/sys/devices/system/cpu/online"); err == nil {
		if n := countCPUs(strings.TrimSpace(string(b))); n > 0 {
			return n
		}
	}
	return runtime.NumCPU()
}

// countCPUs counts a CPU list like 0-21,44-65.
func countCPUs(list string) int {
	n := 0
	for _, part := range strings.Split(list, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil {
			return 0
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return 0
			}
		}
		n += b - a + 1
	}
	return n
}

// loadavg reads the 1-minute load; tests replace it.
var loadavg = func() (float64, bool) {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, false
	}
	f := strings.Fields(string(b))
	if len(f) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(f[0], 64)
	return v, err == nil
}

// busy says why local runs must wait for the machine to calm down, or "".
func (s *Shop) busy() string {
	if s.cfg.BusyLoad <= 0 {
		return ""
	}
	l, ok := loadavg()
	if !ok {
		return ""
	}
	n := hostCPUs()
	if per := l / float64(n); per > s.cfg.BusyLoad {
		return fmt.Sprintf("waiting: the machine is busy (load %.1f on %d cores), so tests wait their turn", l, n)
	}
	return ""
}

// tend pauses quiet workspaces and ends expired ones.
func (s *Shop) tend() {
	if s.dk == nil {
		return
	}
	s.removeBuilt()
	now := unix(s.now())
	s.mu.Lock()
	var pause, expire []Run
	for _, r := range s.runs {
		if r.Kind != "workspace" || r.Container == "" {
			continue
		}
		switch {
		case (r.State == Ready || r.State == Paused) && r.Expires > 0 && now >= r.Expires:
			expire = append(expire, *r)
		case r.State == Ready && s.cfg.IdlePause > 0 && now-r.LastUsed >= int64(s.cfg.IdlePause.Seconds()):
			pause = append(pause, *r)
		}
	}
	s.mu.Unlock()
	for _, r := range pause {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if err := s.dk.Pause(ctx, r.Container); err == nil {
			s.set(r.ID, func(x *Run) {
				if x.State == Ready {
					x.State = Paused
				}
			})
		}
		cancel()
	}
	for _, r := range expire {
		s.collectAndRemove(r.ID, r.Container)
		s.end(r.ID, Ended, "its time ran out", nil)
	}
}

// Recover deals with runs that were live when Workshop stopped: local
// containers are gone or orphaned (removed), forge runs are followed again.
func (s *Shop) Recover(ctx context.Context) {
	s.mu.Lock()
	var live []Run
	for _, r := range s.runs {
		if r.Active() {
			live = append(live, *r)
		}
	}
	s.mu.Unlock()
	for _, r := range live {
		switch {
		case r.State == Held:
			// still held: a release or its start time sends it
		case r.Backend == "node":
			// its node reports in and carries on
		case r.Backend == "forge" && r.State == Waiting || r.Backend == "forge" && r.State == Running:
			id := r.ID
			s.goBG(func() { s.watchForge(id) })
		case r.Backend == "forge":
			s.end(r.ID, Errored, "Workshop restarted before the job was sent", nil)
		case r.State == Queued:
			// still queued: the scheduler takes it
		case r.Kind == "workspace" && r.Container != "" && s.dk != nil:
			// A workspace may live on: keep it if its container is there.
			if st, err := s.dk.Inspect(ctx, r.Container); err == nil && (st.Running || st.Paused) {
				continue
			}
			s.end(r.ID, Ended, "its container was gone after Workshop restarted", nil)
		default:
			if r.Container != "" && s.dk != nil {
				_ = s.dk.Remove(ctx, r.Container)
			}
			s.end(r.ID, Errored, "Workshop restarted while it ran: start it again", nil)
		}
	}
	// Remove leftover run containers Workshop no longer knows.
	if s.dk != nil {
		ids, err := s.dk.ListByLabel(ctx, "workshop.run", "")
		if err == nil {
			known := map[string]bool{}
			s.mu.Lock()
			for _, r := range s.runs {
				if r.Active() && r.Container != "" {
					known[r.Container] = true
				}
			}
			s.mu.Unlock()
			for _, id := range ids {
				if !known[id] {
					_ = s.dk.Remove(ctx, id)
				}
			}
		}
	}
	s.prune()
}

// prune keeps the newest KeepRuns finished runs on disk.
func (s *Shop) prune() {
	if s.cfg.KeepRuns <= 0 {
		return
	}
	s.mu.Lock()
	var done []string
	for id, r := range s.runs {
		if !r.Active() {
			done = append(done, id)
		}
	}
	sort.Strings(done)
	var drop []string
	if len(done) > s.cfg.KeepRuns {
		drop = done[:len(done)-s.cfg.KeepRuns]
		for _, id := range drop {
			delete(s.runs, id)
		}
	}
	s.mu.Unlock()
	for _, id := range drop {
		_ = os.RemoveAll(s.dir(id))
	}
}

// fetchRepo opens the archive of a run's repo, or nil if it has none.
func (s *Shop) fetchRepo(ctx context.Context, sp Spec) (io.ReadCloser, error) {
	if sp.Repo == "" {
		return nil, nil
	}
	if s.fj == nil || s.cfg.ForgeURL == "" {
		return nil, errors.New("repo is set but Forgejo isn't (FORGE_URL, FORGE_TOKEN)")
	}
	rc, err := s.fj.Archive(ctx, sp.Repo, sp.Ref)
	if forge.NotFound(err) {
		return nil, fmt.Errorf("no repo %s at %s on the forge (or Workshop's FORGE_TOKEN can't read it)", sp.Repo, sp.Ref)
	}
	return rc, err
}

func (s *Shop) inTar(ctx context.Context, r *Run) ([]byte, error) {
	if r.Backend == "local" {
		// On a node the hub sends in.tar ahead of the run.
		if b, err := os.ReadFile(filepath.Join(s.dir(r.ID), "in.tar")); err == nil {
			return b, nil
		}
	}
	rc, err := s.fetchRepo(ctx, r.Spec)
	if err != nil {
		return nil, err
	}
	var repo io.Reader
	if rc != nil {
		defer rc.Close()
		repo = rc
	}
	return buildIn(r.ID, r.Spec, repo, s.cfg.MaxInMB<<20)
}

// caps are what a run's root may still do once everything else is
// dropped: enough for package managers, nothing for the host.
var caps = guard.Caps // the guard refuses any other

func (s *Shop) runLocal(id string) {
	r, ok := s.get(id)
	if !ok {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.stop[id] = cancel
	s.mu.Unlock()
	defer func() {
		cancel()
		s.mu.Lock()
		delete(s.stop, id)
		s.mu.Unlock()
	}()
	fail := func(msg string) { s.end(id, Errored, msg, nil) }

	var start string
	if r.Spec.Build != "" {
		s.set(id, func(x *Run) { x.Started = unix(s.now()); x.Note = "building " + r.Spec.Repo })
		var err error
		if r, start, err = s.buildStation(ctx, r); err != nil {
			fail("couldn't build the image: " + err.Error())
			return
		}
	} else {
		s.set(id, func(x *Run) { x.Started = unix(s.now()); x.Note = "pulling " + r.Spec.Image })
		pctx, pcancel := context.WithTimeout(ctx, 30*time.Minute)
		err := s.dk.Pull(pctx, r.Spec.Image)
		pcancel()
		if err != nil {
			fail("couldn't get the image: " + err.Error())
			return
		}
	}
	in, err := s.stationIn(ctx, r, start)
	if err != nil {
		fail(err.Error())
		return
	}
	spec := docker.Spec{
		Name:     "workshop-" + id,
		Image:    r.Spec.Image,
		Labels:   map[string]string{"workshop.run": id, "workshop.caller": r.Caller},
		CPUs:     r.Spec.CPUs,
		MemoryMB: r.Spec.MemoryMB,
		ShmMB:    r.Spec.ShmMB,
		PidsMax:  4096,
		Cmd:      []string{"/bin/sh", "/work/.workshop/run.sh"},
		WorkDir:  "/work",
		CapAdd:   caps,
		// Tests give way to everything else on the machine.
		CPUShares:   256,
		OOMScoreAdj: 500,
	}
	if !r.Spec.HasNetwork() {
		spec.Network = "none"
	}
	if r.Spec.GPU != "" {
		g := s.cfg.GPUs[r.Spec.GPU]
		spec.Devices = g.Devices
		spec.Seccomp = g.Seccomp
		spec.GroupAdd = append(append([]string{}, g.GIDs...), deviceGIDs(g.Devices)...)
		if g.NVIDIA {
			spec.GPU = "nvidia"
		}
	}
	if r.Spec.Models && s.cfg.Models != "" {
		spec.ROBinds = []string{s.cfg.Models + ":/models"}
	}
	digest := s.dk.ImageDigest(ctx, r.Spec.Image)
	cid, err := s.dk.Create(ctx, spec)
	if err != nil {
		fail("couldn't make the container: " + err.Error())
		return
	}
	s.set(id, func(x *Run) { x.Container = cid; x.Note = ""; x.ImageDigest = digest; x.Runner = "workshop" })
	keepContainer := false
	defer func() {
		if !keepContainer {
			rctx, rc := context.WithTimeout(context.Background(), 30*time.Second)
			_ = s.dk.Remove(rctx, cid)
			rc()
		}
	}()
	if err := s.dk.PutArchive(ctx, cid, "/", bytes.NewReader(in)); err != nil {
		fail("couldn't copy the files in: " + err.Error())
		return
	}
	if len(r.Spec.Ports) > 0 {
		// The port proxy's end inside: Workshop reaches the ports through
		// exec, so they work with the network off too.
		if err := s.putRelay(ctx, cid); err != nil {
			fail("couldn't set up the workspace's ports: " + err.Error())
			return
		}
	}
	if err := s.dk.Start(ctx, cid); err != nil {
		fail("couldn't start: " + err.Error())
		return
	}
	readyCh := make(chan struct{})
	lw := &logWriter{s: s, id: id}
	if r.Spec.Keep {
		lw.ready = func() { close(readyCh) }
	}
	logsDone := make(chan struct{})
	go func() {
		_ = s.dk.Logs(context.Background(), cid, true, lw)
		close(logsDone)
	}()
	// A workspace outlives this function, so its readings go on until it ends.
	sctx := ctx
	if r.Spec.Keep {
		sctx = context.Background()
	}
	go s.sample(sctx, id, cid)
	now := s.now()
	s.set(id, func(x *Run) {
		x.State = Running
		if r.Spec.Keep {
			x.Note = "setting up"
		}
	})

	limit := time.Duration(r.Spec.Minutes) * time.Minute
	type waited struct {
		code int
		err  error
	}
	exited := make(chan waited, 1)
	go func() {
		code, err := s.dk.Wait(context.Background(), cid)
		exited <- waited{code, err}
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	if r.Spec.Keep {
		// A workspace: setup must finish within the time limit, then it lives on.
		select {
		case <-readyCh:
			keepContainer = true
			s.set(id, func(x *Run) {
				x.State, x.Note = Ready, ""
				x.LastUsed = unix(s.now())
				x.Expires = unix(now.Add(time.Duration(r.Spec.Hours * float64(time.Hour))))
			})
			return
		case w := <-exited:
			<-logsDone
			code := w.code
			s.end(id, Failed, "setup failed, so the workspace was closed", &code)
			return
		case <-timer.C:
			s.end(id, TimedOut, fmt.Sprintf("setup took over %d minutes", r.Spec.Minutes), nil)
			return
		case <-ctx.Done():
			return
		}
	}
	select {
	case w := <-exited:
		select {
		case <-logsDone:
		case <-time.After(5 * time.Second):
		}
		s.collectOut(id, cid)
		if w.err != nil {
			fail("lost the container: " + w.err.Error())
			return
		}
		code := w.code
		if code == 0 {
			s.end(id, Passed, "", &code)
		} else {
			s.end(id, Failed, "", &code)
		}
	case <-timer.C:
		sctx, sc := context.WithTimeout(context.Background(), 20*time.Second)
		_ = s.dk.Stop(sctx, cid, 5*time.Second)
		sc()
		s.collectOut(id, cid)
		s.end(id, TimedOut, fmt.Sprintf("it ran past its %d minutes and was stopped", r.Spec.Minutes), nil)
	case <-ctx.Done():
		// Cancelled: Cancel already set the state.
		s.collectOut(id, cid)
	}
}

// deviceGIDs are the groups that own the GPU device files here (the render
// group's number differs per host), so the run can open them.
func deviceGIDs(devs []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if gid, ok := fileGID(p); ok && gid != "0" && !seen[gid] {
			seen[gid] = true
			out = append(out, gid)
		}
	}
	for _, d := range devs {
		add(d)
		if es, err := os.ReadDir(d); err == nil {
			for _, e := range es {
				add(filepath.Join(d, e.Name()))
			}
		}
	}
	sort.Strings(out)
	return out
}

// sample keeps the peak memory and CPU of a local run.
func (s *Shop) sample(ctx context.Context, id, cid string) {
	var prev docker.Usage
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		r, ok := s.get(id)
		if !ok || !r.Active() || r.State == Paused {
			if !ok || !r.Active() {
				return
			}
			continue
		}
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		u, err := s.dk.Stats(sctx, cid)
		cancel()
		if err != nil {
			continue
		}
		cores := 0.0
		if prev.SystemCPU > 0 {
			cores = docker.CoresUsed(prev, u)
		}
		prev = u
		mem := float64(u.MemBytes) / (1 << 20)
		s.set(id, func(x *Run) {
			x.CoresNow, x.MemoryMBNow = float64(int(cores*100))/100, float64(int(mem*10))/10
			if mem > x.PeakMemoryMB {
				x.PeakMemoryMB = float64(int(mem*10)) / 10
			}
			if cores > x.PeakCores {
				x.PeakCores = float64(int(cores*100)) / 100
			}
		})
	}
}

// collectOut saves /work/out of a container as out.tar.gz.
func (s *Shop) collectOut(id, cid string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rc, err := s.dk.GetArchive(ctx, cid, "/work/out")
	if err != nil {
		return
	}
	defer rc.Close()
	n, err := s.saveOut(id, rc, true)
	if err != nil {
		s.appendLog(id, "== workshop: couldn't keep /work/out: "+err.Error()+"\n")
	}
	_ = n
}

// saveOut stores a tar (gzip it when raw) as out.tar.gz, dropping empty ones.
func (s *Shop) saveOut(id string, r io.Reader, raw bool) (int64, error) {
	max := s.cfg.MaxOutMB << 20
	tmp := s.OutPath(id) + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return 0, err
	}
	var w io.Writer = f
	var zw *gzip.Writer
	if raw {
		zw = gzip.NewWriter(f)
		w = zw
	}
	// Count files so an empty out folder leaves nothing behind.
	files := 0
	var src io.Reader = io.LimitReader(r, max+1)
	var counted bytes.Buffer
	if raw {
		tr := tar.NewReader(io.TeeReader(src, w))
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			if h.Typeflag == tar.TypeReg {
				files++
			}
		}
		_, _ = io.Copy(io.Discard, src)
	} else {
		_, err = io.Copy(io.MultiWriter(w, &counted), src)
		files = 1
		if counted.Len() == 0 {
			files = 0
		}
	}
	if zw != nil {
		_ = zw.Close()
	}
	st, _ := f.Stat()
	f.Close()
	if err != nil || files == 0 {
		os.Remove(tmp)
		return 0, err
	}
	if st != nil && st.Size() > max {
		os.Remove(tmp)
		return 0, fmt.Errorf("/work/out is over %d MB (WORKSHOP_MAX_OUT_MB)", s.cfg.MaxOutMB)
	}
	if err := os.Rename(tmp, s.OutPath(id)); err != nil {
		return 0, err
	}
	size := st.Size()
	s.set(id, func(x *Run) { x.OutBytes = size })
	return size, nil
}

func (s *Shop) collectAndRemove(id, cid string) {
	if s.dk == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	_ = s.dk.Unpause(ctx, cid)
	cancel()
	s.collectOut(id, cid)
	ctx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	_ = s.dk.Remove(ctx, cid)
	cancel()
}

// ExecResult is one workspace command.
type ExecResult struct {
	ExitCode  int    `json:"exit_code"`
	Output    string `json:"output"`
	Truncated bool   `json:"truncated,omitempty"`
	TimedOut  bool   `json:"timed_out,omitempty"`
}

type capped struct {
	buf   bytes.Buffer
	max   int
	trunc bool
}

func (c *capped) Write(p []byte) (int, error) {
	n := len(p)
	if room := c.max - c.buf.Len(); room < len(p) {
		c.trunc = true
		// keep the end: drop from the front
		c.buf.Write(p)
		b := c.buf.Bytes()
		keep := append([]byte(nil), b[len(b)-c.max:]...)
		c.buf.Reset()
		c.buf.Write(keep)
		return n, nil
	}
	c.buf.Write(p)
	return n, nil
}

// Exec runs a command in a workspace (waking it if paused).
func (s *Shop) Exec(ctx context.Context, id, command string, timeout time.Duration) (ExecResult, error) {
	r, ok := s.get(id)
	if !ok {
		return ExecResult{}, errors.New("no such run")
	}
	if r.Kind != "workspace" {
		return ExecResult{}, errors.New("that run is a job, not a workspace: start one with keep: true")
	}
	if r.State != Ready && r.State != Paused {
		return ExecResult{}, fmt.Errorf("the workspace is %s, not ready", r.State)
	}
	if strings.TrimSpace(command) == "" {
		return ExecResult{}, errors.New("command is empty")
	}
	if r.Backend == "node" {
		return s.nodeExec(ctx, r, command, timeout)
	}
	if r.State == Paused {
		if err := s.dk.Unpause(ctx, r.Container); err != nil {
			return ExecResult{}, fmt.Errorf("couldn't wake the workspace: %w", err)
		}
	}
	s.set(id, func(x *Run) { x.State, x.LastUsed = Ready, unix(s.now()) })
	s.appendLog(id, "$ "+command+"\n")
	out := &capped{max: 256 << 10}
	lw := &logWriter{s: s, id: id}
	ectx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	dir := "/work"
	if r.Spec.Repo != "" {
		dir = "/work/repo"
	}
	if r.Spec.Dir != "" {
		dir += "/" + r.Spec.Dir
	}
	script := ". /work/.workshop/env.sh; cd " + shellQuote(dir) + " 2>/dev/null || cd /work; " + command
	code, err := s.dk.Exec(ectx, r.Container, []string{"/bin/sh", "-c", script}, nil, "", io.MultiWriter(out, lw))
	s.set(id, func(x *Run) { x.LastUsed = unix(s.now()) })
	res := ExecResult{ExitCode: code, Output: out.buf.String(), Truncated: out.trunc}
	if errors.Is(err, context.DeadlineExceeded) {
		res.TimedOut, res.ExitCode = true, -1
		s.appendLog(id, fmt.Sprintf("== workshop: the command ran past %s; Workshop stopped waiting (it may still run)\n", timeout))
		return res, nil
	}
	if err != nil {
		return res, err
	}
	s.appendLog(id, fmt.Sprintf("== workshop: exit %d\n", code))
	return res, nil
}

// PortOpen checks a request for one of a workspace's ports. It wakes a
// paused workspace, and use through the proxy keeps it from being paused
// (marked at most every 15 s).
func (s *Shop) PortOpen(ctx context.Context, id string, port int) error {
	r, ok := s.get(id)
	if !ok || r.Kind != "workspace" {
		return errors.New("no such workspace")
	}
	if r.State != Ready && r.State != Paused {
		return fmt.Errorf("the workspace is %s, not ready", r.State)
	}
	if r.Backend == "node" {
		return errors.New("ports work only on this Workshop's own workspaces, not on nodes yet")
	}
	listed := false
	for _, p := range r.Spec.Ports {
		listed = listed || p == port
	}
	if !listed {
		return fmt.Errorf("the workspace doesn't serve port %d (it asked for %v)", port, r.Spec.Ports)
	}
	now := unix(s.now())
	if r.State == Paused {
		if err := s.dk.Unpause(ctx, r.Container); err != nil {
			return fmt.Errorf("couldn't wake the workspace: %w", err)
		}
		s.set(id, func(x *Run) { x.State, x.LastUsed = Ready, now })
	} else if now-r.LastUsed >= 15 {
		s.set(id, func(x *Run) { x.LastUsed = now })
	}
	return nil
}

// PutFile writes a file in a workspace under /work.
func (s *Shop) PutFile(ctx context.Context, id, p string, data []byte) error {
	r, ok := s.get(id)
	if !ok || r.Kind != "workspace" || (r.State != Ready && r.State != Paused) {
		return errors.New("no ready workspace with that id")
	}
	rel, err := cleanRel(p)
	if err != nil {
		return err
	}
	if len(data) > 64<<20 {
		return errors.New("over 64 MB: put big files in a repo")
	}
	if r.Backend == "node" {
		return s.nodePut(ctx, r, rel, data)
	}
	if r.State == Paused {
		_ = s.dk.Unpause(ctx, r.Container)
	}
	var buf bytes.Buffer
	t := newTar(&buf, 64<<20)
	if err := t.file("work/"+rel, 0o644, data); err != nil {
		return err
	}
	_ = t.tw.Close()
	s.set(id, func(x *Run) { x.State, x.LastUsed = Ready, unix(s.now()) })
	return s.dk.PutArchive(ctx, r.Container, "/", &buf)
}

// GetFile reads one file from a workspace under /work.
func (s *Shop) GetFile(ctx context.Context, id, p string, max int64) ([]byte, error) {
	r, ok := s.get(id)
	if !ok || r.Kind != "workspace" || (r.State != Ready && r.State != Paused) {
		return nil, errors.New("no ready workspace with that id")
	}
	rel, err := cleanRel(p)
	if err != nil {
		return nil, err
	}
	if r.Backend == "node" {
		return s.nodeGet(ctx, r, rel, max)
	}
	if r.State == Paused {
		_ = s.dk.Unpause(ctx, r.Container)
		s.set(id, func(x *Run) { x.State = Ready })
	}
	s.set(id, func(x *Run) { x.LastUsed = unix(s.now()) })
	rc, err := s.dk.GetArchive(ctx, r.Container, "/work/"+rel)
	if err != nil {
		if docker.NotFound(err) {
			return nil, fmt.Errorf("no file %s in the workspace", rel)
		}
		return nil, err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	h, err := tr.Next()
	if err != nil {
		return nil, err
	}
	if h.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("%s is not a file", rel)
	}
	if h.Size > max {
		return nil, fmt.Errorf("%s is %d bytes, over %d", rel, h.Size, max)
	}
	return io.ReadAll(io.LimitReader(tr, max))
}

// ReadLog returns up to max bytes of a run's log from offset.
func (s *Shop) ReadLog(id string, offset, max int64) ([]byte, int64, error) {
	f, err := os.Open(s.LogPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()
	st, _ := f.Stat()
	size := st.Size()
	if offset < 0 {
		offset = size + offset
		if offset < 0 {
			offset = 0
		}
	}
	if offset > size {
		offset = size
	}
	b := make([]byte, min64(max, size-offset))
	n, _ := f.ReadAt(b, offset)
	return b[:n], size, nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// Tail is the last n lines of a run's log.
func (s *Shop) Tail(id string, lines int) string {
	b, _, _ := s.ReadLog(id, -64<<10, 64<<10)
	parts := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(parts) > lines {
		parts = parts[len(parts)-lines:]
	}
	return strings.Join(parts, "\n")
}

func init() { log.SetFlags(log.LstdFlags) }

// maxHoldAhead is how far ahead start_at may be.
const maxHoldAhead = 31 * 24 * time.Hour

func heldNote(r *Run) string {
	switch {
	case r.Hold && r.StartAt > 0:
		return "held: waits for a release (it was set for " + time.Unix(r.StartAt, 0).UTC().Format("2006-01-02 15:04 UTC") + ")"
	case r.Hold:
		return "held: waits for a release"
	default:
		return "held: starts at " + time.Unix(r.StartAt, 0).UTC().Format("2006-01-02 15:04 UTC")
	}
}

// Release sends a held run now.
func (s *Shop) Release(id, who string) (Run, error) {
	s.mu.Lock()
	r, ok := s.runs[id]
	if !ok {
		s.mu.Unlock()
		return Run{}, errors.New("no such run")
	}
	if r.State != Held {
		v := r.view()
		s.mu.Unlock()
		return v, fmt.Errorf("run %s is %s, not held", id, v.State)
	}
	s.releaseLocked(r)
	v := r.view()
	s.mu.Unlock()
	s.send(v, "released by "+who)
	return v, nil
}

// releaseLocked moves a held run to the queue; call with s.mu held, then send.
func (s *Shop) releaseLocked(r *Run) {
	r.State, r.Hold, r.Note = Queued, false, ""
	s.save(r)
}

// send starts a run that just joined the queue (call without s.mu).
func (s *Shop) send(r Run, why string) {
	s.appendLog(r.ID, "== workshop: "+why+"\n")
	switch r.Backend {
	case "forge":
		s.goBG(func() { s.runForge(r.ID) })
	case "node":
		s.poke(r.Node)
	default:
		s.kick()
	}
}

// Hold takes a queued run out of line until it is released. Only runs that
// haven't started yet (local runs waiting for room) can be held.
func (s *Shop) Hold(id, who string) (Run, error) {
	s.mu.Lock()
	r, ok := s.runs[id]
	if !ok {
		s.mu.Unlock()
		return Run{}, errors.New("no such run")
	}
	if r.State != Held && (r.State != Queued || r.Backend != "local") {
		v := r.view()
		s.mu.Unlock()
		return v, fmt.Errorf("run %s is %s on %s: only a local run still waiting in the queue can be held", id, v.State, v.Backend)
	}
	r.State, r.Hold = Held, true
	r.Note = heldNote(r)
	s.save(r)
	v := r.view()
	s.mu.Unlock()
	s.appendLog(id, "== workshop: held by "+who+"\n")
	return v, nil
}

// releaseDue sends held runs whose start time has come.
func (s *Shop) releaseDue() {
	now := unix(s.now())
	var due []Run
	s.mu.Lock()
	for _, r := range s.runs {
		if r.State == Held && !r.Hold && r.StartAt > 0 && r.StartAt <= now {
			s.releaseLocked(r)
			due = append(due, r.view())
		}
	}
	s.mu.Unlock()
	for _, r := range due {
		s.send(r, "its start time came")
	}
}

// GuardPolicy is what the Docker guard lets a run have, from the same
// settings: devices, groups and seccomp only for local GPUs, and the
// per-run CPU and memory cap.
func GuardPolicy(c Config) guard.Policy {
	p := guard.Policy{Devices: map[string]bool{}, MaxCPUs: c.MaxCPUs, MaxMemoryMB: c.MaxMemoryMB}
	for k := range c.LocalGPUs {
		g := c.GPUs[k]
		for _, d := range g.Devices {
			p.Devices[d] = true
		}
		p.GIDs = p.GIDs || len(g.GIDs) > 0 || len(g.Devices) > 0
		p.Seccomp = p.Seccomp || g.Seccomp
		p.NVIDIA = p.NVIDIA || g.NVIDIA
	}
	if c.Models != "" {
		p.Binds = map[string]bool{c.Models + ":/models:ro": true}
	}
	return p
}
