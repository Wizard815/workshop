package shop

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/wizard815/workshop/internal/gateway"
)

type tclient struct {
	t   *testing.T
	url string
}

func (c tclient) do(method, path, key, body string) (int, map[string]any) {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.url+path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func apiServer(t *testing.T, s *Shop) *httptest.Server {
	gw := gateway.New(gateway.Options{App: "workshop", Timeout: time.Minute}, s.GatewayKeys(), &GatewayBackend{S: s})
	srv := httptest.NewServer((&Web{S: s, GW: gw}).Handler())
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTP_OneAPIKeyMadeOnThePageWorksEverywhereAtOnce(t *testing.T) {
	cfg := testConfig(t, nil)
	s := newShop(t, cfg, nil)
	c := tclient{t, apiServer(t, s).URL}

	for _, key := range []string{"", titanKey, readKey} {
		if code, _ := c.do("POST", "/api/key", key, ""); code != 401 && code != 403 {
			t.Fatalf("key %q made the API key: %d", key, code)
		}
	}
	if _, m := c.do("GET", "/api/key", ownerKey, ""); m["made"] != false || m["limits"] != APIDefaultLimits {
		t.Fatalf("before: %v", m)
	}
	if code, _ := c.do("PATCH", "/api/key", ownerKey, `{"limits":"cpus=1"}`); code != 400 {
		t.Fatal("limits were saved with no key")
	}
	code, m := c.do("POST", "/api/key", ownerKey, "")
	if code != 200 {
		t.Fatalf("make: %d %v", code, m)
	}
	key := m["key"].(string)
	if !strings.HasPrefix(key, "wks_") || len(key) < 40 {
		t.Fatalf("key %q", key)
	}
	// At once on /api, /mcp and the gateway /v1, as the caller "api".
	if code, m := c.do("GET", "/api/limits", key, ""); code != 200 || m["caller"] != APIName || m["limits"].(map[string]any)["cpus"] != 4.0 {
		t.Fatalf("limits: %d %v", code, m)
	}
	if code, _ := c.do("POST", "/mcp", key, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 200 {
		t.Fatalf("mcp: %d", code)
	}
	if code, m := c.do("GET", "/v1/ops", key, ""); code != 200 {
		t.Fatalf("gateway: %d %v", code, m)
	}
	// Never shown again; only the hash is stored.
	_, v := c.do("GET", "/api/key", ownerKey, "")
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), key[4:]) || v["made"] != true {
		t.Fatalf("view %s", raw)
	}
	rows, _ := s.db.Callers()
	if len(rows) != 1 || strings.Contains(rows[0].Hash, key[4:]) || len(rows[0].Hash) != 64 {
		t.Fatalf("stored %+v", rows)
	}
	// Limits: the next request sees them; bad ones are refused.
	for _, bad := range []string{`{"limits":"cpus=2\nfoo=1"}`, `{"limits":"rockets=on"}`} {
		if code, _ := c.do("PATCH", "/api/key", ownerKey, bad); code != 400 {
			t.Fatalf("bad limits saved: %s", bad)
		}
	}
	c.do("PATCH", "/api/key", ownerKey, `{"limits":"cpus=3,network=on"}`)
	if _, m := c.do("GET", "/api/limits", key, ""); m["limits"].(map[string]any)["cpus"] != 3.0 {
		t.Fatalf("new limits not used: %v", m)
	}
	// Off stops it everywhere, gateway too; on brings it back.
	c.do("PATCH", "/api/key", ownerKey, `{"off":true}`)
	if code, _ := c.do("GET", "/api/limits", key, ""); code != 401 {
		t.Fatalf("an off key works on /api: %d", code)
	}
	if code, _ := c.do("GET", "/v1/ops", key, ""); code != 401 {
		t.Fatalf("an off key works on /v1: %d", code)
	}
	c.do("PATCH", "/api/key", ownerKey, `{"off":false}`)
	// New key: the old one stops at once, gateway too; limits stay.
	_, m = c.do("POST", "/api/key", ownerKey, "")
	key2 := m["key"].(string)
	for _, p := range []string{"/api/limits", "/v1/ops"} {
		if code, _ := c.do("GET", p, key, ""); code != 401 {
			t.Fatalf("the old key still works on %s", p)
		}
		if code, _ := c.do("GET", p, key2, ""); code != 200 {
			t.Fatalf("the new key doesn't work on %s", p)
		}
	}
	// The gateway's inner key can't be sent in from outside.
	if code, _ := c.do("GET", "/v1/ops", s.ak.inner, ""); code != 401 {
		t.Fatal("the inner key was taken from a request")
	}
	// Settings callers keep working next to it.
	if code, _ := c.do("GET", "/api/limits", titanKey, ""); code != 200 {
		t.Fatal("a settings caller stopped working")
	}
	// It survives a restart, with its limits.
	s.Close()
	s2 := newShop(t, cfg, nil)
	if cl, ok := s2.Caller(key2); !ok || cl.Name != APIName || cl.Limits.CPUs != 3 {
		t.Fatalf("after restart: %+v %v", cl, ok)
	}
	c2 := tclient{t, apiServer(t, s2).URL}
	if code, _ := c2.do("GET", "/v1/ops", key2, ""); code != 200 {
		t.Fatal("the key doesn't reach the gateway after a restart")
	}
}

func TestHTTP_APIKeyNeedsItsNameFree(t *testing.T) {
	cfg := testConfig(t, nil)
	cfg.Callers = append(cfg.Callers, Caller{Name: APIName})
	s := newShop(t, cfg, nil)
	c := tclient{t, apiServer(t, s).URL}
	if code, m := c.do("POST", "/api/key", ownerKey, ""); code != 400 || !strings.Contains(m["error"].(string), "WORKSHOP_KEY_API") {
		t.Fatalf("made with the name taken: %d %v", code, m)
	}
}
