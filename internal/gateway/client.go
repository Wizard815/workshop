package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client calls another app's run gateway.
type Client struct {
	BaseURL string // e.g. http://auto:8140
	Key     string
	HTTP    *http.Client // nil: a client with a 30 s timeout (streams use their own)
}

// On says whether the client has somewhere to call.
func (c *Client) On() bool { return c != nil && c.BaseURL != "" && c.Key != "" }

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// APIError is an error answer from the other app.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("gateway answered %d", e.Status)
	}
	return e.Message
}

func (c *Client) call(ctx context.Context, method, path string, hdr map[string]string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error *Problem `json:"error"`
		}
		ae := &APIError{Status: res.StatusCode}
		if json.Unmarshal(b, &e) == nil && e.Error != nil {
			ae.Code, ae.Message = e.Error.Code, e.Error.Message
		}
		return ae
	}
	if out != nil {
		return json.Unmarshal(b, out)
	}
	return nil
}

// OpsList is GET /v1/ops.
type OpsList struct {
	Contract string `json:"contract"`
	App      string `json:"app"`
	Caller   Caller `json:"caller"`
	Ops      []Op   `json:"ops"`
}

// Ops lists what this key may start.
func (c *Client) Ops(ctx context.Context) (OpsList, error) {
	var o OpsList
	err := c.call(ctx, "GET", "/v1/ops", nil, nil, &o)
	return o, err
}

// Start starts a run. idem may be empty.
func (c *Client) Start(ctx context.Context, req Request, idem string) (Run, error) {
	var r Run
	h := map[string]string{}
	if idem != "" {
		h["Idempotency-Key"] = idem
	}
	err := c.call(ctx, "POST", "/v1/runs", h, req, &r)
	return r, err
}

// Get polls a run.
func (c *Client) Get(ctx context.Context, id string) (Run, error) {
	var r Run
	err := c.call(ctx, "GET", "/v1/runs/"+url.PathEscape(id), nil, nil, &r)
	return r, err
}

// List lists this key's recent runs; status may be "", "active" or a status.
func (c *Client) List(ctx context.Context, status string) ([]Run, error) {
	var o struct {
		Runs []Run `json:"runs"`
	}
	p := "/v1/runs"
	if status != "" {
		p += "?status=" + url.QueryEscape(status)
	}
	err := c.call(ctx, "GET", p, nil, nil, &o)
	return o.Runs, err
}

// Stop stops a run.
func (c *Client) Stop(ctx context.Context, id string) (Run, error) {
	var r Run
	err := c.call(ctx, "POST", "/v1/runs/"+url.PathEscape(id)+"/stop", nil, struct{}{}, &r)
	return r, err
}

// Answer gives a waiting run its Yes or No (needs the approve scope).
func (c *Client) Answer(ctx context.Context, id string, yes bool, by string) (Run, error) {
	choice := "no"
	if yes {
		choice = "yes"
	}
	var r Run
	err := c.call(ctx, "POST", "/v1/runs/"+url.PathEscape(id)+"/approval", nil, map[string]string{"choice": choice, "by": by}, &r)
	return r, err
}

// Follow streams a run's events after seq `after` and calls fn for each,
// until the terminal event, fn returns false, or ctx ends.
func (c *Client) Follow(ctx context.Context, id string, after int, fn func(Event) bool) error {
	req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(c.BaseURL, "/")+"/v1/runs/"+url.PathEscape(id)+"/events", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Key)
	req.Header.Set("Accept", "text/event-stream")
	if after > 0 {
		req.Header.Set("Last-Event-ID", strconv.Itoa(after))
	}
	hc := &http.Client{Transport: c.http().Transport} // no timeout: ctx ends it
	res, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return &APIError{Status: res.StatusCode, Message: fmt.Sprintf("events answered %d", res.StatusCode)}
	}
	sc := bufio.NewScanner(res.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var data strings.Builder
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if data.Len() == 0 {
				continue
			}
			var e Event
			err := json.Unmarshal([]byte(data.String()), &e)
			data.Reset()
			if err != nil {
				continue
			}
			if !fn(e) || isEnd(e.Event) {
				return nil
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data.WriteString(strings.TrimPrefix(v, " "))
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return ctx.Err()
}

func isEnd(event string) bool {
	s, ok := strings.CutPrefix(event, "run.")
	return ok && Terminal(s)
}
