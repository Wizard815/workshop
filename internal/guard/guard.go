// Package guard is the filter between Workshop's app and its own Docker.
// Only the guard can reach the real Docker socket; the app talks to the
// guard's socket instead. The guard passes the calls Workshop makes and
// refuses the rest, and it checks every container and exec it is asked to
// create: no privileged mode, no mounts, no host namespaces, all
// capabilities dropped but Caps, a CPU and memory limit always, devices
// only from the local GPUs. So taking over the app gets no more than a run
// already has.
package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Caps are what a run's root may still do once everything else is dropped
// (what package managers need). The app asks for exactly these.
var Caps = []string{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "SETUID", "SETGID", "KILL", "NET_BIND_SERVICE"}

// Policy is what the guard lets a container have beyond the locked-down
// default. The zero Policy allows no devices and no GPU.
type Policy struct {
	Devices     map[string]bool // device paths a run may get (local GPUs)
	GIDs        bool            // runs may join extra groups (a local GPU's)
	Seccomp     bool            // seccomp=unconfined (a local GPU needs it)
	NVIDIA      bool            // the NVIDIA runtime's GPUs
	MaxCPUs     float64         // 0 = no cap beyond "some limit"
	MaxMemoryMB int64
	Binds       map[string]bool // exact read-only binds a run may get ("src:/models:ro")
}

// Guard is an http.Handler that forwards allowed calls to Docker.
type Guard struct {
	Policy Policy
	proxy  *httputil.ReverseProxy
}

// New forwards to the Docker socket at upstream (a file path).
func New(upstream string, p Policy) *Guard {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", upstream)
	}
	return newGuard(&http.Transport{DialContext: dial, DisableCompression: true}, p)
}

func newGuard(tr http.RoundTripper, p Policy) *Guard {
	target, _ := url.Parse("http://docker")
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.Transport = tr
	rp.FlushInterval = -1 // logs, pulls and exec streams go through as they come
	rp.ErrorLog = log.New(io.Discard, "", 0)
	return &Guard{Policy: p, proxy: rp}
}

const maxBody = 1 << 20

var (
	reVer = regexp.MustCompile(`^/v[0-9]+\.[0-9]+(/.*)$`)
	reID  = `[A-Za-z0-9][A-Za-z0-9_.-]{0,127}`
	// method + path (without the API version) Workshop's client uses.
	routes = []struct {
		method string
		re     *regexp.Regexp
		check  string // "" | create | exec | pull
	}{
		{"GET", regexp.MustCompile(`^/_ping$`), ""},
		{"HEAD", regexp.MustCompile(`^/_ping$`), ""},
		{"GET", regexp.MustCompile(`^/containers/json$`), ""},
		{"POST", regexp.MustCompile(`^/containers/create$`), "create"},
		{"GET", regexp.MustCompile(`^/containers/` + reID + `/(json|logs|stats|archive)$`), ""},
		{"PUT", regexp.MustCompile(`^/containers/` + reID + `/archive$`), ""},
		{"POST", regexp.MustCompile(`^/containers/` + reID + `/(start|wait|pause|unpause|stop)$`), ""},
		{"DELETE", regexp.MustCompile(`^/containers/` + reID + `$`), ""},
		{"POST", regexp.MustCompile(`^/containers/` + reID + `/exec$`), "exec"},
		{"POST", regexp.MustCompile(`^/exec/[A-Za-z0-9]{1,128}/start$`), ""},
		{"GET", regexp.MustCompile(`^/exec/[A-Za-z0-9]{1,128}/json$`), ""},
		{"POST", regexp.MustCompile(`^/images/create$`), "pull"},
		{"GET", regexp.MustCompile(`^/images/[A-Za-z0-9][A-Za-z0-9_./:@-]{0,255}/json$`), ""},
		// Stations: building an image, and removing only built ones.
		{"POST", regexp.MustCompile(`^/build$`), "build"},
		{"DELETE", regexp.MustCompile(`^/images/localhost/station/[a-z0-9-]+/[a-z0-9-]+:[a-z0-9-]+$`), ""},
	}
)

func (g *Guard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if m := reVer.FindStringSubmatch(path); m != nil {
		path = m[1]
	}
	if strings.Contains(path, "..") || strings.Contains(path, "//") {
		deny(w, r, "a path with .. or //")
		return
	}
	check, ok := "", false
	for _, rt := range routes {
		if rt.method == r.Method && rt.re.MatchString(path) {
			check, ok = rt.check, true
			break
		}
	}
	if !ok {
		deny(w, r, "not a call Workshop makes")
		return
	}
	switch check {
	case "pull":
		for k := range r.URL.Query() {
			if k != "fromImage" && k != "tag" && k != "platform" {
				deny(w, r, "images/create with "+k+" (pulls only)")
				return
			}
		}
		if r.URL.Query().Get("fromImage") == "" {
			deny(w, r, "images/create without fromImage (pulls only)")
			return
		}
	case "build":
		if why := g.Policy.checkBuild(r.URL.Query()); why != "" {
			deny(w, r, why)
			return
		}
		if r.Header.Get("Content-Type") != "application/x-tar" {
			deny(w, r, "a build whose context isn't a tar")
			return
		}
		r.Header.Del("X-Registry-Config")
		r.Header.Del("X-Registry-Auth")
	case "create", "exec":
		if check == "create" {
			for k := range r.URL.Query() {
				if k != "name" {
					deny(w, r, "containers/create with "+k)
					return
				}
			}
		}
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		r.Body.Close()
		if err != nil || len(b) > maxBody {
			deny(w, r, "a body that couldn't be read or is over 1 MB")
			return
		}
		var why string
		if check == "create" {
			why = g.Policy.checkCreate(b)
		} else {
			why = checkExec(b)
		}
		if why != "" {
			deny(w, r, why)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(b))
		r.ContentLength = int64(len(b))
		r.Header.Set("Content-Length", fmt.Sprint(len(b)))
	}
	g.proxy.ServeHTTP(w, r)
}

func deny(w http.ResponseWriter, r *http.Request, why string) {
	log.Printf("guard: refused %s %s: %s", r.Method, r.URL.Path, why)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "workshop guard: " + why})
}

// decode reads a JSON object and refuses keys outside allowed.
func decode(b []byte, allowed ...string) (map[string]json.RawMessage, string) {
	var m map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, "a body that isn't a JSON object"
	}
	if dec.More() {
		return nil, "more than one JSON value"
	}
	ok := map[string]bool{}
	for _, k := range allowed {
		ok[k] = true
	}
	for k := range m {
		if !ok[k] {
			return nil, fmt.Sprintf("%q isn't allowed", k)
		}
	}
	return m, ""
}

func (p Policy) checkCreate(b []byte) string {
	top, why := decode(b, "Image", "Env", "Labels", "ExposedPorts", "HostConfig", "Cmd", "Entrypoint", "WorkingDir")
	if why != "" {
		return why
	}
	raw, ok := top["HostConfig"]
	if !ok {
		return "no HostConfig (every run needs limits)"
	}
	hc, why := decode(raw, "PortBindings", "Memory", "MemorySwap", "NanoCpus", "SecurityOpt", "CapDrop", "CapAdd",
		"ReadonlyRootfs", "ShmSize", "Init", "PidsLimit", "CpuShares", "OomScoreAdj", "NetworkMode", "GroupAdd",
		"Devices", "DeviceRequests", "Binds")
	if why != "" {
		return "HostConfig: " + why
	}
	var mem, swap, nano, pids int64
	if json.Unmarshal(hc["Memory"], &mem) != nil || mem <= 0 {
		return "no memory limit"
	}
	if json.Unmarshal(hc["MemorySwap"], &swap) != nil || swap != mem {
		return "MemorySwap must equal Memory (no swap on top)"
	}
	if json.Unmarshal(hc["NanoCpus"], &nano) != nil || nano <= 0 {
		return "no CPU limit"
	}
	if json.Unmarshal(hc["PidsLimit"], &pids) != nil || pids <= 0 {
		return "no pids limit"
	}
	if p.MaxMemoryMB > 0 && mem > p.MaxMemoryMB<<20 {
		return fmt.Sprintf("memory over the %d MB a run may have", p.MaxMemoryMB)
	}
	if p.MaxCPUs > 0 && float64(nano) > p.MaxCPUs*1e9+1 {
		return fmt.Sprintf("CPUs over the %v a run may have", p.MaxCPUs)
	}
	var drop, add, sec, groups []string
	if json.Unmarshal(hc["CapDrop"], &drop) != nil || !has(drop, "ALL") {
		return "CapDrop must be ALL"
	}
	if raw, ok := hc["CapAdd"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &add) != nil {
			return "CapAdd isn't a list"
		}
		for _, c := range add {
			if !has(Caps, strings.TrimPrefix(strings.ToUpper(c), "CAP_")) {
				return "capability " + c + " isn't allowed"
			}
		}
	}
	if json.Unmarshal(hc["SecurityOpt"], &sec) != nil || !has(sec, "no-new-privileges") {
		return "SecurityOpt must have no-new-privileges"
	}
	for _, o := range sec {
		if o == "no-new-privileges" || o == "no-new-privileges:true" || (o == "seccomp=unconfined" && p.Seccomp) {
			continue
		}
		return "security option " + o + " isn't allowed"
	}
	if raw, ok := hc["NetworkMode"]; ok {
		var n string
		if json.Unmarshal(raw, &n) != nil || (n != "" && n != "none" && n != "bridge" && n != "default") {
			return "network mode " + string(raw) + " isn't allowed (none or bridge only)"
		}
	}
	var ro bool
	if raw, ok := hc["ReadonlyRootfs"]; ok && json.Unmarshal(raw, &ro) != nil {
		return "ReadonlyRootfs isn't true or false"
	}
	if raw, ok := hc["GroupAdd"]; ok && string(raw) != "null" {
		if !p.GIDs {
			return "GroupAdd without a local GPU"
		}
		if json.Unmarshal(raw, &groups) != nil {
			return "GroupAdd isn't a list"
		}
		for _, g := range groups {
			if g == "" || strings.Trim(g, "0123456789") != "" || g == "0" {
				return "group " + g + " isn't allowed (numbers only, not 0)"
			}
		}
	}
	if raw, ok := hc["Binds"]; ok && string(raw) != "null" {
		var binds []string
		if json.Unmarshal(raw, &binds) != nil {
			return "Binds isn't a list"
		}
		for _, b := range binds {
			if !p.Binds[b] {
				return "bind " + b + " isn't allowed"
			}
		}
	}
	if raw, ok := hc["Devices"]; ok && string(raw) != "null" {
		var devs []struct {
			PathOnHost, PathInContainer, CgroupPermissions string
		}
		if json.Unmarshal(raw, &devs) != nil {
			return "Devices isn't a list"
		}
		for _, d := range devs {
			if !p.Devices[d.PathOnHost] || d.PathInContainer != d.PathOnHost {
				return "device " + d.PathOnHost + " isn't a local GPU's"
			}
		}
	}
	if raw, ok := hc["DeviceRequests"]; ok && string(raw) != "null" {
		var reqs []struct {
			Driver string
		}
		if !p.NVIDIA || json.Unmarshal(raw, &reqs) != nil {
			return "DeviceRequests without a local NVIDIA GPU"
		}
		for _, r := range reqs {
			if r.Driver != "nvidia" {
				return "device driver " + r.Driver + " isn't allowed"
			}
		}
	}
	if raw, ok := hc["PortBindings"]; ok && string(raw) != "null" {
		var pb map[string][]struct{ HostIP, HostPort string }
		if json.Unmarshal(raw, &pb) != nil {
			return "PortBindings isn't a map"
		}
	}
	return ""
}

func checkExec(b []byte) string {
	m, why := decode(b, "Cmd", "AttachStdin", "AttachStdout", "AttachStderr", "Env", "WorkingDir", "Tty")
	if why != "" {
		return "exec: " + why
	}
	var cmd []string
	if json.Unmarshal(m["Cmd"], &cmd) != nil || len(cmd) == 0 {
		return "exec without a command"
	}
	return ""
}

func has(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Serve answers on l until ctx ends.
func Serve(ctx context.Context, l net.Listener, g *Guard) error {
	srv := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(l); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

var (
	reStationTag = regexp.MustCompile(`^localhost/station/[a-z0-9-]+/[a-z0-9-]+:[a-z0-9-]+$`)
	buildKeys    = map[string]bool{"version": true, "t": true, "dockerfile": true, "rm": true, "forcerm": true,
		"memory": true, "memswap": true, "cpuperiod": true, "cpuquota": true, "networkmode": true}
)

// checkBuild lets through one kind of image build: the legacy builder, a
// station's name, a CPU and memory limit, and none or the default network.
// Anything else (a remote context, host network, extra hosts, another
// cgroup, security options) is refused because its key isn't listed.
func (p Policy) checkBuild(q url.Values) string {
	for k, v := range q {
		if !buildKeys[k] || len(v) != 1 {
			return "build with " + k
		}
	}
	if q.Get("version") != "1" {
		return "a build that isn't the legacy builder (version=1)"
	}
	if !reStationTag.MatchString(q.Get("t")) {
		return "a build tagged other than localhost/station/..."
	}
	if d := q.Get("dockerfile"); d == "" || strings.HasPrefix(d, "/") || strings.Contains(d, "..") {
		return "dockerfile " + d
	}
	if n := q.Get("networkmode"); n != "" && n != "none" {
		return "build network " + n
	}
	num := func(k string) int64 {
		n, _ := strconv.ParseInt(q.Get(k), 10, 64)
		return n
	}
	mem := num("memory")
	if mem <= 0 || num("memswap") != mem || (p.MaxMemoryMB > 0 && mem > p.MaxMemoryMB<<20) {
		return "a build without a memory limit, or over one run's"
	}
	quota := num("cpuquota")
	if num("cpuperiod") != 100000 || quota <= 0 || (p.MaxCPUs > 0 && float64(quota) > p.MaxCPUs*100000) {
		return "a build without a CPU limit, or over one run's"
	}
	return ""
}
