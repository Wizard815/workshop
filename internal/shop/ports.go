package shop

import (
	"bytes"
	"context"
	"debug/elf"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A workspace's ports: the caller that owns a workspace may reach a few
// ports inside it through /api/runs/{id}/port/{port}/. Workshop gets there
// with an exec stream into the container (a relay that joins stdin and
// stdout to 127.0.0.1:<port>), not over a network, so it works for
// workspaces with network off too. It is no more than exec already allows.

// maxPorts is how many ports one workspace may open.
const maxPorts = 4

// relayPath is where Workshop puts its own binary inside a workspace with
// ports; it runs there as "relay <port>".
const relayPath = "/work/.workshop/relay"

func checkPorts(s Spec) error {
	if len(s.Ports) == 0 {
		return nil
	}
	if !s.Keep {
		return errors.New("ports are for workspaces (keep: true); a job can write what it needs to /work/out")
	}
	if len(s.Ports) > maxPorts {
		return fmt.Errorf("%d ports: %d at most", len(s.Ports), maxPorts)
	}
	seen := map[int]bool{}
	for _, p := range s.Ports {
		if p < 1 || p > 65535 {
			return fmt.Errorf("port %d: give a port from 1 to 65535", p)
		}
		if seen[p] {
			return fmt.Errorf("port %d is listed twice", p)
		}
		seen[p] = true
	}
	return nil
}

// Relay joins stdin and stdout to 127.0.0.1:port. It is "workshop relay
// <port>", run inside a workspace by the port proxy.
func Relay(port string, in io.Reader, out io.Writer) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("relay: port %q is not a port number", port)
	}
	var conn net.Conn
	// The app may still be starting; give it a moment.
	for i := 0; ; i++ {
		conn, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", port), 2*time.Second)
		if err == nil || i == 4 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("relay: nothing answers on port %s in the workspace: %w", port, err)
	}
	defer conn.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(conn, in)
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		close(done)
	}()
	_, err = io.Copy(out, conn)
	return err
}

// putRelay copies Workshop's own binary into a workspace that asked for ports.
func (s *Shop) putRelay(ctx context.Context, cid string) error {
	bin := s.cfg.RelayBin
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		bin = exe
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		return fmt.Errorf("read the relay (%s): %w", bin, err)
	}
	if !static(data) {
		return fmt.Errorf("the relay (%s) needs shared libraries, so it won't start in most images; build Workshop with CGO_ENABLED=0 (the Dockerfile does) or set WORKSHOP_RELAY_BIN to a static build", bin)
	}
	var buf bytes.Buffer
	t := newTar(&buf, int64(len(data))+1)
	if err := t.file(strings.TrimPrefix(relayPath, "/"), 0o755, data); err != nil {
		return err
	}
	if err := t.tw.Close(); err != nil {
		return err
	}
	return s.dk.PutArchive(ctx, cid, "/", &buf)
}

// static says whether an ELF binary runs without a loader (no PT_INTERP).
func static(b []byte) bool {
	f, err := elf.NewFile(bytes.NewReader(b))
	if err != nil {
		return false
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return false
		}
	}
	return true
}

// streamConn makes an exec stream look like a net.Conn for http.Transport.
type streamConn struct {
	io.ReadWriteCloser
	name string
}

type portAddr string

func (a portAddr) Network() string { return "workshop-port" }
func (a portAddr) String() string  { return string(a) }

func (c *streamConn) LocalAddr() net.Addr              { return portAddr("workshop") }
func (c *streamConn) RemoteAddr() net.Addr             { return portAddr(c.name) }
func (c *streamConn) SetDeadline(time.Time) error      { return nil }
func (c *streamConn) SetReadDeadline(time.Time) error  { return nil }
func (c *streamConn) SetWriteDeadline(time.Time) error { return nil }
func (c *streamConn) CloseWrite() error {
	if cw, ok := c.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// DialPort opens a connection to a port inside a ready workspace.
func (s *Shop) DialPort(ctx context.Context, id string, port int) (net.Conn, error) {
	r, ok := s.get(id)
	if !ok || r.Kind != "workspace" || r.Container == "" {
		return nil, errors.New("no workspace with that id")
	}
	if s.portDial != nil {
		return s.portDial(ctx, *r, port)
	}
	if s.dk == nil {
		return nil, errors.New("this Workshop has no local Docker")
	}
	st, err := s.dk.ExecStream(ctx, r.Container, []string{relayPath, "relay", strconv.Itoa(port)})
	if err != nil {
		return nil, err
	}
	return &streamConn{ReadWriteCloser: st, name: fmt.Sprintf("%s:%d", id, port)}, nil
}

// portOpen checks a port request and wakes the workspace. It returns the
// error to show and its status code.
func (s *Shop) portOpen(ctx context.Context, id string, port int) (int, error) {
	r, ok := s.get(id)
	if !ok || r.Kind != "workspace" {
		return 404, errors.New("ports are only on workspaces")
	}
	if r.State != Ready && r.State != Paused {
		return 409, fmt.Errorf("the workspace is %s, not ready", r.State)
	}
	listed := false
	for _, p := range r.Spec.Ports {
		listed = listed || p == port
	}
	if !listed {
		return 404, fmt.Errorf("port %d isn't one of this workspace's ports (start it with \"ports\": [%d])", port, port)
	}
	if r.State == Paused {
		if err := s.dk.Unpause(ctx, r.Container); err != nil {
			return 502, fmt.Errorf("couldn't wake the workspace: %w", err)
		}
	}
	s.set(id, func(x *Run) { x.State, x.LastUsed = Ready, unix(s.now()) })
	return 0, nil
}

// portProxy serves /api/runs/{id}/port/{port}/{rest...}.
type portProxy struct {
	s    *Shop
	once sync.Once
	rp   *httputil.ReverseProxy
}

func (p *portProxy) proxy() *httputil.ReverseProxy {
	p.once.Do(func() {
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				host, _, _ := net.SplitHostPort(addr)
				i := strings.LastIndex(host, ".p")
				if i < 0 {
					return nil, fmt.Errorf("bad port address %q", addr)
				}
				port, err := strconv.Atoi(host[i+2:])
				if err != nil {
					return nil, fmt.Errorf("bad port address %q", addr)
				}
				return p.s.DialPort(ctx, host[:i], port)
			},
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: 3 * time.Minute,
			DisableCompression:    true,
		}
		p.rp = &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				id, port, rest := pr.In.PathValue("id"), pr.In.PathValue("port"), pr.In.PathValue("rest")
				pr.Out.URL.Scheme = "http"
				pr.Out.URL.Host = id + ".p" + port
				pr.Out.URL.Path = "/" + rest
				pr.Out.URL.RawPath = ""
				pr.Out.Host = "127.0.0.1:" + port
				// Workshop's own key and login never go into the workspace.
				pr.Out.Header.Del("Authorization")
				pr.Out.Header.Del("Cookie")
				pr.Out.Header.Set("X-Forwarded-Prefix", "/api/runs/"+id+"/port/"+port)
			},
			Transport: tr,
			ErrorHandler: func(rw http.ResponseWriter, r *http.Request, err error) {
				fail(rw, 502, "nothing answered on that port in the workspace: "+Redact(err.Error()))
			},
		}
	})
	return p.rp
}

func (w *Web) servePort(pp *portProxy) handler {
	return func(rw http.ResponseWriter, r *http.Request, c Caller, read bool) {
		run, ok := w.run(rw, r, c, read)
		if !ok {
			return
		}
		port, err := strconv.Atoi(r.PathValue("port"))
		if err != nil {
			fail(rw, 404, "give a port number")
			return
		}
		if code, err := w.S.portOpen(r.Context(), run.ID, port); err != nil {
			fail(rw, code, err.Error())
			return
		}
		// The app inside decides about framing (noVNC is shown in a frame).
		rw.Header().Del("X-Frame-Options")
		pp.proxy().ServeHTTP(rw, r)
	}
}
