package shop

import (
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wizard815/workshop/internal/gateway"
)

//go:embed page.html
var pageHTML []byte

// Web serves the dashboard, /api, /mcp, the run gateway (/v1) and the
// runners' one-off links (/job) behind keys.
type Web struct {
	S  *Shop
	GW *gateway.Gateway

	mu       sync.Mutex
	sessions map[string]time.Time
}

const cookieName = "workshop_session"

// who is the caller of a request: an app key, the owner's key or the
// dashboard login. read is true for the read-only key (Overseer).
func (w *Web) who(r *http.Request) (c Caller, read bool, ok bool) {
	cfg := w.S.cfg
	if cfg.Open {
		return Caller{Name: "owner", Owner: true}, false, true
	}
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		t := strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		if cfg.ReadToken != "" && subtle.ConstantTimeCompare([]byte(t), []byte(cfg.ReadToken)) == 1 {
			return Caller{Name: "reader"}, true, true
		}
		c, ok := w.S.Caller(t)
		return c, false, ok
	}
	if ck, err := r.Cookie(cookieName); err == nil {
		w.mu.Lock()
		exp, ok := w.sessions[ck.Value]
		w.mu.Unlock()
		if ok && time.Now().Before(exp) {
			return Caller{Name: "owner", Owner: true}, false, true
		}
	}
	return Caller{}, false, false
}

type handler func(rw http.ResponseWriter, r *http.Request, c Caller, read bool)

// need: "read" lets the read key in; "act" needs a caller key or the owner.
func (w *Web) need(level string, h handler) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		c, read, ok := w.who(r)
		if !ok {
			rw.Header().Set("WWW-Authenticate", `Bearer realm="workshop"`)
			fail(rw, 401, "send Authorization: Bearer <your Workshop key>, or log in on the dashboard")
			return
		}
		if level == "act" && read {
			fail(rw, 403, "the read key only reads")
			return
		}
		h(rw, r, c, read)
	}
}

// sees says whether a caller may see a run: its own, or everything for the
// owner and the read key.
func sees(c Caller, read bool, r Run) bool { return c.Owner || read || r.Caller == c.Name }

func (w *Web) run(rw http.ResponseWriter, r *http.Request, c Caller, read bool) (Run, bool) {
	run, ok := w.S.Get(r.PathValue("id"))
	if !ok || !sees(c, read, run) {
		fail(rw, 404, "no such run")
		return Run{}, false
	}
	return run, true
}

// port passes a request (websockets too) to one of a workspace's ports.
func (w *Web) port(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
	run, ok := w.run(rw, r, c, read)
	if !ok {
		return
	}
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil {
		fail(rw, 404, "no such port")
		return
	}
	if err := w.S.PortOpen(r.Context(), run.ID, port); err != nil {
		fail(rw, 409, err.Error())
		return
	}
	// The app inside decides about framing (noVNC is shown in a frame).
	rw.Header().Del("X-Frame-Options")
	w.S.portProxy().ServeHTTP(rw, r)
}

// Handler is every route.
func (w *Web) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		rw.Header().Set("Cache-Control", "no-store")
		_, _ = rw.Write(pageHTML)
	})
	mux.HandleFunc("GET /runs/{id}", func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = rw.Write(pageHTML)
	})
	mux.HandleFunc("GET /health", func(rw http.ResponseWriter, r *http.Request) { _, _ = rw.Write([]byte("ok\n")) })
	mux.HandleFunc("POST /login", w.login)
	mux.HandleFunc("POST /logout", func(rw http.ResponseWriter, r *http.Request) {
		if ck, err := r.Cookie(cookieName); err == nil {
			w.mu.Lock()
			delete(w.sessions, ck.Value)
			w.mu.Unlock()
		}
		http.SetCookie(rw, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1})
		rw.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/mcp", w.need("act", (&MCP{S: w.S}).serve))
	w.nodeRoutes(mux)
	mux.HandleFunc("GET /api/nodes", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		writeJSON(rw, map[string]any{"nodes": w.S.Nodes()})
	}))
	if w.GW != nil {
		w.GW.Register(mux)
	}

	mux.HandleFunc("GET /api/me", func(rw http.ResponseWriter, r *http.Request) {
		c, read, ok := w.who(r)
		writeJSON(rw, map[string]any{"signed_in": ok, "caller": c.Name, "owner": c.Owner, "read_only": read, "open": w.S.cfg.Open})
	})
	// Callers made on the dashboard, and apps pairing for a key (callers.go). Owner only, except the pairing ask and poll.
	owner := func(h handler) http.HandlerFunc {
		return w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
			if !c.Owner {
				fail(rw, 403, "only Workshop's owner manages callers")
				return
			}
			h(rw, r, c, read)
		})
	}
	readIn := func(rw http.ResponseWriter, r *http.Request, v any) bool {
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 64<<10)).Decode(v); err != nil {
			fail(rw, 400, "send a JSON request: "+err.Error())
			return false
		}
		return true
	}
	mux.HandleFunc("GET /api/callers", owner(func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		writeJSON(rw, map[string]any{"callers": w.S.CallerList(), "presets": CallerPresets, "waiting": w.S.PairList(), "mcp_url": strings.TrimRight(w.S.cfg.PublicURL, "/") + "/mcp", "url": strings.TrimRight(w.S.cfg.PublicURL, "/")})
	}))
	mux.HandleFunc("POST /api/callers", owner(func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		var in CallerInput
		if !readIn(rw, r, &in) {
			return
		}
		v, key, err := w.S.AddCaller(in)
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"caller": v, "key": key, "note": "the key is shown this once; Workshop keeps only its hash"})
	}))
	mux.HandleFunc("PATCH /api/callers/{name}", owner(func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		var in CallerInput
		if !readIn(rw, r, &in) {
			return
		}
		if err := w.S.ChangeCaller(r.PathValue("name"), in); err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"ok": true})
	}))
	mux.HandleFunc("POST /api/callers/{name}/rotate", owner(func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		key, err := w.S.RotateCaller(r.PathValue("name"))
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"key": key, "note": "the old key stopped working; this one is shown once"})
	}))
	mux.HandleFunc("DELETE /api/callers/{name}", owner(func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		if err := w.S.RemoveCaller(r.PathValue("name")); err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"ok": true})
	}))
	mux.HandleFunc("POST /api/pair", func(rw http.ResponseWriter, r *http.Request) {
		var in struct{ Name, App, Limits string }
		if !readIn(rw, r, &in) {
			return
		}
		from, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			from = r.RemoteAddr
		}
		code, poll, exp, err := w.S.PairAsk(in.Name, in.App, in.Limits, from)
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"code": code, "poll": poll, "expires": exp, "next": "show the code; the owner says Yes on Workshop's Callers card; then GET /api/pair/<poll> gives the key once"})
	})
	mux.HandleFunc("GET /api/pair/{poll}", func(rw http.ResponseWriter, r *http.Request) {
		writeJSON(rw, w.S.PairPoll(r.PathValue("poll")))
	})
	mux.HandleFunc("POST /api/pairs/{code}/{answer}", owner(func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		ans := r.PathValue("answer")
		if ans != "yes" && ans != "no" {
			fail(rw, 404, "answer yes or no")
			return
		}
		var in CallerInput
		if r.ContentLength != 0 && !readIn(rw, r, &in) {
			return
		}
		v, err := w.S.PairAnswer(r.PathValue("code"), ans == "yes", in)
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"ok": true, "caller": v})
	}))
	mux.HandleFunc("GET /api/info", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		writeJSON(rw, w.S.Info(c))
	}))
	mux.HandleFunc("GET /api/gpus", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		writeJSON(rw, w.S.GPUs(c))
	}))
	mux.HandleFunc("GET /api/limits", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		writeJSON(rw, map[string]any{"caller": c.Name, "owner": c.Owner, "limits": c.Limits})
	}))
	mux.HandleFunc("GET /api/tests", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		ts, err := w.S.Tests(r.Context())
		if err != nil {
			fail(rw, 502, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"tests": ts})
	}))
	mux.HandleFunc("GET /api/runs", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit <= 0 || limit > 1000 {
			limit = 200
		}
		since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
		who := c.Name
		if c.Owner || read {
			who = q.Get("caller")
		}
		runs := w.S.List(who, limit, since)
		out := make([]map[string]any, 0, len(runs))
		for _, run := range runs {
			out = append(out, listed(run))
		}
		writeJSON(rw, map[string]any{"runs": out, "budget": w.S.Budget()})
	}))
	mux.HandleFunc("POST /api/runs", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		var in struct {
			Spec
			Wait int `json:"wait"` // seconds to wait for the end (or for a workspace to be ready); 0 = answer now
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 48<<20)).Decode(&in); err != nil {
			fail(rw, 400, "send a JSON request: "+err.Error())
			return
		}
		run, err := w.S.Submit(r.Context(), c, in.Spec)
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		if in.Wait > 0 {
			if in.Wait > 1800 {
				in.Wait = 1800
			}
			run = w.S.Wait(r.Context(), run.ID, time.Duration(in.Wait)*time.Second)
		}
		writeJSON(rw, w.S.detail(run))
	}))
	mux.HandleFunc("GET /api/runs/{id}", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		if wait, _ := strconv.Atoi(r.URL.Query().Get("wait")); wait > 0 {
			if wait > 600 {
				wait = 600
			}
			run = w.S.Wait(r.Context(), run.ID, time.Duration(wait)*time.Second)
		}
		writeJSON(rw, w.S.detail(run))
	}))
	mux.HandleFunc("GET /api/schedules", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		xs, err := w.S.Schedules(c, read)
		if err != nil {
			fail(rw, 500, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"schedules": xs, "time_zone": w.S.loc().String()})
	}))
	mux.HandleFunc("POST /api/schedules", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		var in ScheduleIn
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 48<<20)).Decode(&in); err != nil {
			fail(rw, 400, "send a JSON request: "+err.Error())
			return
		}
		x, err := w.S.AddSchedule(r.Context(), c, in)
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"schedule": x})
	}))
	mux.HandleFunc("GET /api/schedules/{id}", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		xs, _ := w.S.Schedules(c, read)
		for _, x := range xs {
			if x.ID == r.PathValue("id") {
				writeJSON(rw, map[string]any{"schedule": x})
				return
			}
		}
		fail(rw, 404, "no such schedule")
	}))
	for _, act := range []string{"pause", "resume"} {
		paused := act == "pause"
		mux.HandleFunc("POST /api/schedules/{id}/"+act, w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
			x, err := w.S.PauseSchedule(c, r.PathValue("id"), paused)
			if err != nil {
				fail(rw, 404, err.Error())
				return
			}
			writeJSON(rw, map[string]any{"schedule": x})
		}))
	}
	mux.HandleFunc("POST /api/schedules/{id}/run", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, err := w.S.RunScheduleNow(r.Context(), c, r.PathValue("id"))
		if err != nil {
			code := 400
			if err.Error() == "no such schedule" {
				code = 404
			}
			fail(rw, code, err.Error())
			return
		}
		writeJSON(rw, w.S.detail(run))
	}))
	mux.HandleFunc("DELETE /api/schedules/{id}", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		if err := w.S.DeleteSchedule(c, r.PathValue("id")); err != nil {
			fail(rw, 404, err.Error())
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /api/history", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		q, err := HistoryQuery(c, read, r.URL.Query())
		if err != nil {
			fail(rw, 403, err.Error())
			return
		}
		rows, err := w.S.History(q)
		if err != nil {
			fail(rw, 500, err.Error())
			return
		}
		next := ""
		if len(rows) > 0 && len(rows) == q.Limit {
			next = rows[len(rows)-1].ID
		}
		writeJSON(rw, map[string]any{"runs": rows, "next_before": next})
	}))
	mux.HandleFunc("GET /api/history/{id}", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		out, ok := w.S.HistoryRun(c, read, r.PathValue("id"), !read || c.Owner)
		if !ok {
			fail(rw, 404, "no such run in the history")
			return
		}
		writeJSON(rw, out)
	}))
	mux.HandleFunc("GET /api/stats", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		v := r.URL.Query()
		v.Del("log")
		q, _ := HistoryQuery(c, read, v)
		st, err := w.S.Stats(q)
		if err != nil {
			fail(rw, 500, err.Error())
			return
		}
		writeJSON(rw, map[string]any{"callers": st})
	}))
	mux.HandleFunc("GET /api/runs/{id}/log", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		off, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		max, _ := strconv.ParseInt(r.URL.Query().Get("max"), 10, 64)
		if max <= 0 || max > 4<<20 {
			max = 1 << 20
		}
		if r.URL.Query().Get("forge") == "1" {
			b, err := os.ReadFile(w.S.ForgeLogPath(run.ID))
			if err != nil {
				fail(rw, 404, "no Forgejo log for this run (it needs Forgejo v16 or newer, and a forge run)")
				return
			}
			rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = rw.Write(b)
			return
		}
		b, size, err := w.S.ReadLog(run.ID, off, max)
		if err != nil {
			fail(rw, 500, err.Error())
			return
		}
		rw.Header().Set("Content-Type", "text/plain; charset=utf-8")
		rw.Header().Set("X-Log-Size", strconv.FormatInt(size, 10))
		_, _ = rw.Write(b)
	}))
	// A workspace's own ports (an app's API, a browser view), for the caller
	// that started it and the owner. The key never reaches the workspace.
	mux.HandleFunc("/api/runs/{id}/port/{port}/{rest...}", w.need("act", w.port))
	mux.HandleFunc("GET /api/runs/{id}/out", w.need("read", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		w.serveOut(rw, r, run.ID)
	}))
	mux.HandleFunc("GET /out/{file}", func(rw http.ResponseWriter, r *http.Request) {
		id, ok := strings.CutSuffix(r.PathValue("file"), ".tar.gz")
		q := r.URL.Query()
		if !ok || !w.S.CheckOutLink(id, q.Get("exp"), q.Get("sig")) {
			fail(rw, 403, "this link has expired or is wrong: ask for the run again")
			return
		}
		w.serveOut(rw, r, id)
	})
	mux.HandleFunc("POST /api/runs/{id}/cancel", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		run, err := w.S.Cancel(run.ID, "stopped by "+c.Name)
		if err != nil {
			fail(rw, 404, err.Error())
			return
		}
		writeJSON(rw, w.S.detail(run))
	}))
	for _, act := range []string{"release", "hold"} {
		act := act
		mux.HandleFunc("POST /api/runs/{id}/"+act, w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
			run, ok := w.run(rw, r, c, read)
			if !ok {
				return
			}
			do := w.S.Release
			if act == "hold" {
				do = w.S.Hold
			}
			run, err := do(run.ID, c.Name)
			if err != nil {
				fail(rw, 409, err.Error())
				return
			}
			writeJSON(rw, w.S.detail(run))
		}))
	}
	mux.HandleFunc("POST /api/runs/{id}/exec", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		var in struct {
			Command string `json:"command"`
			Timeout int    `json:"timeout_seconds"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 1<<20)).Decode(&in); err != nil {
			fail(rw, 400, "send {\"command\": \"...\"}")
			return
		}
		res, err := w.S.Exec(r.Context(), run.ID, in.Command, execTimeout(in.Timeout))
		if err != nil {
			fail(rw, 409, err.Error())
			return
		}
		writeJSON(rw, res)
	}))
	mux.HandleFunc("PUT /api/runs/{id}/files", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 64<<20+1))
		if err != nil {
			fail(rw, 400, err.Error())
			return
		}
		if err := w.S.PutFile(r.Context(), run.ID, r.URL.Query().Get("path"), data); err != nil {
			fail(rw, 409, err.Error())
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /api/runs/{id}/files", w.need("act", func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		b, err := w.S.GetFile(r.Context(), run.ID, r.URL.Query().Get("path"), 64<<20)
		if err != nil {
			fail(rw, 404, err.Error())
			return
		}
		rw.Header().Set("Content-Type", "application/octet-stream")
		_, _ = rw.Write(b)
	}))

	// One-off links for a Forgejo runner job: no other key works here.
	mux.HandleFunc("GET /job/{id}/{jt}/run.sh", func(rw http.ResponseWriter, r *http.Request) {
		if _, ok := w.S.JobAuth(r.PathValue("id"), r.PathValue("jt")); !ok {
			fail(rw, 403, "this job link has been used up or is wrong")
			return
		}
		rw.Header().Set("Content-Type", "text/x-shellscript")
		_, _ = io.WriteString(rw, w.S.JobScript())
	})
	mux.HandleFunc("GET /job/{id}/{jt}/in.tar", func(rw http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, ok := w.S.JobAuth(id, r.PathValue("jt")); !ok {
			fail(rw, 403, "this job link has been used up or is wrong")
			return
		}
		f, err := w.S.JobIn(id)
		if err != nil {
			fail(rw, 404, "this run's files are gone")
			return
		}
		defer f.Close()
		rw.Header().Set("Content-Type", "application/x-tar")
		_, _ = io.Copy(rw, f)
	})
	mux.HandleFunc("POST /job/{id}/{jt}/report", func(rw http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if _, ok := w.S.JobAuth(id, r.PathValue("jt")); !ok {
			fail(rw, 403, "this job link has been used up or is wrong")
			return
		}
		body := http.MaxBytesReader(rw, r.Body, w.S.cfg.MaxOutMB<<20+maxLog)
		if err := w.S.Report(id, r.URL.Query().Get("part"), r.URL.Query().Get("exit"), body); err != nil {
			fail(rw, 400, err.Error())
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	})
	return securityHeaders(mux)
}

func execTimeout(sec int) time.Duration {
	if sec <= 0 {
		sec = 300
	}
	if sec > 3600 {
		sec = 3600
	}
	return time.Duration(sec) * time.Second
}

func (w *Web) serveOut(rw http.ResponseWriter, r *http.Request, id string) {
	f, err := os.Open(w.S.OutPath(id))
	if err != nil {
		fail(rw, 404, "this run kept no files: write them to /work/out (or $WORKSHOP_OUT)")
		return
	}
	defer f.Close()
	rw.Header().Set("Content-Type", "application/gzip")
	rw.Header().Set("Content-Disposition", `attachment; filename="`+id+`-out.tar.gz"`)
	http.ServeContent(rw, r, "", time.Time{}, f)
}

// listed is a run in a listing: numbers and the plain summary, no log.
func listed(r Run) map[string]any {
	return map[string]any{
		"id": r.ID, "caller": r.Caller, "kind": r.Kind, "backend": r.Backend, "state": r.State, "test": r.Spec.Test, "title": r.Spec.Title,
		"image": r.Spec.Image, "gpu": r.Spec.GPU, "cpus": r.Spec.CPUs, "memory_mb": r.Spec.MemoryMB, "created": r.Created, "started": r.Started,
		"finished": r.Finished, "exit_code": r.ExitCode, "peak_cores": r.PeakCores, "peak_memory_mb": r.PeakMemoryMB, "runner": r.Runner,
		"summary": Summary(r), "link": "/runs/" + r.ID, "out_bytes": r.OutBytes, "note": r.Note, "error": r.Error,
		"hold": r.Hold, "start_at": r.StartAt, "node": placeNode(r.Node), "gpu_reason": r.GPUReason, "ports": r.Spec.Ports, "cores_now": r.CoresNow, "memory_mb_now": r.MemoryMBNow,
	}
}

func (s *Shop) detail(r Run) map[string]any {
	return map[string]any{"run": r, "summary": Summary(r), "link": "/runs/" + r.ID, "log_tail": s.Tail(r.ID, 60), "out_url": s.OutLink(r.ID, time.Hour)}
}

// Info is what the lab offers.
func (s *Shop) Info(c Caller) map[string]any {
	gpus := []map[string]any{}
	for _, p := range s.places() {
		node, k := splitPlace(p)
		if !s.gpuKinds()[k] {
			continue
		}
		gpus = append(gpus, map[string]any{"name": p, "node": node, "kind": k, "local": node == localNode && s.cfg.LocalGPUs[k], "forge": s.cfg.runnerFor(node, k)})
	}
	cpu := s.defaultsFor(c, Spec{Command: "true", GPU: "none"})
	workers := map[string]any{"cpu": map[string]any{"cpus": cpu.CPUs, "memory_mb": cpu.MemoryMB, "image": cpu.Image, "minutes": cpu.Minutes}}
	if kind := s.gpuWorker(c); kind != "" {
		g := s.defaultsFor(c, Spec{Command: "true", GPU: kind})
		workers["gpu"] = map[string]any{"gpu": kind, "cpus": g.CPUs, "memory_mb": g.MemoryMB, "shm_mb": g.ShmMB, "retry": s.cfg.GPURetry}
	}
	out := map[string]any{
		"app": "workshop", "caller": c.Name, "nodes": s.Nodes(), "workers": workers, "local": s.dk != nil, "forge": s.cfg.forgeOn(), "tests_repo": s.cfg.TestsRepo,
		"gpus": gpus, "budget": s.Budget(), "default_image": s.cfg.DefaultImage, "max_minutes": s.cfg.MaxMinutes,
		"mcp_url": strings.TrimRight(s.cfg.PublicURL, "/") + "/mcp", "gateway": "run-gateway/1",
	}
	if c.Owner { // the owner sees what each caller was given
		out["callers"] = s.callers()
	}
	return out
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("X-Content-Type-Options", "nosniff")
		rw.Header().Set("Referrer-Policy", "no-referrer")
		rw.Header().Set("X-Frame-Options", "DENY")
		h.ServeHTTP(rw, r)
	})
}

func (w *Web) login(rw http.ResponseWriter, r *http.Request) {
	var in struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4096)).Decode(&in)
	if w.S.cfg.Token == "" || subtle.ConstantTimeCompare([]byte(in.Token), []byte(w.S.cfg.Token)) != 1 {
		time.Sleep(700 * time.Millisecond)
		fail(rw, 401, "that isn't WORKSHOP_TOKEN")
		return
	}
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	sid := hex.EncodeToString(b)
	w.mu.Lock()
	if w.sessions == nil {
		w.sessions = map[string]time.Time{}
	}
	for k, exp := range w.sessions {
		if time.Now().After(exp) {
			delete(w.sessions, k)
		}
	}
	w.sessions[sid] = time.Now().Add(30 * 24 * time.Hour)
	w.mu.Unlock()
	secure := strings.HasPrefix(w.S.cfg.PublicURL, "https://")
	http.SetCookie(rw, &http.Cookie{Name: cookieName, Value: sid, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteStrictMode, MaxAge: 30 * 24 * 3600})
	rw.WriteHeader(http.StatusNoContent)
}

func writeJSON(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(rw).Encode(v)
}

func fail(rw http.ResponseWriter, code int, msg string) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	_ = json.NewEncoder(rw).Encode(map[string]any{"error": msg})
}
