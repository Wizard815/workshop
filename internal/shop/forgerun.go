package shop

import (
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The Forgejo backend: Workshop builds the run's files, dispatches the
// workflow (forgejo/workshop-run.yml) to a runner label, and the job fetches
// its files and reports back over one-off links. Forgejo v16 and up also
// give Workshop the runner's own log, and let it cancel.

func (s *Shop) jobURL(r *Run) string {
	return strings.TrimRight(s.cfg.PublicURL, "/") + "/job/" + r.ID + "/" + r.JT
}

func (s *Shop) runForge(id string) {
	r, ok := s.get(id)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	in, err := s.inTar(ctx, r)
	if err != nil {
		s.end(id, Errored, err.Error(), nil)
		return
	}
	if err := os.WriteFile(filepath.Join(s.dir(id), "in.tar"), in, 0o600); err != nil {
		s.end(id, Errored, err.Error(), nil)
		return
	}
	label := s.cfg.ForgeRunners["cpu"]
	if r.Spec.GPU != "" {
		label = s.cfg.ForgeRunners[r.Spec.GPU]
	}
	jt := newKey()
	s.set(id, func(x *Run) { x.JT = jt; x.Runner = label; x.Started = unix(s.now()) })
	r.JT = jt
	inputs := map[string]string{
		"runner":  label,
		"image":   r.Spec.Image,
		"options": dockerOptions(r.Spec, s.cfg.GPUs[r.Spec.GPU]),
		"job_url": s.jobURL(r),
		"minutes": strconv.Itoa(r.Spec.Minutes),
		"title":   "workshop: " + firstLine(r.Spec.Title, 80) + " (" + r.Caller + ")",
	}
	runID, err := s.fj.Dispatch(ctx, s.cfg.TestsRepo, s.cfg.Workflow, s.cfg.TestsRef, inputs)
	if err != nil {
		s.end(id, Errored, err.Error(), nil)
		return
	}
	stopped := false
	s.set(id, func(x *Run) {
		if runID > 0 {
			x.ForgeRun = runID
			x.ForgeURL = fmt.Sprintf("%s/%s/actions/runs/%d", strings.TrimRight(s.cfg.ForgeURL, "/"), s.cfg.TestsRepo, runID)
		}
		if !x.Active() {
			stopped = true // cancelled while it was being sent; never bring it back
			return
		}
		x.State, x.Note = Waiting, "sent to Forgejo, waiting for a "+label+" runner"
	})
	if stopped {
		if runID > 0 {
			_ = s.fj.Cancel(ctx, s.cfg.TestsRepo, runID)
		}
		return
	}
	s.appendLog(id, fmt.Sprintf("== workshop: sent to Forgejo (%s, runs-on %s)\n", s.cfg.TestsRepo, label))
	s.watchForge(id)
}

// watchForge follows a dispatched run until it reports back or ends.
func (s *Shop) watchForge(id string) {
	r, ok := s.get(id)
	if !ok {
		return
	}
	deadline := time.Unix(r.Created, 0).Add(s.cfg.QueueWait + time.Duration(r.Spec.Minutes)*time.Minute + 5*time.Minute)
	for {
		r, ok = s.get(id)
		if !ok || !r.Active() {
			s.fetchForgeLog(id)
			return
		}
		if s.now().After(deadline) {
			if r.ForgeRun > 0 {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				_ = s.fj.Cancel(ctx, s.cfg.TestsRepo, r.ForgeRun)
				cancel()
			}
			msg := fmt.Sprintf("no result came back within %s of waiting plus its %d minutes", s.cfg.QueueWait, r.Spec.Minutes)
			if r.State == Waiting {
				msg = fmt.Sprintf("no %s runner took it within %s: is that runner up?", r.Runner, s.cfg.QueueWait)
			}
			s.end(id, TimedOut, msg, nil)
			s.fetchForgeLog(id)
			return
		}
		if r.ForgeRun > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			fr, err := s.fj.GetRun(ctx, s.cfg.TestsRepo, r.ForgeRun)
			cancel()
			if err == nil {
				switch {
				case fr.Status == "running" && r.State == Waiting:
					s.set(id, func(x *Run) {
						if x.State == Waiting {
							x.State, x.Note = Running, "a runner took it"
						}
					})
				case fr.Done():
					// Give a late report a moment to land.
					select {
					case <-s.quit:
						return
					case <-time.After(lateReport):
					}
					if r2, ok := s.get(id); ok && r2.Active() {
						st := Failed
						if fr.Status == "cancelled" {
							st = Cancelled
						}
						s.end(id, st, "the Forgejo job ended ("+fr.Status+") without reporting back: see "+fr.HTMLURL, nil)
					}
					s.fetchForgeLog(id)
					return
				}
			}
		}
		select {
		case <-s.quit:
			return
		case <-time.After(forgePoll):
		}
	}
}

// forgePoll is how often a forge run is checked (tests shorten it).
var forgePoll = 10 * time.Second

// lateReport is how long a finished Forgejo run may still report back.
var lateReport = 5 * time.Second

// fetchForgeLog keeps the runner's own log as forge.log (Forgejo v16+).
func (s *Shop) fetchForgeLog(id string) {
	r, ok := s.get(id)
	if !ok || r.ForgeRun == 0 || s.fj == nil {
		return
	}
	p := filepath.Join(s.dir(id), "forge.log")
	if _, err := os.Stat(p); err == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	jobs, err := s.fj.Jobs(ctx, s.cfg.TestsRepo, r.ForgeRun)
	if err != nil || len(jobs) == 0 {
		return
	}
	b, err := s.fj.JobLog(ctx, s.cfg.TestsRepo, jobs[0].ID, 16<<20)
	if err != nil {
		return
	}
	_ = os.WriteFile(p, []byte(Redact(string(b))), 0o600)
}

// ForgeLogPath is the runner's own log, if Workshop could get it.
func (s *Shop) ForgeLogPath(id string) string { return filepath.Join(s.dir(id), "forge.log") }

// JobAuth checks a runner's one-off key for a run.
func (s *Shop) JobAuth(id, jt string) (Run, bool) {
	r, ok := s.get(id)
	if !ok || r.JT == "" || jt == "" || subtle.ConstantTimeCompare([]byte(r.JT), []byte(jt)) != 1 {
		return Run{}, false
	}
	return *r, true
}

// JobScript is what the runner fetches first.
func (s *Shop) JobScript() string { return forgeScript }

// JobIn opens the run's files for the runner.
func (s *Shop) JobIn(id string) (*os.File, error) {
	s.set(id, func(x *Run) {
		if x.State == Waiting {
			x.State, x.Note = Running, "a runner took it"
		}
	})
	return os.Open(filepath.Join(s.dir(id), "in.tar"))
}

// Report takes the runner's log, /work/out, or its exit code.
func (s *Shop) Report(id, part string, exit string, body io.Reader) error {
	switch part {
	case "log":
		b, err := io.ReadAll(io.LimitReader(body, maxLog))
		if err != nil {
			return err
		}
		s.appendLog(id, string(b))
	case "out":
		if _, err := s.saveOut(id, body, false); err != nil {
			return err
		}
	case "done":
		code, err := strconv.Atoi(exit)
		if err != nil {
			return fmt.Errorf("exit %q is not a number", exit)
		}
		st := Passed
		if code != 0 {
			st = Failed
		}
		s.end(id, st, "", &code)
		_ = os.Remove(filepath.Join(s.dir(id), "in.tar"))
	default:
		return fmt.Errorf("part %q: log, out or done", part)
	}
	return nil
}
