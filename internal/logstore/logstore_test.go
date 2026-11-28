package logstore

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "logs.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// add stores "svc:text" lines a second apart, starting at t0.
func add(t *testing.T, s *Store, lines ...string) {
	t.Helper()
	var ls []Line
	for i, l := range lines {
		svc, text, _ := strings.Cut(l, ":")
		ls = append(ls, Line{Service: svc, Seq: int64(i + 1), At: t0.Add(time.Duration(i) * time.Second), Text: text})
	}
	if err := s.Add(context.Background(), ls, nil); err != nil {
		t.Fatal(err)
	}
}

func texts(p Page) string {
	var out []string
	for _, l := range p.Lines {
		out = append(out, l.Text)
	}
	return strings.Join(out, " ")
}

func read(t *testing.T, s *Store, q Query) Page {
	t.Helper()
	p, err := s.Read(context.Background(), q)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTheNewestLinesComeOldestFirstAndSayWhetherThereIsMore(t *testing.T) {
	s := open(t)
	add(t, s, "bank:a", "b4b:b", "bank:c", "b4b:d")
	p := read(t, s, Query{Limit: 2})
	if texts(p) != "c d" || p.Next != 4 || p.Prev != 3 || !p.Older {
		t.Fatalf("page = %q next %d prev %d older %v", texts(p), p.Next, p.Prev, p.Older)
	}
	back := read(t, s, Query{Before: p.Prev, HasBefore: true, Limit: 2})
	if texts(back) != "a b" || back.Prev != 1 || back.Older {
		t.Errorf("before = %q prev %d older %v", texts(back), back.Prev, back.Older)
	}
	if line := p.Lines[0]; line.Service != "bank" || !line.At.Equal(t0.Add(2*time.Second)) || line.Seq != 3 {
		t.Errorf("line = %+v", line)
	}
}

func TestSinceReadsOnAndTheCursorNeverSkipsALine(t *testing.T) {
	s := open(t)
	add(t, s, "bank:a", "b4b:b", "bank:c", "b4b:d", "bank:e")
	var seen []string
	var since int64
	for i := 0; i < 10; i++ {
		p := read(t, s, Query{Since: since, HasSince: true, Limit: 2})
		if len(p.Lines) == 0 {
			break
		}
		seen = append(seen, texts(p))
		since = p.Next
	}
	if got := strings.Join(seen, " "); got != "a b c d e" {
		t.Fatalf("paged = %q", got)
	}
	add(t, s, "bank:f")
	if p := read(t, s, Query{Since: since, HasSince: true}); texts(p) != "f" {
		t.Errorf("after = %q", texts(p))
	}
}

func TestFiltersKeepTheCursorMoving(t *testing.T) {
	s := open(t)
	add(t, s, "bank:bcp_1 booked", "b4b:noise", "bank:noise", "b4b:BCP_1 paid")
	p := read(t, s, Query{Q: "bcp_1", HasSince: true})
	if texts(p) != "bcp_1 booked BCP_1 paid" || p.Next != 4 {
		t.Errorf("q = %q next %d", texts(p), p.Next)
	}
	p = read(t, s, Query{Services: []string{"b4b"}, HasSince: true})
	if texts(p) != "noise BCP_1 paid" || p.Next != 4 {
		t.Errorf("services = %q next %d", texts(p), p.Next)
	}
	p = read(t, s, Query{Services: []string{"bank"}, Q: "noise", Limit: 5})
	if texts(p) != "noise" || p.Older {
		t.Errorf("both = %q older %v", texts(p), p.Older)
	}
}

func TestDeletingTheNewestLinesNeverHandsTheirIdsOut(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	add(t, s, "bank:a", "b4b:b")
	since := read(t, s, Query{}).Next
	n, err := s.Delete(ctx, nil)
	if err != nil || n != 2 {
		t.Fatalf("delete = %d %v", n, err)
	}
	if g, _ := s.Generation(ctx); g != 1 {
		t.Errorf("generation = %d, want 1 after one delete", g)
	}
	add(t, s, "bank:c")
	if p := read(t, s, Query{Since: since, HasSince: true}); texts(p) != "c" || p.Lines[0].ID != 3 {
		t.Errorf("after delete = %+v: a reader past the deleted lines still gets the new one", p.Lines)
	}
}

func TestDeletingOneServiceLeavesTheOthers(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	add(t, s, "bank:a", "b4b:b", "bank:c")
	if err := s.Add(ctx, nil, map[string]Cursor{"bank": {Seq: 3, Missed: 7}, "b4b": {Seq: 2, Missed: 1}}); err != nil {
		t.Fatal(err)
	}
	if n, err := s.Delete(ctx, []string{"bank"}); err != nil || n != 2 {
		t.Fatalf("delete = %d %v", n, err)
	}
	if p := read(t, s, Query{}); texts(p) != "b" {
		t.Errorf("left = %q", texts(p))
	}
	c, _ := s.Cursors(ctx)
	if c["bank"].Seq != 3 || c["bank"].Missed != 0 || c["b4b"].Missed != 1 {
		t.Errorf("cursors = %+v: the place in the ring stays, the deleted service's missed count goes", c)
	}
}

func TestPruneTakesTheOldEndByAgeThenByCount(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	add(t, s, "bank:a", "bank:b", "bank:c", "bank:d", "bank:e")
	n, err := s.Prune(ctx, t0.Add(time.Second), 0) // a is older
	if err != nil || n != 1 {
		t.Fatalf("by age = %d %v", n, err)
	}
	n, err = s.Prune(ctx, t0, 2)
	if err != nil || n != 2 {
		t.Fatalf("by count = %d %v", n, err)
	}
	if p := read(t, s, Query{}); texts(p) != "d e" {
		t.Errorf("left = %q", texts(p))
	}
	if g, _ := s.Generation(ctx); g != 0 {
		t.Errorf("generation = %d: pruning is not a delete", g)
	}
	st, err := s.Stats(ctx)
	if err != nil || st.Lines != 2 || st.Services["bank"] != 2 || !st.Oldest.Equal(t0.Add(3*time.Second)) {
		t.Errorf("stats = %+v %v", st, err)
	}
}

func TestLinesAndCursorsSurviveReopening(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs.db")
	ctx := context.Background()
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Add(ctx, []Line{{Service: "bank", Seq: 41, At: t0, Text: "last words"}},
		map[string]Cursor{"bank": {Seq: 41, StartedAt: "2026-11-28T08:00:00Z"}})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, _ := s.Cursors(ctx)
	if p := read(t, s, Query{}); texts(p) != "last words" || fmt.Sprint(c["bank"]) != "{41 2026-11-28T08:00:00Z 0}" {
		t.Errorf("after reopening: %q, cursor %+v", texts(p), c["bank"])
	}
}
