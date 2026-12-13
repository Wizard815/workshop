package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The GPU picker: gpu "auto" takes the first free place in order (the
// request's gpu_order, else WORKSHOP_GPU_ORDER, else this machine's kinds,
// other nodes' runner labels and connected nodes' GPUs). A place is "kind"
// on this machine or "node/kind" on another: a connected node (node.go) or
// a runner label. Nothing free: the run goes on the CPU. It never waits for
// a GPU and never fails for want of one. Cards are shared by default: only
// WORKSHOP_GPU_SLOTS > 0 caps Workshop's own runs per card.

// GPUReading is one look at a GPU.
type GPUReading struct {
	Util     float64 `json:"util"`                     // percent busy (sysfs: the highest of 3 samples)
	UsedMiB  int64   `json:"vram_used_mib"`            // VRAM in use
	TotalMiB int64   `json:"vram_total_mib,omitempty"` // 0 = not known (status probes)
	TempC    float64 `json:"temp_c,omitempty"`         // 0 = not read
	AgeS     float64 `json:"age_s,omitempty"`          // status probes: how old the reading is
	Busy     bool    `json:"busy,omitempty"`           // status probes: the service calls it busy
}

// probeFunc reads one place. Tests swap it.
type probeFunc func(ctx context.Context, p GPUProbe) (GPUReading, error)

const (
	probeTimeout  = 2 * time.Second
	statusMaxAge  = 60.0 // seconds
	sysfsSamples  = 3
	sysfsInterval = 300 * time.Millisecond
)

// cpuNode reads a CPU place: "local", "codebox" or "codebox/cpu".
func cpuNode(s string) (string, error) {
	n := strings.TrimSpace(s)
	if node, kind, ok := strings.Cut(n, "/"); ok {
		if kind != "cpu" {
			return "", fmt.Errorf("%q: a CPU place is a node, or node/cpu", s)
		}
		n = node
	}
	if n == "cpu" || n == "" {
		n = localNode
	}
	if !reName.MatchString(n) {
		return "", fmt.Errorf("%q: a node name is lower-case letters, digits, - and _", s)
	}
	return n, nil
}

// readProbe is the real probe: sysfs on this machine, or a status service.
func (s *Shop) readProbe(ctx context.Context, p GPUProbe) (GPUReading, error) {
	if p.Type == "sysfs" {
		return readSysfs(ctx, "/sys", p.Ref, sysfsSamples, sysfsInterval)
	}
	u := p.URL
	if u == "" {
		u = s.cfg.GPUStatusURL
	}
	if u == "" {
		return GPUReading{}, errors.New("no status URL (WORKSHOP_GPU_STATUS_URL)")
	}
	return readStatus(ctx, u, p.Ref, s.now())
}

// readSysfs reads an AMD card under root/bus/pci/devices/<addr>.
func readSysfs(ctx context.Context, root, addr string, samples int, gap time.Duration) (GPUReading, error) {
	dir := filepath.Join(root, "bus/pci/devices", addr)
	num := func(name string) (float64, error) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			return 0, err
		}
		return strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	}
	var rd GPUReading
	for i := 0; i < samples; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return rd, ctx.Err()
			case <-time.After(gap):
			}
		}
		u, err := num("gpu_busy_percent")
		if err != nil {
			return rd, fmt.Errorf("can't read gpu_busy_percent of %s", addr)
		}
		if u > rd.Util {
			rd.Util = u
		}
	}
	total, err1 := num("mem_info_vram_total")
	used, err2 := num("mem_info_vram_used")
	if err1 != nil || err2 != nil {
		return rd, fmt.Errorf("can't read the VRAM of %s", addr)
	}
	rd.TotalMiB, rd.UsedMiB = int64(total)>>20, int64(used)>>20
	if ms, _ := filepath.Glob(filepath.Join(dir, "hwmon/hwmon*/temp1_input")); len(ms) > 0 {
		if b, err := os.ReadFile(ms[0]); err == nil {
			if t, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64); err == nil {
				rd.TempC = t / 1000
			}
		}
	}
	return rd, nil
}

var statusHTTP = &http.Client{Timeout: probeTimeout}

// readStatus reads one GPU from a status service:
// {"time": <unix>, "age_s": 12.7, "gpus": [{"id", "util", "vram_mib", "busy"}]}.
func readStatus(ctx context.Context, url, id string, now time.Time) (GPUReading, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return GPUReading{}, err
	}
	resp, err := statusHTTP.Do(req)
	if err != nil {
		return GPUReading{}, errors.New("status service didn't answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return GPUReading{}, fmt.Errorf("status service answered %d", resp.StatusCode)
	}
	var doc struct {
		Time float64 `json:"time"`
		AgeS float64 `json:"age_s"`
		GPUs []struct {
			ID      string  `json:"id"`
			Util    float64 `json:"util"`
			VRAMMiB int64   `json:"vram_mib"`
			Busy    bool    `json:"busy"`
		} `json:"gpus"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return GPUReading{}, errors.New("status service sent no JSON")
	}
	age := doc.AgeS
	if doc.Time > 0 {
		if d := float64(now.Unix()) - doc.Time; d > age {
			age = d
		}
	}
	for _, g := range doc.GPUs {
		if g.ID == id {
			return GPUReading{Util: g.Util, UsedMiB: g.VRAMMiB, AgeS: age, Busy: g.Busy}, nil
		}
	}
	return GPUReading{}, fmt.Errorf("status has no GPU %q", id)
}

// judge says whether a reading is free for a run that needs needMB.
func (s *Shop) judge(name string, rd GPUReading, needMB int64) (bool, string) {
	c := s.cfg
	gib := func(mib int64) string { return fmt.Sprintf("%.1f GiB", float64(mib)/1024) }
	switch {
	case rd.AgeS > statusMaxAge:
		return false, fmt.Sprintf("%s: status is %.0f s old", name, rd.AgeS)
	case rd.Util > c.GPUFreeUtil:
		return false, fmt.Sprintf("%s busy: util %.0f%%", name, rd.Util)
	case rd.TotalMiB > 0 && rd.TotalMiB-rd.UsedMiB < needMB:
		return false, fmt.Sprintf("%s: %s free, needs %s", name, gib(rd.TotalMiB-rd.UsedMiB), gib(needMB))
	case rd.TotalMiB == 0 && rd.UsedMiB > c.GPUStatusMaxMiB:
		return false, fmt.Sprintf("%s busy: %d MiB in use (more than %d)", name, rd.UsedMiB, c.GPUStatusMaxMiB)
	case rd.Busy:
		return false, name + " busy: its status says so"
	case c.GPUMaxTemp > 0 && rd.TempC >= c.GPUMaxTemp:
		return false, fmt.Sprintf("%s too hot: %.0f C (limit %.0f)", name, rd.TempC, c.GPUMaxTemp)
	}
	parts := []string{fmt.Sprintf("util %.0f%%", rd.Util)}
	if rd.TotalMiB > 0 {
		parts = append(parts, gib(rd.TotalMiB-rd.UsedMiB)+" free")
	} else {
		parts = append(parts, fmt.Sprintf("%d MiB in use", rd.UsedMiB))
	}
	if rd.TempC > 0 {
		parts = append(parts, fmt.Sprintf("%.0f C", rd.TempC))
	}
	return true, name + " free (" + strings.Join(parts, ", ") + ")"
}

// liveOn counts Workshop's own live runs on a place's card.
func (s *Shop) liveOn(node, kind string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, r := range s.runs {
		if r.Active() && s.cfg.sameCard(r.Spec.GPU, kind) && placeNode(r.Node) == node {
			n++
		}
	}
	return n
}

func placeNode(n string) string {
	if n == "" {
		return localNode
	}
	return n
}

// reachWhy is a short reason a run can't get to a place, or "".
func (s *Shop) reachWhy(c Caller, sp Spec, node, kind string) string {
	t := sp
	t.GPU = kind
	if t.Backend == "" {
		t.Backend = "auto"
	}
	if _, err := s.pickBackendOn(t, c, node); err != nil {
		if sp.Keep && node == localNode && kind != "" && !s.cfg.LocalGPUs[kind] {
			return "not on Workshop's own Docker (workspaces run only there)"
		}
		return err.Error()
	}
	return ""
}

// gpuOrder is the order to try: the request's, else Workshop's. Unless
// WORKSHOP_GPU_ORDER is set, connected nodes' GPUs come last.
func (s *Shop) gpuOrder(sp Spec) []string {
	if len(sp.GPUOrder) > 0 {
		return sp.GPUOrder
	}
	if s.cfg.GPUOrderSet || len(s.cfg.Nodes) == 0 {
		return s.cfg.GPUOrder
	}
	out := append([]string{}, s.cfg.GPUOrder...)
	for _, v := range s.Nodes() {
		if v.Online {
			for _, g := range v.GPUs {
				if p := placeName(v.Name, g); !has(out, p) {
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// nodeView is a connected-node's view, if node is one of this hub's.
func (s *Shop) nodeView(node string) (NodeView, bool) {
	if !s.isNode(node) {
		return NodeView{}, false
	}
	for _, v := range s.Nodes() {
		if v.Name == node {
			return v, true
		}
	}
	return NodeView{}, false
}

// readPlace says whether a place is free now. A connected node must be
// online and not busy; then its probe (WORKSHOP_GPU_PROBE) decides, or with
// no probe the node's word. rd is nil when nothing was read.
func (s *Shop) readPlace(name, node string, need int64) (rd *GPUReading, free bool, why string, err error) {
	v, isNode := s.nodeView(node)
	switch {
	case isNode && !v.Online:
		return nil, false, name + ": node " + node + " isn't connected", nil
	case isNode && v.Busy != "":
		return nil, false, fmt.Sprintf("%s busy: node %s says %q", name, node, v.Busy), nil
	}
	p, ok := s.cfg.GPUProbes[name]
	if !ok {
		if isNode {
			return nil, true, name + " free (node reports not busy)", nil
		}
		return nil, false, name + ": no probe (WORKSHOP_GPU_PROBE)", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	r, err := s.probe(ctx, p)
	cancel()
	if err != nil {
		return nil, false, name + ": can't read it (" + err.Error() + ")", err
	}
	free, why = s.judge(name, r, need)
	return &r, free, why, nil
}

// slotsFull says why a place takes no more of Workshop's runs, or "".
// WORKSHOP_GPU_SLOTS 0 (the default) = no limit: cards are shared.
func (s *Shop) slotsFull(name, node, kind string) string {
	if s.cfg.GPUSlots <= 0 {
		return ""
	}
	if live := s.liveOn(node, kind); live >= s.cfg.GPUSlots {
		return fmt.Sprintf("%s: %d Workshop run on it (slots %d)", name, live, s.cfg.GPUSlots)
	}
	return ""
}

// pickGPU finds the first free place in order that c may use and this run
// can reach (only on sp.Node when it names one). ok is false when none is
// free; why says what it saw.
func (s *Shop) pickGPU(c Caller, sp Spec) (node, kind, why string, ok bool) {
	need := sp.VRAMMB
	if need <= 0 {
		need = s.cfg.GPUNeedMB
	}
	want := wantNode(sp.Node)
	var notes []string
	for _, name := range s.gpuOrder(sp) {
		n, k := splitPlace(name)
		if (!c.Owner && !has(c.Limits.GPUs, k)) || (want != "" && n != want) {
			continue
		}
		if w := s.reachWhy(c, sp, n, k); w != "" {
			notes = append(notes, name+": "+w)
			continue
		}
		if w := s.slotsFull(name, n, k); w != "" {
			notes = append(notes, w)
			continue
		}
		_, free, w, _ := s.readPlace(name, n, need)
		notes = append(notes, w)
		if free {
			why = "auto: " + strings.Join(notes, "; ")
			if n != localNode {
				why += " → running on " + n
			}
			return n, k, why, true
		}
	}
	if len(notes) == 0 {
		return "", "", "auto: no GPU this caller may use, running on CPU", false
	}
	return "", "", "auto: no GPU free (" + strings.Join(notes, "; ") + "), running on CPU", false
}

// checkPlaces checks a request's gpu_order, cpu_order and cpu_node: every
// kind must be in WORKSHOP_GPUS and every node one the settings name.
func (s *Shop) checkPlaces(sp *Spec) error {
	nodes := s.cfg.nodes()
	var names []string
	for n := range nodes {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, p := range sp.GPUOrder {
		node, kind, err := parsePlace(p, s.cfg.GPUs)
		if err != nil {
			return fmt.Errorf("gpu_order: %v", err)
		}
		if !nodes[node] {
			return fmt.Errorf("gpu_order: %q: no node %s here (nodes: %s)", p, node, strings.Join(names, ", "))
		}
		sp.GPUOrder[i] = placeName(node, kind)
	}
	if sp.CPUNode != "" {
		if len(sp.CPUOrder) > 0 {
			return errors.New("give cpu_node or cpu_order, not both")
		}
		sp.CPUOrder, sp.CPUNode = []string{sp.CPUNode}, ""
	}
	for i, p := range sp.CPUOrder {
		node, err := cpuNode(p)
		if err == nil && !nodes[node] {
			err = fmt.Errorf("%q: no node %s here (nodes: %s)", p, node, strings.Join(names, ", "))
		}
		if err != nil {
			return fmt.Errorf("cpu_order: %v", err)
		}
		sp.CPUOrder[i] = node
	}
	return nil
}

// placeGPU settles a request's GPU before sizes: a fixed kind, node/kind,
// "auto" (or "gpu"), or the auto GPU worker's guess. live=false checks
// only (no probes): auto then counts as the CPU. sp.GPU comes back as a
// kind, "none" or "" (left to the fixed GPU worker); node is where it goes:
// localNode, a node, or "" = any place with room (pickBackendOn decides).
// "auto" is resolved here (the picker), never in sizeFor.
func (s *Shop) placeGPU(c Caller, sp Spec, live bool) (Spec, string, string, bool, error) {
	if err := s.checkPlaces(&sp); err != nil {
		return sp, "", "", false, err
	}
	if sp.GPU == "gpu" {
		sp.GPU = "auto"
	}
	want := wantNode(sp.Node)
	if strings.Contains(sp.GPU, "/") {
		node, kind, err := parsePlace(sp.GPU, s.cfg.GPUs)
		if err != nil {
			return sp, "", "", false, fmt.Errorf("gpu: %v", err)
		}
		if want != "" && want != node {
			return sp, "", "", false, fmt.Errorf("gpu %s is on node %s, but node says %s", sp.GPU, node, sp.Node)
		}
		sp.GPU = kind
		return sp, node, "", false, nil
	}
	why := ""
	if sp.GPU == "" && s.gpuWorker(c) == "auto" {
		need := needsGPU(sp)
		if need == "" {
			return sp, want, "", false, nil
		}
		why = "GPU worker: " + need + "; "
		sp.GPU = "auto"
	}
	if sp.GPU != "auto" {
		return sp, want, "", false, nil
	}
	if !live {
		sp.GPU = "none"
		return sp, want, "", true, nil
	}
	node, kind, w, ok := s.pickGPU(c, sp)
	if !ok {
		sp.GPU = "none"
		return sp, want, why + w, true, nil
	}
	sp.GPU = kind
	return sp, node, why + w, true, nil
}

// pickCPU is the request's node, else the first CPU place in order this
// run can reach. When none can, it gives the first, and the backend check
// says why. No order: "" (the place with the most room).
func (s *Shop) pickCPU(c Caller, sp Spec) (string, string) {
	if want := wantNode(sp.Node); want != "" {
		return want, ""
	}
	order := sp.CPUOrder
	if len(order) == 0 {
		order = s.cfg.CPUOrder
	}
	if len(order) == 0 {
		return "", ""
	}
	var notes []string
	for _, n := range order {
		if w := s.reachWhy(c, sp, n, ""); w != "" {
			notes = append(notes, n+": "+w)
			continue
		}
		if len(notes) > 0 {
			return n, "cpu: " + strings.Join(notes, "; ") + " → running on " + n
		}
		return n, ""
	}
	return order[0], ""
}

// placeRun is placeGPU, the sizes, and the CPU place for a CPU run.
func (s *Shop) placeRun(c Caller, sp Spec, live bool) (Spec, string, string, bool, error) {
	sp, node, why, picked, err := s.placeGPU(c, sp, live)
	if err != nil {
		return sp, "", "", false, err
	}
	sp, guess := s.sizeFor(c, sp)
	if guess != "" {
		why = "GPU worker: " + guess
	}
	if sp.GPU == "" {
		n, w := s.pickCPU(c, sp)
		node = n
		if w != "" && why != "" {
			why += "; " + w
		} else if w != "" {
			why = w
		}
	}
	if sp.Models && node == "" {
		node = localNode // the models folder is only here
	}
	return sp, node, why, picked, nil
}

// precheck checks a request the way submit would, without probing GPUs.
func (s *Shop) precheck(c Caller, sp Spec) error {
	sp, node, _, _, err := s.placeRun(c, sp, false)
	if err != nil {
		return err
	}
	if err := sp.check(c, s.gpuKinds(), s.cfg.MaxMinutes); err != nil {
		return err
	}
	_, err = s.pickBackendOn(sp, c, node)
	return err
}

// GPUPlace is one place on GET /api/gpus.
type GPUPlace struct {
	Place   string      `json:"place"` // kind, or node/kind
	Node    string      `json:"node"`
	Kind    string      `json:"kind"`
	Where   string      `json:"where"`           // local, node:<name>, forge:<label>, or "" (can't be reached)
	Reach   string      `json:"reach,omitempty"` // why it can't be reached
	Probe   string      `json:"probe,omitempty"`
	Reading *GPUReading `json:"reading,omitempty"`
	Error   string      `json:"error,omitempty"` // the probe failed
	Free    bool        `json:"free"`
	Why     string      `json:"why"`
	Runs    int         `json:"workshop_runs"`
	Yours   bool        `json:"yours"` // the caller may use it
}

// places is every GPU place: the order first, then the rest.
func (s *Shop) places() []string {
	seen := map[string]bool{}
	var out []string
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, p := range s.gpuOrder(Spec{}) {
		add(p)
	}
	var rest []string
	for k := range s.cfg.LocalGPUs {
		rest = append(rest, k)
	}
	for k := range s.cfg.ForgeRunners {
		if _, kind := splitPlace(k); kind != "cpu" {
			rest = append(rest, k)
		}
	}
	for k := range s.cfg.GPUProbes {
		rest = append(rest, k)
	}
	for _, v := range s.Nodes() {
		for _, g := range v.GPUs {
			rest = append(rest, placeName(v.Name, g))
		}
	}
	sort.Strings(rest)
	for _, p := range rest {
		add(p)
	}
	return out
}

// GPUs reads every place now (in parallel), for GET /api/gpus.
func (s *Shop) GPUs(c Caller) map[string]any {
	ps := s.places()
	out := make([]GPUPlace, len(ps))
	var wg sync.WaitGroup
	for i, name := range ps {
		node, kind := splitPlace(name)
		g := GPUPlace{Place: name, Node: node, Kind: kind, Runs: s.liveOn(node, kind), Yours: c.Owner || has(c.Limits.GPUs, kind)}
		job := Spec{GPU: kind, Backend: "auto", Network: netTrue()}
		if b, err := s.pickBackendOn(job, Caller{Name: "owner", Owner: true}, node); err != nil {
			g.Reach = err.Error()
		} else if b == "forge" {
			g.Where = "forge:" + s.cfg.runnerFor(node, kind)
		} else {
			g.Where = b
		}
		if p, ok := s.cfg.GPUProbes[name]; ok {
			g.Probe = p.String()
		}
		wg.Add(1)
		go func(i int, g GPUPlace) {
			defer wg.Done()
			rd, free, why, err := s.readPlace(g.Place, g.Node, s.cfg.GPUNeedMB)
			g.Reading, g.Free, g.Why = rd, free, why
			if err != nil {
				g.Error = err.Error()
			}
			if w := s.slotsFull(g.Place, g.Node, g.Kind); g.Free && w != "" {
				g.Free, g.Why = false, w
			}
			out[i] = g
		}(i, g)
	}
	wg.Wait()
	return map[string]any{
		"gpus": out, "order": s.gpuOrder(Spec{}), "cpu_order": s.cfg.CPUOrder, "default_gpu": s.cfg.DefaultGPU,
		"free_util": s.cfg.GPUFreeUtil, "need_mb": s.cfg.GPUNeedMB, "status_max_mib": s.cfg.GPUStatusMaxMiB,
		"max_temp_c": s.cfg.GPUMaxTemp, "slots": s.cfg.GPUSlots,
	}
}

func netTrue() *bool { t := true; return &t }

// sameCard says whether two GPU kinds hold a card in common: the same kind,
// or kinds that pass a shared device (mi50x2 holds mi50's card3), so a run on
// one fills the other's slot.
func (c Config) sameCard(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	devs := map[string]bool{}
	for _, d := range c.GPUs[a].Devices {
		if strings.HasPrefix(d, "/dev/dri/") {
			devs[d] = true
		}
	}
	for _, d := range c.GPUs[b].Devices {
		if devs[d] {
			return true
		}
	}
	return false
}
