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
	"strings"
	"sync"

	"github.com/wizard815/workshop/internal/gateway"
	"github.com/wizard815/workshop/internal/store"
)

// The API key: one key the owner makes on the dashboard (the API key card)
// for every agent and app that has no key of its own. It works at once, with
// no restart, on /api, /mcp and the run gateway /v1. New key stops the old
// one at once; Turn off stops it until it is turned on again. Runs made
// with it show as the caller "api". Only the key's hash is stored, in
// history.db; the key is shown once, when it is made.
//
// Callers from WORKSHOP_KEY_<NAME> keep working next to it, unchanged.

// APIName is the caller name the API key acts as.
const APIName = "api"

// APIDefaultLimits are the API key's limits until the owner changes them:
// room for a coding agent (Studio-cli, Hermes) to try things.
const APIDefaultLimits = "cpus=4,memory_mb=8192,runs=3,workspaces=2,hours=48,minutes=120,network=on"

type apiKey struct {
	mu     sync.RWMutex
	row    *store.CallerRow // nil until the owner makes the key
	caller *Caller          // nil when there's no key, it's off, or its row is broken
	used   int64
	// inner is a key only this process knows. The gateway holds its hash from
	// the start; a request with the current API key is handed to the gateway
	// with inner instead, so a new or turned-off API key counts at once there too.
	inner string
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (s *Shop) loadAPIKey() {
	s.ak = &apiKey{inner: "wks_inner_" + randHex(32)}
	rows, err := s.db.Callers()
	if err != nil {
		log.Printf("workshop: couldn't read the API key: %v", err)
		return
	}
	for _, r := range rows {
		if r.Name == APIName {
			r := r
			s.ak.row = &r
		}
	}
	s.rebuildAPIKey()
}

// rebuildAPIKey parses the row. Call with ak.mu held for writing (or before use).
func (s *Shop) rebuildAPIKey() {
	s.ak.caller = nil
	if s.ak.row == nil || s.ak.row.Off {
		return
	}
	c, err := s.parseAPIRow(*s.ak.row)
	if err != nil {
		log.Printf("workshop: the API key is left off: %v", err)
		return
	}
	s.ak.caller = &c
}

func (s *Shop) parseAPIRow(r store.CallerRow) (Caller, error) {
	l, err := ParseLimits(r.Limits)
	if err != nil {
		return Caller{}, fmt.Errorf("limits: %v", err)
	}
	raw, err := hex.DecodeString(r.Hash)
	if err != nil || len(raw) != 32 {
		return Caller{}, errors.New("the stored key hash is broken; make a new key")
	}
	c := Caller{Name: APIName, Limits: l}
	copy(c.Hash[:], raw)
	return c, nil
}

// callers is every caller that may act: WORKSHOP_KEY_<NAME> ones, then the API key.
func (s *Shop) callers() []Caller {
	if s.ak == nil {
		return s.cfg.Callers
	}
	s.ak.mu.RLock()
	defer s.ak.mu.RUnlock()
	if s.ak.caller == nil {
		return s.cfg.Callers
	}
	out := make([]Caller, 0, len(s.cfg.Callers)+1)
	out = append(out, s.cfg.Callers...)
	return append(out, *s.ak.caller)
}

// callerByHash finds a caller (settings or the API key) by its key's hash.
func (s *Shop) callerByHash(h [32]byte) (Caller, bool) {
	for _, c := range s.callers() {
		if subtle.ConstantTimeCompare(h[:], c.Hash[:]) == 1 {
			if c.Name == APIName {
				s.noteAPIUsed()
			}
			return c, true
		}
	}
	return Caller{}, false
}

// noteAPIUsed keeps when the API key was last used (saved now and then, not on every call).
func (s *Shop) noteAPIUsed() {
	now := s.now().Unix()
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	last := s.ak.used
	s.ak.used = now
	if s.ak.row != nil && now-max(last, s.ak.row.LastUsed) > 300 {
		s.ak.row.LastUsed = now
		_ = s.db.PutCaller(*s.ak.row)
	}
}

// APIKeyView is the API key card. It never carries the key.
type APIKeyView struct {
	Made     bool     `json:"made"`
	Off      bool     `json:"off"`
	Limits   string   `json:"limits"`
	Parsed   *Limits  `json:"parsed,omitempty"`
	Problem  string   `json:"problem,omitempty"`
	Created  int64    `json:"created,omitempty"`
	Rotated  int64    `json:"rotated,omitempty"`
	LastUsed int64    `json:"last_used,omitempty"`
	Runs     int      `json:"runs_now"`
	URL      string   `json:"url"`
	MCPURL   string   `json:"mcp_url"`
	Settings []string `json:"settings_callers"` // WORKSHOP_KEY_<NAME> callers, for the note under the card
}

// APIKey is the card's state.
func (s *Shop) APIKey() APIKeyView {
	base := strings.TrimRight(s.cfg.PublicURL, "/")
	v := APIKeyView{Limits: APIDefaultLimits, URL: base, MCPURL: base + "/mcp", Settings: []string{}}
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
	if r := s.ak.row; r != nil {
		v.Made, v.Off, v.Limits, v.Created, v.Rotated, v.LastUsed = true, r.Off, r.Limits, r.Created, r.Rotated, max(r.LastUsed, s.ak.used)
		if c, err := s.parseAPIRow(*r); err != nil {
			v.Problem = err.Error()
		} else {
			l := c.Limits
			v.Parsed = &l
		}
	} else if l, err := ParseLimits(APIDefaultLimits); err == nil {
		v.Parsed = &l
	}
	return v
}

func (s *Shop) apiNameTaken() error {
	for _, c := range s.cfg.Callers {
		if c.Name == APIName {
			return errors.New("WORKSHOP_KEY_API is set in Workshop's settings; the dashboard's API key needs that name. Rename that caller")
		}
	}
	return nil
}

func checkLimitsLine(v string) error {
	if strings.ContainsAny(v, "\r\n") {
		return errors.New("limits must be one line")
	}
	if len(v) > 400 {
		return errors.New("limits are longer than 400 characters")
	}
	if _, err := ParseLimits(v); err != nil {
		return fmt.Errorf("limits: %v", err)
	}
	return nil
}

// MakeAPIKey makes the API key, or a new one in place of the old (which
// stops at once). It gives the key back this once. Limits stay as they were.
func (s *Shop) MakeAPIKey() (string, error) {
	if err := s.apiNameTaken(); err != nil {
		return "", err
	}
	key := "wks_" + randHex(24)
	h := sha256.Sum256([]byte(key))
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	now := s.now().Unix()
	row := store.CallerRow{Name: APIName, Limits: APIDefaultLimits, Created: now}
	if s.ak.row != nil {
		row = *s.ak.row
		row.Rotated = now
	}
	row.Hash, row.Off = hex.EncodeToString(h[:]), false
	if err := s.db.PutCaller(row); err != nil {
		return "", err
	}
	s.ak.row = &row
	s.rebuildAPIKey()
	return key, nil
}

// ChangeAPIKey changes the limits (new runs get them; runs going keep theirs) or turns the key off or on.
func (s *Shop) ChangeAPIKey(limits string, off *bool) error {
	s.ak.mu.Lock()
	defer s.ak.mu.Unlock()
	if s.ak.row == nil {
		return errors.New("there's no API key yet: make one first")
	}
	row := *s.ak.row
	if limits = strings.TrimSpace(limits); limits != "" {
		if err := checkLimitsLine(limits); err != nil {
			return err
		}
		row.Limits = limits
	}
	if off != nil {
		row.Off = *off
	}
	if err := s.db.PutCaller(row); err != nil {
		return err
	}
	s.ak.row = &row
	s.rebuildAPIKey()
	return nil
}

// GatewayInnerKey is the gateway's key for the API key's caller (see apiKey.inner).
func (s *Shop) gatewayInnerKey() gateway.Key {
	return gateway.NewKey(APIName, s.ak.inner, gateway.ScopeRead, gateway.ScopeRun)
}

// GatewayAuth hands a /v1 request that carries the current API key to the
// gateway with the inner key instead. Any other key passes untouched; a
// request can never carry the inner key in by itself, because it is never
// shown and is checked against here.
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
