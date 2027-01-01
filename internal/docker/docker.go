// Package docker is a small client for the parts of the Docker Engine API
// that Workshop uses: pull, create, copy files in and out, start, wait,
// logs, exec, pause, stop and remove. It talks to Workshop's own rootless
// Docker, never to the host's socket.
package docker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// APIVersion is the Engine API version Workshop asks for (Docker 24 and up).
const APIVersion = "v1.43"

// Client talks to one Docker daemon.
type Client struct {
	base string
	http *http.Client
	// dial opens a raw connection to the daemon, for streams that take
	// over the connection (ExecStream). nil = not offered.
	dial func(ctx context.Context) (net.Conn, error)
}

// New makes a client for host: unix:///path/docker.sock or tcp://host:port.
func New(host string) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("docker host %q: %w", host, err)
	}
	switch u.Scheme {
	case "unix":
		path := u.Path
		dial := func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}
		tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) }}
		return &Client{base: "http://docker/" + APIVersion, http: &http.Client{Transport: tr}, dial: dial}, nil
	case "tcp", "http":
		hostport := u.Host
		dial := func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", hostport)
		}
		return &Client{base: "http://" + u.Host + "/" + APIVersion, http: &http.Client{}, dial: dial}, nil
	default:
		return nil, fmt.Errorf("docker host %q: use unix:// or tcp://", host)
	}
}

// NewWithHTTP makes a client against a plain HTTP base URL (tests).
func NewWithHTTP(base string, hc *http.Client) *Client {
	return &Client{base: strings.TrimRight(base, "/") + "/" + APIVersion, http: hc}
}

// Error is a non-2xx answer from the daemon.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

// NotFound reports whether err is a 404 from the daemon.
func NotFound(err error) bool {
	e, ok := err.(*Error)
	return ok && e.Status == http.StatusNotFound
}

func (c *Client) do(ctx context.Context, method, path string, body io.Reader, ctype string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return nil
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var m struct {
			Message string `json:"message"`
		}
		if json.Unmarshal(b, &m) != nil || m.Message == "" {
			m.Message = strings.TrimSpace(string(b))
		}
		return &Error{Status: resp.StatusCode, Message: m.Message}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	return c.do(ctx, method, path, body, "application/json", out)
}

// Ping checks the daemon answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/_ping", nil, "", nil)
}

// Spec is what Workshop sets when it creates a run container.
type Spec struct {
	Name     string
	Image    string
	Env      []string
	Labels   map[string]string
	Ports    []string // container ports like "7070/tcp", published on a free host port
	BindIP   string   // host address the ports are published on; "" = all
	MemoryMB int64
	CPUs     float64
	PidsMax  int64
	GPU      string   // "", or "nvidia" to request the NVIDIA runtime's GPUs
	Devices  []string // host device paths passed in, e.g. /dev/kfd
	GroupAdd []string // extra groups, e.g. video, render
	Network  string   // "" = the daemon's default bridge, "none" = no network
	Cmd      []string
	WorkDir  string
	CapAdd   []string // added back after dropping all
	ShmMB    int64    // /dev/shm size; 0 = 256 MB
	Seccomp  bool     // seccomp=unconfined (ROCm/HIP often needs it)

	CPUShares   int64    // CPU weight against other containers (Docker's default is 1024); 0 = default
	OOMScoreAdj int      // higher = killed first when memory runs out; 0 = default
	ROBinds     []string // host:container folders mounted read-only
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

// Create makes a container and returns its ID.
func (c *Client) Create(ctx context.Context, s Spec) (string, error) {
	exposed := map[string]struct{}{}
	bindings := map[string][]portBinding{}
	for _, p := range s.Ports {
		exposed[p] = struct{}{}
		bindings[p] = []portBinding{{HostIP: s.BindIP, HostPort: ""}}
	}
	shm := s.ShmMB
	if shm <= 0 {
		shm = 256
	}
	sec := []string{"no-new-privileges"}
	if s.Seccomp {
		sec = append(sec, "seccomp=unconfined")
	}
	host := map[string]any{
		"PortBindings":   bindings,
		"Memory":         s.MemoryMB << 20,
		"MemorySwap":     s.MemoryMB << 20, // no swap on top
		"NanoCpus":       int64(s.CPUs * 1e9),
		"SecurityOpt":    sec,
		"CapDrop":        []string{"ALL"},
		"ReadonlyRootfs": false,
		"ShmSize":        shm << 20,
		"Init":           true,
	}
	if s.PidsMax > 0 {
		host["PidsLimit"] = s.PidsMax
	}
	if s.CPUShares > 0 {
		host["CpuShares"] = s.CPUShares
	}
	if s.OOMScoreAdj != 0 {
		host["OomScoreAdj"] = s.OOMScoreAdj
	}
	if s.Network != "" {
		host["NetworkMode"] = s.Network
	}
	if len(s.CapAdd) > 0 {
		host["CapAdd"] = s.CapAdd
	}
	if len(s.ROBinds) > 0 {
		var binds []string
		for _, b := range s.ROBinds {
			binds = append(binds, b+":ro")
		}
		host["Binds"] = binds
	}
	if len(s.GroupAdd) > 0 {
		host["GroupAdd"] = s.GroupAdd
	}
	if len(s.Devices) > 0 {
		var devs []map[string]string
		for _, d := range s.Devices {
			devs = append(devs, map[string]string{"PathOnHost": d, "PathInContainer": d, "CgroupPermissions": "rwm"})
		}
		host["Devices"] = devs
	}
	if s.GPU == "nvidia" {
		host["DeviceRequests"] = []map[string]any{{
			"Driver":       "nvidia",
			"Count":        1,
			"Capabilities": [][]string{{"gpu", "graphics", "utility", "compute", "display"}},
		}}
	}
	body := map[string]any{
		"Image":        s.Image,
		"Env":          s.Env,
		"Labels":       s.Labels,
		"ExposedPorts": exposed,
		"HostConfig":   host,
	}
	if len(s.Cmd) > 0 {
		body["Cmd"] = s.Cmd
		body["Entrypoint"] = []string{}
	}
	if s.WorkDir != "" {
		body["WorkingDir"] = s.WorkDir
	}
	var out struct {
		ID string `json:"Id"`
	}
	path := "/containers/create"
	if s.Name != "" {
		path += "?name=" + url.QueryEscape(s.Name)
	}
	if err := c.doJSON(ctx, http.MethodPost, path, body, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// PutArchive unpacks a tar stream into dir inside the container.
func (c *Client) PutArchive(ctx context.Context, id, dir string, tar io.Reader) error {
	return c.do(ctx, http.MethodPut, "/containers/"+id+"/archive?path="+url.QueryEscape(dir), tar, "application/x-tar", nil)
}

// Start starts a created container.
func (c *Client) Start(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/start", nil, "", nil)
}

// Pull fetches an image unless it is already there.
func (c *Client) Pull(ctx context.Context, image string) error {
	if err := c.do(ctx, http.MethodGet, "/images/"+image+"/json", nil, "", nil); err == nil {
		return nil
	}
	name, tag := image, "latest"
	if i := strings.LastIndex(image, ":"); i > strings.LastIndex(image, "/") {
		name, tag = image[:i], image[i+1:]
	}
	if i := strings.Index(image, "@"); i > 0 {
		name, tag = image[:i], image[i+1:]
	}
	// The answer is a stream of progress lines; an error can come as the last one.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/images/create?fromImage="+url.QueryEscape(name)+"&tag="+url.QueryEscape(tag), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("docker pull %s: %w", image, err)
		}
		if m.Error != "" {
			return fmt.Errorf("docker pull %s: %s", image, m.Error)
		}
	}
}

// ImageDigest is the repo digest of a local image (name@sha256:…), or its ID.
func (c *Client) ImageDigest(ctx context.Context, image string) string {
	var out struct {
		ID          string   `json:"Id"`
		RepoDigests []string `json:"RepoDigests"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/images/"+image+"/json", nil, &out); err != nil {
		return ""
	}
	if len(out.RepoDigests) > 0 {
		return out.RepoDigests[0]
	}
	return out.ID
}

// Wait blocks until the container stops and returns its exit code.
func (c *Client) Wait(ctx context.Context, id string) (int, error) {
	var out struct {
		StatusCode int `json:"StatusCode"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/wait", nil, &out); err != nil {
		return -1, err
	}
	return out.StatusCode, nil
}

// Pause freezes a container; Unpause thaws it.
func (c *Client) Pause(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/pause", nil, "", nil)
}

// Unpause thaws a paused container.
func (c *Client) Unpause(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/containers/"+id+"/unpause", nil, "", nil)
}

// GetArchive returns a tar of path inside the container. The caller closes it.
func (c *Client) GetArchive(ctx context.Context, id, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/containers/"+id+"/archive?path="+url.QueryEscape(path), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	return resp.Body, nil
}

// Logs copies the container's stdout and stderr (since start) into w.
// With follow it keeps going until the container stops or ctx ends.
func (c *Client) Logs(ctx context.Context, id string, follow bool, w io.Writer) error {
	q := "stdout=1&stderr=1"
	if follow {
		q += "&follow=1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/containers/"+id+"/logs?"+q, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	return Demux(resp.Body, w)
}

// Demux copies Docker's multiplexed stream (8-byte frame headers) into w,
// stdout and stderr together. A stream with no headers is copied as is.
func Demux(r io.Reader, w io.Writer) error {
	head := make([]byte, 8)
	for {
		n, err := io.ReadFull(r, head)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			_, _ = w.Write(head[:n])
			if err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		if head[0] > 2 || head[1] != 0 || head[2] != 0 || head[3] != 0 {
			// Not framed (a TTY stream): copy the rest raw.
			_, _ = w.Write(head)
			_, err := io.Copy(w, r)
			return err
		}
		size := int64(head[4])<<24 | int64(head[5])<<16 | int64(head[6])<<8 | int64(head[7])
		if _, err := io.CopyN(w, r, size); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

// Exec runs cmd in a running container, copies its output into w, and
// returns its exit code.
func (c *Client) Exec(ctx context.Context, id string, cmd []string, env []string, dir string, w io.Writer) (int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	in := map[string]any{"Cmd": cmd, "AttachStdout": true, "AttachStderr": true, "Env": env}
	if dir != "" {
		in["WorkingDir"] = dir
	}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/exec", in, &created); err != nil {
		return -1, err
	}
	b, _ := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/exec/"+created.ID+"/start", bytes.NewReader(b))
	if err != nil {
		return -1, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return -1, fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return -1, &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	derr := Demux(resp.Body, w)
	resp.Body.Close()
	if ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if derr != nil {
		return -1, derr
	}
	var st struct {
		ExitCode int  `json:"ExitCode"`
		Running  bool `json:"Running"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/exec/"+created.ID+"/json", nil, &st); err != nil {
		return -1, err
	}
	return st.ExitCode, nil
}

// ExecStream starts cmd in a running container with its stdin and stdout
// joined to the returned connection: writes go to the command's stdin,
// reads come from its stdout (stderr is dropped). Closing it ends the
// stream. Workshop uses it to reach a workspace's ports with no network.
func (c *Client) ExecStream(ctx context.Context, id string, cmd []string) (io.ReadWriteCloser, error) {
	if c.dial == nil {
		return nil, fmt.Errorf("docker: this client can't open exec streams")
	}
	var created struct {
		ID string `json:"Id"`
	}
	in := map[string]any{"Cmd": cmd, "AttachStdin": true, "AttachStdout": true, "AttachStderr": true}
	if err := c.doJSON(ctx, http.MethodPost, "/containers/"+id+"/exec", in, &created); err != nil {
		return nil, err
	}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	body, _ := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	u, _ := url.Parse(c.base + "/exec/" + created.ID + "/start")
	req := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: docker\r\nContent-Type: application/json\r\nConnection: Upgrade\r\nUpgrade: tcp\r\nContent-Length: %d\r\n\r\n%s", u.Path, len(body), body)
	if _, err := io.WriteString(conn, req); err != nil {
		conn.Close()
		return nil, fmt.Errorf("docker: %w", err)
	}
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		conn.Close()
		return nil, &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(b))}
	}
	_ = conn.SetDeadline(time.Time{})
	pr, pw := io.Pipe()
	go func() {
		pw.CloseWithError(stdoutOnly(br, pw))
	}()
	return &execConn{conn: conn, r: pr}, nil
}

// stdoutOnly copies the stdout frames of a multiplexed exec stream to w
// and drops the stderr ones.
func stdoutOnly(r io.Reader, w io.Writer) error {
	head := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, head); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		size := int64(head[4])<<24 | int64(head[5])<<16 | int64(head[6])<<8 | int64(head[7])
		dst := w
		if head[0] != 1 {
			dst = io.Discard
		}
		if _, err := io.CopyN(dst, r, size); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

type execConn struct {
	conn net.Conn
	r    *io.PipeReader
}

func (e *execConn) Read(p []byte) (int, error)  { return e.r.Read(p) }
func (e *execConn) Write(p []byte) (int, error) { return e.conn.Write(p) }

// CloseWrite tells the command its stdin ended.
func (e *execConn) CloseWrite() error {
	if cw, ok := e.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

func (e *execConn) Close() error {
	_ = e.r.Close()
	return e.conn.Close()
}

// Stop stops a container, killing it after grace.
func (c *Client) Stop(ctx context.Context, id string, grace time.Duration) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/containers/%s/stop?t=%d", id, int(grace.Seconds())), nil, "", nil)
}

// Remove deletes a container and its anonymous volumes.
func (c *Client) Remove(ctx context.Context, id string) error {
	err := c.do(ctx, http.MethodDelete, "/containers/"+id+"?force=1&v=1", nil, "", nil)
	if NotFound(err) {
		return nil
	}
	return err
}

// State is the part of an inspect Workshop reads.
type State struct {
	Running  bool
	Paused   bool
	Status   string
	ExitCode int
	Ports    map[string]string // "7070/tcp" -> host port
}

// Inspect reads a container's state and published ports.
func (c *Client) Inspect(ctx context.Context, id string) (State, error) {
	var out struct {
		State struct {
			Running  bool   `json:"Running"`
			Paused   bool   `json:"Paused"`
			Status   string `json:"Status"`
			ExitCode int    `json:"ExitCode"`
		} `json:"State"`
		NetworkSettings struct {
			Ports map[string][]portBinding `json:"Ports"`
		} `json:"NetworkSettings"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/containers/"+id+"/json", nil, &out); err != nil {
		return State{}, err
	}
	st := State{Running: out.State.Running, Paused: out.State.Paused, Status: out.State.Status, ExitCode: out.State.ExitCode, Ports: map[string]string{}}
	for p, bs := range out.NetworkSettings.Ports {
		for _, b := range bs {
			if b.HostPort != "" {
				st.Ports[p] = b.HostPort
				break
			}
		}
	}
	return st, nil
}

// ListByLabel returns IDs of containers (running or not) with label=value,
// or with the label at all when value is empty.
func (c *Client) ListByLabel(ctx context.Context, label, value string) ([]string, error) {
	filter := label
	if value != "" {
		filter += "=" + value
	}
	f, _ := json.Marshal(map[string][]string{"label": {filter}})
	var out []struct {
		ID string `json:"Id"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/containers/json?all=1&filters="+url.QueryEscape(string(f)), nil, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out))
	for _, o := range out {
		ids = append(ids, o.ID)
	}
	return ids, nil
}

// Usage is one reading of a container's CPU and memory counters.
type Usage struct {
	CPUTotal   uint64 // container CPU time, ns
	SystemCPU  uint64 // host CPU time, ns
	OnlineCPUs int
	MemBytes   uint64 // in use, page cache left out
	MemLimit   uint64
}

// Stats reads a container's counters once, without waiting.
func (c *Client) Stats(ctx context.Context, id string) (Usage, error) {
	var out struct {
		CPUStats struct {
			CPUUsage struct {
				TotalUsage uint64 `json:"total_usage"`
			} `json:"cpu_usage"`
			SystemCPUUsage uint64 `json:"system_cpu_usage"`
			OnlineCPUs     int    `json:"online_cpus"`
		} `json:"cpu_stats"`
		MemoryStats struct {
			Usage uint64            `json:"usage"`
			Limit uint64            `json:"limit"`
			Stats map[string]uint64 `json:"stats"`
		} `json:"memory_stats"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/containers/"+id+"/stats?stream=false&one-shot=true", nil, &out); err != nil {
		return Usage{}, err
	}
	mem := out.MemoryStats.Usage
	// Same as `docker stats`: page cache is not the game's memory.
	if f, ok := out.MemoryStats.Stats["inactive_file"]; ok && f < mem {
		mem -= f
	} else if f, ok := out.MemoryStats.Stats["total_inactive_file"]; ok && f < mem {
		mem -= f
	}
	return Usage{CPUTotal: out.CPUStats.CPUUsage.TotalUsage, SystemCPU: out.CPUStats.SystemCPUUsage, OnlineCPUs: out.CPUStats.OnlineCPUs,
		MemBytes: mem, MemLimit: out.MemoryStats.Limit}, nil
}

// CoresUsed is how many CPU cores the container used between two readings.
func CoresUsed(prev, cur Usage) float64 {
	if cur.CPUTotal < prev.CPUTotal || cur.SystemCPU <= prev.SystemCPU || cur.OnlineCPUs == 0 {
		return 0
	}
	return float64(cur.CPUTotal-prev.CPUTotal) / float64(cur.SystemCPU-prev.SystemCPU) * float64(cur.OnlineCPUs)
}

// BuildSpec is one image build, held to the run's CPUs and memory. The
// legacy builder is asked for (version=1): its steps are ordinary
// containers, under the daemon's cgroup and user namespace, with limits.
type BuildSpec struct {
	Tag        string
	Dockerfile string
	CPUs       float64
	MemoryMB   int64
	NoNetwork  bool
}

// Build builds an image from a tar of the context, writing the output to out.
func (c *Client) Build(ctx context.Context, b BuildSpec, buildContext io.Reader, out io.Writer) error {
	mem := strconv.FormatInt(b.MemoryMB<<20, 10)
	q := url.Values{
		"version": {"1"}, "t": {b.Tag}, "dockerfile": {b.Dockerfile}, "rm": {"1"}, "forcerm": {"1"},
		"memory": {mem}, "memswap": {mem},
		"cpuperiod": {"100000"}, "cpuquota": {strconv.FormatInt(int64(b.CPUs*100000), 10)},
	}
	if b.NoNetwork {
		q.Set("networkmode", "none")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/build?"+q.Encode(), buildContext)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-tar")
	// The client's own timeout is for short calls; ctx bounds a build.
	hc := *c.http
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &Error{Status: resp.StatusCode, Message: strings.TrimSpace(string(msg))}
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Stream string `json:"stream"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				return nil
			}
			return fmt.Errorf("docker build: %w", err)
		}
		if m.Error != "" {
			return fmt.Errorf("docker build: %s", m.Error)
		}
		_, _ = io.WriteString(out, m.Stream)
	}
}

// Image is what an image says about running it.
type Image struct {
	Entrypoint []string
	Cmd        []string
	WorkDir    string
	Ports      []int // the TCP ports it exposes, from 1024, lowest first
}

// ImageConfig reads an image's run settings.
func (c *Client) ImageConfig(ctx context.Context, image string) (Image, error) {
	var out struct {
		Config struct {
			Entrypoint   []string
			Cmd          []string
			WorkingDir   string
			ExposedPorts map[string]struct{}
		}
	}
	if err := c.doJSON(ctx, http.MethodGet, "/images/"+image+"/json", nil, &out); err != nil {
		return Image{}, err
	}
	img := Image{Entrypoint: out.Config.Entrypoint, Cmd: out.Config.Cmd, WorkDir: out.Config.WorkingDir}
	for p := range out.Config.ExposedPorts {
		n, proto, _ := strings.Cut(p, "/")
		// 2375 and 2376 are a Docker daemon's, left over from a dind base
		// image: never an app's web page.
		if v, err := strconv.Atoi(n); err == nil && v >= 1024 && v <= 65535 && v != 2375 && v != 2376 && proto != "udp" {
			img.Ports = append(img.Ports, v)
		}
	}
	slices.Sort(img.Ports)
	return img, nil
}

// RemoveImage deletes a built image.
func (c *Client) RemoveImage(ctx context.Context, image string) error {
	return c.do(ctx, http.MethodDelete, "/images/"+image, nil, "", nil)
}
