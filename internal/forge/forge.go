// Package forge is the slice of the Forgejo API Workshop uses: dispatch a
// workflow, follow its run, read job logs, cancel, and read files and
// archives from repos. The token goes in a header, never in a URL.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client talks to one Forgejo.
type Client struct {
	URL   string // e.g. http://Forgejo:3000
	Token string
	HTTP  *http.Client
	// SyncEvery is how often Sync looks (tests); 0 = 2 s.
	SyncEvery time.Duration
}

// Error is a non-2xx answer.
type Error struct {
	Status int
	Body   string
}

func (e *Error) Error() string { return fmt.Sprintf("Forgejo said %d: %s", e.Status, e.Body) }

// NotFound reports a 404 (also what an older Forgejo says for API it lacks).
func NotFound(err error) bool {
	e, ok := err.(*Error)
	return ok && e.Status == http.StatusNotFound
}

func (c *Client) hc() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

func split(repo string) (string, string, error) {
	o, n, ok := strings.Cut(repo, "/")
	if !ok || o == "" || n == "" || strings.Contains(n, "/") {
		return "", "", fmt.Errorf("repo %q: write it as owner/name", repo)
	}
	return url.PathEscape(o), url.PathEscape(n), nil
}

func (c *Client) req(ctx context.Context, method, path string, in any) (*http.Response, error) {
	if c.URL == "" {
		return nil, fmt.Errorf("FORGE_URL is empty: set it to your Forgejo, e.g. http://Forgejo:3000")
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.URL, "/")+"/api/v1"+path, body)
	if err != nil {
		return nil, err
	}
	if in != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		r.Header.Set("Authorization", "token "+c.Token)
	}
	resp, err := c.hc().Do(r)
	if err != nil {
		return nil, fmt.Errorf("Forgejo: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode, Body: strings.TrimSpace(string(b))}
	}
	return resp, nil
}

func (c *Client) json(ctx context.Context, method, path string, in, out any) error {
	resp, err := c.req(ctx, method, path, in)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil
	}
	return json.Unmarshal(b, out)
}

// Dispatch starts workflow on ref with inputs and returns the run id (0 if
// this Forgejo doesn't return run info).
func (c *Client) Dispatch(ctx context.Context, repo, workflow, ref string, inputs map[string]string) (int64, error) {
	o, n, err := split(repo)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID int64 `json:"id"`
	}
	err = c.json(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/actions/workflows/%s/dispatches", o, n, url.PathEscape(workflow)),
		map[string]any{"ref": ref, "inputs": inputs, "return_run_info": true}, &out)
	if NotFound(err) {
		return 0, fmt.Errorf("Forgejo has no %s in %s on %s: copy forgejo/%s from the workshop repo into %s/.forgejo/workflows/ (%v)", workflow, repo, ref, workflow, repo, err)
	}
	return out.ID, err
}

// Run is the part of an action run Workshop reads.
type Run struct {
	ID      int64  `json:"id"`
	Status  string `json:"status"` // waiting, running, success, failure, cancelled, skipped, blocked
	HTMLURL string `json:"html_url"`
	Title   string `json:"title"`
}

// Done reports whether the run has ended.
func (r Run) Done() bool {
	switch r.Status {
	case "success", "failure", "cancelled", "skipped":
		return true
	}
	return false
}

// GetRun reads one run.
func (c *Client) GetRun(ctx context.Context, repo string, id int64) (Run, error) {
	o, n, err := split(repo)
	if err != nil {
		return Run{}, err
	}
	var r Run
	err = c.json(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/runs/%d", o, n, id), nil, &r)
	return r, err
}

// Job is one job of a run.
type Job struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	HTMLURL string `json:"html_url"`
}

// Jobs lists a run's jobs (Forgejo v16 and up).
func (c *Client) Jobs(ctx context.Context, repo string, run int64) ([]Job, error) {
	o, n, err := split(repo)
	if err != nil {
		return nil, err
	}
	var out []Job
	err = c.json(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs", o, n, run), nil, &out)
	return out, err
}

// JobLog reads a job's plain-text log, up to max bytes (Forgejo v16 and up).
func (c *Client) JobLog(ctx context.Context, repo string, job int64, max int64) ([]byte, error) {
	o, n, err := split(repo)
	if err != nil {
		return nil, err
	}
	resp, err := c.req(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/actions/jobs/%d/logs", o, n, job), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, max))
}

// Cancel stops a run (Forgejo v16 and up).
func (c *Client) Cancel(ctx context.Context, repo string, run int64) error {
	o, n, err := split(repo)
	if err != nil {
		return err
	}
	return c.json(ctx, http.MethodPost, fmt.Sprintf("/repos/%s/%s/actions/runs/%d/cancel", o, n, run), nil, nil)
}

// Raw reads one file from a repo at ref.
func (c *Client) Raw(ctx context.Context, repo, ref, path string, max int64) ([]byte, error) {
	o, n, err := split(repo)
	if err != nil {
		return nil, err
	}
	p := fmt.Sprintf("/repos/%s/%s/raw/%s", o, n, escapePath(path))
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	resp, err := c.req(ctx, http.MethodGet, p, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, max))
}

// Entry is one item of a folder listing.
type Entry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Type string `json:"type"` // file, dir
}

// List lists a folder in a repo at ref.
func (c *Client) List(ctx context.Context, repo, ref, path string) ([]Entry, error) {
	o, n, err := split(repo)
	if err != nil {
		return nil, err
	}
	p := fmt.Sprintf("/repos/%s/%s/contents/%s", o, n, escapePath(path))
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	var out []Entry
	err = c.json(ctx, http.MethodGet, p, nil, &out)
	return out, err
}

// Archive opens a .tar.gz of repo at ref. The caller closes it.
func (c *Client) Archive(ctx context.Context, repo, ref string) (io.ReadCloser, error) {
	o, n, err := split(repo)
	if err != nil {
		return nil, err
	}
	if ref == "" {
		ref = "main"
	}
	resp, err := c.req(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/%s/archive/%s.tar.gz", o, n, escapePath(ref)), nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func escapePath(p string) string {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	for i, s := range parts {
		parts[i] = url.PathEscape(s)
	}
	return strings.Join(parts, "/")
}

// Sync pulls a mirror's upstream now and waits for it (Forgejo syncs in the
// background). It says false for a repo that is not a mirror.
func (c *Client) Sync(ctx context.Context, repo string) (bool, error) {
	o, n, err := split(repo)
	if err != nil {
		return false, err
	}
	type info struct {
		Mirror  bool   `json:"mirror"`
		Updated string `json:"mirror_updated"`
	}
	path := "/repos/" + o + "/" + n
	var before info
	if err := c.json(ctx, http.MethodGet, path, nil, &before); err != nil || !before.Mirror {
		return false, err
	}
	if err := c.json(ctx, http.MethodPost, path+"/mirror-sync", nil, nil); err != nil {
		return false, err
	}
	for range 60 {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(c.syncEvery()):
		}
		var now info
		if err := c.json(ctx, http.MethodGet, path, nil, &now); err != nil {
			return false, err
		}
		if now.Updated != before.Updated {
			return true, nil
		}
	}
	return false, fmt.Errorf("the mirror of %s did not finish syncing", repo)
}

func (c *Client) syncEvery() time.Duration {
	if c.SyncEvery > 0 {
		return c.SyncEvery
	}
	return 2 * time.Second
}
