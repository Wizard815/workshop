package store

import (
	"path/filepath"
	"testing"
)

func TestStore_PutSearchStats(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	zero, one := 0, 1
	rows := []Row{
		{ID: "a", Caller: "titan", Kind: "job", State: "passed", Title: "smoke 50%", Image: "alpine:3.20", CPUs: 1, Created: 100, Started: 100, Finished: 160, ExitCode: &zero},
		{ID: "b", Caller: "titan", Kind: "job", State: "failed", Title: "train", Image: "python:3.12", CPUs: 2, Created: 200, Started: 200, Finished: 260, ExitCode: &one, RetriedAs: "c"},
		{ID: "c", Caller: "titan", Kind: "job", State: "passed", Title: "train", GPU: "p4", Image: "python:3.12", CPUs: 4, Created: 300, Started: 300, Finished: 330, RetryOf: "b"},
		{ID: "d", Caller: "faith", Kind: "workspace", State: "ended", Title: "workspace", Created: 400},
	}
	for _, r := range rows {
		if err := s.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	rows[0].State = "failed" // an update replaces the row
	_ = s.Put(rows[0])
	_ = s.PutLog("b", "RuntimeError: No CUDA GPUs are available")

	got, _ := s.Search(Query{Caller: "titan"})
	if len(got) != 3 || got[0].ID != "c" || got[2].State != "failed" || got[2].ExitCode == nil || *got[2].ExitCode != 0 {
		t.Fatalf("titan: %+v", got)
	}
	if got, _ := s.Search(Query{InLog: "cuda"}); len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("in log: %+v", got)
	}
	// % and _ are plain letters in a search.
	if got, _ := s.Search(Query{Text: "50%"}); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("text: %+v", got)
	}
	if got, _ := s.Search(Query{Text: "%"}); len(got) != 1 {
		t.Fatalf("a bare %% matched %d", len(got))
	}
	if got, _ := s.Search(Query{Before: "c", Limit: 1}); len(got) != 1 || got[0].ID != "b" {
		t.Fatalf("paging: %+v", got)
	}
	if got, _ := s.Search(Query{Caller: "faith", InLog: "cuda"}); len(got) != 0 {
		t.Fatal("a caller's search found another caller's log")
	}
	st, _ := s.Stats(Query{})
	if len(st) != 2 || st[1].Caller != "titan" || st[1].Runs != 3 || st[1].GPURuns != 1 || st[1].Retries != 1 || st[1].CPUMinutes != 1+2*1+4*0.5 {
		t.Fatalf("stats: %+v", st)
	}
	if r, ok := s.Get("c"); !ok || r.RetryOf != "b" {
		t.Fatalf("get: %+v %v", r, ok)
	}
}
