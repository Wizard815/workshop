package shop

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ConfigFromEnv reads WORKSHOP_* (and FORGE_URL, FORGE_TOKEN) from env, a
// list of KEY=value lines (os.Environ()).
func ConfigFromEnv(env []string) (Config, error) {
	vals := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		vals[k] = strings.TrimSpace(v)
	}
	get := func(k, def string) string {
		if v := vals[k]; v != "" {
			return v
		}
		return def
	}
	var errs []string
	num := func(k string, def float64) float64 {
		v := get(k, "")
		if v == "" {
			return def
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s=%q is not a number", k, v))
			return def
		}
		return f
	}
	dur := func(k string, def time.Duration) time.Duration {
		v := get(k, "")
		if v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s=%q is not a duration like 10m or 2h", k, v))
			return def
		}
		return d
	}
	c := Config{
		Addr:      get("WORKSHOP_ADDR", ":8175"),
		PublicURL: strings.TrimRight(get("WORKSHOP_PUBLIC_URL", "http://localhost:8175"), "/"),
		DataDir:   get("WORKSHOP_DATA", "/data"),
		Token:     get("WORKSHOP_TOKEN", ""),
		ReadToken: get("WORKSHOP_READ_TOKEN", ""),
		Open:      get("WORKSHOP_OPEN", "") == "1",

		DockerHost:    get("WORKSHOP_DOCKER_HOST", ""),
		Models:        get("WORKSHOP_MODELS", ""),
		TotalCPUs:     num("WORKSHOP_TOTAL_CPUS", 4),
		TotalMemoryMB: int64(num("WORKSHOP_TOTAL_MEMORY_MB", 8192)),
		MaxCPUs:       num("WORKSHOP_MAX_CPUS", 0),
		MaxMemoryMB:   int64(num("WORKSHOP_MAX_MEMORY_MB", 0)),
		BusyLoad:      num("WORKSHOP_BUSY_LOAD", 0.8),

		ForgeURL:     get("FORGE_URL", ""),
		ForgeToken:   get("FORGE_TOKEN", ""),
		TestsRepo:    get("WORKSHOP_TESTS_REPO", ""),
		TestsRef:     get("WORKSHOP_TESTS_REF", "main"),
		Workflow:     get("WORKSHOP_WORKFLOW", "workshop-run.yml"),
		ForgeRunners: ParseMap(get("WORKSHOP_FORGE_RUNNERS", "cpu=ubuntu-latest")),

		DefaultImage:    get("WORKSHOP_IMAGE", "debian:bookworm-slim"),
		DefaultCPUs:     num("WORKSHOP_CPUS", 1),
		DefaultMemoryMB: int64(num("WORKSHOP_MEMORY_MB", 1024)),
		DefaultMinutes:  int(num("WORKSHOP_MINUTES", 15)),
		MaxMinutes:      int(num("WORKSHOP_MAX_MINUTES", 360)),
		DefaultHours:    num("WORKSHOP_HOURS", 8),
		DefaultGPU:      get("WORKSHOP_GPU", ""),
		GPUCPUs:         num("WORKSHOP_GPU_CPUS", 4),
		GPUMemoryMB:     int64(num("WORKSHOP_GPU_MEMORY_MB", 8192)),
		GPUShmMB:        int64(num("WORKSHOP_GPU_SHM_MB", 2048)),
		GPURetry:        get("WORKSHOP_GPU_RETRY", "on") != "off",
		QueueWait:       dur("WORKSHOP_QUEUE_WAIT", 2*time.Hour),
		IdlePause:       dur("WORKSHOP_IDLE_PAUSE", 10*time.Minute),
		RelayBin:        get("WORKSHOP_RELAY_BIN", ""),
		MaxInMB:         int64(num("WORKSHOP_MAX_IN_MB", 512)),
		MaxOutMB:        int64(num("WORKSHOP_MAX_OUT_MB", 1024)),
		KeepRuns:        int(num("WORKSHOP_KEEP_RUNS", 500)),
	}
	preview, err := parsePortRange(get("WORKSHOP_PREVIEW_PORTS", ""))
	if err != nil {
		return c, fmt.Errorf("WORKSHOP_PREVIEW_PORTS: %w", err)
	}
	c.PreviewPorts = preview
	gpus, err := ParseGPUs(get("WORKSHOP_GPUS", ""))
	if err != nil {
		errs = append(errs, "WORKSHOP_GPUS: "+err.Error())
	}
	c.GPUs = gpus
	c.LocalGPUs = map[string]bool{}
	for _, k := range strings.Split(get("WORKSHOP_LOCAL_GPUS", ""), ",") {
		if k = strings.TrimSpace(k); k != "" {
			if _, ok := gpus[k]; !ok {
				errs = append(errs, fmt.Sprintf("WORKSHOP_LOCAL_GPUS names %q, which WORKSHOP_GPUS doesn't describe", k))
			}
			c.LocalGPUs[k] = true
		}
	}
	for k := range c.ForgeRunners {
		if _, ok := gpus[k]; k != "cpu" && !ok && !strings.Contains(k, "/") {
			errs = append(errs, fmt.Sprintf("WORKSHOP_FORGE_RUNNERS names %q, which WORKSHOP_GPUS doesn't describe", k))
		}
	}
	if c.Token != "" && len(c.Token) < 24 {
		errs = append(errs, "WORKSHOP_TOKEN is shorter than 24 characters; use openssl rand -hex 24")
	}
	if c.ReadToken != "" && len(c.ReadToken) < 24 {
		errs = append(errs, "WORKSHOP_READ_TOKEN is shorter than 24 characters")
	}
	if g := c.DefaultGPU; g != "" && g != "none" && g != "auto" && !c.gpuKinds()[g] {
		errs = append(errs, fmt.Sprintf("WORKSHOP_GPU=%s: no GPU of that kind can run here (WORKSHOP_GPUS plus WORKSHOP_LOCAL_GPUS or WORKSHOP_FORGE_RUNNERS), and it isn't auto", g))
	}
	// The GPU picker.
	c.GPUStatusURL = get("WORKSHOP_GPU_STATUS_URL", "")
	if u := c.GPUStatusURL; u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		errs = append(errs, fmt.Sprintf("WORKSHOP_GPU_STATUS_URL=%q is not an http(s) URL", u))
	}
	c.GPUFreeUtil = num("WORKSHOP_GPU_FREE_UTIL", 10)
	c.GPUNeedMB = int64(num("WORKSHOP_GPU_NEED_MB", 2048))
	c.GPUStatusMaxMiB = int64(num("WORKSHOP_GPU_STATUS_MAX_MIB", 1024))
	c.GPUMaxTemp = num("WORKSHOP_GPU_MAX_TEMP", 80)
	c.GPUSlots = int(num("WORKSHOP_GPU_SLOTS", 0))
	switch {
	case c.GPUFreeUtil < 0 || c.GPUFreeUtil > 100:
		errs = append(errs, fmt.Sprintf("WORKSHOP_GPU_FREE_UTIL=%g: a percent from 0 to 100", c.GPUFreeUtil))
	case c.GPUNeedMB < 0 || c.GPUStatusMaxMiB < 0:
		errs = append(errs, "WORKSHOP_GPU_NEED_MB and WORKSHOP_GPU_STATUS_MAX_MIB can't be below 0")
	case c.GPUMaxTemp < 0:
		errs = append(errs, "WORKSHOP_GPU_MAX_TEMP can't be below 0 (0 = no check)")
	case c.GPUSlots < 0:
		errs = append(errs, fmt.Sprintf("WORKSHOP_GPU_SLOTS=%d: give 0 (no limit: cards are shared) or more", c.GPUSlots))
	}
	if probes, err := ParseGPUProbes(get("WORKSHOP_GPU_PROBE", ""), gpus); err != nil {
		errs = append(errs, "WORKSHOP_GPU_PROBE: "+err.Error())
	} else {
		c.GPUProbes = probes
	}
	for k := range c.ForgeRunners {
		if node, kind := splitPlace(k); node != localNode {
			if _, ok := gpus[kind]; (kind != "cpu" && !ok) || !reName.MatchString(node) {
				errs = append(errs, fmt.Sprintf("WORKSHOP_FORGE_RUNNERS names %q: write node/cpu or node/<a kind in WORKSHOP_GPUS>", k))
			}
		}
	}
	if v := get("WORKSHOP_GPU_ORDER", ""); v != "" {
		c.GPUOrderSet = true
		for _, p := range splitList(v) {
			node, kind, err := parsePlace(p, gpus)
			if err != nil {
				errs = append(errs, "WORKSHOP_GPU_ORDER: "+err.Error())
				continue
			}
			c.GPUOrder = append(c.GPUOrder, placeName(node, kind))
		}
	} else {
		// This machine's kinds as WORKSHOP_GPUS lists them, then other nodes'
		// runner labels; connected nodes' GPUs follow when a run picks.
		c.GPUOrder = gpuNames(get("WORKSHOP_GPUS", ""))
		var far []string
		for k := range c.ForgeRunners {
			if node, kind := splitPlace(k); node != localNode && kind != "cpu" {
				far = append(far, k)
			}
		}
		sort.Strings(far)
		c.GPUOrder = append(c.GPUOrder, far...)
	}
	// Node mode: this Workshop is a node of another one.
	c.HubURL, c.NodeName, c.NodeKey = strings.TrimRight(get("WORKSHOP_HUB_URL", ""), "/"), strings.ToLower(get("WORKSHOP_NODE_NAME", "")), get("WORKSHOP_NODE_KEY", "")
	if c.HubURL != "" {
		switch {
		case !reName.MatchString(c.NodeName) || c.NodeName == "here" || c.NodeName == "auto":
			errs = append(errs, "WORKSHOP_NODE_NAME: this node's name (letters, digits, - and _, not here or auto), the same name the hive uses for this PC")
		case len(c.NodeKey) < 24:
			errs = append(errs, "WORKSHOP_NODE_KEY is shorter than 24 characters: use the key you set as WORKSHOP_NODEKEY_"+strings.ToUpper(c.NodeName)+" on the hub")
		case c.DockerHost == "":
			errs = append(errs, "a node runs jobs on its own Docker: set WORKSHOP_DOCKER_HOST")
		}
	}
	// Nodes this hub accepts: WORKSHOP_NODEKEY_<NAME>=<key>.
	nodeSeen := map[[32]byte]string{}
	var nodeNames []string
	for k := range vals {
		if n, ok := strings.CutPrefix(k, "WORKSHOP_NODEKEY_"); ok && n != "" {
			nodeNames = append(nodeNames, n)
		}
	}
	sort.Strings(nodeNames)
	for _, n := range nodeNames {
		key, name := vals["WORKSHOP_NODEKEY_"+n], strings.ToLower(n)
		switch {
		case !reName.MatchString(name) || name == "here" || name == "auto":
			errs = append(errs, fmt.Sprintf("WORKSHOP_NODEKEY_%s: the node name must be letters, digits and _ (and not here or auto)", n))
			continue
		case len(key) < 24:
			errs = append(errs, fmt.Sprintf("WORKSHOP_NODEKEY_%s is shorter than 24 characters; use openssl rand -hex 24", n))
			continue
		case key == c.Token || key == c.ReadToken:
			errs = append(errs, fmt.Sprintf("WORKSHOP_NODEKEY_%s is the owner's or the read key: give each node its own", n))
			continue
		}
		h := sha256.Sum256([]byte(key))
		if other, dup := nodeSeen[h]; dup {
			errs = append(errs, fmt.Sprintf("WORKSHOP_NODEKEY_%s is the same key as WORKSHOP_NODEKEY_%s: give each node its own", n, other))
			continue
		}
		nodeSeen[h] = n
		c.Nodes = append(c.Nodes, NodeKey{Name: name, Hash: h})
	}
	// CPU places: none set with nodes = the place with the most room.
	cpuOrder := localNode
	if len(c.Nodes) > 0 {
		cpuOrder = ""
	}
	for _, n := range splitList(get("WORKSHOP_CPU_ORDER", cpuOrder)) {
		node, err := cpuNode(n)
		if err != nil {
			errs = append(errs, "WORKSHOP_CPU_ORDER: "+err.Error())
			continue
		}
		c.CPUOrder = append(c.CPUOrder, node)
	}
	// Callers: WORKSHOP_KEY_<NAME>=<key>, WORKSHOP_LIMITS_<NAME>=cpus=2,...
	var names []string
	for k := range vals {
		if n, ok := strings.CutPrefix(k, "WORKSHOP_KEY_"); ok && n != "" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	seen := map[[32]byte]string{}
	for _, n := range names {
		key := vals["WORKSHOP_KEY_"+n]
		name := strings.ToLower(n)
		if !reName.MatchString(name) || name == "owner" || name == "reader" {
			errs = append(errs, fmt.Sprintf("WORKSHOP_KEY_%s: the caller name must be letters, digits and _ (and not owner or reader)", n))
			continue
		}
		if len(key) < 24 {
			errs = append(errs, fmt.Sprintf("WORKSHOP_KEY_%s is shorter than 24 characters; use openssl rand -hex 24", n))
			continue
		}
		h := sha256.Sum256([]byte(key))
		if other, dup := seen[h]; dup {
			errs = append(errs, fmt.Sprintf("WORKSHOP_KEY_%s is the same key as WORKSHOP_KEY_%s: give each caller its own", n, other))
			continue
		}
		seen[h] = n
		if key == c.Token || key == c.ReadToken {
			errs = append(errs, fmt.Sprintf("WORKSHOP_KEY_%s is the owner's or the read key: give it its own", n))
			continue
		}
		l, err := ParseLimits(vals["WORKSHOP_LIMITS_"+n])
		if err != nil {
			errs = append(errs, fmt.Sprintf("WORKSHOP_LIMITS_%s: %v", n, err))
			continue
		}
		d, err := ParseDefaults(vals["WORKSHOP_DEFAULTS_"+n])
		if err == nil {
			if why := d.fits(l, c.gpuKinds()); why != "" {
				err = fmt.Errorf("%s", why)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("WORKSHOP_DEFAULTS_%s: %v", n, err))
			continue
		}
		c.Callers = append(c.Callers, Caller{Name: name, Hash: h, Limits: l, Defaults: d})
	}
	for _, nk := range c.Nodes {
		if other, dup := seen[nk.Hash]; dup {
			errs = append(errs, fmt.Sprintf("WORKSHOP_NODEKEY_%s is the same key as WORKSHOP_KEY_%s: give each its own", strings.ToUpper(nk.Name), other))
		}
	}
	if c.Token == "" && !c.Open && c.HubURL == "" {
		errs = append(errs, "set WORKSHOP_TOKEN (openssl rand -hex 24): it is your key and the dashboard login. WORKSHOP_OPEN=1 runs with no login, for a local demo only")
	}
	if c.DockerHost == "" && !c.forgeOn() && len(c.Nodes) == 0 {
		errs = append(errs, "nothing can run jobs: set WORKSHOP_DOCKER_HOST (Workshop's own Docker) or FORGE_URL, FORGE_TOKEN and WORKSHOP_TESTS_REPO")
	}
	if len(errs) > 0 {
		return c, fmt.Errorf("%s", strings.Join(errs, "\n"))
	}
	return c, nil
}
