package shop

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Nodes are other PCs that run Workshop in node mode (workshop-node). A node
// dials out to this Workshop (the hub) and long-polls /node/sync; nothing
// listens on the node. The hub keeps the runs, limits, history and
// schedules; a node only runs what it is handed on its own Docker, and
// sends back state, the log and /work/out.

// nodeOffline is how long a node may be quiet before placement skips it.
const nodeOffline = 45 * time.Second

// NodeInfo is what a node says about itself on every sync.
type NodeInfo struct {
	Name     string   `json:"name"`
	CPUs     float64  `json:"cpus"`      // WORKSHOP_TOTAL_CPUS on the node
	MemoryMB int64    `json:"memory_mb"` // WORKSHOP_TOTAL_MEMORY_MB on the node
	GPUs     []string `json:"gpus"`      // GPU kinds its own Docker has
	Busy     string   `json:"busy,omitempty"`
	Budget   Budget   `json:"budget"`
	Version  string   `json:"version,omitempty"`
}

// nodeTask is work the hub hands a node.
type nodeTask struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"` // start, cancel, exec, put, get
	Run     string `json:"run"`
	Spec    *Spec  `json:"spec,omitempty"`
	Command string `json:"command,omitempty"`
	Timeout int    `json:"timeout,omitempty"` // seconds
	Path    string `json:"path,omitempty"`
	DataB64 string `json:"data_b64,omitempty"`
	Max     int64  `json:"max,omitempty"`
}

// nodeResult answers an exec, put or get task.
type nodeResult struct {
	Task    string      `json:"task"`
	Error   string      `json:"error,omitempty"`
	Exec    *ExecResult `json:"exec,omitempty"`
	DataB64 string      `json:"data_b64,omitempty"`
}

// nodeReport is one run as the node sees it.
type nodeReport struct {
	ID           string  `json:"id"`
	State        string  `json:"state"`
	Note         string  `json:"note,omitempty"`
	Error        string  `json:"error,omitempty"`
	ExitCode     *int    `json:"exit_code,omitempty"`
	Started      int64   `json:"started,omitempty"`
	Finished     int64   `json:"finished,omitempty"`
	Expires      int64   `json:"expires,omitempty"`
	LastUsed     int64   `json:"last_used,omitempty"`
	PeakMemoryMB float64 `json:"peak_memory_mb,omitempty"`
	PeakCores    float64 `json:"peak_cores,omitempty"`
	ImageDigest  string  `json:"image_digest,omitempty"`
	LogSize      int64   `json:"log_size"`
	OutBytes     int64   `json:"out_bytes,omitempty"` // sent to the hub already when set
}

type nodeSyncIn struct {
	Info NodeInfo     `json:"info"`
	Runs []nodeReport `json:"runs"`
}

type nodeSyncOut struct {
	Tasks   []nodeTask       `json:"tasks"`
	LogFrom map[string]int64 `json:"log_from"` // send the log from here on
	Acked   []string         `json:"acked"`    // finished runs the hub has; forget them
}

type nodeState struct {
	info  NodeInfo
	seen  time.Time
	tasks []nodeTask
	wake  chan struct{}
	wait  map[string]chan nodeResult
}

type nodeHub struct {
	mu sync.Mutex
	m  map[string]*nodeState
}

func (h *nodeHub) get(name string) *nodeState {
	n := h.m[name]
	if n == nil {
		n = &nodeState{wake: make(chan struct{}, 1), wait: map[string]chan nodeResult{}}
		h.m[name] = n
	}
	return n
}

// NodeView is a node in listings.
type NodeView struct {
	Name     string   `json:"name"`
	Online   bool     `json:"online"`
	Seen     int64    `json:"seen,omitempty"`
	CPUs     float64  `json:"cpus"`
	MemoryMB int64    `json:"memory_mb"`
	UsedCPUs float64  `json:"used_cpus"`
	UsedMB   int64    `json:"used_memory_mb"`
	GPUs     []string `json:"gpus"`
	Busy     string   `json:"busy,omitempty"`
	Runs     int      `json:"runs"`
}

// Nodes lists the nodes this hub knows (from WORKSHOP_NODE_<NAME>).
func (s *Shop) Nodes() []NodeView {
	s.mu.Lock()
	used := map[string][2]float64{}
	count := map[string]int{}
	for _, r := range s.runs {
		if r.Backend == "node" && r.Active() && r.State != Held {
			u := used[r.Node]
			used[r.Node] = [2]float64{u[0] + r.Spec.CPUs, u[1] + float64(r.Spec.MemoryMB)}
			count[r.Node]++
		}
	}
	s.mu.Unlock()
	s.nodes.mu.Lock()
	defer s.nodes.mu.Unlock()
	out := []NodeView{}
	for _, k := range s.cfg.Nodes {
		n := s.nodes.get(k.Name)
		v := NodeView{Name: k.Name, Online: !n.seen.IsZero() && s.now().Sub(n.seen) < nodeOffline, CPUs: n.info.CPUs, MemoryMB: n.info.MemoryMB,
			UsedCPUs: used[k.Name][0], UsedMB: int64(used[k.Name][1]), GPUs: append([]string{}, n.info.GPUs...), Busy: n.info.Busy, Runs: count[k.Name]}
		if !n.seen.IsZero() {
			v.Seen = unix(n.seen)
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// gpuKinds is every GPU kind this hub can place: its own, its Forgejo
// runners' and its online nodes'.
func (s *Shop) gpuKinds() map[string]bool {
	m := s.cfg.gpuKinds()
	for _, n := range s.Nodes() {
		if n.Online {
			for _, g := range n.GPUs {
				m[g] = true
			}
		}
	}
	return m
}

// pickPlace chooses where a run goes among here (local) and the nodes.
// want is "", "auto", "here" or a node's name. It returns "local" or
// "node:<name>".
func (s *Shop) pickPlace(sp Spec, c Caller, localOK bool) (string, error) {
	may := func(place string) bool { return c.Owner || has(c.Limits.Nodes, place) || has(c.Limits.Nodes, "*") }
	nodes := s.Nodes()
	fits := func(n NodeView) bool {
		if sp.GPU != "" && !has(n.GPUs, sp.GPU) {
			return false
		}
		return n.CPUs >= sp.CPUs && n.MemoryMB >= sp.MemoryMB
	}
	switch want := sp.Node; want {
	case "", "auto":
	case "here":
		if !localOK {
			return "", errors.New("node here: this Workshop's own Docker can't run it")
		}
		if !may("here") {
			return "", fmt.Errorf("%s may not run here, only on nodes", c.Name)
		}
		return "local", nil
	default:
		for _, n := range nodes {
			if n.Name != want {
				continue
			}
			if !may(want) {
				return "", fmt.Errorf("%s may not use node %s", c.Name, want)
			}
			if !n.Online {
				return "", fmt.Errorf("node %s isn't connected (last seen %s)", want, map[bool]string{true: "never", false: time.Unix(n.Seen, 0).Format(time.RFC3339)}[n.Seen == 0])
			}
			if !fits(n) {
				return "", fmt.Errorf("node %s can't run it (%g CPUs, %d MB, GPUs %v)", want, n.CPUs, n.MemoryMB, n.GPUs)
			}
			return "node:" + want, nil
		}
		return "", fmt.Errorf("no node named %q (WORKSHOP_NODE_<NAME> on the hub)", want)
	}
	// Auto: the place with the most CPUs free that fits; here wins a tie.
	best, bestFree := "", -1e9
	if localOK && may("here") {
		b := s.Budget()
		best, bestFree = "local", b.TotalCPUs-b.CPUs
		if b.Queued > 0 {
			bestFree -= sp.CPUs // a line already waits here
		}
	}
	for _, n := range nodes {
		if !n.Online || !fits(n) || !may(n.Name) || len(sp.Ports) > 0 {
			continue
		}
		free := n.CPUs - n.UsedCPUs
		if n.Busy != "" {
			free -= n.CPUs // busy machines last
		}
		if free > bestFree+1e-9 {
			best, bestFree = "node:"+n.Name, free
		}
	}
	if best == "" {
		return "", nil
	}
	return best, nil
}

// nodeCaller finds the node a key belongs to.
func (s *Shop) nodeCaller(r *http.Request) (string, bool) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if key == "" {
		return "", false
	}
	h := sha256.Sum256([]byte(key))
	for _, n := range s.cfg.Nodes {
		if subtle.ConstantTimeCompare(h[:], n.Hash[:]) == 1 {
			return n.Name, true
		}
	}
	return "", false
}

// enqueue hands a node a task and wakes its long poll.
func (s *Shop) enqueue(name string, t nodeTask) {
	s.nodes.mu.Lock()
	n := s.nodes.get(name)
	n.tasks = append(n.tasks, t)
	s.nodes.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// callNode hands a node a task and waits for its answer.
func (s *Shop) callNode(ctx context.Context, name string, t nodeTask, wait time.Duration) (nodeResult, error) {
	t.ID = newKey()[:16]
	ch := make(chan nodeResult, 1)
	s.nodes.mu.Lock()
	n := s.nodes.get(name)
	online := !n.seen.IsZero() && s.now().Sub(n.seen) < nodeOffline
	if online {
		n.wait[t.ID] = ch
	}
	s.nodes.mu.Unlock()
	if !online {
		return nodeResult{}, fmt.Errorf("node %s isn't connected", name)
	}
	defer func() {
		s.nodes.mu.Lock()
		delete(n.wait, t.ID)
		s.nodes.mu.Unlock()
	}()
	s.enqueue(name, t)
	select {
	case res := <-ch:
		if res.Error != "" {
			return res, errors.New(res.Error)
		}
		return res, nil
	case <-time.After(wait):
		return nodeResult{}, fmt.Errorf("node %s didn't answer in %s", name, wait)
	case <-ctx.Done():
		return nodeResult{}, ctx.Err()
	}
}

// nodeSpec is what a node gets to run: the checked spec without what is
// already in in.tar (files, env, repo contents) and without hub-only fields.
func nodeSpec(sp Spec) *Spec {
	sp.Files, sp.FilesB64, sp.Env = nil, nil, nil
	sp.Test, sp.Node, sp.Backend, sp.Hold, sp.StartAt = "", "", "local", false, 0
	sp.GPUOrder, sp.CPUOrder, sp.CPUNode, sp.Models = nil, nil, "", false
	return &sp
}

// nodeSync handles one long poll from a node: take its news, answer with
// work.
func (s *Shop) nodeSync(rw http.ResponseWriter, r *http.Request, name string) {
	var in nodeSyncIn
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4<<20)).Decode(&in); err != nil {
		fail(rw, 400, "send JSON: "+err.Error())
		return
	}
	in.Info.Name = name
	now := s.now()
	s.nodes.mu.Lock()
	n := s.nodes.get(name)
	first := n.seen.IsZero() || now.Sub(n.seen) >= nodeOffline
	n.info, n.seen = in.Info, now
	s.nodes.mu.Unlock()
	if first {
		s.kick()
	}

	reported := map[string]nodeReport{}
	for _, rep := range in.Runs {
		reported[rep.ID] = rep
	}
	out := nodeSyncOut{LogFrom: map[string]int64{}}
	type ending struct {
		id, state, msg string
		exit           *int
	}
	var ends []ending
	var cancels []string
	s.mu.Lock()
	for id, rep := range reported {
		hr := s.runs[id]
		if hr == nil || hr.Backend != "node" || hr.Node != name {
			if !isEnded(rep.State) {
				cancels = append(cancels, id) // not ours (any more): stop it
			}
			out.Acked = append(out.Acked, id)
			continue
		}
		if !hr.Active() {
			if !isEnded(rep.State) {
				cancels = append(cancels, id) // cancelled here while it ran there
			}
			out.Acked = append(out.Acked, id)
			continue
		}
		// Mirror what the node says.
		if !isEnded(rep.State) {
			hr.State = rep.State
		}
		hr.Note, hr.Started, hr.Expires, hr.LastUsed = rep.Note, rep.Started, rep.Expires, rep.LastUsed
		hr.PeakMemoryMB, hr.PeakCores, hr.ImageDigest = rep.PeakMemoryMB, rep.PeakCores, rep.ImageDigest
		if rep.OutBytes > 0 {
			hr.OutBytes = rep.OutBytes
		}
		if hr.NodeLog < rep.LogSize {
			out.LogFrom[id] = hr.NodeLog
		}
		if isEnded(rep.State) && hr.NodeLog >= rep.LogSize {
			msg := rep.Error
			if msg == "" {
				msg = rep.Note
			}
			ends = append(ends, ending{id, rep.State, msg, rep.ExitCode})
			out.Acked = append(out.Acked, id)
		}
		s.save(hr)
	}
	// Runs placed here that the node doesn't have yet: hand them over (again,
	// if a start went missing). Runs it lost: end them.
	var starts []nodeTask
	for _, hr := range s.runs {
		if hr.Backend != "node" || hr.Node != name || !hr.Active() || hr.State == Held {
			continue
		}
		if _, ok := reported[hr.ID]; ok {
			continue
		}
		if hr.State == Queued {
			if hr.NodeSent == 0 || unix(now)-hr.NodeSent > 60 {
				hr.NodeSent = unix(now)
				hr.Note = "sent to node " + name
				s.save(hr)
				starts = append(starts, nodeTask{ID: newKey()[:16], Kind: "start", Run: hr.ID, Spec: nodeSpec(hr.Spec)})
			}
			continue
		}
		ends = append(ends, ending{hr.ID, Errored, "node " + name + " no longer has it (it restarted or lost its data)", nil})
	}
	s.mu.Unlock()
	for _, e := range ends {
		s.end(e.id, e.state, e.msg, e.exit)
	}
	for _, id := range cancels {
		s.enqueue(name, nodeTask{ID: newKey()[:16], Kind: "cancel", Run: id})
	}

	// Long poll: answer at once with work, else wait a little for some.
	wait := 20 * time.Second
	if v, err := strconv.Atoi(r.URL.Query().Get("wait")); err == nil && v >= 0 && v <= 25 {
		wait = time.Duration(v) * time.Second
	}
	if len(starts) > 0 || len(out.LogFrom) > 0 || len(out.Acked) > 0 {
		wait = 0
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		s.nodes.mu.Lock()
		out.Tasks = append(starts, n.tasks...)
		n.tasks = nil
		s.nodes.mu.Unlock()
		if len(out.Tasks) > 0 || wait == 0 {
			break
		}
		select {
		case <-n.wake:
			// New work, maybe a run to start: answer now so the node syncs
			// again at once and gets it.
		case <-t.C:
		case <-r.Context().Done():
		}
		s.nodes.mu.Lock()
		out.Tasks = append(out.Tasks, n.tasks...)
		n.tasks = nil
		s.nodes.mu.Unlock()
		break
	}
	if out.Tasks == nil {
		out.Tasks = []nodeTask{}
	}
	writeJSON(rw, out)
}

func isEnded(state string) bool {
	switch state {
	case Passed, Failed, Errored, Cancelled, TimedOut, Ended:
		return true
	}
	return false
}

// nodeRun finds a run a node may touch.
func (s *Shop) nodeRun(name, id string) (Run, bool) {
	r, ok := s.Get(id)
	return r, ok && r.Backend == "node" && r.Node == name
}

// NodeHandler serves the routes nodes call; every one needs a node key.
func (w *Web) nodeRoutes(mux *http.ServeMux) {
	s := w.S
	auth := func(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
		return func(rw http.ResponseWriter, r *http.Request) {
			name, ok := s.nodeCaller(r)
			if !ok {
				fail(rw, 401, "send Authorization: Bearer <this node's WORKSHOP_NODE_KEY>")
				return
			}
			h(rw, r, name)
		}
	}
	mux.HandleFunc("POST /node/sync", auth(s.nodeSync))
	mux.HandleFunc("GET /node/runs/{id}/in.tar", auth(func(rw http.ResponseWriter, r *http.Request, name string) {
		run, ok := s.nodeRun(name, r.PathValue("id"))
		if !ok || !run.Active() {
			fail(rw, 404, "no such run for this node")
			return
		}
		full, _ := s.get(run.ID)
		b, err := s.inTar(r.Context(), full)
		if err != nil {
			fail(rw, 502, err.Error())
			return
		}
		rw.Header().Set("Content-Type", "application/x-tar")
		_, _ = rw.Write(b)
	}))
	mux.HandleFunc("POST /node/runs/{id}/log", auth(func(rw http.ResponseWriter, r *http.Request, name string) {
		run, ok := s.nodeRun(name, r.PathValue("id"))
		if !ok {
			fail(rw, 404, "no such run for this node")
			return
		}
		from, _ := strconv.ParseInt(r.URL.Query().Get("from"), 10, 64)
		b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		s.mu.Lock()
		hr := s.runs[run.ID]
		okFrom := hr != nil && hr.NodeLog == from
		if okFrom {
			hr.NodeLog += int64(len(b))
			s.save(hr)
		}
		next := int64(0)
		if hr != nil {
			next = hr.NodeLog
		}
		s.mu.Unlock()
		if okFrom && len(b) > 0 {
			s.appendLog(run.ID, string(b))
		}
		writeJSON(rw, map[string]any{"next": next})
	}))
	mux.HandleFunc("POST /node/runs/{id}/out", auth(func(rw http.ResponseWriter, r *http.Request, name string) {
		run, ok := s.nodeRun(name, r.PathValue("id"))
		if !ok {
			fail(rw, 404, "no such run for this node")
			return
		}
		n, err := s.saveOut(run.ID, r.Body, false)
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		s.set(run.ID, func(x *Run) { x.OutBytes = n })
		writeJSON(rw, map[string]any{"bytes": n})
	}))
	mux.HandleFunc("POST /node/result", auth(func(rw http.ResponseWriter, r *http.Request, name string) {
		var res nodeResult
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 8<<20)).Decode(&res); err != nil {
			fail(rw, 400, err.Error())
			return
		}
		s.nodes.mu.Lock()
		ch := s.nodes.get(name).wait[res.Task]
		s.nodes.mu.Unlock()
		if ch != nil {
			select {
			case ch <- res:
			default:
			}
		}
		rw.WriteHeader(http.StatusNoContent)
	}))
}

// The workspace calls below go to the node that holds the workspace.

func (s *Shop) nodeExec(ctx context.Context, r *Run, command string, timeout time.Duration) (ExecResult, error) {
	res, err := s.callNode(ctx, r.Node, nodeTask{Kind: "exec", Run: r.ID, Command: command, Timeout: int(timeout.Seconds())}, timeout+30*time.Second)
	if err != nil {
		return ExecResult{}, err
	}
	if res.Exec == nil {
		return ExecResult{}, errors.New("the node sent no answer")
	}
	s.appendLog(r.ID, "$ "+command+"\n")
	s.set(r.ID, func(x *Run) { x.LastUsed = unix(s.now()) })
	return *res.Exec, nil
}

func (s *Shop) nodePut(ctx context.Context, r *Run, p string, data []byte) error {
	_, err := s.callNode(ctx, r.Node, nodeTask{Kind: "put", Run: r.ID, Path: p, DataB64: base64.StdEncoding.EncodeToString(data)}, 2*time.Minute)
	return err
}

func (s *Shop) nodeGet(ctx context.Context, r *Run, p string, max int64) ([]byte, error) {
	res, err := s.callNode(ctx, r.Node, nodeTask{Kind: "get", Run: r.ID, Path: p, Max: max}, 2*time.Minute)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(res.DataB64)
}
