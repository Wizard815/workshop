package shop

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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

func TestHTTP_DashboardCallersWorkAtOnceAndOnlyTheOwnerMakesThem(t *testing.T) {
	cfg := testConfig(t, nil)
	s := newShop(t, cfg, nil)
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	c := tclient{t, srv.URL}

	for _, key := range []string{"", titanKey, readKey} {
		if code, _ := c.do("POST", "/api/callers", key, `{"name":"studiocli","limits":"cpus=2"}`); code != 401 && code != 403 {
			t.Fatalf("key %q made a caller: %d", key, code)
		}
	}
	if code, m := c.do("POST", "/api/callers", ownerKey, `{"name":"titan","limits":"cpus=1"}`); code != 400 || !strings.Contains(m["error"].(string), "settings") {
		t.Fatalf("a settings caller's name must be refused: %d %v", code, m)
	}
	if code, m := c.do("POST", "/api/callers", ownerKey, `{"name":"bad","limits":"cpus=2\nfoo=1"}`); code != 400 {
		t.Fatalf("two-line limits must be refused: %d %v", code, m)
	}
	if code, m := c.do("POST", "/api/callers", ownerKey, `{"name":"bad","limits":"rockets=on"}`); code != 400 {
		t.Fatalf("unknown limits must be refused: %d %v", code, m)
	}
	code, m := c.do("POST", "/api/callers", ownerKey, `{"name":"studiocli","limits":"cpus=2,memory_mb=2048,runs=2,network=off","note":"Orb"}`)
	if code != 200 {
		t.Fatalf("add: %d %v", code, m)
	}
	key := m["key"].(string)
	if !strings.HasPrefix(key, "wks_") || len(key) < 40 {
		t.Fatalf("key %q", key)
	}
	// Works at once, with its own limits, on /api and /mcp.
	if code, m := c.do("GET", "/api/limits", key, ""); code != 200 || m["caller"] != "studiocli" || m["limits"].(map[string]any)["cpus"] != 2.0 {
		t.Fatalf("limits: %d %v", code, m)
	}
	if code, _ := c.do("POST", "/mcp", key, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`); code != 200 {
		t.Fatalf("mcp: %d", code)
	}
	// The key is never shown again, and the store keeps only its hash.
	_, list := c.do("GET", "/api/callers", ownerKey, "")
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), key) || strings.Contains(string(raw), key[4:]) {
		t.Fatal("the key came back in the list")
	}
	rows, _ := s.db.Callers()
	if len(rows) != 1 || strings.Contains(rows[0].Hash, key[4:]) || len(rows[0].Hash) != 64 {
		t.Fatalf("stored %+v", rows)
	}
	// Change limits: the next request sees them.
	if code, m := c.do("PATCH", "/api/callers/studiocli", ownerKey, `{"limits":"cpus=3,network=on"}`); code != 200 {
		t.Fatalf("patch: %d %v", code, m)
	}
	if _, m := c.do("GET", "/api/limits", key, ""); m["limits"].(map[string]any)["cpus"] != 3.0 {
		t.Fatalf("new limits not used: %v", m)
	}
	if code, _ := c.do("PATCH", "/api/callers/titan", ownerKey, `{"limits":"cpus=8"}`); code != 400 {
		t.Fatal("a settings caller must not be changed from the page")
	}
	// Off: the key stops; on again: it works.
	c.do("PATCH", "/api/callers/studiocli", ownerKey, `{"off":true}`)
	if code, _ := c.do("GET", "/api/limits", key, ""); code != 401 {
		t.Fatalf("an off caller still works: %d", code)
	}
	c.do("PATCH", "/api/callers/studiocli", ownerKey, `{"off":false}`)
	// Rotate: the old key stops at once.
	_, m = c.do("POST", "/api/callers/studiocli/rotate", ownerKey, "")
	key2 := m["key"].(string)
	if code, _ := c.do("GET", "/api/limits", key, ""); code != 401 {
		t.Fatal("the old key still works after a new one was made")
	}
	if code, _ := c.do("GET", "/api/limits", key2, ""); code != 200 {
		t.Fatal("the new key doesn't work")
	}
	// It survives a restart (a new Shop on the same data folder).
	s.Close()
	s2 := newShop(t, cfg, nil)
	if c2, ok := s2.Caller(key2); !ok || c2.Name != "studiocli" || c2.Limits.CPUs != 3 {
		t.Fatalf("after restart: %+v %v", c2, ok)
	}
	// Dashboard callers are not on the run gateway (its keys are fixed at start).
	for _, k := range s2.GatewayKeys() {
		if k.Caller == "studiocli" {
			t.Fatal("a dashboard caller is on the gateway")
		}
	}
	srv2 := httptest.NewServer((&Web{S: s2}).Handler())
	defer srv2.Close()
	c2 := tclient{t, srv2.URL}
	if code, _ := c2.do("DELETE", "/api/callers/studiocli", ownerKey, ""); code != 200 {
		t.Fatal("remove")
	}
	if code, _ := c2.do("GET", "/api/limits", key2, ""); code != 401 {
		t.Fatal("a removed caller still works")
	}
}

func TestHTTP_PairingNeedsTheOwnersYesAndHandsTheKeyOverOnce(t *testing.T) {
	s := newShop(t, testConfig(t, nil), nil)
	srv := httptest.NewServer((&Web{S: s}).Handler())
	defer srv.Close()
	c := tclient{t, srv.URL}

	code, m := c.do("POST", "/api/pair", "", `{"name":"studiocli","app":"Studio-cli 0.7.0 on orb","limits":"cpus=4,workspaces=2"}`)
	if code != 200 {
		t.Fatalf("ask: %d %v", code, m)
	}
	pc, poll := m["code"].(string), m["poll"].(string)
	if len(pc) != 6 || len(poll) < 40 {
		t.Fatalf("code %q poll %q", pc, poll)
	}
	if _, m := c.do("GET", "/api/pair/"+poll, "", ""); m["state"] != "waiting" || m["key"] != nil {
		t.Fatalf("before the Yes: %v", m)
	}
	// Only the owner sees and answers asks.
	if code, _ := c.do("GET", "/api/callers", titanKey, ""); code != 403 {
		t.Fatal("a caller saw the Callers card")
	}
	if code, _ := c.do("POST", "/api/pairs/"+pc+"/yes", titanKey, `{}`); code != 403 {
		t.Fatal("a caller said yes")
	}
	if code, _ := c.do("POST", "/api/pairs/AAAAAA/yes", ownerKey, `{}`); code != 400 {
		t.Fatal("a wrong code was taken")
	}
	_, list := c.do("GET", "/api/callers", ownerKey, "")
	if w := list["waiting"].([]any); len(w) != 1 || w[0].(map[string]any)["code"] != pc {
		t.Fatalf("waiting %v", list["waiting"])
	}
	raw, _ := json.Marshal(list)
	if strings.Contains(string(raw), poll) {
		t.Fatal("the poll secret is shown on the card")
	}
	// The owner may change limits before saying Yes.
	if code, m := c.do("POST", "/api/pairs/"+pc+"/yes", ownerKey, `{"limits":"cpus=2,workspaces=1,hours=4"}`); code != 200 {
		t.Fatalf("yes: %d %v", code, m)
	}
	_, m = c.do("GET", "/api/pair/"+poll, "", "")
	key, _ := m["key"].(string)
	if m["state"] != "approved" || key == "" || m["mcp_url"] != "http://workshop.test/mcp" {
		t.Fatalf("after the Yes: %v", m)
	}
	if _, m := c.do("GET", "/api/pair/"+poll, "", ""); m["key"] != nil || m["state"] != "gone" {
		t.Fatalf("the key was handed over twice: %v", m)
	}
	if cl, ok := s.Caller(key); !ok || cl.Limits.CPUs != 2 || cl.Limits.Workspaces != 1 {
		t.Fatalf("paired caller %+v %v", cl, ok)
	}
	// No: the app is told, no caller is made.
	_, m = c.do("POST", "/api/pair", "", `{"name":"other","app":"x"}`)
	c.do("POST", "/api/pairs/"+m["code"].(string)+"/no", ownerKey, "")
	if _, m2 := c.do("GET", "/api/pair/"+m["poll"].(string), "", ""); m2["state"] != "denied" {
		t.Fatalf("no: %v", m2)
	}
	if _, ok := s.callerNamed("other"); ok {
		t.Fatal("a caller was made after No")
	}
	// Nobody can fill the card.
	for i := 0; i < pairMax; i++ {
		c.do("POST", "/api/pair", "", `{"name":"spam","app":"x"}`)
	}
	if code, _ := c.do("POST", "/api/pair", "", `{"name":"spam","app":"x"}`); code != 400 {
		t.Fatal("more asks than pairMax were taken")
	}
	if code, _ := c.do("POST", "/api/pair", "", `{"name":"Bad Name!","app":"x"}`); code != 400 {
		t.Fatal("a bad name was taken")
	}
}
