package shop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wizard815/workshop/internal/store"
)

// Schedules repeat a job: every day at a time (in Workshop's time zone, TZ),
// on some weekdays, or every so often. Each time it comes up, the job is
// submitted like any other request from that caller, so the caller's limits
// apply then. A schedule whose last run is still going skips that turn.

// minEvery is the shortest repeat.
const minEvery = 5 * time.Minute

// ScheduleIn is a request for a schedule.
type ScheduleIn struct {
	Spec
	At    string `json:"at"`    // "03:00"
	Days  string `json:"days"`  // "mon,wed,fri"; empty = every day
	Every string `json:"every"` // "6h", "30m"; instead of at
}

// ScheduleView is a schedule as callers see it.
type ScheduleView struct {
	store.Schedule
	Spec    Spec   `json:"spec"`
	When    string `json:"when"`    // "every day at 03:00 (America/Detroit)"
	NextISO string `json:"next"`    // next time, Workshop's time zone
	Summary string `json:"summary"` // one plain line
}

var dayNames = map[string]time.Weekday{"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday, "thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday}

func parseDays(s string) (map[time.Weekday]bool, string, error) {
	out := map[time.Weekday]bool{}
	var names []string
	for _, d := range strings.Split(strings.ToLower(s), ",") {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if len(d) > 3 {
			d = d[:3]
		}
		w, ok := dayNames[d]
		if !ok {
			return nil, "", fmt.Errorf("days: %q isn't a weekday (mon, tue, wed, thu, fri, sat, sun)", d)
		}
		if !out[w] {
			out[w] = true
			names = append(names, d)
		}
	}
	return out, strings.Join(names, ","), nil
}

func parseAt(s string) (int, int, error) {
	h, m, ok := strings.Cut(strings.TrimSpace(s), ":")
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, 0, fmt.Errorf("at: %q: write a 24-hour time like 03:00 or 18:30", s)
	}
	return hh, mm, nil
}

// nextAfter is the schedule's next time after t.
func nextAfter(x store.Schedule, t time.Time, loc *time.Location) time.Time {
	if x.Every > 0 {
		every := time.Duration(x.Every) * time.Second
		next := time.Unix(x.NextAt, 0)
		if x.NextAt == 0 || t.Sub(next) > 100*every {
			return t.Add(every) // new, resumed, or down a long time: start from now
		}
		// Keep to the same beat (6h stays 00:00, 06:00, ...) after a late turn.
		for !next.After(t) {
			next = next.Add(every)
		}
		return next
	}
	hh, mm, _ := parseAt(x.At)
	days, _, _ := parseDays(x.Days)
	lt := t.In(loc)
	for i := 0; i < 8; i++ {
		d := lt.AddDate(0, 0, i)
		c := time.Date(d.Year(), d.Month(), d.Day(), hh, mm, 0, 0, loc)
		if c.After(t) && (len(days) == 0 || days[c.Weekday()]) {
			return c
		}
	}
	return t.Add(24 * time.Hour)
}

func (s *Shop) when(x store.Schedule) string {
	if x.Every > 0 {
		d := (time.Duration(x.Every) * time.Second).String()
		d = strings.TrimSuffix(strings.TrimSuffix(d, "0s"), "0m")
		return "every " + d
	}
	on := "every day"
	if x.Days != "" {
		on = "on " + strings.ReplaceAll(x.Days, ",", ", ")
	}
	return fmt.Sprintf("%s at %s (%s)", on, x.At, s.loc().String())
}

func (s *Shop) loc() *time.Location { return time.Local }

func (s *Shop) scheduleView(x store.Schedule) ScheduleView {
	var sp Spec
	_ = json.Unmarshal([]byte(x.Spec), &sp)
	v := ScheduleView{Schedule: x, Spec: (&Run{Spec: sp}).view().Spec, When: s.when(x)}
	if x.NextAt > 0 {
		v.NextISO = time.Unix(x.NextAt, 0).In(s.loc()).Format("2006-01-02 15:04 MST")
	}
	state := "on"
	if x.Paused {
		state = "paused"
	}
	v.Summary = fmt.Sprintf("%s: %s, %s, %d runs so far", x.Title, v.When, state, x.Runs)
	return v
}

// AddSchedule checks a schedule request like a job request and saves it.
func (s *Shop) AddSchedule(ctx context.Context, c Caller, in ScheduleIn) (ScheduleView, error) {
	sp := in.Spec
	if sp.Keep {
		return ScheduleView{}, errors.New("schedules repeat jobs, not workspaces: leave out keep")
	}
	if sp.Hold || sp.StartAt != 0 {
		return ScheduleView{}, errors.New("a schedule starts its own jobs: leave out hold and start_at")
	}
	x := store.Schedule{ID: "s-" + newID(), Caller: c.Name, Created: unix(s.now())}
	switch {
	case in.Every != "" && in.At != "":
		return ScheduleView{}, errors.New("give at (a time of day) or every (how often), not both")
	case in.Every != "":
		d, err := time.ParseDuration(in.Every)
		if err != nil {
			return ScheduleView{}, fmt.Errorf("every: %q: write it like 30m, 6h or 24h", in.Every)
		}
		if d < minEvery {
			return ScheduleView{}, fmt.Errorf("every: %s is too often; the shortest is %s", d, minEvery)
		}
		if in.Days != "" {
			return ScheduleView{}, errors.New("days goes with at, not every")
		}
		x.Every = int64(d / time.Second)
	case in.At != "":
		if _, _, err := parseAt(in.At); err != nil {
			return ScheduleView{}, err
		}
		_, days, err := parseDays(in.Days)
		if err != nil {
			return ScheduleView{}, err
		}
		x.At, x.Days = strings.TrimSpace(in.At), days
	default:
		return ScheduleView{}, errors.New("say when: at (\"03:00\", with days like \"mon,fri\" if not every day) or every (\"6h\")")
	}
	// Check the job now, the way it would be checked when it runs.
	full := sp
	if full.Test != "" {
		p, err := s.Preset(ctx, full.Test)
		if err != nil {
			return ScheduleView{}, err
		}
		full = full.merge(p)
	}
	full, _ = s.sizeFor(c, full)
	if err := full.check(c, s.cfg.gpuKinds(), s.cfg.MaxMinutes); err != nil {
		return ScheduleView{}, err
	}
	if _, err := s.pickBackend(full, c); err != nil {
		return ScheduleView{}, err
	}
	if !c.Owner {
		mine, err := s.db.Schedules(c.Name)
		if err != nil {
			return ScheduleView{}, err
		}
		if len(mine) >= c.Limits.Schedules {
			return ScheduleView{}, fmt.Errorf("%s already has %d schedules (its limit): delete one first", c.Name, len(mine))
		}
	}
	x.Title = sp.Title
	if x.Title == "" {
		x.Title = full.Title
	}
	b, _ := json.Marshal(sp) // the request as given; defaults apply at each run
	x.Spec = string(b)
	x.NextAt = unix(nextAfter(x, s.now(), s.loc()))
	if err := s.db.PutSchedule(x); err != nil {
		return ScheduleView{}, err
	}
	return s.scheduleView(x), nil
}

// Schedules lists a caller's schedules (all, for the owner and the read key).
func (s *Shop) Schedules(c Caller, read bool) ([]ScheduleView, error) {
	who := c.Name
	if c.Owner || read {
		who = ""
	}
	xs, err := s.db.Schedules(who)
	if err != nil {
		return nil, err
	}
	out := make([]ScheduleView, 0, len(xs))
	for _, x := range xs {
		out = append(out, s.scheduleView(x))
	}
	return out, nil
}

// ownSchedule finds a schedule the caller may change.
func (s *Shop) ownSchedule(c Caller, id string) (store.Schedule, error) {
	x, ok := s.db.Schedule(id)
	if !ok || !(c.Owner || x.Caller == c.Name) {
		return store.Schedule{}, errors.New("no such schedule")
	}
	return x, nil
}

// PauseSchedule pauses or resumes; resuming picks the next time from now.
func (s *Shop) PauseSchedule(c Caller, id string, paused bool) (ScheduleView, error) {
	x, err := s.ownSchedule(c, id)
	if err != nil {
		return ScheduleView{}, err
	}
	if x.Paused && !paused {
		x.NextAt = 0
		x.NextAt = unix(nextAfter(x, s.now(), s.loc()))
	}
	x.Paused = paused
	return s.scheduleView(x), s.db.PutSchedule(x)
}

// DeleteSchedule removes a schedule. Its runs stay in the history.
func (s *Shop) DeleteSchedule(c Caller, id string) error {
	if _, err := s.ownSchedule(c, id); err != nil {
		return err
	}
	return s.db.DeleteSchedule(id)
}

// RunScheduleNow starts the schedule's job now; the next time stays.
func (s *Shop) RunScheduleNow(ctx context.Context, c Caller, id string) (Run, error) {
	x, err := s.ownSchedule(c, id)
	if err != nil {
		return Run{}, err
	}
	return s.fire(ctx, x, false)
}

// fire submits a schedule's job as its caller and records how it went.
func (s *Shop) fire(ctx context.Context, x store.Schedule, due bool) (Run, error) {
	now := s.now()
	if due {
		x.NextAt = unix(nextAfter(x, now, s.loc()))
	}
	var r Run
	err := func() error {
		if last, ok := s.Get(x.LastRun); ok && last.Active() {
			return fmt.Errorf("skipped at %s: the last run (%s) is still going", now.In(s.loc()).Format("Jan 2 15:04"), last.ID)
		}
		c, ok := s.callerNamed(x.Caller)
		if !ok {
			x.Paused = true
			return fmt.Errorf("paused: the caller %s has no key any more", x.Caller)
		}
		var sp Spec
		if err := json.Unmarshal([]byte(x.Spec), &sp); err != nil {
			x.Paused = true
			return fmt.Errorf("paused: the saved request doesn't read: %v", err)
		}
		if sp.Title == "" {
			sp.Title = x.Title
		}
		var err error
		r, err = s.Submit(ctx, c, sp)
		return err
	}()
	x.LastAt = unix(now)
	if err != nil {
		x.LastError = err.Error()
	} else {
		x.LastError, x.LastRun = "", r.ID
		x.Runs++
		s.appendLog(r.ID, fmt.Sprintf("== workshop: started by schedule %s (%s)\n", x.ID, s.when(x)))
	}
	if perr := s.db.PutSchedule(x); perr != nil && err == nil {
		err = perr
	}
	return r, err
}

// runSchedules starts every schedule that is due.
func (s *Shop) runSchedules() {
	xs, err := s.db.Schedules("")
	if err != nil {
		return
	}
	now := unix(s.now())
	for _, x := range xs {
		if !x.Paused && x.NextAt > 0 && x.NextAt <= now {
			_, _ = s.fire(context.Background(), x, true)
		}
	}
}
