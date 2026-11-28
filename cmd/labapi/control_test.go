package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/webduvet/fintechlab-simple/internal/console"
	"github.com/webduvet/fintechlab-simple/internal/logring"
)

// fakeSims is a set of services, each on its own address, that answer the
// control contract: POST /sim/reset recorded in the order it arrives, and
// GET /sim/logs from a real ring.
type fakeSims struct {
	mu     sync.Mutex
	resets []string // "service scope force"
	held   bool     // the clock's GET /clock reports a hold
	fail   string   // this service answers its reset with 500
	rings  map[string]*logring.Ring
}

func newFakeSims(t *testing.T, a *app, ids ...string) *fakeSims {
	t.Helper()
	f := &fakeSims{rings: map[string]*logring.Ring{}}
	var svcs []console.Service
	for _, id := range ids {
		id := id
		ring := logring.New(100)
		f.rings[id] = ring
		mux := http.NewServeMux()
		mux.HandleFunc("POST /sim/reset", func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Scope string `json:"scope"`
				Force bool   `json:"force"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.mu.Lock()
			f.resets = append(f.resets, fmt.Sprintf("%s %s %v", id, body.Scope, body.Force))
			fail := f.fail == id
			f.mu.Unlock()
			if fail {
				w.WriteHeader(500)
				_, _ = w.Write([]byte(`{"error":"remove /sftp/x: permission denied","status":500}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"service":%q,"scope":%q,"cleared":{"things":1},"kept":[]}`, id, body.Scope)
		})
		// The ring is looked up per read, so a test can swap it for a new
		// one: the service restarted.
		mux.HandleFunc("GET /sim/logs", func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			ring := f.rings[id]
			f.mu.Unlock()
			ring.Handler(id)(w, r)
		})
		mux.HandleFunc("GET /clock", func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			held := f.held
			f.mu.Unlock()
			if held {
				_, _ = w.Write([]byte(`{"holds":[{"holder":"runner","reason":"settlement run GBP"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"holds":[]}`))
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		svcs = append(svcs, console.Service{ID: id, Name: id, BaseURL: srv.URL, Control: srv.URL})
	}
	a.cat = &console.Catalogue{Services: svcs}
	return f
}

func decode(t *testing.T, w *httptest.ResponseRecorder, into any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body, err)
	}
}

type labResetAnswer struct {
	Scope    string           `json:"scope"`
	OK       bool             `json:"ok"`
	Services []map[string]any `json:"services"`
}

func TestALabResetGoesProducersFirstAndTheClockLast(t *testing.T) {
	a := testApp(t, nil)
	// Catalogue order is not reset order: the reset puts them in its own.
	f := newFakeSims(t, a, "clock", "settlement", "bank", "worldline")
	w := call(t, a, "POST", "/v1/lab/reset", "")
	var got labResetAnswer
	decode(t, w, &got)
	if w.Code != 200 || !got.OK || got.Scope != "flow" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	want := []string{"worldline flow false", "bank flow false", "settlement flow false", "clock flow false"}
	if fmt.Sprint(f.resets) != fmt.Sprint(want) {
		t.Errorf("reset order %v, want %v", f.resets, want)
	}
	last := got.Services[len(got.Services)-1]
	if last["service"] != "lab-api" || !strings.Contains(fmt.Sprint(last["kept"]), "merchants") {
		t.Errorf("the lab API's own entry = %v; flow keeps the merchant registry", last)
	}
	if got.Services[0]["cleared"] == nil {
		t.Errorf("a service's own answer is not passed on: %v", got.Services[0])
	}
}

func TestAHeldClockStopsALabResetUnlessForced(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "worldline", "clock")
	f.held = true
	w := call(t, a, "POST", "/v1/lab/reset", `{"scope":"flow"}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "runner") {
		t.Fatalf("%d %s, want 409 naming the holder", w.Code, w.Body)
	}
	if len(f.resets) != 0 {
		t.Fatalf("something was reset under a held clock: %v", f.resets)
	}
	if w := call(t, a, "POST", "/v1/lab/reset", `{"force":true}`); w.Code != 200 {
		t.Fatalf("forced = %d %s", w.Code, w.Body)
	}
	if fmt.Sprint(f.resets) != "[worldline flow true clock flow true]" {
		t.Errorf("forced resets %v: force goes to every service", f.resets)
	}
}

func TestAFailedServiceIsReportedAndTheRestStillReset(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "worldline", "bank", "clock")
	f.fail = "worldline"
	w := call(t, a, "POST", "/v1/lab/reset", "")
	var got labResetAnswer
	decode(t, w, &got)
	if w.Code != 502 || got.OK {
		t.Fatalf("%d ok=%v: a partial failure is not a success", w.Code, got.OK)
	}
	if got.Services[0]["status"] != float64(500) || !strings.Contains(fmt.Sprint(got.Services[0]["error"]), "permission denied") {
		t.Errorf("worldline's entry = %v: its own words should be there", got.Services[0])
	}
	if len(f.resets) != 3 {
		t.Errorf("resets %v: the others still go", f.resets)
	}
}

func TestOnlyTheNamedServicesAndAnUnknownOneIsRefused(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "worldline", "bank", "clock")
	if w := call(t, a, "POST", "/v1/lab/reset", `{"services":["clock","bank"]}`); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if fmt.Sprint(f.resets) != "[bank flow false clock flow false]" {
		t.Errorf("resets %v: only those named, still in order", f.resets)
	}
	for _, body := range []string{`{"services":["nope"]}`, `{"scope":"some"}`, `{"scop":"all"}`} {
		if w := call(t, a, "POST", "/v1/lab/reset", body); w.Code != 400 {
			t.Errorf("%s = %d, want 400", body, w.Code)
		}
	}
}

func TestAnAllResetClearsTheMerchantRegistry(t *testing.T) {
	a := testApp(t, nil)
	newFakeSims(t, a, "clock")
	if w := call(t, a, "POST", "/v1/merchants", `{"legal_name":"Acme Ltd","country":"GB"}`); w.Code >= 300 {
		t.Fatalf("create merchant = %d %s", w.Code, w.Body)
	}
	w := call(t, a, "POST", "/v1/lab/reset", `{"scope":"all"}`)
	var got labResetAnswer
	decode(t, w, &got)
	own := got.Services[len(got.Services)-1]
	if fmt.Sprint(own["cleared"]) != "map[batches:0 merchants:1]" {
		t.Errorf("lab API entry = %v", own)
	}
	if n := len(a.reg.Merchants()); n != 0 {
		t.Errorf("%d merchants left after an all reset", n)
	}
}

type labLogsAnswer struct {
	Lines []struct {
		ID      int64  `json:"id"`
		Service string `json:"service"`
		Env     string `json:"env"`
		Text    string `json:"text"`
	} `json:"lines"`
	Next        string           `json:"next"`
	Prev        string           `json:"prev"`
	Older       bool             `json:"older"`
	Generation  int64            `json:"generation"`
	Dropped     map[string]int64 `json:"dropped"`
	Unreachable []map[string]any `json:"unreachable"`
}

func (l labLogsAnswer) texts() string {
	var s []string
	for _, x := range l.Lines {
		s = append(s, x.Text)
	}
	return strings.Join(s, " ")
}

// collect is one round of the lab reading every ring, as runLogs does
// each second.
func collect(t *testing.T, a *app) {
	t.Helper()
	if err := a.collectLogs(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func readLogs(t *testing.T, a *app, query string) labLogsAnswer {
	t.Helper()
	var got labLogsAnswer
	w := call(t, a, "GET", "/v1/logs"+query, "")
	if w.Code != 200 {
		t.Fatalf("GET /v1/logs%s = %d %s", query, w.Code, w.Body)
	}
	decode(t, w, &got)
	return got
}

func TestLogsAreMergedByTimeAndTheCursorMissesNothing(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "worldline", "bank")
	// Each line a tick later: macOS's clock moves in microseconds, so lines
	// written back to back would share a time and merge by service name.
	for i := 1; i <= 3; i++ {
		fmt.Fprintf(f.rings["worldline"], "w%d\n", i)
		time.Sleep(time.Millisecond)
		fmt.Fprintf(f.rings["bank"], "b%d\n", i)
		time.Sleep(time.Millisecond)
	}
	collect(t, a)

	newest := readLogs(t, a, "?limit=4")
	if newest.texts() != "w2 b2 w3 b3" || !newest.Older {
		t.Fatalf("newest 4 = %q, older %v", newest.texts(), newest.Older)
	}
	back := readLogs(t, a, "?limit=4&before="+newest.Prev)
	if back.texts() != "w1 b1" || back.Older {
		t.Errorf("before = %q, older %v", back.texts(), back.Older)
	}

	// Page from the start: every line once, in time order.
	var all []string
	since := "0"
	for i := 0; i < 10; i++ {
		page := readLogs(t, a, "?limit=2&since="+since)
		if len(page.Lines) == 0 {
			break
		}
		all = append(all, page.texts())
		since = page.Next
	}
	if got := strings.Join(all, " "); got != "w1 b1 w2 b2 w3 b3" {
		t.Errorf("paged = %q", got)
	}

	// Lines written after the last read are the next read's, once the lab
	// has read them from the ring.
	fmt.Fprintln(f.rings["bank"], "b4")
	if got := readLogs(t, a, "?since="+since); got.texts() != "" {
		t.Errorf("before the lab read the ring: %q", got.texts())
	}
	collect(t, a)
	if got := readLogs(t, a, "?since="+since); got.texts() != "b4" {
		t.Errorf("after = %q", got.texts())
	}
	// A second round reads nothing twice.
	collect(t, a)
	if got := readLogs(t, a, "?since="+since); got.texts() != "b4" {
		t.Errorf("after a second round = %q", got.texts())
	}
}

func TestALineOutlivesTheProcessThatPrintedIt(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "bank")
	fmt.Fprintln(f.rings["bank"], "one")
	fmt.Fprintln(f.rings["bank"], "two")
	fmt.Fprintln(f.rings["bank"], "last words")
	collect(t, a)

	// The bank restarts: a new ring, numbering from 1 again, and already
	// past where the lab had read the old one.
	time.Sleep(time.Millisecond)
	fresh := logring.New(100)
	f.mu.Lock()
	f.rings["bank"] = fresh
	f.mu.Unlock()
	for _, l := range []string{"starting", "listening", "ready", "first call", "second call"} {
		fmt.Fprintln(fresh, l)
	}
	collect(t, a)

	got := readLogs(t, a, "")
	if got.texts() != "one two last words starting listening ready first call second call" {
		t.Errorf("lines = %q: the old process's lines stay, and the new one's are read from its first", got.texts())
	}
	if len(got.Dropped) != 0 {
		t.Errorf("dropped = %v: a restart is not lines missed", got.Dropped)
	}
}

func TestLinesARingLetGoBeforeTheLabReadThemAreCounted(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "bank")
	fmt.Fprintln(f.rings["bank"], "seen")
	collect(t, a)
	for i := 0; i < 150; i++ { // the ring holds 100
		fmt.Fprintf(f.rings["bank"], "burst %d\n", i)
	}
	collect(t, a)
	got := readLogs(t, a, "?limit=1000")
	if got.Dropped["bank"] != 50 || len(got.Lines) != 101 {
		t.Errorf("dropped = %v, %d lines held", got.Dropped, len(got.Lines))
	}
}

func TestLogsSayWhichServiceCouldNotBeRead(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "worldline", "bank")
	fmt.Fprintln(f.rings["bank"], "still here")
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	a.cat.Services[0].Control = down.URL
	collect(t, a)
	got := readLogs(t, a, "?q=STILL")
	if got.texts() != "still here" || len(got.Unreachable) != 1 || got.Unreachable[0]["service"] != "worldline" {
		t.Errorf("answer = %+v", got)
	}
	for _, bad := range []string{"?services=nope", "?since=***", "?before=-1", "?since=1&before=4", "?limit=0"} {
		if w := call(t, a, "GET", "/v1/logs"+bad, ""); w.Code != 400 {
			t.Errorf("%s = %d %s", bad, w.Code, w.Body)
		}
	}
}

func TestDeletedLinesAreGoneForEveryoneAndNotReadBack(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "worldline", "bank")
	fmt.Fprintln(f.rings["bank"], "bank line")
	fmt.Fprintln(f.rings["worldline"], "worldline line")
	collect(t, a)

	w := call(t, a, "DELETE", "/v1/logs?services=bank", "")
	var del struct {
		Deleted    int64 `json:"deleted"`
		Generation int64 `json:"generation"`
	}
	decode(t, w, &del)
	if w.Code != 200 || del.Deleted != 1 || del.Generation != 1 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	// The bank's ring still holds its line; the lab does not read it again.
	collect(t, a)
	got := readLogs(t, a, "")
	if got.texts() != "worldline line" || got.Generation != 1 {
		t.Errorf("after deleting bank's = %q, generation %d", got.texts(), got.Generation)
	}

	fmt.Fprintln(f.rings["bank"], "new bank line")
	collect(t, a)
	if w := call(t, a, "DELETE", "/v1/logs", ""); w.Code != 200 {
		t.Fatalf("delete all = %d %s", w.Code, w.Body)
	}
	if got := readLogs(t, a, ""); len(got.Lines) != 0 || got.Generation != 2 {
		t.Errorf("after deleting all = %q, generation %d", got.texts(), got.Generation)
	}
	if w := call(t, a, "DELETE", "/v1/logs?services=nope", ""); w.Code != 400 {
		t.Errorf("unknown service = %d", w.Code)
	}
}

func TestAPlatformPushesItsOwnLinesBesideTheLabs(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "bank")
	fmt.Fprintln(f.rings["bank"], "credit booked")
	collect(t, a)
	w := call(t, a, "POST", "/v1/logs", `{"service":"local-runner","lines":[{"text":"run started"},{"at":"2020-01-01T00:00:00Z","text":"late line\n"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"stored":2`) {
		t.Fatalf("push = %d %s", w.Code, w.Body)
	}
	if got := readLogs(t, a, "?services=local-runner"); got.texts() != "run started late line" {
		t.Errorf("pushed = %q", got.texts())
	}
	if got := readLogs(t, a, ""); got.texts() != "credit booked run started late line" {
		t.Errorf("all = %q", got.texts())
	}
	for _, bad := range []string{
		`{"service":"bank","lines":[{"text":"x"}]}`,
		`{"service":"Local Runner","lines":[{"text":"x"}]}`,
		`{"service":"runner","lines":[]}`,
		`{"service":"runner","lines":[{"text":"x"}],"extra":1}`,
	} {
		if w := call(t, a, "POST", "/v1/logs", bad); w.Code != 400 {
			t.Errorf("%s = %d %s", bad, w.Code, w.Body)
		}
	}
}

func TestServiceLogsAndResetGoToTheService(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "bank")
	fmt.Fprintln(f.rings["bank"], "hello")
	w := call(t, a, "GET", "/v1/services/bank/logs?q=hello", "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
		t.Errorf("logs = %d %s", w.Code, w.Body)
	}
	w = call(t, a, "POST", "/v1/services/bank/reset", `{"scope":"all"}`)
	if w.Code != 200 || fmt.Sprint(f.resets) != "[bank all false]" {
		t.Errorf("reset = %d %s, resets %v", w.Code, w.Body, f.resets)
	}
	_ = io.Discard
}
