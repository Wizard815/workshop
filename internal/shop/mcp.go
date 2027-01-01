package shop

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// MCP is Workshop's MCP endpoint (streamable HTTP, JSON answers, no
// server stream) for chat models: Hermes, Claude Code, FAITH's connector.
type MCP struct{ S *Shop }

// ProtocolVersion is the MCP revision Workshop speaks.
const ProtocolVersion = "2025-06-18"

type rpcReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcErr struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResp struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcErr         `json:"error,omitempty"`
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations map[string]any  `json:"annotations,omitempty"`
}

const specProps = `
 "test": {"type": "string", "description": "a named test from list_tests; the other fields override it"},
 "command": {"type": "string", "description": "sh to run, in /work/repo (or /work). Write results to /work/out to get them back."},
 "image": {"type": "string", "description": "Docker image, e.g. debian:bookworm-slim, python:3.12-slim"},
 "cpus": {"type": "number"}, "memory_mb": {"type": "integer"},
 "shm_mb": {"type": "integer", "description": "/dev/shm size; Chromium and PyTorch want 1024+"},
 "gpu": {"type": "string", "description": "a GPU kind from workshop_info (node/kind for another machine); auto = the first free GPU, else the CPU (the run's gpu_reason says why); leave out to let Workshop pick (the GPU worker when the request looks like it needs one, or a retry on it after a GPU error); none = never a GPU"},
 "gpu_order": {"type": "array", "items": {"type": "string"}, "description": "for gpu auto: places to try in order, e.g. [\"p4\", \"mi50\"]"},
 "vram_mb": {"type": "integer", "description": "for gpu auto: VRAM the run needs free"},
 "cpu_order": {"type": "array", "items": {"type": "string"}, "description": "nodes a CPU run may go to, in order (local = this machine)"},
 "packages": {"type": "array", "items": {"type": "string"}, "description": "installed first with the image's package manager"},
 "setup": {"type": "string", "description": "sh run before the command (pip install, builds)"},
 "repo": {"type": "string", "description": "owner/name of a forge repo, unpacked in /work/repo"},
 "ref": {"type": "string"}, "dir": {"type": "string", "description": "folder in the repo to run in"},
 "files": {"type": "object", "additionalProperties": {"type": "string"}, "description": "text files: path -> content"},
 "files_b64": {"type": "object", "additionalProperties": {"type": "string"}, "description": "binary files: path -> base64"},
 "env": {"type": "object", "additionalProperties": {"type": "string"}},
 "minutes": {"type": "integer", "description": "time limit"},
 "network": {"type": "boolean", "description": "true = give the run a network (off by default; packages need it)"},
 "backend": {"type": "string", "enum": ["auto", "local", "forge"]},
 "build": {"type": "string", "description": "a Dockerfile in repo (e.g. Dockerfile): build it and run that image; leave command empty to run what the image runs. With keep: true the app starts and stays up"},
 "preview": {"type": "integer", "description": "one of ports: also serve it on a port of its own, so a web page and its login work (preview_port in the run says which)"},
 "settings": {"type": "string", "description": "name of saved settings the owner made; their variables are set in the run"},
 "title": {"type": "string"}`

func schema(props string, required ...string) json.RawMessage {
	req, _ := json.Marshal(required)
	if len(required) == 0 {
		req = []byte("[]")
	}
	return json.RawMessage(`{"type": "object", "properties": {` + props + `}, "required": ` + string(req) + `}`)
}

func tools() []tool {
	ro := map[string]any{"readOnlyHint": true}
	return []tool{
		{Name: "run_job", Description: "Run a throwaway job in a fresh container: install packages, run setup and the command, then delete the container. Answers with pass/fail, the exit code, the log's end and a link to /work/out. Waits up to wait_seconds; if it is still going, call get_run.",
			InputSchema: schema(specProps + `, "wait_seconds": {"type": "integer", "description": "how long to wait for the end (default 120, max 600)"}`)},
		{Name: "get_run", Description: "A run's state, result and log end. wait_seconds waits for it to finish.",
			InputSchema: schema(`"id": {"type": "string"}, "wait_seconds": {"type": "integer"}`, "id"), Annotations: ro},
		{Name: "read_log", Description: "Read a run's full log from offset (bytes). A negative offset reads from the end.",
			InputSchema: schema(`"id": {"type": "string"}, "offset": {"type": "integer"}, "max_bytes": {"type": "integer"}`, "id"), Annotations: ro},
		{Name: "list_runs", Description: "Your recent runs, newest first.", InputSchema: schema(`"limit": {"type": "integer"}`), Annotations: ro},
		{Name: "schedule_job", Description: "Repeat a job: every day at a time (at \"03:00\", in Workshop's time zone; days \"mon,fri\" for some days only) or every so often (every \"6h\", at least 5m). Takes the same fields as run_job. Each run is checked against your limits when it starts; a turn is skipped while the last run is still going.",
			InputSchema: schema(specProps + `, "at": {"type": "string"}, "days": {"type": "string"}, "every": {"type": "string"}`)},
		{Name: "list_schedules", Description: "Your schedules: when, next time, last run, last error.", InputSchema: schema(""), Annotations: ro},
		{Name: "change_schedule", Description: "Pause, resume, run now, or delete one of your schedules.",
			InputSchema: schema(`"id": {"type": "string"}, "action": {"type": "string", "enum": ["pause", "resume", "run_now", "delete"]}`, "id", "action")},
		{Name: "search_history", Description: "Search your past runs, kept after their folders are cleaned up: by words in the title, test, image or command (query), words in the log (in_log), state (passed, failed, ...), gpu, or the last N days. Give id to get one run with the end of its log.",
			InputSchema: schema(`"query": {"type": "string"}, "in_log": {"type": "string"}, "state": {"type": "string"}, "gpu": {"type": "string"}, "days": {"type": "number"}, "id": {"type": "string"}, "limit": {"type": "integer"}`), Annotations: ro},
		{Name: "cancel_run", Description: "Stop a job, or close a workspace.", InputSchema: schema(`"id": {"type": "string"}`, "id")},
		{Name: "list_tests", Description: "The named tests (tests/<name>.yaml in the tests repo).", InputSchema: schema(""), Annotations: ro},
		{Name: "list_gpus", Description: "Each GPU place (kind, or node/kind), where it runs, its probe and a live reading: util, VRAM, temperature, free or not and why, Workshop runs on it.", InputSchema: schema(""), Annotations: ro},
		{Name: "workshop_info", Description: "What this Workshop offers (GPU kinds, backends, room left) and your limits.", InputSchema: schema(""), Annotations: ro},
		{Name: "start_workspace", Description: "Start a workspace: a container that stays up (paused when quiet) so you can run many commands in it. Give a session name to get the same workspace back later. Waits until setup is done.",
			InputSchema: schema(specProps + `, "session": {"type": "string", "description": "your name for it; the same name returns the same workspace"}, "hours": {"type": "number", "description": "how long it may live"}`)},
		{Name: "workspace_exec", Description: "Run a shell command in a workspace and get its output and exit code.",
			InputSchema: schema(`"id": {"type": "string"}, "command": {"type": "string"}, "timeout_seconds": {"type": "integer"}`, "id", "command")},
		{Name: "workspace_write_file", Description: "Write a file under /work in a workspace (text, or base64 for binary).",
			InputSchema: schema(`"id": {"type": "string"}, "path": {"type": "string"}, "content": {"type": "string"}, "content_b64": {"type": "string"}`, "id", "path")},
		{Name: "workspace_read_file", Description: "Read a file under /work in a workspace (up to 1 MB; binary comes back as base64).",
			InputSchema: schema(`"id": {"type": "string"}, "path": {"type": "string"}`, "id", "path"), Annotations: ro},
	}
}

func (m *MCP) serve(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
	switch r.Method {
	case http.MethodPost:
	case http.MethodDelete:
		rw.WriteHeader(http.StatusNoContent)
		return
	default:
		rw.Header().Set("Allow", "POST, DELETE")
		http.Error(rw, "Workshop answers MCP requests over POST; it has no server stream", http.StatusMethodNotAllowed)
		return
	}
	var raw json.RawMessage
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 48<<20)).Decode(&raw); err != nil {
		writeRPC(rw, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32700, "parse error"}})
		return
	}
	batch := len(raw) > 0 && raw[0] == '['
	var reqs []rpcReq
	if batch {
		if json.Unmarshal(raw, &reqs) != nil {
			writeRPC(rw, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32600, "invalid batch"}})
			return
		}
	} else {
		var one rpcReq
		if json.Unmarshal(raw, &one) != nil {
			writeRPC(rw, rpcResp{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcErr{-32600, "invalid request"}})
			return
		}
		reqs = []rpcReq{one}
	}
	if sid := r.Header.Get("Mcp-Session-Id"); sid != "" {
		rw.Header().Set("Mcp-Session-Id", sid)
	} else {
		rw.Header().Set("Mcp-Session-Id", newKey()[:32])
	}
	var out []rpcResp
	for _, q := range reqs {
		if len(q.ID) == 0 {
			continue // a notification
		}
		out = append(out, m.handle(r.Context(), c, q))
	}
	if len(out) == 0 {
		rw.WriteHeader(http.StatusAccepted)
		return
	}
	if batch {
		writeRPC(rw, out)
		return
	}
	writeRPC(rw, out[0])
}

func writeRPC(rw http.ResponseWriter, v any) {
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(v)
}

func (m *MCP) handle(ctx context.Context, c Caller, q rpcReq) rpcResp {
	resp := rpcResp{JSONRPC: "2.0", ID: q.ID}
	switch q.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "workshop", "version": "1"},
			"instructions":    "Workshop runs throwaway jobs and keeps workspaces in containers. Results go in /work/out. You are " + c.Name + "; workshop_info shows your limits.",
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": tools()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(q.Params, &p); err != nil {
			resp.Error = &rpcErr{-32602, "bad params"}
			return resp
		}
		if len(p.Arguments) == 0 {
			p.Arguments = json.RawMessage("{}")
		}
		text, err := m.call(ctx, c, p.Name, p.Arguments)
		if err != nil {
			resp.Result = map[string]any{"content": []map[string]string{{"type": "text", "text": err.Error()}}, "isError": true}
		} else {
			resp.Result = map[string]any{"content": []map[string]string{{"type": "text", "text": text}}}
		}
	default:
		resp.Error = &rpcErr{-32601, "no method " + q.Method}
	}
	return resp
}

func jsonText(v any) string {
	b, _ := json.MarshalIndent(v, "", " ")
	return string(b)
}

func clampWait(sec, def, max int) time.Duration {
	if sec <= 0 {
		sec = def
	}
	if sec > max {
		sec = max
	}
	return time.Duration(sec) * time.Second
}

func (m *MCP) own(c Caller, id string) (Run, error) {
	r, ok := m.S.Get(id)
	if !ok || !sees(c, false, r) {
		return Run{}, fmt.Errorf("no run %q of yours", id)
	}
	return r, nil
}

func (m *MCP) call(ctx context.Context, c Caller, name string, args json.RawMessage) (string, error) {
	s := m.S
	var a struct {
		Spec
		Wait       int             `json:"wait_seconds"`
		ID         string          `json:"id"`
		Offset     int64           `json:"offset"`
		MaxBytes   int64           `json:"max_bytes"`
		Limit      int             `json:"limit"`
		TimeoutSec int             `json:"timeout_seconds"`
		Path       string          `json:"path"`
		Content    *string         `json:"content"`
		ContentB64 string          `json:"content_b64"`
		Session    string          `json:"session"`
		Query      string          `json:"query"`
		InLog      string          `json:"in_log"`
		State      string          `json:"state"`
		Days       json.RawMessage `json:"days"`
		At         string          `json:"at"`
		Every      string          `json:"every"`
		Action     string          `json:"action"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("arguments: %v", err)
	}
	switch name {
	case "run_job":
		sp := a.Spec
		sp.Keep, sp.Session = false, ""
		r, err := s.Submit(ctx, c, sp)
		if err != nil {
			return "", err
		}
		r = s.Wait(ctx, r.ID, clampWait(a.Wait, 120, 600))
		if r.Active() {
			return fmt.Sprintf("Run %s is still %s. Call get_run with id %s and wait_seconds to follow it.\n\n%s", r.ID, r.State, r.ID, s.Tail(r.ID, 20)), nil
		}
		return jsonText(s.ResultOf(r)), nil
	case "get_run":
		r, err := m.own(c, a.ID)
		if err != nil {
			return "", err
		}
		if a.Wait > 0 {
			r = s.Wait(ctx, r.ID, clampWait(a.Wait, 60, 600))
		}
		if r.Active() {
			return jsonText(map[string]any{"run": listed(r), "log_tail": s.Tail(r.ID, 40)}), nil
		}
		return jsonText(s.ResultOf(r)), nil
	case "read_log":
		r, err := m.own(c, a.ID)
		if err != nil {
			return "", err
		}
		max := a.MaxBytes
		if max <= 0 || max > 256<<10 {
			max = 64 << 10
		}
		b, size, err := s.ReadLog(r.ID, a.Offset, max)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("(log is %d bytes)\n%s", size, b), nil
	case "list_runs":
		lim := a.Limit
		if lim <= 0 || lim > 100 {
			lim = 20
		}
		who := c.Name
		if c.Owner {
			who = ""
		}
		var out []map[string]any
		for _, r := range s.List(who, lim, 0) {
			out = append(out, listed(r))
		}
		return jsonText(out), nil
	case "schedule_job":
		days := ""
		_ = json.Unmarshal(a.Days, &days)
		x, err := s.AddSchedule(ctx, c, ScheduleIn{Spec: a.Spec, At: a.At, Days: days, Every: a.Every})
		if err != nil {
			return "", err
		}
		return jsonText(x), nil
	case "list_schedules":
		xs, err := s.Schedules(c, false)
		if err != nil {
			return "", err
		}
		return jsonText(xs), nil
	case "change_schedule":
		switch a.Action {
		case "pause", "resume":
			x, err := s.PauseSchedule(c, a.ID, a.Action == "pause")
			if err != nil {
				return "", err
			}
			return x.Summary, nil
		case "run_now":
			r, err := s.RunScheduleNow(ctx, c, a.ID)
			if err != nil {
				return "", err
			}
			return Summary(r) + " (run " + r.ID + ")", nil
		case "delete":
			if err := s.DeleteSchedule(c, a.ID); err != nil {
				return "", err
			}
			return "deleted; its past runs stay in the history", nil
		}
		return "", errors.New("action: pause, resume, run_now or delete")
	case "search_history":
		if a.ID != "" {
			out, ok := s.HistoryRun(c, false, a.ID, true)
			if !ok {
				return "", errors.New("no such run in your history")
			}
			return jsonText(out), nil
		}
		v := url.Values{}
		v.Set("q", a.Query)
		v.Set("log", a.InLog)
		v.Set("state", a.State)
		v.Set("gpu", a.GPU)
		v.Set("limit", strconv.Itoa(a.Limit))
		var days float64
		_ = json.Unmarshal(a.Days, &days)
		if days > 0 {
			v.Set("since", strconv.FormatInt(s.now().Add(-time.Duration(days*24*float64(time.Hour))).Unix(), 10))
		}
		q, err := HistoryQuery(c, false, v)
		if err != nil {
			return "", err
		}
		if q.Limit <= 0 || q.Limit > 100 {
			q.Limit = 20
		}
		rows, err := s.History(q)
		if err != nil {
			return "", err
		}
		return jsonText(rows), nil
	case "cancel_run":
		if _, err := m.own(c, a.ID); err != nil {
			return "", err
		}
		r, err := s.Cancel(a.ID, "stopped by "+c.Name)
		if err != nil {
			return "", err
		}
		return Summary(r), nil
	case "list_tests":
		ts, err := s.Tests(ctx)
		if err != nil {
			return "", err
		}
		return jsonText(ts), nil
	case "list_gpus":
		return jsonText(s.GPUs(c)), nil
	case "workshop_info":
		info := s.Info(c)
		info["limits"] = c.Limits
		info["owner"] = c.Owner
		return jsonText(info), nil
	case "start_workspace":
		sp := a.Spec
		sp.Keep, sp.Session = true, a.Session
		r, err := s.Submit(ctx, c, sp)
		if err != nil {
			return "", err
		}
		r = s.Wait(ctx, r.ID, 5*time.Minute)
		if r.State == Ready || r.State == Paused {
			return fmt.Sprintf("Workspace %s is ready (until %s). Use workspace_exec with id %s.%s", r.ID,
				time.Unix(r.Expires, 0).Format(time.RFC3339), r.ID, map[bool]string{true: " " + r.Note, false: ""}[r.Note != ""]), nil
		}
		if r.Active() {
			return fmt.Sprintf("Workspace %s is still %s. Call get_run with id %s and wait_seconds.", r.ID, r.State, r.ID), nil
		}
		return jsonText(s.ResultOf(r)), fmt.Errorf("the workspace didn't start: %s", Summary(r))
	case "workspace_exec":
		if _, err := m.own(c, a.ID); err != nil {
			return "", err
		}
		res, err := s.Exec(ctx, a.ID, a.Command, execTimeout(a.TimeoutSec))
		if err != nil {
			return "", err
		}
		return jsonText(res), nil
	case "workspace_write_file":
		if _, err := m.own(c, a.ID); err != nil {
			return "", err
		}
		var data []byte
		switch {
		case a.ContentB64 != "":
			b, err := base64.StdEncoding.DecodeString(a.ContentB64)
			if err != nil {
				return "", fmt.Errorf("content_b64 is not base64")
			}
			data = b
		case a.Content != nil:
			data = []byte(*a.Content)
		default:
			return "", fmt.Errorf("give content or content_b64")
		}
		if err := s.PutFile(ctx, a.ID, a.Path, data); err != nil {
			return "", err
		}
		return fmt.Sprintf("wrote %d bytes to /work/%s", len(data), strings.TrimPrefix(a.Path, "/")), nil
	case "workspace_read_file":
		if _, err := m.own(c, a.ID); err != nil {
			return "", err
		}
		b, err := s.GetFile(ctx, a.ID, a.Path, 1<<20)
		if err != nil {
			return "", err
		}
		if utf8.Valid(b) {
			return string(b), nil
		}
		return "base64:" + base64.StdEncoding.EncodeToString(b), nil
	}
	return "", fmt.Errorf("no tool %s", name)
}
