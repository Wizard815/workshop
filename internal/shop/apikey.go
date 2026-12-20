package shop

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/wizard815/workshop/internal/store"
)

// API keys: keys the owner makes on the dashboard (the API keys card) for
// agents and apps that have no key of their own. Make as many as you like,
// one per machine or app, each with a label; they all act as the one caller
// "api" and share its limits. They work at once, with no restart, on /api,
// /mcp and the run gateway /v1. Removing a key stops it at once; Turn off
// stops them all until turned on. Only hashes are stored, in history.db; a
// key is shown once, when it is made.
//
// Callers from WORKSHOP_KEY_<NAME> keep working next to them, unchanged.
//
// In the callers table, the row named "api" holds the shared limits and the
// off switch; each key is a row named "key_<id>" with its label in Note.

// APIName is the caller name the API keys act as.
const APIName = "api"

// APIDefaultLimits are the API keys' limits until the owner changes them:
// room for a coding agent (Studio-cli, Hermes) to try things.
const APIDefaultLimits = "cpus=4,memory_mb=8192,runs=3,workspaces=2,hours=48,minutes=120,network=on"

const apiKeyPrefix = "key_"

// apiMax is how many API keys there may be.
const apiMax = 50

type apiKeys struct {
	mu     sync.RWMutex
	shared store.CallerRow            // Name "api": Limits, Off
	keys   map[string]store.CallerRow // by row name key_<id>
	list   []Caller                   // one per key, all named api, when on and the limits parse
	byHash map[[32]byte]string        // key hash -> row name
	used   map[string]int64
	// inner is a key only this process knows. The gateway holds its hash from
	// the start; a request with any current API key is handed to the gateway
	// with inner instead, so a new, removed or turned-off key counts at once there too.
	inner string
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (s *Shop) loadAPIKeys() {
	s.ak = &apiKeys{inner: "wks_inner_" + randHex(32), keys: map[string]store.CallerRow{}, used: map[string]int64{},
		shared: store.CallerRow{Name: APIName, Limits: APIDefaultLimits}}
	rows, err := s.db.Callers()
	if err != nil {
		log.Printf("workshop: couldn't read the API keys: %v", err)
		return
	}
	for _, r := range rows {
		switch {
		case r.Name == APIName:
			s.ak.shared = r
		case strings.HasPrefix(r.Name, apiKeyPrefix):
			s.ak.keys[r.Name] = r
		}
	}
	s.rebuildAPIKeys()
}

// rebuildAPIKeys parses the rows. Call with ak.mu held for writing (or before use).
func (s *Shop) rebuildAPIKeys() {
	s.ak.list, s.ak.byHash = nil, map[[32]byte]string{}
	if s.ak.shared.Off {
		return
	}
	l, err := ParseLimits(s.ak.shared.Limits)
	if err != nil {
		log.Printf("workshop: the API keys are left off, their limits don't parse: %v", err)
		return
	}
	for name, r := range s.ak.keys {
		raw, err := hex.DecodeString(r.Hash)
		if err != nil || len(raw) != 32 {
			log.Printf("workshop: API key %s is left out: its stored hash is broken", r.Note)
			continue
		}
		c := Caller{Name: APIName, Limits: l}
		copy(c.Hash[:], raw)
		s.ak.list = append(s.ak.list, c)
		s.ak.byHash[c.Hash] = name
	}
}

// callers is every caller that may act: WORKSHOP_KEY_<NAME> ones, then one per API key.
func (s *Shop) callers() []Caller {
	if s.ak == nil {
		return s.cfg.Callers
	}
	s.ak.mu.RLock()
	defer s.ak.mu.RUnlock()
	out := make([]Caller, 0, len(s.cfg.Callers)+len(s.ak.list))
	out = append(out, s.cfg.Callers...)
	return append(out, s.ak.list...)
}

// callerByHash finds a caller (settings or an API key) by its key's hash.
func (s *Shop) callerByHash(h [32]byte) (Caller, bool) {
	var found Caller
	ok := false
	for _, c := range s.callers() { // every one compared, in constant time
		if subtle.ConstantTimeCompare(h[:], c.Hash[:]) == 1 {
			found, ok = c, true
		}
	}
	if ok && found.Name == APIName {
		s.noteAPIUsed(h)
	}
	return found, ok
}

// noteAPIUsed keeps when a key was last used (saved now and then, not on every call).
func (s *Shop) noteAPIUsed(h [32]byte) {
	now := s.now().Unix()
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	name, ok := s.ak.byHash[h]
	if !ok {
		return
	}
	r := s.ak.keys[name]
	last := s.ak.used[name]
	s.ak.used[name] = now
	if now-max(last, r.LastUsed) > 300 {
		r.LastUsed = now
		s.ak.keys[name] = r
		_ = s.db.PutCaller(r)
	}
}

// APIKeyRow is one key on the card. It never carries the key.
type APIKeyRow struct {
	ID       string `json:"id"`
	Label    string `json:"label"`
	Created  int64  `json:"created"`
	Rotated  int64  `json:"rotated,omitempty"` // when it last got a new key
	LastUsed int64  `json:"last_used,omitempty"`
	Problem  string `json:"problem,omitempty"`
}

// APIKeysView is the API keys card.
type APIKeysView struct {
	Keys     []APIKeyRow `json:"keys"`
	Off      bool        `json:"off"`
	Limits   string      `json:"limits"`
	Parsed   *Limits     `json:"parsed,omitempty"`
	Problem  string      `json:"problem,omitempty"`
	Runs     int         `json:"runs_now"`
	URL      string      `json:"url"`
	MCPURL   string      `json:"mcp_url"`
	Settings []string    `json:"settings_callers"` // WORKSHOP_KEY_<NAME> callers, for the note under the card
}

// APIKeys is the card's state.
func (s *Shop) APIKeys() APIKeysView {
	base := strings.TrimRight(s.cfg.PublicURL, "/")
	v := APIKeysView{Keys: []APIKeyRow{}, URL: base, MCPURL: base + "/mcp", Settings: []string{}}
	for _, c := range s.cfg.Callers {
		v.Settings = append(v.Settings, c.Name)
	}
	s.mu.Lock()
	for _, r := range s.runs {
		if r.Active() && r.Caller == APIName {
			v.Runs++
		}
	}
	s.mu.Unlock()
	s.ak.mu.RLock()
	defer s.ak.mu.RUnlock()
	v.Off, v.Limits = s.ak.shared.Off, s.ak.shared.Limits
	if l, err := ParseLimits(v.Limits); err != nil {
		v.Problem = "limits: " + err.Error()
	} else {
		v.Parsed = &l
	}
	for name, r := range s.ak.keys {
		row := APIKeyRow{ID: strings.TrimPrefix(name, apiKeyPrefix), Label: r.Note, Created: r.Created, Rotated: r.Rotated, LastUsed: max(r.LastUsed, s.ak.used[name])}
		if raw, err := hex.DecodeString(r.Hash); err != nil || len(raw) != 32 {
			row.Problem = "its stored hash is broken; remove it and make another"
		}
		v.Keys = append(v.Keys, row)
	}
	sort.Slice(v.Keys, func(i, j int) bool {
		if v.Keys[i].Created != v.Keys[j].Created {
			return v.Keys[i].Created < v.Keys[j].Created
		}
		return v.Keys[i].ID < v.Keys[j].ID
	})
	return v
}

func (s *Shop) apiNameTaken() error {
	for _, c := range s.cfg.Callers {
		if c.Name == APIName {
			return errors.New("WORKSHOP_KEY_API is set in Workshop's settings; the dashboard's API keys need that name. Rename that caller")
		}
	}
	return nil
}

// MakeAPIKey makes a new key with a label and gives it back this once.
func (s *Shop) MakeAPIKey(label string) (APIKeyRow, string, error) {
	if err := s.apiNameTaken(); err != nil {
		return APIKeyRow{}, "", err
	}
	label = strings.TrimSpace(label)
	if label == "" {
		return APIKeyRow{}, "", errors.New("give the key a label, so you know where it went (for example studio-cli on PonderingOrb)")
	}
	if strings.ContainsAny(label, "\r\n") || len(label) > 80 {
		return APIKeyRow{}, "", errors.New("a label is one line of 80 characters at most")
	}
	key := "wks_" + randHex(24)
	h := sha256.Sum256([]byte(key))
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	if len(s.ak.keys) >= apiMax {
		return APIKeyRow{}, "", fmt.Errorf("there are %d API keys already; remove ones you don't use", apiMax)
	}
	id := randHex(4)
	for _, dup := s.ak.keys[apiKeyPrefix+id]; dup; _, dup = s.ak.keys[apiKeyPrefix+id] {
		id = randHex(4)
	}
	if s.ak.shared.Created == 0 { // the first key saves the shared row too
		s.ak.shared.Created = s.now().Unix()
		if err := s.db.PutCaller(s.ak.shared); err != nil {
			return APIKeyRow{}, "", err
		}
	}
	row := store.CallerRow{Name: apiKeyPrefix + id, Hash: hex.EncodeToString(h[:]), Limits: "-", Note: label, Created: s.now().Unix()}
	if err := s.db.PutCaller(row); err != nil {
		return APIKeyRow{}, "", err
	}
	s.ak.keys[row.Name] = row
	s.rebuildAPIKeys()
	return APIKeyRow{ID: id, Label: label, Created: row.Created}, key, nil
}

// RegenAPIKey gives one key a new value with the same label; the old value
// stops at once. The new key is shown this once.
func (s *Shop) RegenAPIKey(id string) (APIKeyRow, string, error) {
	name := apiKeyPrefix + id
	key := "wks_" + randHex(24)
	h := sha256.Sum256([]byte(key))
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	r, ok := s.ak.keys[name]
	if !ok {
		return APIKeyRow{}, "", errors.New("no API key with that id")
	}
	r.Hash, r.Rotated, r.LastUsed = hex.EncodeToString(h[:]), s.now().Unix(), 0
	if err := s.db.PutCaller(r); err != nil {
		return APIKeyRow{}, "", err
	}
	s.ak.keys[name] = r
	delete(s.ak.used, name)
	s.rebuildAPIKeys()
	return APIKeyRow{ID: id, Label: r.Note, Created: r.Created, Rotated: r.Rotated}, key, nil
}

// RemoveAPIKey deletes one key; it stops at once. Runs it started carry on.
func (s *Shop) RemoveAPIKey(id string) error {
	name := apiKeyPrefix + id
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	if _, ok := s.ak.keys[name]; !ok {
		return errors.New("no API key with that id")
	}
	if err := s.db.DeleteCaller(name); err != nil {
		return err
	}
	delete(s.ak.keys, name)
	delete(s.ak.used, name)
	s.rebuildAPIKeys()
	return nil
}

// ChangeAPIKeys changes the shared limits (new runs get them; runs going keep
// theirs) or turns every API key off or on.
func (s *Shop) ChangeAPIKeys(limits string, off *bool) error {
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	row := s.ak.shared
	if limits = strings.TrimSpace(limits); limits != "" {
		if strings.ContainsAny(limits, "\r\n") || len(limits) > 400 {
			return errors.New("limits are one line of 400 characters at most")
		}
		if _, err := ParseLimits(limits); err != nil {
			return fmt.Errorf("limits: %v", err)
		}
		row.Limits = limits
	}
	if off != nil {
		row.Off = *off
	}
	if row.Created == 0 {
		row.Created = s.now().Unix()
	}
	if err := s.db.PutCaller(row); err != nil {
		return err
	}
	s.ak.shared = row
	s.rebuildAPIKeys()
	return nil
}

// GatewayAuth hands a /v1 request that carries a current API key to the
// gateway with the inner key instead. Any other key passes untouched; a
// request can never bring the inner key in by itself.
func (s *Shop) GatewayAuth(next http.Handler) http.Handler {
	if s.ak == nil {
		return next
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if ok {
			tok = strings.TrimSpace(tok)
			if subtle.ConstantTimeCompare([]byte(tok), []byte(s.ak.inner)) == 1 {
				http.Error(rw, `{"error":{"code":"unauthorized","message":"bad key"}}`, http.StatusUnauthorized)
				return
			}
			if c, found := s.callerByHash(sha256.Sum256([]byte(tok))); found && c.Name == APIName {
				r = r.Clone(r.Context())
				r.Header.Set("Authorization", "Bearer "+s.ak.inner)
			}
		}
		next.ServeHTTP(rw, r)
	})
}
