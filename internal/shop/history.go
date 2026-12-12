package shop

import (
	"encoding/json"
	"errors"
	"net/url"
	"strconv"

	"github.com/wizard815/workshop/internal/store"
)

// HistoryQuery builds a history search for a caller. Callers only ever see
// their own runs; the owner and the read key see all. Only the read key may
// not search inside logs (logs can hold secrets).
func HistoryQuery(c Caller, read bool, v url.Values) (store.Query, error) {
	num := func(k string) int64 { n, _ := strconv.ParseInt(v.Get(k), 10, 64); return n }
	q := store.Query{
		State: v.Get("state"), Kind: v.Get("kind"), GPU: v.Get("gpu"), Text: v.Get("q"), InLog: v.Get("log"),
		Since: num("since"), Until: num("until"), Limit: int(num("limit")), Before: v.Get("before"),
	}
	if c.Owner || read {
		q.Caller = v.Get("caller")
	} else {
		q.Caller = c.Name
	}
	if read && !c.Owner && q.InLog != "" {
		return q, errors.New("the read key can't search inside logs")
	}
	return q, nil
}

// History searches the run history.
func (s *Shop) History(q store.Query) ([]store.Row, error) { return s.db.Search(q) }

// Stats rolls up the history per caller.
func (s *Shop) Stats(q store.Query) ([]store.Stat, error) { return s.db.Stats(q) }

// HistoryRun gives one run from the history, as callers see it, and the end
// of its log when withLog is set. It works after the run's folder is gone.
func (s *Shop) HistoryRun(c Caller, read bool, id string, withLog bool) (map[string]any, bool) {
	row, ok := s.db.Get(id)
	if !ok || !(c.Owner || read || row.Caller == c.Name) {
		return nil, false
	}
	out := map[string]any{"row": row, "kept": false}
	var r Run
	if json.Unmarshal([]byte(row.JSON), &r) == nil {
		out["run"] = r
		out["summary"] = Summary(r)
	}
	if _, kept := s.Get(id); kept {
		out["kept"] = true
		out["link"] = "/runs/" + id
	}
	if withLog {
		if t, ok := s.db.Log(id); ok {
			out["log_tail"] = t
		}
	}
	return out, true
}
