package shop

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A workspace with preview gets a port of its own on Workshop, so an app's
// web page works: its paths start at / and its own login headers and cookies
// reach it. Workshop's key is not asked for there: anyone who can reach the
// port reaches the app, so the app's own login is what protects it.

// parsePortRange reads "8720-8729"; empty = none.
func parsePortRange(s string) ([]int, error) {
	if s == "" {
		return nil, nil
	}
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		b = a
	}
	from, err1 := strconv.Atoi(strings.TrimSpace(a))
	to, err2 := strconv.Atoi(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || from < 1024 || to > 65535 || to < from || to-from >= 100 {
		return nil, fmt.Errorf("%q: write a range like 8720-8729 (1024 to 65535, 100 at most)", s)
	}
	var out []int
	for p := from; p <= to; p++ {
		out = append(out, p)
	}
	return out, nil
}

// Previews opens and closes workspaces' own ports until ctx ends.
func (s *Shop) Previews(ctx context.Context) {
	open := map[string]*http.Server{}
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		s.syncPreviews(open)
		select {
		case <-ctx.Done():
			for _, srv := range open {
				_ = srv.Close()
			}
			return
		case <-t.C:
		}
	}
}

func (s *Shop) syncPreviews(open map[string]*http.Server) {
	s.mu.Lock()
	want := map[string]Run{}
	var stale []string
	for id, r := range s.runs {
		if r.Kind == "workspace" && r.Spec.Preview > 0 && (r.State == Ready || r.State == Paused) {
			want[id] = *r
		} else if r.PreviewPort != 0 && open[id] == nil {
			stale = append(stale, id) // left from before a restart
		}
	}
	s.mu.Unlock()
	for _, id := range stale {
		s.set(id, func(x *Run) { x.PreviewPort = 0 })
	}
	for id, srv := range open {
		if _, ok := want[id]; !ok {
			_ = srv.Close()
			delete(open, id)
			s.set(id, func(x *Run) { x.PreviewPort = 0 })
		}
	}
	for id, r := range want {
		if open[id] != nil {
			continue
		}
		// A workspace keeps its port across restarts when it is still free.
		ports := s.cfg.PreviewPorts
		if slices.Contains(ports, r.PreviewPort) {
			ports = append([]int{r.PreviewPort}, ports...)
		}
		port := 0
		for _, p := range ports {
			l, err := net.Listen("tcp", ":"+strconv.Itoa(p))
			if err != nil {
				continue
			}
			srv := &http.Server{Handler: s.previewHandler(id, r.Spec.Preview), ReadHeaderTimeout: 10 * time.Second}
			go func() { _ = srv.Serve(l) }()
			open[id], port = srv, p
			break
		}
		if port != r.PreviewPort {
			s.set(id, func(x *Run) { x.PreviewPort = port })
			if port != 0 {
				s.appendLog(id, fmt.Sprintf("== workshop: its web page is on port %d\n", port))
			} else if len(s.cfg.PreviewPorts) > 0 {
				log.Printf("preview: no free port for %s", id)
			}
		}
	}
}

// previewHandler passes everything to the app, less Workshop's own login:
// browsers send a host's cookies to all of its ports.
func (s *Shop) previewHandler(id string, port int) http.Handler {
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = id + ".p" + strconv.Itoa(port)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Del("Cookie")
			for _, c := range pr.In.Cookies() {
				if c.Name != cookieName {
					pr.Out.AddCookie(c)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			set := resp.Header.Values("Set-Cookie")
			resp.Header.Del("Set-Cookie")
			for _, v := range set {
				if name, _, _ := strings.Cut(v, "="); strings.TrimSpace(name) != cookieName {
					resp.Header.Add("Set-Cookie", v)
				}
			}
			return nil
		},
		Transport: s.portProxy().Transport,
		ErrorHandler: func(rw http.ResponseWriter, r *http.Request, err error) {
			fail(rw, 502, "the app didn't answer: is its server up yet?")
		},
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if err := s.PortOpen(r.Context(), id, port); err != nil {
			fail(rw, 409, err.Error())
			return
		}
		rp.ServeHTTP(rw, r)
	})
}
