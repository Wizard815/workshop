package shop

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// SubmitNode queues a run the hub handed this node. The hub already checked
// the caller's limits and built in.tar; the node only checks what it has.
func (s *Shop) SubmitNode(id string, sp Spec, in []byte) error {
	if s.dk == nil {
		return errors.New("this node has no Docker")
	}
	if sp.GPU != "" && !s.cfg.LocalGPUs[sp.GPU] {
		return fmt.Errorf("this node has no %s GPU (WORKSHOP_LOCAL_GPUS)", sp.GPU)
	}
	if sp.CPUs > s.cfg.TotalCPUs || sp.MemoryMB > s.cfg.TotalMemoryMB {
		return fmt.Errorf("asked for %g CPUs and %d MB, this node has %g and %d in all", sp.CPUs, sp.MemoryMB, s.cfg.TotalCPUs, s.cfg.TotalMemoryMB)
	}
	if !reRunID.MatchString(id) {
		return fmt.Errorf("run id %q", id)
	}
	sp.Backend, sp.Node, sp.Models = "local", "", false // models stay on the hub
	s.mu.Lock()
	if _, ok := s.runs[id]; ok {
		s.mu.Unlock()
		return nil // handed over twice: already here
	}
	r := &Run{ID: id, Caller: "hub", Kind: "job", Backend: "local", State: Queued, Spec: sp, Created: unix(s.now())}
	if sp.Keep {
		r.Kind = "workspace"
	}
	if err := os.MkdirAll(s.dir(id), 0o700); err != nil {
		s.mu.Unlock()
		return err
	}
	if err := os.WriteFile(filepath.Join(s.dir(id), "in.tar"), in, 0o600); err != nil {
		s.mu.Unlock()
		return err
	}
	s.runs[id] = r
	s.save(r)
	s.mu.Unlock()
	s.appendLog(id, fmt.Sprintf("== workshop: on node %s: %s, %g CPUs, %d MB\n", s.cfg.NodeName, sp.Image, sp.CPUs, sp.MemoryMB))
	s.kick()
	return nil
}

// NodeAgent is a node's side: it dials the hub, runs what it is handed on
// this node's Shop, and sends back state, logs and /work/out.
type NodeAgent struct {
	S       *Shop
	HC      *http.Client
	mu      sync.Mutex
	acked   map[string]bool
	outSent map[string]bool
	busy    map[string]bool // runs being cancelled now
	soon    bool            // the last answer had work: look again quickly
}

// Run syncs with the hub until ctx ends.
func (a *NodeAgent) Run(ctx context.Context) {
	if a.HC == nil {
		a.HC = &http.Client{Timeout: 60 * time.Second}
	}
	a.acked, a.outSent, a.busy = map[string]bool{}, map[string]bool{}, map[string]bool{}
	back := time.Second
	said := false
	for ctx.Err() == nil {
		out, err := a.sync(ctx)
		if err != nil {
			if !said {
				log.Printf("node: can't reach the hub at %s: %v (trying again)", a.S.cfg.HubURL, err)
				said = true
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(back):
			}
			if back < 30*time.Second {
				back *= 2
			}
			continue
		}
		if said {
			log.Printf("node: connected to the hub at %s as %s", a.S.cfg.HubURL, a.S.cfg.NodeName)
			said = false
		}
		back = time.Second
		a.mu.Lock()
		for _, id := range out.Acked {
			a.acked[id] = true
		}
		a.mu.Unlock()
		for id, from := range out.LogFrom {
			a.pushLog(ctx, id, from)
		}
		a.soon = len(out.Tasks) > 0
		for _, t := range out.Tasks {
			t := t
			go a.handle(ctx, t)
		}
	}
}

func (a *NodeAgent) req(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.S.cfg.HubURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+a.S.cfg.NodeKey)
	resp, err := a.HC.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		return nil, fmt.Errorf("hub said %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}
	return resp, nil
}

func (a *NodeAgent) info() NodeInfo {
	var gpus []string
	for k := range a.S.cfg.LocalGPUs {
		gpus = append(gpus, k)
	}
	return NodeInfo{Name: a.S.cfg.NodeName, CPUs: a.S.cfg.TotalCPUs, MemoryMB: a.S.cfg.TotalMemoryMB, GPUs: gpus, Busy: a.S.busy(), Budget: a.S.Budget()}
}

// reports lists this node's runs for the hub: live ones, and finished ones
// the hub hasn't taken yet (their /work/out goes first).
func (a *NodeAgent) reports(ctx context.Context) ([]nodeReport, bool) {
	cut := unix(a.S.now().Add(-24 * time.Hour))
	live := false
	var out []nodeReport
	for _, r := range a.S.List("", 0, 0) {
		a.mu.Lock()
		acked, sent := a.acked[r.ID], a.outSent[r.ID]
		a.mu.Unlock()
		ended := isEnded(r.State)
		if ended && (acked || r.Finished < cut) || r.Caller != "hub" {
			continue
		}
		if !ended {
			live = true
		}
		rep := nodeReport{ID: r.ID, State: r.State, Note: r.Note, Error: r.Error, ExitCode: r.ExitCode, Started: r.Started, Finished: r.Finished,
			Expires: r.Expires, LastUsed: r.LastUsed, PeakMemoryMB: r.PeakMemoryMB, PeakCores: r.PeakCores, ImageDigest: r.ImageDigest}
		if st, err := os.Stat(a.S.LogPath(r.ID)); err == nil {
			rep.LogSize = st.Size()
		}
		if ended && r.OutBytes > 0 && !sent {
			if err := a.pushOut(ctx, r.ID); err == nil {
				sent = true
			} else {
				log.Printf("node: couldn't send /work/out of %s: %v", r.ID, err)
			}
		}
		if sent {
			rep.OutBytes = r.OutBytes
		}
		out = append(out, rep)
	}
	return out, live
}

func (a *NodeAgent) sync(ctx context.Context) (nodeSyncOut, error) {
	reps, live := a.reports(ctx)
	wait := 20
	if live || a.soon {
		wait = 1 // logs flow while something runs; a start may be landing
	}
	b, _ := json.Marshal(nodeSyncIn{Info: a.info(), Runs: reps})
	resp, err := a.req(ctx, "POST", "/node/sync?wait="+strconv.Itoa(wait), bytes.NewReader(b))
	if err != nil {
		return nodeSyncOut{}, err
	}
	defer resp.Body.Close()
	var out nodeSyncOut
	err = json.NewDecoder(resp.Body).Decode(&out)
	return out, err
}

// pushLog sends the log from where the hub has it, in pieces.
func (a *NodeAgent) pushLog(ctx context.Context, id string, from int64) {
	for i := 0; i < 16; i++ {
		b, size, err := a.S.ReadLog(id, from, 1<<20)
		if err != nil || len(b) == 0 || from >= size {
			return
		}
		resp, err := a.req(ctx, "POST", "/node/runs/"+id+"/log?from="+strconv.FormatInt(from, 10), bytes.NewReader(b))
		if err != nil {
			return
		}
		var got struct {
			Next int64 `json:"next"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&got)
		resp.Body.Close()
		if got.Next <= from {
			return
		}
		from = got.Next
	}
}

func (a *NodeAgent) pushOut(ctx context.Context, id string) error {
	f, err := os.Open(a.S.OutPath(id))
	if err != nil {
		return err
	}
	defer f.Close()
	resp, err := a.req(ctx, "POST", "/node/runs/"+id+"/out", f)
	if err != nil {
		return err
	}
	resp.Body.Close()
	a.mu.Lock()
	a.outSent[id] = true
	a.mu.Unlock()
	return nil
}

func (a *NodeAgent) answer(ctx context.Context, res nodeResult) {
	b, _ := json.Marshal(res)
	if resp, err := a.req(ctx, "POST", "/node/result", bytes.NewReader(b)); err == nil {
		resp.Body.Close()
	}
}

// handle carries out one task from the hub.
func (a *NodeAgent) handle(ctx context.Context, t nodeTask) {
	s := a.S
	switch t.Kind {
	case "start":
		if t.Spec == nil {
			return
		}
		if _, ok := s.Get(t.Run); ok {
			return
		}
		resp, err := a.req(ctx, "GET", "/node/runs/"+t.Run+"/in.tar", nil)
		if err != nil {
			log.Printf("node: couldn't get the files for %s: %v", t.Run, err)
			return // the hub hands it over again in a minute
		}
		in, err := io.ReadAll(io.LimitReader(resp.Body, s.cfg.MaxInMB<<20+1<<20))
		resp.Body.Close()
		if err != nil {
			return
		}
		if err := s.SubmitNode(t.Run, *t.Spec, in); err != nil && reRunID.MatchString(t.Run) {
			// Keep a record of it so the hub hears why.
			s.mu.Lock()
			if _, ok := s.runs[t.Run]; !ok && os.MkdirAll(s.dir(t.Run), 0o700) == nil {
				now := unix(s.now())
				r := &Run{ID: t.Run, Caller: "hub", Kind: "job", Backend: "local", State: Errored, Error: "node " + s.cfg.NodeName + ": " + err.Error(), Spec: *t.Spec, Created: now, Finished: now}
				s.runs[t.Run] = r
				s.save(r)
			}
			s.mu.Unlock()
		}
	case "cancel":
		a.mu.Lock()
		dup := a.busy[t.Run]
		a.busy[t.Run] = true
		a.mu.Unlock()
		if dup {
			return // the hub asked again while the first stop is still going
		}
		_, _ = s.Cancel(t.Run, "stopped by the hub")
		a.mu.Lock()
		delete(a.busy, t.Run)
		a.mu.Unlock()
	case "exec":
		res := nodeResult{Task: t.ID}
		er, err := s.Exec(ctx, t.Run, t.Command, time.Duration(t.Timeout)*time.Second)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.Exec = &er
		}
		a.answer(ctx, res)
	case "put":
		res := nodeResult{Task: t.ID}
		data, err := base64.StdEncoding.DecodeString(t.DataB64)
		if err == nil {
			err = s.PutFile(ctx, t.Run, t.Path, data)
		}
		if err != nil {
			res.Error = err.Error()
		}
		a.answer(ctx, res)
	case "get":
		res := nodeResult{Task: t.ID}
		data, err := s.GetFile(ctx, t.Run, t.Path, t.Max)
		if err != nil {
			res.Error = err.Error()
		} else {
			res.DataB64 = base64.StdEncoding.EncodeToString(data)
		}
		a.answer(ctx, res)
	}
}
