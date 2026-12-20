package shop

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wizard815/workshop/internal/gateway"
)

// Workshop on the run gateway (docs/gateway.md, run-gateway/1): T.I.T.A.N,
// A.U.T.O and Overseer start jobs with the same Go client they already use
// for each other. Workspaces don't fit the run model; they use /api.

// GatewayKeys are the gateway's keys: the owner's, every caller's and the API keys' (one inner key), with
// the same names and limits as everywhere else in Workshop.
func (s *Shop) GatewayKeys() []gateway.Key {
	var keys []gateway.Key
	if s.cfg.Token != "" {
		keys = append(keys, gateway.Key{Caller: "owner", Hash: sha256.Sum256([]byte(s.cfg.Token)), Scopes: []string{gateway.ScopeRead, gateway.ScopeRun}})
	}
	for _, c := range s.cfg.Callers {
		keys = append(keys, gateway.Key{Caller: c.Name, Hash: c.Hash, Scopes: []string{gateway.ScopeRead, gateway.ScopeRun}})
	}
	if s.ak != nil { // the dashboard's API keys, through GatewayAuth
		keys = append(keys, gateway.NewKey(APIName, s.ak.inner, gateway.ScopeRead, gateway.ScopeRun))
	}
	return keys
}

// GatewayBackend is Workshop's side of the gateway.
type GatewayBackend struct{ S *Shop }

func (s *Shop) callerNamed(name string) (Caller, bool) {
	if name == "owner" {
		return Caller{Name: "owner", Owner: true}, true
	}
	for _, c := range s.callers() {
		if c.Name == name {
			return c, true
		}
	}
	return Caller{}, false
}

var jobArgs = []gateway.Arg{
	{Name: "test", Title: "a named test (tests/<name>.yaml in the tests repo); the other args override it"},
	{Name: "command", Title: "what to run (sh), in the repo folder or /work"},
	{Name: "image", Title: "Docker image, e.g. debian:bookworm-slim"},
	{Name: "cpus", Title: "CPUs, e.g. 2"},
	{Name: "memory_mb", Title: "memory in MB"},
	{Name: "shm_mb", Title: "/dev/shm in MB (Chromium and PyTorch want 1024 or more)"},
	{Name: "gpu", Title: "a GPU kind (GET /api/info lists them); node/kind for another machine; auto = the first free GPU (else the CPU); empty = Workshop picks (GPU worker if it looks needed, or a retry after a GPU error); none = never"},
	{Name: "packages", Title: "packages to install first, space-separated"},
	{Name: "setup", Title: "sh run before the command"},
	{Name: "repo", Title: "owner/name of a repo on the forge, unpacked in /work/repo"},
	{Name: "ref", Title: "branch, tag or commit of repo (default main)"},
	{Name: "dir", Title: "folder inside the repo to run in"},
	{Name: "minutes", Title: "time limit"},
	{Name: "network", Title: "on or off"},
	{Name: "backend", Title: "local, forge or auto"},
	{Name: "title", Title: "a short name for the run"},
	{Name: "env", Title: `JSON object of env vars, e.g. {"MODE":"fast"}`},
	{Name: "files", Title: `JSON object of text files, path -> content`},
	{Name: "files_b64", Title: `JSON object of binary files, path -> base64`},
	{Name: "spec", Title: "the whole request as JSON (the fields of POST /api/runs); the other args override it"},
}

// Ops lists what callers may start.
func (b *GatewayBackend) Ops(c gateway.Caller) []gateway.Op {
	return []gateway.Op{
		{Name: "job", Title: "Run a throwaway job in a fresh container and get back the result, the log's end and a link to /work/out", Changes: true, Args: jobArgs},
		{Name: "tests", Title: "The named tests in the tests repo"},
		{Name: "limits", Title: "What this caller may ask for"},
	}
}

func specFromArgs(a map[string]string) (Spec, error) {
	var sp Spec
	if v := a["spec"]; v != "" {
		if err := json.Unmarshal([]byte(v), &sp); err != nil {
			return sp, gateway.BadArgs("spec is not a JSON request: %v", err)
		}
	}
	str := func(k string, dst *string) {
		if v, ok := a[k]; ok && v != "" {
			*dst = v
		}
	}
	str("test", &sp.Test)
	str("command", &sp.Command)
	str("image", &sp.Image)
	str("gpu", &sp.GPU)
	str("setup", &sp.Setup)
	str("repo", &sp.Repo)
	str("ref", &sp.Ref)
	str("dir", &sp.Dir)
	str("backend", &sp.Backend)
	str("title", &sp.Title)
	if v := a["packages"]; v != "" {
		sp.Packages = strings.Fields(v)
	}
	num := func(k string, f func(string) error) error {
		if v := strings.TrimSpace(a[k]); v != "" {
			if err := f(v); err != nil {
				return gateway.BadArgs("%s %q is not a number", k, v)
			}
		}
		return nil
	}
	if err := num("cpus", func(v string) (err error) { sp.CPUs, err = strconv.ParseFloat(v, 64); return }); err != nil {
		return sp, err
	}
	if err := num("memory_mb", func(v string) (err error) { sp.MemoryMB, err = strconv.ParseInt(v, 10, 64); return }); err != nil {
		return sp, err
	}
	if err := num("shm_mb", func(v string) (err error) { sp.ShmMB, err = strconv.ParseInt(v, 10, 64); return }); err != nil {
		return sp, err
	}
	if err := num("minutes", func(v string) (err error) { sp.Minutes, err = strconv.Atoi(v); return }); err != nil {
		return sp, err
	}
	switch strings.ToLower(strings.TrimSpace(a["network"])) {
	case "":
	case "on", "yes", "true", "1":
		t := true
		sp.Network = &t
	case "off", "no", "false", "0":
		f := false
		sp.Network = &f
	default:
		return sp, gateway.BadArgs("network: on or off")
	}
	for _, k := range []string{"env", "files", "files_b64"} {
		v := a[k]
		if v == "" {
			continue
		}
		var m map[string]string
		if err := json.Unmarshal([]byte(v), &m); err != nil {
			return sp, gateway.BadArgs("%s is not a JSON object of strings", k)
		}
		switch k {
		case "env":
			sp.Env = m
		case "files":
			sp.Files = m
		case "files_b64":
			sp.FilesB64 = m
		}
	}
	sp.Keep, sp.Session = false, ""
	if sp.Hold || sp.StartAt != 0 {
		return sp, gateway.BadArgs("the gateway runs jobs now: hold and start_at are for /api")
	}
	return sp, nil
}

// Check refuses what can't run before a run exists (limits included).
func (b *GatewayBackend) Check(ctx context.Context, gc gateway.Caller, req gateway.Request) error {
	if req.Op != "job" {
		return nil
	}
	c, ok := b.S.callerNamed(gc.Name)
	if !ok {
		return gateway.NotAllowed("%s has no limits in Workshop", gc.Name)
	}
	sp, err := specFromArgs(req.Args)
	if err != nil {
		return err
	}
	if sp.Test != "" {
		p, err := b.S.Preset(ctx, sp.Test)
		if err != nil {
			return gateway.BadArgs("%s", err.Error())
		}
		sp = sp.merge(p)
	}
	if err := b.S.precheck(c, sp); err != nil {
		return gateway.NotAllowed("%s", err.Error())
	}
	return nil
}

// Result is a job's output on the gateway (JSON in the run's output).
type Result struct {
	ID           string  `json:"workshop_run"`
	Link         string  `json:"link"`
	Summary      string  `json:"summary"`
	State        string  `json:"state"`
	Passed       bool    `json:"passed"`
	ExitCode     *int    `json:"exit_code,omitempty"`
	Error        string  `json:"error,omitempty"`
	Seconds      int64   `json:"seconds"`
	PeakCores    float64 `json:"peak_cores,omitempty"`
	PeakMemoryMB float64 `json:"peak_memory_mb,omitempty"`
	ImageDigest  string  `json:"image_digest,omitempty"`
	Backend      string  `json:"backend"`
	Runner       string  `json:"runner,omitempty"`
	ForgeURL     string  `json:"forge_url,omitempty"`
	OutURL       string  `json:"out_url,omitempty"` // expires in an hour
	LogTail      string  `json:"log_tail"`          // the last 64 KB
}

// ResultOf is the result shape for a finished run.
func (s *Shop) ResultOf(r Run) Result {
	res := Result{ID: r.ID, Link: "/runs/" + r.ID, Summary: Summary(r), State: r.State, Passed: r.State == Passed, ExitCode: r.ExitCode,
		Error: r.Error, PeakCores: r.PeakCores, PeakMemoryMB: r.PeakMemoryMB, ImageDigest: r.ImageDigest, Backend: r.Backend, Runner: r.Runner,
		ForgeURL: r.ForgeURL, OutURL: s.OutLink(r.ID, time.Hour)}
	if r.Started > 0 && r.Finished >= r.Started {
		res.Seconds = r.Finished - r.Started
	}
	b, _, _ := s.ReadLog(r.ID, -64<<10, 64<<10)
	res.LogTail = string(b)
	return res
}

// Do runs the op.
func (b *GatewayBackend) Do(ctx context.Context, gc gateway.Caller, gr *gateway.Run) (string, error) {
	c, ok := b.S.callerNamed(gc.Name)
	if !ok {
		return "", gateway.NotAllowed("%s has no limits in Workshop", gc.Name)
	}
	switch gr.Op {
	case "tests":
		ts, err := b.S.Tests(ctx)
		if err != nil {
			return "", err
		}
		out, _ := json.Marshal(ts)
		return string(out), nil
	case "limits":
		out, _ := json.Marshal(map[string]any{"caller": c.Name, "owner": c.Owner, "limits": c.Limits})
		return string(out), nil
	case "job":
	default:
		return "", gateway.NotAllowed("no op %s", gr.Op)
	}
	sp, err := specFromArgs(gr.Args)
	if err != nil {
		return "", err
	}
	if sp.Title == "" && gr.Note != "" {
		sp.Title = firstLine(gr.Note, 60)
	}
	r, err := b.S.Submit(ctx, c, sp)
	if err != nil {
		return "", gateway.NotAllowed("%s", err.Error())
	}
	gr.Progress(fmt.Sprintf("Workshop run %s on %s", r.ID, r.Backend))
	last := r.State
	for {
		select {
		case <-ctx.Done():
			_, _ = b.S.Cancel(r.ID, "stopped by "+c.Name+" through the run gateway")
			cur, _ := b.S.Get(r.ID)
			out, _ := json.Marshal(b.S.ResultOf(cur))
			return string(out), ctx.Err()
		case <-time.After(time.Second):
		}
		cur, ok := b.S.Get(r.ID)
		if !ok {
			return "", fmt.Errorf("run %s went away", r.ID)
		}
		if cur.State != last {
			last = cur.State
			gr.Progress(strings.TrimSpace(cur.State + " " + cur.Note))
		}
		if !cur.Active() {
			out, _ := json.Marshal(b.S.ResultOf(cur))
			if cur.State == Passed {
				return string(out), nil
			}
			return string(out), fmt.Errorf("%s", Summary(cur))
		}
	}
}
