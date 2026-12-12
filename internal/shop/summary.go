package shop

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Summary is one plain line about a run, safe to post anywhere: no hosts,
// paths or log text.
func Summary(r Run) string {
	what := r.Spec.Title
	if r.Spec.Test != "" {
		what = "test " + r.Spec.Test
	}
	if what == "" {
		what = r.Kind
	}
	took := ""
	if r.Started > 0 && r.Finished >= r.Started {
		took = " in " + (time.Duration(r.Finished-r.Started) * time.Second).String()
	}
	switch r.State {
	case Passed:
		return fmt.Sprintf("%s passed%s", what, took)
	case Failed:
		if r.ExitCode != nil {
			return fmt.Sprintf("%s failed (exit %d)%s", what, *r.ExitCode, took)
		}
		return fmt.Sprintf("%s failed%s", what, took)
	case TimedOut:
		return what + " ran out of time"
	case Errored:
		return what + " couldn't run"
	case Cancelled:
		return what + " was cancelled"
	case Ended:
		return what + " (workspace) has ended"
	case Ready, Paused:
		return what + " (workspace) is ready"
	}
	return what + " is " + r.State
}

func (s *Shop) secret() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.key != nil {
		return s.key
	}
	p := filepath.Join(s.cfg.DataDir, "link.key")
	if b, err := os.ReadFile(p); err == nil && len(b) >= 32 {
		s.key = b
		return b
	}
	b := []byte(newKey())
	_ = os.WriteFile(p, b, 0o600)
	s.key = b
	return b
}

func (s *Shop) sign(id string, exp int64) string {
	m := hmac.New(sha256.New, s.secret())
	fmt.Fprintf(m, "out|%s|%d", id, exp)
	return hex.EncodeToString(m.Sum(nil))
}

// OutLink is a link to a run's /work/out that works without a key until it
// expires. "" when the run kept no files.
func (s *Shop) OutLink(id string, ttl time.Duration) string {
	r, ok := s.Get(id)
	if !ok || r.OutBytes == 0 {
		return ""
	}
	exp := s.now().Add(ttl).Unix()
	return fmt.Sprintf("%s/out/%s.tar.gz?exp=%d&sig=%s", strings.TrimRight(s.cfg.PublicURL, "/"), id, exp, s.sign(id, exp))
}

// CheckOutLink checks a link made by OutLink.
func (s *Shop) CheckOutLink(id, exp, sig string) bool {
	e, err := strconv.ParseInt(exp, 10, 64)
	if err != nil || s.now().Unix() > e {
		return false
	}
	return hmac.Equal([]byte(sig), []byte(s.sign(id, e)))
}
