package guard

import (
	"net/url"
	"testing"
)

func TestGuard_Build(t *testing.T) {
	p := Policy{MaxCPUs: 8, MaxMemoryMB: 4096}
	good := func() url.Values {
		return url.Values{"version": {"1"}, "t": {"localhost/station/titan/bmo:0101-abc"}, "dockerfile": {"Dockerfile"},
			"memory": {"1073741824"}, "memswap": {"1073741824"}, "cpuperiod": {"100000"}, "cpuquota": {"200000"}, "rm": {"1"}, "forcerm": {"1"}}
	}
	if why := p.checkBuild(good()); why != "" {
		t.Fatalf("a plain build was refused: %s", why)
	}
	for k, v := range map[string]string{
		"remote": "https://example.com/x.git", "extrahosts": "a:1.2.3.4", "cgroupparent": "/", "securityopt": "seccomp=unconfined",
		"networkmode": "host", "version": "2", "t": "alpine:latest", "dockerfile": "../x", "memory": "0", "cpuquota": "900000", "cpusetcpus": "0",
	} {
		q := good()
		q.Set(k, v)
		if p.checkBuild(q) == "" {
			t.Errorf("%s=%s got through", k, v)
		}
	}
	q := good()
	q.Add("t", "alpine:latest")
	if p.checkBuild(q) == "" {
		t.Error("a second tag got through")
	}
}
