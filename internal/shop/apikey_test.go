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

func TestHTTP_APIKeysMadeOnThePageWorkEverywhereAtOnce(t *testing.T) {
	cfg := testConfig(t, nil)
	s := newShop(t, cfg, nil)
	c := tclient{t, apiServer(t, s).URL}

	for _, key := range []string{"", titanKey, readKey} {
		if code, _ := c.do("POST", "/api/keys", key, `{"label":"x"}`); code != 401 && code != 403 {
			t.Fatalf("key %q made an API key: %d", key, code)
		}
	}
	if _, m := c.do("GET", "/api/keys", ownerKey, ""); len(m["keys"].([]any)) != 0 || m["limits"] != APIDefaultLimits {
		t.Fatalf("before: %v", m)
	}
	for _, bad := range []string{`{"label":""}`, `{"label":"a\nb"}`} {
		if code, _ := c.do("POST", "/api/keys", ownerKey, bad); code != 400 {
			t.Fatalf("bad label taken: %s", bad)
		}
	}
	mk := func(label string) (string, string) {
		code, m := c.do("POST", "/api/keys", ownerKey, `{"label":"`+label+`"}`)
		if code != 200 {
			t.Fatalf("make: %d %v", code, m)
		}
		return m["key"].(string), m["made"].(map[string]any)["id"].(string)
	}
	orb, orbID := mk("studio-cli on orb")
	box, boxID := mk("studio-cli on codebox")
	if !strings.HasPrefix(orb, "wks_") || len(orb) < 40 || orb == box {
		t.Fatalf("keys %q %q", orb, box)
	}
	// Both at once on /api, /mcp and the gateway /v1, as the caller "api".
	for _, k := range []string{orb, box} {
		if code, m := c.do("GET", "/api/limits", k, ""); code != 200 || m["caller"] != APIName || m["limits"].(map[string]any)["cpus"] != 4.0 {
			t.Fatalf("limits: %d %v", code, m)
		}
		if code, _ := c.do("POST", "/mcp", k, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 200 {
			t.Fatalf("mcp: %d", code)
		}
		if code, m := c.do("GET", "/v1/ops", k, ""); code != 200 {
			t.Fatalf("gateway: %d %v", code, m)
		}
	}
	// The card lists both by label; never a key. Only hashes are stored.
	_, v := c.do("GET", "/api/keys", ownerKey, "")
	raw, _ := json.Marshal(v)
	if strings.Contains(string(raw), orb[4:]) || strings.Contains(string(raw), box[4:]) || len(v["keys"].([]any)) != 2 || !strings.Contains(string(raw), "studio-cli on orb") {
		t.Fatalf("view %s", raw)
	}
	rows, _ := s.db.Callers()
	for _, r := range rows {
		if strings.Contains(r.Hash, orb[4:]) || strings.Contains(r.Hash, box[4:]) {
			t.Fatal("a key was stored")
		}
	}
	// Shared limits: the next request sees them; bad ones are refused.
	for _, bad := range []string{`{"limits":"cpus=2\nfoo=1"}`, `{"limits":"rockets=on"}`} {
		if code, _ := c.do("PATCH", "/api/keys", ownerKey, bad); code != 400 {
			t.Fatalf("bad limits saved: %s", bad)
		}
	}
	c.do("PATCH", "/api/keys", ownerKey, `{"limits":"cpus=3,network=on"}`)
	if _, m := c.do("GET", "/api/limits", box, ""); m["limits"].(map[string]any)["cpus"] != 3.0 {
		t.Fatalf("new limits not used: %v", m)
	}
	// Removing one stops only that one, gateway too.
	if code, _ := c.do("DELETE", "/api/keys/"+orbID, ownerKey, ""); code != 200 {
		t.Fatal("remove")
	}
	for _, p := range []string{"/api/limits", "/v1/ops"} {
		if code, _ := c.do("GET", p, orb, ""); code != 401 {
			t.Fatalf("a removed key still works on %s", p)
		}
		if code, _ := c.do("GET", p, box, ""); code != 200 {
			t.Fatalf("the other key stopped on %s", p)
		}
	}
	// New key for one: same label, the old value stops at once, gateway too; the other keys stay.
	_, m := c.do("POST", "/api/keys/"+boxID+"/new", ownerKey, "")
	box2, _ := m["key"].(string)
	if box2 == "" || box2 == box || m["made"].(map[string]any)["label"] != "studio-cli on codebox" {
		t.Fatalf("new key: %v", m)
	}
	for _, p := range []string{"/api/limits", "/v1/ops"} {
		if code, _ := c.do("GET", p, box, ""); code != 401 {
			t.Fatalf("the old key still works on %s", p)
		}
		if code, _ := c.do("GET", p, box2, ""); code != 200 {
			t.Fatalf("the new key doesn't work on %s", p)
		}
	}
	if code, _ := c.do("POST", "/api/keys/"+boxID+"/new", titanKey, ""); code != 403 {
		t.Fatal("a caller reset a key")
	}
	if code, _ := c.do("POST", "/api/keys/nope/new", ownerKey, ""); code != 404 {
		t.Fatal("reset a key that isn't there")
	}
	box = box2
	// Turn all off stops every key, gateway too; on brings them back.
	c.do("PATCH", "/api/keys", ownerKey, `{"off":true}`)
	for _, p := range []string{"/api/limits", "/v1/ops"} {
		if code, _ := c.do("GET", p, box, ""); code != 401 {
			t.Fatalf("an off key works on %s: %d", p, code)
		}
	}
	c.do("PATCH", "/api/keys", ownerKey, `{"off":false}`)
	// The gateway's inner key can't be sent in from outside.
	if code, _ := c.do("GET", "/v1/ops", s.ak.inner, ""); code != 401 {
		t.Fatal("the inner key was taken from a request")
	}
	// Settings callers keep working next to them.
	if code, _ := c.do("GET", "/api/limits", titanKey, ""); code != 200 {
		t.Fatal("a settings caller stopped working")
	}
	// They survive a restart, with the limits.
	s.Close()
	s2 := newShop(t, cfg, nil)
	if cl, ok := s2.Caller(box); !ok || cl.Name != APIName || cl.Limits.CPUs != 3 {
		t.Fatalf("after restart: %+v %v", cl, ok)
	}
	if _, ok := s2.Caller(orb); ok {
		t.Fatal("a removed key came back after a restart")
	}
	c2 := tclient{t, apiServer(t, s2).URL}
	if code, _ := c2.do("GET", "/v1/ops", box, ""); code != 200 {
		t.Fatal("a key doesn't reach the gateway after a restart")
	}
}

func TestHTTP_APIKeyNeedsItsNameFree(t *testing.T) {
	cfg := testConfig(t, nil)
	cfg.Callers = append(cfg.Callers, Caller{Name: APIName})
	s := newShop(t, cfg, nil)
	c := tclient{t, apiServer(t, s).URL}
	if code, m := c.do("POST", "/api/keys", ownerKey, `{"label":"x"}`); code != 400 || !strings.Contains(m["error"].(string), "WORKSHOP_KEY_API") {
		t.Fatalf("made with the name taken: %d %v", code, m)
	}
}
