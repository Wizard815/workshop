package shop

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wizard815/workshop/internal/store"
)

// Callers made on the dashboard (the Callers card), next to the ones from
// WORKSHOP_KEY_<NAME>. They work the moment they are made, with no restart,
// on /api and /mcp. They are not on the run gateway (/v1): it holds its keys
// from start, so a rotated or removed key would live on there until a
// restart. Apps on the gateway keep their WORKSHOP_KEY_<NAME>. Only the
// key's hash is stored; the key is shown once, when it is made or rotated.

var reCaller = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// pageCallers holds the dashboard callers in memory; the database is the truth.
type pageCallers struct {
	mu   sync.RWMutex
	rows map[string]store.CallerRow
	list []Caller // the ones that are on, parsed
	used map[string]int64
}

// CallerPresets are starting limits the dashboard offers. They are only
// text in the form: the owner can change any of it before saving.
var CallerPresets = []struct {
	Name   string `json:"name"`
	Title  string `json:"title"`
	Limits string `json:"limits"`
}{
	{"app", "An app that runs small jobs (T.I.T.A.N, A.U.T.O, FAITH)", "cpus=1,memory_mb=1024,runs=1,minutes=10,network=off,backends=local"},
	{"agent", "A coding agent or CLI (Studio-cli, Hermes)", "cpus=4,memory_mb=8192,runs=3,workspaces=2,hours=48,minutes=120,network=on"},
	{"lab", "A test lab with workspaces and ports (B.M.O, L.A.B)", "cpus=4,memory_mb=8192,runs=2,workspaces=2,hours=8,minutes=60,network=off,ports=on"},
}

func (s *Shop) loadCallers() {
	s.pc = &pageCallers{rows: map[string]store.CallerRow{}, used: map[string]int64{}}
	rows, err := s.db.Callers()
	if err != nil {
		log.Printf("workshop: couldn't read the dashboard callers: %v", err)
		return
	}
	for _, r := range rows {
		s.pc.rows[r.Name] = r
	}
	s.rebuildCallers()
}

// rebuildCallers parses the rows that are on. Call with pc.mu held for writing (or before use).
func (s *Shop) rebuildCallers() {
	var list []Caller
	names := make([]string, 0, len(s.pc.rows))
	for n := range s.pc.rows {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := s.pc.rows[n]
		if r.Off {
			continue
		}
		c, err := s.parseCallerRow(r)
		if err != nil {
			log.Printf("workshop: dashboard caller %s is left out: %v", n, err)
			continue
		}
		list = append(list, c)
	}
	s.pc.list = list
}

func (s *Shop) parseCallerRow(r store.CallerRow) (Caller, error) {
	l, err := ParseLimits(r.Limits)
	if err != nil {
		return Caller{}, fmt.Errorf("limits: %v", err)
	}
	d, err := ParseDefaults(r.Defaults)
	if err == nil {
		if why := d.fits(l, s.cfg.gpuKinds()); why != "" {
			err = errors.New(why)
		}
	}
	if err != nil {
		return Caller{}, fmt.Errorf("defaults: %v", err)
	}
	raw, err := hex.DecodeString(r.Hash)
	if err != nil || len(raw) != 32 {
		return Caller{}, errors.New("the stored key hash is broken; rotate the key")
	}
	c := Caller{Name: r.Name, Limits: l, Defaults: d}
	copy(c.Hash[:], raw)
	return c, nil
}

// callers is every caller that may act: WORKSHOP_KEY_<NAME> ones, then the dashboard's.
func (s *Shop) callers() []Caller {
	if s.pc == nil {
		return s.cfg.Callers
	}
	s.pc.mu.RLock()
	defer s.pc.mu.RUnlock()
	out := make([]Caller, 0, len(s.cfg.Callers)+len(s.pc.list))
	out = append(out, s.cfg.Callers...)
	return append(out, s.pc.list...)
}

// noteUsed keeps when a dashboard caller last used its key (saved now and then, not on every call).
func (s *Shop) noteUsed(name string) {
	if s.pc == nil {
		return
	}
	now := s.now().Unix()
	s.pc.mu.Lock()
	r, ok := s.pc.rows[name]
	last := s.pc.used[name]
	s.pc.used[name] = now // settings callers too, in memory only
	s.pc.mu.Unlock()
	if ok && now-max(last, r.LastUsed) > 300 {
		r.LastUsed = now
		s.pc.mu.Lock()
		s.pc.rows[name] = r
		s.pc.mu.Unlock()
		_ = s.db.PutCaller(r)
	}
}

// CallerView is one row of the Callers card.
type CallerView struct {
	Name     string  `json:"name"`
	From     string  `json:"from"` // "settings" (WORKSHOP_KEY_<NAME>, read only here) or "page"
	Limits   string  `json:"limits"`
	Defaults string  `json:"defaults,omitempty"`
	Note     string  `json:"note,omitempty"`
	Off      bool    `json:"off"`
	Created  int64   `json:"created,omitempty"`
	Rotated  int64   `json:"rotated,omitempty"`
	LastUsed int64   `json:"last_used,omitempty"`
	Parsed   *Limits `json:"parsed,omitempty"`
	Problem  string  `json:"problem,omitempty"`
	Gateway  bool    `json:"gateway"` // also on the run gateway (/v1): settings callers only
	Runs     int     `json:"runs_now"`
}

// CallerList is the Callers card: settings callers first, then the dashboard's.
func (s *Shop) CallerList() []CallerView {
	active := map[string]int{}
	s.mu.Lock()
	for _, r := range s.runs {
		if r.Active() {
			active[r.Caller]++
		}
	}
	s.mu.Unlock()
	var out []CallerView
	s.pc.mu.RLock()
	defer s.pc.mu.RUnlock()
	for _, c := range s.cfg.Callers {
		l := c.Limits
		out = append(out, CallerView{Name: c.Name, From: "settings", Limits: "set in WORKSHOP_LIMITS_" + strings.ToUpper(c.Name), Parsed: &l, Gateway: true, Runs: active[c.Name], LastUsed: s.pc.used[c.Name]})
	}
	names := make([]string, 0, len(s.pc.rows))
	for n := range s.pc.rows {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		r := s.pc.rows[n]
		v := CallerView{Name: n, From: "page", Limits: r.Limits, Defaults: r.Defaults, Note: r.Note, Off: r.Off, Created: r.Created, Rotated: r.Rotated, LastUsed: max(r.LastUsed, s.pc.used[n]), Runs: active[n]}
		if c, err := s.parseCallerRow(r); err != nil {
			v.Problem = err.Error()
		} else {
			l := c.Limits
			v.Parsed = &l
		}
		out = append(out, v)
	}
	return out
}

// CallerInput is what the dashboard sends to make or change a caller.
type CallerInput struct {
	Name     string `json:"name"`
	Limits   string `json:"limits"`
	Defaults string `json:"defaults"`
	Note     string `json:"note"`
	Off      *bool  `json:"off"`
}

func newCallerKey() (string, [32]byte) {
	key := "wks_" + randHex(24)
	return key, sha256.Sum256([]byte(key))
}

func (s *Shop) nameTaken(name string) string {
	if name == "owner" || name == "reader" {
		return name + " is kept for Workshop's own keys"
	}
	for _, c := range s.cfg.Callers {
		if c.Name == name {
			return name + " is already a caller in Workshop's settings (WORKSHOP_KEY_" + strings.ToUpper(name) + ")"
		}
	}
	for _, n := range s.cfg.Nodes {
		if n.Name == name {
			return name + " is a node's name; give the caller another"
		}
	}
	return ""
}

func oneLine(field, v string, max int) error {
	if strings.ContainsAny(v, "\r\n") {
		return fmt.Errorf("%s must be one line", field)
	}
	if len(v) > max {
		return fmt.Errorf("%s is longer than %d characters", field, max)
	}
	return nil
}

// checkRow checks limits and defaults the way the settings ones are checked.
func (s *Shop) checkRow(r store.CallerRow) error {
	for _, f := range []struct{ name, v string }{{"limits", r.Limits}, {"defaults", r.Defaults}, {"note", r.Note}} {
		if err := oneLine(f.name, f.v, 400); err != nil {
			return err
		}
	}
	r.Hash = strings.Repeat("0", 64)
	_, err := s.parseCallerRow(r)
	return err
}

// AddCaller makes a dashboard caller and gives back its key, once.
func (s *Shop) AddCaller(in CallerInput) (CallerView, string, error) {
	name := strings.ToLower(strings.TrimSpace(in.Name))
	if !reCaller.MatchString(name) {
		return CallerView{}, "", errors.New("a caller's name is 2 to 32 lower-case letters, digits or _, starting with a letter (studiocli, titan, bmo)")
	}
	if why := s.nameTaken(name); why != "" {
		return CallerView{}, "", errors.New(why)
	}
	row := store.CallerRow{Name: name, Limits: strings.TrimSpace(in.Limits), Defaults: strings.TrimSpace(in.Defaults), Note: strings.TrimSpace(in.Note), Created: s.now().Unix()}
	if err := s.checkRow(row); err != nil {
		return CallerView{}, "", err
	}
	key, h := newCallerKey()
	row.Hash = hex.EncodeToString(h[:])
	s.pc.mu.Lock()
	defer s.pc.mu.Unlock()
	if _, dup := s.pc.rows[name]; dup {
		return CallerView{}, "", fmt.Errorf("there is already a caller named %s: rotate its key or pick another name", name)
	}
	if err := s.db.PutCaller(row); err != nil {
		return CallerView{}, "", err
	}
	s.pc.rows[name] = row
	s.rebuildCallers()
	return CallerView{Name: name, From: "page", Limits: row.Limits, Defaults: row.Defaults, Note: row.Note, Created: row.Created}, key, nil
}

func (s *Shop) pageRow(name string) (store.CallerRow, error) {
	r, ok := s.pc.rows[name]
	if !ok {
		if s.nameTaken(name) != "" {
			return r, fmt.Errorf("%s is set in Workshop's settings (WORKSHOP_KEY_%s); change it there", name, strings.ToUpper(name))
		}
		return r, fmt.Errorf("no caller named %s", name)
	}
	return r, nil
}

// ChangeCaller changes a dashboard caller's limits, defaults, note or on/off.
// It takes effect for the next request; runs already going keep their size.
func (s *Shop) ChangeCaller(name string, in CallerInput) error {
	s.pc.mu.Lock()
	defer s.pc.mu.Unlock()
	r, err := s.pageRow(name)
	if err != nil {
		return err
	}
	if in.Limits != "" {
		r.Limits = strings.TrimSpace(in.Limits)
	}
	if in.Defaults != "" || in.Limits != "" {
		r.Defaults = strings.TrimSpace(in.Defaults)
	}
	if in.Note != "" {
		r.Note = strings.TrimSpace(in.Note)
	}
	if in.Off != nil {
		r.Off = *in.Off
	}
	if err := s.checkRow(r); err != nil {
		return err
	}
	if err := s.db.PutCaller(r); err != nil {
		return err
	}
	s.pc.rows[name] = r
	s.rebuildCallers()
	return nil
}

// RotateCaller gives a dashboard caller a new key; the old one stops at once.
func (s *Shop) RotateCaller(name string) (string, error) {
	s.pc.mu.Lock()
	defer s.pc.mu.Unlock()
	r, err := s.pageRow(name)
	if err != nil {
		return "", err
	}
	key, h := newCallerKey()
	r.Hash, r.Rotated = hex.EncodeToString(h[:]), s.now().Unix()
	if err := s.db.PutCaller(r); err != nil {
		return "", err
	}
	s.pc.rows[name] = r
	s.rebuildCallers()
	return key, nil
}

// RemoveCaller deletes a dashboard caller. Its key stops at once; runs it
// started carry on to their end and stay in the history.
func (s *Shop) RemoveCaller(name string) error {
	s.pc.mu.Lock()
	defer s.pc.mu.Unlock()
	if _, err := s.pageRow(name); err != nil {
		return err
	}
	if err := s.db.DeleteCaller(name); err != nil {
		return err
	}
	delete(s.pc.rows, name)
	s.rebuildCallers()
	return nil
}

// callerByHash finds a caller (settings or dashboard) by its key's hash.
func (s *Shop) callerByHash(h [32]byte) (Caller, bool) {
	for _, c := range s.callers() {
		if subtle.ConstantTimeCompare(h[:], c.Hash[:]) == 1 {
			return c, true
		}
	}
	return Caller{}, false
}

// Pairing: an app asks for a key without anyone copying one around. It
// sends its name and the limits it would like (POST /api/pair, no key
// needed), shows a short code and waits. The owner sees the ask on the
// Callers card with the same code, can change the name and limits, and says
// Yes or No. On Yes the caller is made and the app picks its key up once
// (GET /api/pair/<poll>). Asks live 10 minutes, in memory only; at most a
// few wait at a time, so nobody can fill the card.

const (
	pairTTL     = 10 * time.Minute
	pairMax     = 5
	pairCodeSet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

type pairAsk struct {
	Code    string `json:"code"`
	Name    string `json:"name"`
	App     string `json:"app"`
	Limits  string `json:"limits"`
	From    string `json:"from"` // the asker's address, as Workshop saw it
	Created int64  `json:"created"`
	Expires int64  `json:"expires"`
	State   string `json:"state"` // waiting, approved, denied
	poll    string
	key     string
	caller  string
}

type pairing struct {
	mu   sync.Mutex
	asks map[string]*pairAsk // by poll secret
}

func randCode(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	for i := range b {
		b[i] = pairCodeSet[int(b[i])%len(pairCodeSet)]
	}
	return string(b)
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (s *Shop) pairs() *pairing {
	s.pairOnce.Do(func() { s.pairState = &pairing{asks: map[string]*pairAsk{}} })
	return s.pairState
}

func (p *pairing) sweep(now time.Time) {
	for k, a := range p.asks {
		if now.Unix() > a.Expires {
			delete(p.asks, k)
		}
	}
}

// PairAsk is an app asking for a key. It gives back the code to show and the poll secret.
func (s *Shop) PairAsk(name, app, limits, from string) (code, poll string, expires int64, err error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if !reCaller.MatchString(name) {
		return "", "", 0, errors.New("name: 2 to 32 lower-case letters, digits or _, starting with a letter")
	}
	for _, f := range []struct{ n, v string }{{"app", app}, {"limits", limits}} {
		if err := oneLine(f.n, f.v, 200); err != nil {
			return "", "", 0, err
		}
	}
	if limits != "" {
		if _, err := ParseLimits(limits); err != nil {
			return "", "", 0, fmt.Errorf("limits: %v", err)
		}
	}
	p := s.pairs()
	p.mu.Lock()
	defer p.mu.Unlock()
	now := s.now()
	p.sweep(now)
	waiting := 0
	for _, a := range p.asks {
		if a.State == "waiting" {
			waiting++
		}
	}
	if waiting >= pairMax {
		return "", "", 0, errors.New("too many apps are waiting to pair; answer them on Workshop's Callers card, or try again in a few minutes")
	}
	a := &pairAsk{Code: randCode(6), Name: name, App: strings.TrimSpace(app), Limits: strings.TrimSpace(limits), From: from,
		Created: now.Unix(), Expires: now.Add(pairTTL).Unix(), State: "waiting", poll: randHex(24)}
	p.asks[a.poll] = a
	return a.Code, a.poll, a.Expires, nil
}

// PairPoll is the app checking on its ask. The key comes back once.
func (s *Shop) PairPoll(poll string) map[string]any {
	p := s.pairs()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(s.now())
	a, ok := p.asks[poll]
	if !ok {
		return map[string]any{"state": "gone", "why": "no such ask: it ran out (10 minutes), was answered and picked up, or Workshop restarted. Ask again"}
	}
	switch a.State {
	case "approved":
		out := map[string]any{"state": "approved", "caller": a.caller, "key": a.key, "mcp_url": strings.TrimRight(s.cfg.PublicURL, "/") + "/mcp", "url": strings.TrimRight(s.cfg.PublicURL, "/")}
		delete(p.asks, poll) // the key is handed over once
		return out
	case "denied":
		delete(p.asks, poll)
		return map[string]any{"state": "denied", "why": "the owner said no on Workshop's Callers card"}
	}
	return map[string]any{"state": "waiting", "code": a.Code, "expires": a.Expires}
}

// PairList is the waiting asks, for the Callers card.
func (s *Shop) PairList() []pairAsk {
	p := s.pairs()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(s.now())
	out := []pairAsk{}
	for _, a := range p.asks {
		if a.State == "waiting" {
			out = append(out, *a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Created < out[j].Created })
	return out
}

// PairAnswer is the owner's Yes or No. On Yes, name and limits may be changed first.
func (s *Shop) PairAnswer(code string, yes bool, in CallerInput) (CallerView, error) {
	p := s.pairs()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(s.now())
	var a *pairAsk
	for _, x := range p.asks {
		if x.State == "waiting" && subtle.ConstantTimeCompare([]byte(x.Code), []byte(strings.ToUpper(strings.TrimSpace(code)))) == 1 {
			a = x
		}
	}
	if a == nil {
		return CallerView{}, errors.New("no app is waiting with that code (asks run out after 10 minutes)")
	}
	if !yes {
		a.State = "denied"
		return CallerView{}, nil
	}
	if in.Name == "" {
		in.Name = a.Name
	}
	if in.Limits == "" {
		in.Limits = a.Limits
	}
	if in.Note == "" {
		in.Note = strings.TrimSpace("paired " + a.App)
	}
	v, key, err := s.AddCaller(in)
	if err != nil {
		return CallerView{}, err
	}
	a.State, a.key, a.caller = "approved", key, v.Name
	return v, nil
}
