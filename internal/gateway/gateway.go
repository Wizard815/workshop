// Package gateway is the run gateway: one small HTTP contract that
// A.U.T.O, T.I.T.A.N and Overseer all speak, so a caller (another app,
// Hermes, a script) can start a run, follow it, check on it and stop it the
// same way everywhere. It is modelled on the /v1/runs API of the Hermes
// gateway that Paperclip's adapters use.
//
// The spec is docs/gateway.md. This package is copied, unchanged, into each
// app: keep the copies identical (only the package doc and the files under
// it, nothing app-specific). The app plugs in a Backend; the gateway only
// does keys, runs, events and the wire format. The app's own allowlist and
// its own Yes rules stay in the Backend, where they already were.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Contract names this version of the wire format.
const Contract = "run-gateway/1"

// Scopes a key can carry.
const (
	ScopeRead    = "read"    // list ops and runs, start ops that change nothing
	ScopeRun     = "run"     // start ops that change something (they still wait for a Yes)
	ScopeApprove = "approve" // answer a run's Yes or No on the app's behalf
)

// Statuses. The last four are terminal.
const (
	Queued      = "queued"
	Running     = "running"
	Waiting     = "waiting_for_approval"
	Stopping    = "stopping"
	Completed   = "completed"
	Failed      = "failed"
	Cancelled   = "cancelled"
	Interrupted = "interrupted"
)

// Terminal says whether a status is final.
func Terminal(status string) bool {
	switch status {
	case Completed, Failed, Cancelled, Interrupted:
		return true
	}
	return false
}

// Key is one caller's bearer key. Only its hash is kept.
type Key struct {
	Caller string
	Hash   [32]byte
	Scopes []string
}

// NewKey makes a key from a raw token.
func NewKey(caller, token string, scopes ...string) Key {
	if len(scopes) == 0 {
		scopes = []string{ScopeRead, ScopeRun}
	}
	return Key{Caller: caller, Hash: sha256.Sum256([]byte(token)), Scopes: scopes}
}

// KeysFromEnv reads one key per caller from the environment:
//
//	<PREFIX>_GATEWAY_KEY_<CALLER>=<token>
//	<PREFIX>_GATEWAY_SCOPES_<CALLER>=read,run,approve   (default read,run)
//
// The caller's name is <CALLER> in lower case. Tokens under 24 characters
// are refused, so a typo doesn't turn into a weak key.
func KeysFromEnv(prefix string) ([]Key, error) {
	return keysFrom(prefix, os.Environ())
}

func keysFrom(prefix string, env []string) ([]Key, error) {
	kp := prefix + "_GATEWAY_KEY_"
	vals := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vals[k] = v
	}
	var keys []Key
	for k, v := range vals {
		if !strings.HasPrefix(k, kp) || len(k) == len(kp) {
			continue
		}
		name := strings.ToLower(strings.TrimPrefix(k, kp))
		v = strings.TrimSpace(v)
		if len(v) < 24 {
			return nil, fmt.Errorf("%s is shorter than 24 characters; use openssl rand -hex 24", k)
		}
		scopes := []string{ScopeRead, ScopeRun}
		if s, ok := vals[prefix+"_GATEWAY_SCOPES_"+strings.TrimPrefix(k, kp)]; ok && strings.TrimSpace(s) != "" {
			scopes = nil
			for _, sc := range strings.Split(s, ",") {
				sc = strings.TrimSpace(strings.ToLower(sc))
				switch sc {
				case ScopeRead, ScopeRun, ScopeApprove:
					scopes = append(scopes, sc)
				case "":
				default:
					return nil, fmt.Errorf("%s: no scope %q (read, run, approve)", prefix+"_GATEWAY_SCOPES_"+strings.TrimPrefix(k, kp), sc)
				}
			}
		}
		keys = append(keys, NewKey(name, v, scopes...))
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Caller < keys[j].Caller })
	return keys, nil
}

// Caller is who is calling, from their key.
type Caller struct {
	Name   string   `json:"name"`
	Scopes []string `json:"scopes"`
}

// Can says whether the caller's key has a scope.
func (c Caller) Can(scope string) bool {
	for _, s := range c.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// Op is one thing a caller may start: an entry on the app's own list.
type Op struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Changes bool   `json:"changes"` // changes something: needs the run scope and the app's Yes
	Args    []Arg  `json:"args,omitempty"`
}

// Arg is one argument of an op. Every argument is a string.
type Arg struct {
	Name     string `json:"name"`
	Title    string `json:"title"`
	Required bool   `json:"required,omitempty"`
}

// Request is what a caller asks for.
type Request struct {
	Op   string            `json:"op"`
	Args map[string]string `json:"args,omitempty"`
	Note string            `json:"note,omitempty"` // why, in a sentence, for whoever says Yes
	By   string            `json:"by,omitempty"`   // the person on the caller's side, if any
}

// Backend is the app's side.
type Backend interface {
	// Ops lists what this caller may start. Only these ops run.
	Ops(c Caller) []Op
	// Check refuses a request before a run exists (unknown machine, not
	// on that machine's list...). Return a *Problem or any error.
	Check(ctx context.Context, c Caller, req Request) error
	// Do does the work in its own goroutine. ctx ends when the caller
	// stops the run or the run times out. Report progress with r.Progress,
	// and r.Wait while it waits for a Yes. Return the output, or an error:
	// Refused(...) for a No, NotAllowed(...) for an allowlist refusal.
	Do(ctx context.Context, c Caller, r *Run) (string, error)
}

// Approver is optional: a Backend that lets a key with the approve scope
// answer the app's Yes or No for a waiting run.
type Approver interface {
	Approve(ctx context.Context, c Caller, r *Run, yes bool, by string) error
}

// Problem is an error with a code on the wire.
type Problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	status  int
}

func (p *Problem) Error() string { return p.Message }

// NotAllowed: the app's allowlist says no.
func NotAllowed(format string, a ...any) error {
	return &Problem{Code: "not_allowed", Message: fmt.Sprintf(format, a...), status: 403}
}

// Refused: the person said No.
func Refused(format string, a ...any) error {
	return &Problem{Code: "refused", Message: fmt.Sprintf(format, a...), status: 409}
}

// BadArgs: the request is missing something or names something unknown.
func BadArgs(format string, a ...any) error {
	return &Problem{Code: "bad_args", Message: fmt.Sprintf(format, a...), status: 400}
}

// Approval is what a waiting run waits on.
type Approval struct {
	ID    string `json:"id"`              // the app's own id (a proposal, a pending fix)
	Text  string `json:"text"`            // what will happen, in plain words
	Where string `json:"where,omitempty"` // where a person can answer it (a page URL)
}

// RunError is a failed or cancelled run's reason.
type RunError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Event is one line of a run's story.
type Event struct {
	Seq   int            `json:"seq"`
	Event string         `json:"event"`
	RunID string         `json:"run_id"`
	At    int64          `json:"at"` // unix ms
	Data  map[string]any `json:"data,omitempty"`
}

// Run is one started op.
type Run struct {
	Object    string            `json:"object"` // "run"
	ID        string            `json:"run_id"`
	App       string            `json:"app"`
	Caller    string            `json:"caller"`
	Op        string            `json:"op"`
	Args      map[string]string `json:"args,omitempty"`
	Note      string            `json:"note,omitempty"`
	By        string            `json:"by,omitempty"`
	Changes   bool              `json:"changes"`
	Status    string            `json:"status"`
	Created   int64             `json:"created_at"` // unix ms
	Updated   int64             `json:"updated_at"`
	Output    string            `json:"output,omitempty"`
	Error     *RunError         `json:"error,omitempty"`
	Approval  *Approval         `json:"approval,omitempty"`
	LastEvent string            `json:"last_event,omitempty"`

	g      *Gateway
	idem   string
	fprint string
	cancel context.CancelFunc
	events []Event
	seq    int
	notify chan struct{} // closed and replaced on every event
}

// Progress adds a progress line to the run.
func (r *Run) Progress(text string) {
	r.g.emit(r, "run.progress", map[string]any{"text": text})
}

// Wait marks the run as waiting for a Yes, and tells the caller what on.
func (r *Run) Wait(a Approval) {
	r.g.mu.Lock()
	r.Approval = &a
	r.g.mu.Unlock()
	r.g.setStatus(r, Waiting, "approval.request", map[string]any{"approval": a})
}

// Pending is what the run waits on, or nil.
func (r *Run) Pending() *Approval {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	if r.Approval == nil {
		return nil
	}
	a := *r.Approval
	return &a
}

// Resume marks a waiting run as running again after the Yes.
func (r *Run) Resume(yes bool, by string) {
	r.g.setStatus(r, Running, "approval.resolved", map[string]any{"yes": yes, "by": by})
}

// Options tunes a Gateway.
type Options struct {
	App       string        // "auto", "titan", "overseer"
	Keep      int           // finished runs kept in memory (default 200)
	MaxActive int           // unfinished runs per caller (default 8)
	Timeout   time.Duration // a run's longest life, waiting included (default 24h)
	Keepalive time.Duration // SSE comment interval (default 15s)
}

// Gateway serves the contract for one app.
type Gateway struct {
	opt  Options
	keys []Key
	be   Backend

	mu   sync.Mutex
	runs map[string]*Run
	ord  []string // run ids, oldest first
	idem map[string]string
	base context.Context
}

// New makes a gateway. With no keys it answers 404 to everything, so an
// app that sets no keys has no gateway at all.
func New(opt Options, keys []Key, be Backend) *Gateway {
	if opt.Keep <= 0 {
		opt.Keep = 200
	}
	if opt.MaxActive <= 0 {
		opt.MaxActive = 8
	}
	if opt.Timeout <= 0 {
		opt.Timeout = 24 * time.Hour
	}
	if opt.Keepalive <= 0 {
		opt.Keepalive = 15 * time.Second
	}
	return &Gateway{opt: opt, keys: keys, be: be, runs: map[string]*Run{}, idem: map[string]string{}, base: context.Background()}
}

// On says whether any key is set.
func (g *Gateway) On() bool { return g != nil && len(g.keys) > 0 }

// Shutdown ends every unfinished run as interrupted.
func (g *Gateway) Shutdown() {
	g.mu.Lock()
	var live []*Run
	for _, r := range g.runs {
		if !Terminal(r.Status) {
			live = append(live, r)
		}
	}
	g.mu.Unlock()
	for _, r := range live {
		g.finish(r, Interrupted, "", &RunError{Code: "shutdown", Message: g.opt.App + " is shutting down"})
		if r.cancel != nil {
			r.cancel()
		}
	}
}

// Register adds the routes to a mux.
func (g *Gateway) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/ops", g.auth(ScopeRead, g.listOps))
	mux.HandleFunc("GET /v1/runs", g.auth(ScopeRead, g.listRuns))
	mux.HandleFunc("POST /v1/runs", g.auth("", g.create))
	mux.HandleFunc("GET /v1/runs/{id}", g.auth(ScopeRead, g.get))
	mux.HandleFunc("GET /v1/runs/{id}/events", g.auth(ScopeRead, g.events))
	mux.HandleFunc("POST /v1/runs/{id}/stop", g.auth("", g.stop))
	mux.HandleFunc("POST /v1/runs/{id}/approval", g.auth(ScopeApprove, g.approval))
}

type handler func(w http.ResponseWriter, r *http.Request, c Caller)

func (g *Gateway) auth(scope string, next handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !g.On() {
			http.NotFound(w, r)
			return
		}
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || strings.TrimSpace(tok) == "" {
			problem(w, &Problem{Code: "unauthorized", Message: "send your gateway key as Authorization: Bearer <key>", status: 401})
			return
		}
		h := sha256.Sum256([]byte(strings.TrimSpace(tok)))
		var c *Caller
		for _, k := range g.keys {
			if subtle.ConstantTimeCompare(h[:], k.Hash[:]) == 1 {
				c = &Caller{Name: k.Caller, Scopes: k.Scopes}
			}
		}
		if c == nil {
			problem(w, &Problem{Code: "unauthorized", Message: "that gateway key isn't known here", status: 401})
			return
		}
		if scope != "" && !c.Can(scope) {
			problem(w, &Problem{Code: "forbidden", Message: fmt.Sprintf("the %s key has no %s scope", c.Name, scope), status: 403})
			return
		}
		next(w, r, *c)
	}
}

func (g *Gateway) listOps(w http.ResponseWriter, r *http.Request, c Caller) {
	ops := g.be.Ops(c)
	if ops == nil {
		ops = []Op{}
	}
	writeJSON(w, 200, map[string]any{"contract": Contract, "app": g.opt.App, "caller": c, "ops": ops})
}

func (g *Gateway) find(c Caller, req Request) (Op, bool) {
	for _, o := range g.be.Ops(c) {
		if o.Name == req.Op {
			return o, true
		}
	}
	return Op{}, false
}

func (g *Gateway) create(w http.ResponseWriter, r *http.Request, c Caller) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10+1))
	if err != nil || len(body) > 64<<10 {
		problem(w, BadArgs("send a JSON body under 64 KB"))
		return
	}
	var req Request
	if err := json.Unmarshal(body, &req); err != nil || strings.TrimSpace(req.Op) == "" {
		problem(w, BadArgs(`send {"op": "...", "args": {...}}`))
		return
	}
	op, ok := g.find(c, req)
	if !ok {
		problem(w, &Problem{Code: "unknown_op", Message: fmt.Sprintf("%s has no op %q for %s; GET /v1/ops lists them", g.opt.App, req.Op, c.Name), status: 404})
		return
	}
	need := ScopeRead
	if op.Changes {
		need = ScopeRun
	}
	if !c.Can(need) {
		problem(w, &Problem{Code: "forbidden", Message: fmt.Sprintf("%s changes something, and the %s key has no run scope", op.Name, c.Name), status: 403})
		return
	}
	known := map[string]bool{}
	for _, a := range op.Args {
		known[a.Name] = true
		if a.Required && strings.TrimSpace(req.Args[a.Name]) == "" {
			problem(w, BadArgs("%s needs %q", op.Name, a.Name))
			return
		}
	}
	for k := range req.Args {
		if !known[k] {
			problem(w, BadArgs("%s takes no %q", op.Name, k))
			return
		}
	}
	idem := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(idem) > 255 {
		problem(w, BadArgs("Idempotency-Key is longer than 255 characters"))
		return
	}
	fp := fingerprint(req)
	if idem != "" {
		g.mu.Lock()
		id, seen := g.idem[c.Name+"\x00"+idem]
		var prev *Run
		if seen {
			prev = g.runs[id]
		}
		g.mu.Unlock()
		if prev != nil {
			if prev.fprint != fp {
				problem(w, &Problem{Code: "idempotency_key_conflict", Message: "that Idempotency-Key was already used for a different request", status: 409})
				return
			}
			w.Header().Set("Idempotency-Replayed", "true")
			writeJSON(w, 202, g.snapshot(prev))
			return
		}
	}
	if err := g.be.Check(r.Context(), c, req); err != nil {
		problem(w, err)
		return
	}
	g.mu.Lock()
	active := 0
	for _, x := range g.runs {
		if x.Caller == c.Name && !Terminal(x.Status) {
			active++
		}
	}
	if active >= g.opt.MaxActive {
		g.mu.Unlock()
		problem(w, &Problem{Code: "too_many_runs", Message: fmt.Sprintf("%s already has %d unfinished runs here; wait or stop one", c.Name, active), status: 429})
		return
	}
	now := time.Now().UnixMilli()
	ctx, cancel := context.WithTimeout(g.base, g.opt.Timeout)
	run := &Run{Object: "run", ID: newID(), App: g.opt.App, Caller: c.Name, Op: op.Name, Args: req.Args, Note: trim(req.Note, 500), By: trim(req.By, 80),
		Changes: op.Changes, Status: Queued, Created: now, Updated: now, g: g, idem: idem, fprint: fp, notify: make(chan struct{}), cancel: cancel}
	g.runs[run.ID] = run
	g.ord = append(g.ord, run.ID)
	if idem != "" {
		g.idem[c.Name+"\x00"+idem] = run.ID
	}
	g.pruneLocked()
	g.mu.Unlock()
	g.emit(run, "run.queued", map[string]any{"op": op.Name})
	go g.do(ctx, c, run)
	writeJSON(w, 202, g.snapshot(run))
}

func (g *Gateway) do(ctx context.Context, c Caller, r *Run) {
	defer r.cancel()
	defer func() {
		if p := recover(); p != nil {
			g.finish(r, Failed, "", &RunError{Code: "failed", Message: fmt.Sprintf("%s broke while running this: %v", g.opt.App, p)})
		}
	}()
	g.setStatus(r, Running, "run.started", nil)
	out, err := g.be.Do(ctx, c, r)
	switch {
	case err == nil:
		g.finish(r, Completed, out, nil)
	case g.statusOf(r) == Stopping || errors.Is(ctx.Err(), context.Canceled):
		g.finish(r, Cancelled, out, &RunError{Code: "stopped", Message: "stopped by " + c.Name})
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		g.finish(r, Failed, out, &RunError{Code: "timeout", Message: fmt.Sprintf("ran out of time (%s)", g.opt.Timeout)})
	default:
		var p *Problem
		if errors.As(err, &p) {
			st := Failed
			if p.Code == "refused" {
				st = Cancelled
			}
			g.finish(r, st, out, &RunError{Code: p.Code, Message: p.Message})
			return
		}
		g.finish(r, Failed, out, &RunError{Code: "failed", Message: err.Error()})
	}
}

func (g *Gateway) statusOf(r *Run) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return r.Status
}

func (g *Gateway) setStatus(r *Run, status, event string, data map[string]any) {
	g.mu.Lock()
	if Terminal(r.Status) || (r.Status == Stopping && status != Stopping) {
		g.mu.Unlock()
		return
	}
	r.Status = status
	if status != Waiting {
		r.Approval = nil
	}
	g.mu.Unlock()
	g.emit(r, event, data)
}

func (g *Gateway) finish(r *Run, status, out string, e *RunError) {
	g.mu.Lock()
	if Terminal(r.Status) {
		g.mu.Unlock()
		return
	}
	r.Status, r.Output, r.Error, r.Approval = status, trim(out, 64<<10), e, nil
	g.mu.Unlock()
	data := map[string]any{}
	if out != "" {
		data["output"] = r.Output
	}
	if e != nil {
		data["error"] = e
	}
	g.emit(r, "run."+status, data)
}

func (g *Gateway) emit(r *Run, name string, data map[string]any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r.seq++
	now := time.Now().UnixMilli()
	r.events = append(r.events, Event{Seq: r.seq, Event: name, RunID: r.ID, At: now, Data: data})
	if len(r.events) > 500 { // keep the first (run.queued) and the latest
		r.events = append(r.events[:1], r.events[len(r.events)-499:]...)
	}
	r.Updated, r.LastEvent = now, name
	close(r.notify)
	r.notify = make(chan struct{})
}

func (g *Gateway) pruneLocked() {
	for len(g.ord) > g.opt.Keep {
		dropped := false
		for i, id := range g.ord {
			if r := g.runs[id]; r == nil || Terminal(r.Status) {
				if r != nil && r.idem != "" {
					delete(g.idem, r.Caller+"\x00"+r.idem)
				}
				delete(g.runs, id)
				g.ord = append(g.ord[:i], g.ord[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			return
		}
	}
}

func (g *Gateway) snapshot(r *Run) Run {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := *r
	s.events, s.notify, s.cancel, s.g = nil, nil, nil, nil
	return s
}

func (g *Gateway) owned(w http.ResponseWriter, r *http.Request, c Caller) *Run {
	g.mu.Lock()
	run := g.runs[r.PathValue("id")]
	g.mu.Unlock()
	if run == nil || run.Caller != c.Name { // another caller's run doesn't exist for you
		problem(w, &Problem{Code: "run_not_found", Message: "no run " + r.PathValue("id") + " (runs live in memory and go when " + g.opt.App + " restarts)", status: 404})
		return nil
	}
	return run
}

func (g *Gateway) get(w http.ResponseWriter, r *http.Request, c Caller) {
	if run := g.owned(w, r, c); run != nil {
		writeJSON(w, 200, g.snapshot(run))
	}
}

func (g *Gateway) listRuns(w http.ResponseWriter, r *http.Request, c Caller) {
	want := r.URL.Query().Get("status")
	g.mu.Lock()
	var ids []string
	for i := len(g.ord) - 1; i >= 0 && len(ids) < 100; i-- {
		x := g.runs[g.ord[i]]
		if x != nil && x.Caller == c.Name && (want == "" || x.Status == want || (want == "active" && !Terminal(x.Status))) {
			ids = append(ids, x.ID)
		}
	}
	g.mu.Unlock()
	out := []Run{}
	for _, id := range ids {
		g.mu.Lock()
		x := g.runs[id]
		g.mu.Unlock()
		if x != nil {
			out = append(out, g.snapshot(x))
		}
	}
	writeJSON(w, 200, map[string]any{"runs": out})
}

func (g *Gateway) stop(w http.ResponseWriter, r *http.Request, c Caller) {
	run := g.owned(w, r, c)
	if run == nil {
		return
	}
	if !c.Can(ScopeRead) && !c.Can(ScopeRun) {
		problem(w, &Problem{Code: "forbidden", Message: "the " + c.Name + " key can't stop runs", status: 403})
		return
	}
	if st := g.statusOf(run); Terminal(st) {
		writeJSON(w, 200, g.snapshot(run))
		return
	}
	g.setStatus(run, Stopping, "run.stopping", nil)
	run.cancel()
	// Give Do a moment to notice, so the answer usually shows the end.
	g.mu.Lock()
	ch := run.notify
	g.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
	}
	writeJSON(w, 200, g.snapshot(run))
}

func (g *Gateway) approval(w http.ResponseWriter, r *http.Request, c Caller) {
	run := g.owned(w, r, c)
	if run == nil {
		return
	}
	ap, ok := g.be.(Approver)
	if !ok {
		problem(w, &Problem{Code: "not_allowed", Message: g.opt.App + " only takes a Yes on its own page", status: 403})
		return
	}
	var b struct {
		Choice string `json:"choice"`
		By     string `json:"by"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&b); err != nil {
		problem(w, BadArgs(`send {"choice": "yes" or "no", "by": "who said it"}`))
		return
	}
	var yes bool
	switch strings.ToLower(b.Choice) {
	case "yes", "once", "approve":
		yes = true
	case "no", "deny":
	default:
		problem(w, BadArgs(`choice is "yes" or "no"`))
		return
	}
	if g.statusOf(run) != Waiting {
		problem(w, &Problem{Code: "run_not_waiting", Message: "that run isn't waiting for a Yes (it is " + g.statusOf(run) + ")", status: 409})
		return
	}
	by := trim(b.By, 80)
	if by == "" {
		by = c.Name
	}
	if err := ap.Approve(r.Context(), c, run, yes, by); err != nil {
		problem(w, err)
		return
	}
	writeJSON(w, 200, g.snapshot(run))
}

// events streams a run's events as SSE. It replays what the caller missed
// (Last-Event-ID or ?after=) and ends after the terminal event.
func (g *Gateway) events(w http.ResponseWriter, r *http.Request, c Caller) {
	run := g.owned(w, r, c)
	if run == nil {
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		problem(w, &Problem{Code: "no_stream", Message: "this server can't stream; poll GET /v1/runs/{id}", status: 500})
		return
	}
	after, _ := strconv.Atoi(firstOf(r.Header.Get("Last-Event-ID"), r.URL.Query().Get("after")))
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	io.WriteString(w, ": open\n\n")
	fl.Flush()
	tick := time.NewTicker(g.opt.Keepalive)
	defer tick.Stop()
	for {
		g.mu.Lock()
		var send []Event
		for _, e := range run.events {
			if e.Seq > after {
				send = append(send, e)
			}
		}
		done := Terminal(run.Status)
		ch := run.notify
		g.mu.Unlock()
		for _, e := range send {
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", e.Seq, e.Event, b)
			after = e.Seq
		}
		fl.Flush()
		if done {
			return
		}
		select {
		case <-ch:
		case <-tick.C:
			io.WriteString(w, ": keepalive\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

func fingerprint(req Request) string {
	b, _ := json.Marshal(req) // map keys marshal sorted
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func newID() string {
	b := make([]byte, 12)
	rand.Read(b)
	return "run_" + hex.EncodeToString(b)
}

func trim(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func firstOf(s ...string) string {
	for _, x := range s {
		if strings.TrimSpace(x) != "" {
			return strings.TrimSpace(x)
		}
	}
	return ""
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, err error) {
	var p *Problem
	if !errors.As(err, &p) {
		p = &Problem{Code: "bad_request", Message: err.Error(), status: 400}
	}
	st := p.status
	if st == 0 {
		st = 400
	}
	writeJSON(w, st, map[string]any{"error": p})
}
