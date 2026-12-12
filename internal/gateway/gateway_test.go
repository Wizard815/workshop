package gateway

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeBackend: "look" changes nothing; "fix" waits for a Yes; "slow" runs
// until stopped; "boom" fails.
type fakeBackend struct {
	mu      sync.Mutex
	answers map[string]chan bool
}

func (f *fakeBackend) Ops(c Caller) []Op {
	return []Op{
		{Name: "look", Title: "Look", Args: []Arg{{Name: "machine", Required: true}}},
		{Name: "fix", Title: "Fix", Changes: true, Args: []Arg{{Name: "machine", Required: true}}},
		{Name: "slow", Title: "Slow"},
		{Name: "boom", Title: "Boom"},
	}
}

func (f *fakeBackend) Check(ctx context.Context, c Caller, req Request) error {
	if m := req.Args["machine"]; m == "ghost" {
		return NotAllowed("no machine called ghost")
	}
	return nil
}

func (f *fakeBackend) Do(ctx context.Context, c Caller, r *Run) (string, error) {
	switch r.Op {
	case "look":
		r.Progress("looking")
		return "all fine on " + r.Args["machine"], nil
	case "fix":
		ch := make(chan bool, 1)
		f.mu.Lock()
		f.answers[r.ID] = ch
		f.mu.Unlock()
		r.Wait(Approval{ID: "p_1", Text: "restart something"})
		select {
		case yes := <-ch:
			if !yes {
				return "", Refused("said No")
			}
			r.Resume(true, "wizard")
			return "restarted", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	case "slow":
		<-ctx.Done()
		return "", ctx.Err()
	}
	return "", errors.New("it broke")
}

func (f *fakeBackend) Approve(ctx context.Context, c Caller, r *Run, yes bool, by string) error {
	f.mu.Lock()
	ch := f.answers[r.ID]
	f.mu.Unlock()
	if ch == nil {
		return BadArgs("nothing waiting")
	}
	ch <- yes
	return nil
}

const (
	tokA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tokB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tokR = "rrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrr"
)

func setup(t *testing.T) (*Gateway, *httptest.Server) {
	t.Helper()
	g := New(Options{App: "test", Keepalive: 50 * time.Millisecond}, []Key{
		NewKey("alpha", tokA, ScopeRead, ScopeRun, ScopeApprove),
		NewKey("beta", tokB),
		NewKey("reader", tokR, ScopeRead),
	}, &fakeBackend{answers: map[string]chan bool{}})
	mux := http.NewServeMux()
	g.Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return g, srv
}

func client(srv *httptest.Server, tok string) *Client {
	return &Client{BaseURL: srv.URL, Key: tok}
}

func wait(t *testing.T, c *Client, id string, want string) Run {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		r, err := c.Get(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if r.Status == want {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s is %s, want %s", id, r.Status, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func code(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return ""
}

func TestGateway_NoKeysNoGateway(t *testing.T) {
	g := New(Options{App: "test"}, nil, &fakeBackend{})
	mux := http.NewServeMux()
	g.Register(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/ops", nil))
	if rec.Code != 404 {
		t.Fatalf("got %d, want 404 with no keys", rec.Code)
	}
}

func TestGateway_Auth(t *testing.T) {
	_, srv := setup(t)
	if _, err := client(srv, "wrong-wrong-wrong-wrong-wrong").Ops(context.Background()); code(err) != "unauthorized" {
		t.Fatalf("wrong key: %v", err)
	}
	o, err := client(srv, tokB).Ops(context.Background())
	if err != nil || o.Contract != Contract || o.App != "test" || o.Caller.Name != "beta" || len(o.Ops) != 4 {
		t.Fatalf("ops: %+v %v", o, err)
	}
}

func TestGateway_LookCompletesAndStreams(t *testing.T) {
	_, srv := setup(t)
	c := client(srv, tokB)
	r, err := c.Start(context.Background(), Request{Op: "look", Args: map[string]string{"machine": "pc"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := c.Follow(ctx, r.ID, 0, func(e Event) bool { names = append(names, e.Event); return true }); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(names, ",")
	if got != "run.queued,run.started,run.progress,run.completed" {
		t.Fatalf("events %s", got)
	}
	done := wait(t, c, r.ID, Completed)
	if done.Output != "all fine on pc" {
		t.Fatalf("output %q", done.Output)
	}
	// Replay after seq 2 skips what the caller saw.
	names = nil
	c.Follow(ctx, r.ID, 2, func(e Event) bool { names = append(names, e.Event); return true })
	if strings.Join(names, ",") != "run.progress,run.completed" {
		t.Fatalf("replay %v", names)
	}
}

func TestGateway_ChecksBeforeRun(t *testing.T) {
	_, srv := setup(t)
	c := client(srv, tokB)
	ctx := context.Background()
	if _, err := c.Start(ctx, Request{Op: "shell"}, ""); code(err) != "unknown_op" {
		t.Fatalf("unknown op: %v", err)
	}
	if _, err := c.Start(ctx, Request{Op: "look"}, ""); code(err) != "bad_args" {
		t.Fatalf("missing arg: %v", err)
	}
	if _, err := c.Start(ctx, Request{Op: "look", Args: map[string]string{"machine": "pc", "cmd": "rm"}}, ""); code(err) != "bad_args" {
		t.Fatalf("extra arg: %v", err)
	}
	if _, err := c.Start(ctx, Request{Op: "look", Args: map[string]string{"machine": "ghost"}}, ""); code(err) != "not_allowed" {
		t.Fatalf("allowlist: %v", err)
	}
}

func TestGateway_ScopesGuardChangesAndYes(t *testing.T) {
	_, srv := setup(t)
	ctx := context.Background()
	reader := client(srv, tokR)
	if _, err := reader.Start(ctx, Request{Op: "fix", Args: map[string]string{"machine": "pc"}}, ""); code(err) != "forbidden" {
		t.Fatalf("reader started a fix: %v", err)
	}
	if _, err := reader.Start(ctx, Request{Op: "look", Args: map[string]string{"machine": "pc"}}, ""); err != nil {
		t.Fatalf("reader can look: %v", err)
	}
	beta := client(srv, tokB)
	r, err := beta.Start(ctx, Request{Op: "fix", Args: map[string]string{"machine": "pc"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	w := wait(t, beta, r.ID, Waiting)
	if w.Approval == nil || w.Approval.ID != "p_1" {
		t.Fatalf("approval %+v", w.Approval)
	}
	if _, err := beta.Answer(ctx, r.ID, true, "beta"); code(err) != "forbidden" {
		t.Fatalf("beta has no approve scope but answered: %v", err)
	}
	// Another caller can't see or answer beta's run.
	if _, err := client(srv, tokA).Answer(ctx, r.ID, true, "alpha"); code(err) != "run_not_found" {
		t.Fatalf("alpha answered beta's run: %v", err)
	}
	beta.Stop(ctx, r.ID)
	wait(t, beta, r.ID, Cancelled)
}

func TestGateway_ApproveAndRefuse(t *testing.T) {
	_, srv := setup(t)
	ctx := context.Background()
	a := client(srv, tokA)
	r, _ := a.Start(ctx, Request{Op: "fix", Args: map[string]string{"machine": "pc"}, By: "wizard"}, "")
	wait(t, a, r.ID, Waiting)
	if _, err := a.Answer(ctx, r.ID, true, "wizard"); err != nil {
		t.Fatal(err)
	}
	if d := wait(t, a, r.ID, Completed); d.Output != "restarted" {
		t.Fatalf("output %q", d.Output)
	}
	r2, _ := a.Start(ctx, Request{Op: "fix", Args: map[string]string{"machine": "pc"}}, "")
	wait(t, a, r2.ID, Waiting)
	a.Answer(ctx, r2.ID, false, "wizard")
	if d := wait(t, a, r2.ID, Cancelled); d.Error == nil || d.Error.Code != "refused" {
		t.Fatalf("refused run: %+v", d.Error)
	}
	if _, err := a.Answer(ctx, r2.ID, true, "wizard"); code(err) != "run_not_waiting" {
		t.Fatalf("answered a finished run: %v", err)
	}
}

func TestGateway_StopFailAndIdempotency(t *testing.T) {
	_, srv := setup(t)
	ctx := context.Background()
	c := client(srv, tokB)
	r, _ := c.Start(ctx, Request{Op: "slow"}, "k1")
	again, err := c.Start(ctx, Request{Op: "slow"}, "k1")
	if err != nil || again.ID != r.ID {
		t.Fatalf("replay gave %s (%v), want %s", again.ID, err, r.ID)
	}
	if _, err := c.Start(ctx, Request{Op: "boom"}, "k1"); code(err) != "idempotency_key_conflict" {
		t.Fatalf("conflict: %v", err)
	}
	s, err := c.Stop(ctx, r.ID)
	if err != nil || s.Status != Cancelled || s.Error.Code != "stopped" {
		t.Fatalf("stop: %+v %v", s, err)
	}
	b, _ := c.Start(ctx, Request{Op: "boom"}, "")
	if d := wait(t, c, b.ID, Failed); d.Error.Message != "it broke" {
		t.Fatalf("fail: %+v", d.Error)
	}
	rs, _ := c.List(ctx, "")
	if len(rs) != 2 || rs[0].ID != b.ID {
		t.Fatalf("list %+v", rs)
	}
	if rs, _ := client(srv, tokA).List(ctx, ""); len(rs) != 0 {
		t.Fatalf("alpha sees beta's runs: %d", len(rs))
	}
}

func TestGateway_ActiveLimitAndShutdown(t *testing.T) {
	g, srv := setup(t)
	g.opt.MaxActive = 2
	ctx := context.Background()
	c := client(srv, tokB)
	r1, _ := c.Start(ctx, Request{Op: "slow"}, "")
	c.Start(ctx, Request{Op: "slow"}, "")
	if _, err := c.Start(ctx, Request{Op: "slow"}, ""); code(err) != "too_many_runs" {
		t.Fatalf("limit: %v", err)
	}
	g.Shutdown()
	if d := wait(t, c, r1.ID, Interrupted); d.Error.Code != "shutdown" {
		t.Fatalf("shutdown: %+v", d.Error)
	}
}

func TestGateway_KeysFromEnv(t *testing.T) {
	keys, err := keysFrom("AUTO", []string{
		"AUTO_GATEWAY_KEY_TITAN=" + tokA,
		"AUTO_GATEWAY_SCOPES_TITAN=read, run,approve",
		"AUTO_GATEWAY_KEY_HERMES=" + tokB,
		"AUTO_OTHER=x",
	})
	if err != nil || len(keys) != 2 || keys[0].Caller != "hermes" || len(keys[0].Scopes) != 2 || keys[1].Caller != "titan" || len(keys[1].Scopes) != 3 {
		t.Fatalf("%+v %v", keys, err)
	}
	if _, err := keysFrom("AUTO", []string{"AUTO_GATEWAY_KEY_X=short"}); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := keysFrom("AUTO", []string{"AUTO_GATEWAY_KEY_X=" + tokA, "AUTO_GATEWAY_SCOPES_X=root"}); err == nil {
		t.Fatal("unknown scope accepted")
	}
}
