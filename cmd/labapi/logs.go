package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/webduvet/fintechlab-simple/internal/httputilx"
	"github.com/webduvet/fintechlab-simple/internal/logring"
	"github.com/webduvet/fintechlab-simple/internal/logstore"
	"github.com/webduvet/fintechlab-simple/internal/tenant"
)

// The lab's logs (docs/api/lab-api.md, GET /v1/logs).
//
// Every service keeps its own last lines in a ring and serves them at
// GET /sim/logs on its control port. The lab API reads every ring once a
// second and stores what is new in logs.db (internal/logstore), beside the
// lab's database: so a line outlives the process that printed it, a run is
// kept whole rather than 2000 lines per service, and a read is one query
// rather than one call to every service. The ring is the buffer between two
// reads. No service changes for this, and none calls out to the lab API: the
// lab API reads them, as it does for everything else.
//
// The lab API's own lines are a ring too (logring.Install in main), read
// here in the process as the lab-api service's: what it did, and every call
// to it that failed, with the error the console's toast showed.
//
// A platform under test has no ring the lab reads; it may push its own
// lines (POST /v1/logs), and they sit in the same timeline.

// Defaults for the store's window. A day covers any run anyone is still
// looking at; the line cap only matters for a lab left running for days
// under load.
const (
	defaultLogPoll     = time.Second
	defaultLogMaxAge   = 24 * time.Hour
	defaultLogMaxLines = 500_000
	logPruneEvery      = time.Minute
	// logPage is one read of a ring; a few per round catch up a busy one.
	logPage       = 1000
	logPagesRound = 5
	// A pushed line longer than this is refused: a log line, not a file.
	maxPushedLine  = 64 << 10
	maxPushedLines = 1000
)

// logCollector is the lab API's half of the logs: the store, and what the
// last read of each ring said.
type logCollector struct {
	store    *logstore.Store
	maxAge   time.Duration // 0: no age limit
	maxLines int64         // 0: no line cap
	// kept is where the store is: a path, or "memory" when LAB_LOG_DB is
	// off or the file could not be opened (storeErr says why).
	kept     string
	storeErr string

	round sync.Mutex // one round of reads at a time

	mu   sync.Mutex
	errs map[string]readErr // service -> why its last read failed, while it fails
}

type readErr struct {
	Error string    `json:"error"`
	Since time.Time `json:"since"`
}

// openLogs opens the log store at path ("off" keeps it in memory). A file
// that cannot be opened is said, not fatal: the lab still keeps its logs, in
// memory, until the lab API restarts.
func openLogs(path string) *logCollector {
	c := &logCollector{
		maxAge:   defaultLogMaxAge,
		maxLines: defaultLogMaxLines,
		errs:     map[string]readErr{},
		kept:     path,
	}
	// Zero turns either limit off; anything unreadable keeps the default.
	if v := strings.TrimSpace(env("LAB_LOG_MAX_AGE", "")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			c.maxAge = d
		} else if v == "0" {
			c.maxAge = 0
		} else {
			log.Printf("lab-api: logs: LAB_LOG_MAX_AGE=%q is not a duration such as 24h; keeping %s", v, c.maxAge)
		}
	}
	if v := strings.TrimSpace(env("LAB_LOG_MAX_LINES", "")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			c.maxLines = n
		} else {
			log.Printf("lab-api: logs: LAB_LOG_MAX_LINES=%q is not a number; keeping %d", v, c.maxLines)
		}
	}
	if path != "off" {
		st, err := logstore.Open(path)
		if err == nil {
			c.store = st
			return c
		}
		c.storeErr = fmt.Sprintf("%s could not be opened (%v): lines are kept in memory until the lab API restarts", path, err)
		log.Printf("lab-api: logs: %s", c.storeErr)
	}
	st, err := logstore.Open(":memory:")
	if err != nil {
		log.Fatalf("lab-api: logs: an in-memory store: %v", err)
	}
	c.store, c.kept = st, "memory"
	return c
}

// runLogs reads every ring every poll and prunes the store every minute,
// until ctx ends.
func (a *app) runLogs(ctx context.Context, poll time.Duration) {
	read := time.NewTicker(poll)
	defer read.Stop()
	prune := time.NewTicker(logPruneEvery)
	defer prune.Stop()
	a.pruneLogs(ctx)
	for {
		if err := a.collectLogs(ctx); err != nil && ctx.Err() == nil {
			log.Printf("lab-api: logs: storing: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-read.C:
		case <-prune.C:
			a.pruneLogs(ctx)
		}
	}
}

func (a *app) pruneLogs(ctx context.Context) {
	c := a.logs
	var cutoff time.Time // zero: nothing is too old
	if c.maxAge > 0 {
		cutoff = time.Now().Add(-c.maxAge)
	}
	if _, err := c.store.Prune(ctx, cutoff, c.maxLines); err != nil && ctx.Err() == nil {
		log.Printf("lab-api: logs: pruning: %v", err)
	}
}

// ringPage is one answer of a service's GET /sim/logs.
type ringPage struct {
	StartedAt string         `json:"started_at"`
	Lines     []logring.Line `json:"lines"`
	Next      int64          `json:"next"`
	Dropped   int64          `json:"dropped"`
}

// collectLogs is one round: every lab service's ring read from where the
// lab left it, and what is new stored in time order with the cursors that
// read it, in one transaction.
func (a *app) collectLogs(ctx context.Context) error {
	c := a.logs
	c.round.Lock()
	defer c.round.Unlock()
	cursors, err := c.store.Cursors(ctx)
	if err != nil {
		return err
	}
	type result struct {
		id    string
		lines []logstore.Line
		cur   logstore.Cursor
		moved bool
		err   error
	}
	ids := a.logSourcesLive()
	results := make([]result, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			r := result{id: id, cur: cursors[id]}
			r.lines, r.cur, r.moved, r.err = a.readRing(ctx, id, r.cur)
			results[i] = r
		}(i, id)
	}
	wg.Wait()

	var lines []logstore.Line
	moved := map[string]logstore.Cursor{}
	now := time.Now().UTC()
	c.mu.Lock()
	for _, r := range results {
		if r.err != nil {
			if _, failing := c.errs[r.id]; !failing {
				log.Printf("lab-api: logs: cannot read %s: %v", r.id, r.err)
				c.errs[r.id] = readErr{Error: r.err.Error(), Since: now}
			}
			continue
		}
		if _, failing := c.errs[r.id]; failing {
			log.Printf("lab-api: logs: reading %s again", r.id)
			delete(c.errs, r.id)
		}
		lines = append(lines, r.lines...)
		if r.moved {
			moved[r.id] = r.cur
		}
	}
	c.mu.Unlock()
	// Time order across services; a service's own lines keep their order.
	sort.SliceStable(lines, func(i, j int) bool {
		if !lines[i].At.Equal(lines[j].At) {
			return lines[i].At.Before(lines[j].At)
		}
		if lines[i].Service != lines[j].Service {
			return lines[i].Service < lines[j].Service
		}
		return lines[i].Seq < lines[j].Seq
	})
	return c.store.Add(ctx, lines, moved)
}

// readRing reads one service's ring after cur, a few pages at most. A ring
// whose process is not the one cur was read from (a restart) is read from
// its first line; the old process's lines the lab had not read yet went
// with it, as they did from stdout's ring.
func (a *app) readRing(ctx context.Context, id string, cur logstore.Cursor) ([]logstore.Line, logstore.Cursor, bool, error) {
	var out []logstore.Line
	start := cur
	// fresh: the lab never read this process before, so lines its ring let
	// go are not lines the lab missed.
	fresh := cur.StartedAt == ""
	for page := 0; page < logPagesRound; page++ {
		v := url.Values{"since": {strconv.FormatInt(cur.Seq, 10)}, "limit": {strconv.Itoa(logPage)}}
		var p ringPage
		if err := a.fetchRing(ctx, id, v, &p); err != nil {
			return nil, start, false, err
		}
		restarted := (p.StartedAt != "" && cur.StartedAt != "" && p.StartedAt != cur.StartedAt) ||
			p.Next < cur.Seq // a ring with no started_at, behind the cursor
		if restarted {
			// Lines already read this round were the old process's, and
			// stay; the new one is read from its first line.
			cur = logstore.Cursor{StartedAt: p.StartedAt, Missed: cur.Missed}
			fresh = true
			continue
		}
		cur.StartedAt = p.StartedAt
		if !fresh {
			cur.Missed += p.Dropped
		}
		fresh = false
		for _, l := range p.Lines {
			out = append(out, logstore.Line{Service: id, Seq: l.Seq, At: l.At.UTC(), Text: l.Text})
		}
		cur.Seq = p.Next
		if len(p.Lines) < logPage {
			break
		}
	}
	return out, cur, cur != start, nil
}

// fetchRing is one GET /sim/logs on a service's control port.
func (a *app) fetchRing(ctx context.Context, id string, v url.Values, into *ringPage) error {
	if id == labAPIService && a.ownLogs != nil {
		a.readOwnRing(v, into)
		return nil
	}
	svc, ok := a.labService(id)
	if !ok {
		return fmt.Errorf("not in the catalogue")
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, svc.Control+"/sim/logs?"+v.Encode(), nil)
	if err != nil {
		return err
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 {
		return fmt.Errorf("no GET /sim/logs: a build from before the control contract?")
	}
	if resp.StatusCode != 200 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		return fmt.Errorf("HTTP %d %s", resp.StatusCode, e.Error)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

// logSourcesLive is every lab service whose ring the lab reads, in
// catalogue order.
func (a *app) logSourcesLive() []string {
	var ids []string
	for _, s := range a.cat.Services {
		if _, ok := a.labService(s.ID); ok {
			ids = append(ids, s.ID)
		}
	}
	if a.ownLogs != nil && !slices.Contains(ids, labAPIService) {
		ids = append(ids, labAPIService)
	}
	return ids
}

// readOwnRing is fetchRing for the lab API's own ring: the page its
// GET /sim/logs would answer, read in this process rather than over HTTP.
func (a *app) readOwnRing(v url.Values, into *ringPage) {
	since, _ := strconv.ParseInt(v.Get("since"), 10, 64)
	limit, _ := strconv.Atoi(v.Get("limit"))
	p := a.ownLogs.Read(since, true, limit, "")
	*into = ringPage{
		StartedAt: a.ownLogs.StartedAt().Format(time.RFC3339Nano),
		Lines:     p.Lines,
		Next:      p.Next,
		Dropped:   p.Dropped,
	}
}

// logServicesParam is a services= list: lab services, and anything that
// has lines in the store (a platform that pushed them). Empty is every one.
func (a *app) logServicesParam(ctx context.Context, list string) ([]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	known := a.logSourcesLive()
	stored, err := a.logs.store.Services(ctx)
	if err != nil {
		return nil, err
	}
	for _, s := range stored {
		if !slices.Contains(known, s) {
			known = append(known, s)
		}
	}
	var out []string
	for _, id := range strings.Split(list, ",") {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !slices.Contains(known, id) {
			return nil, fmt.Errorf("%q has no lines here; one of %s", id, strings.Join(known, ", "))
		}
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}

// labLogs is GET /v1/logs?services=&q=&since=&before=&limit=.
func (a *app) labLogs(w http.ResponseWriter, r *http.Request) {
	qs := r.URL.Query()
	q := logstore.Query{Q: qs.Get("q"), Limit: 200}
	if v := qs.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			httputilx.Error(w, 400, "limit is 1 to 1000")
			return
		}
		q.Limit = n
	}
	cursor := func(name, what string) (int64, bool, bool) {
		v := qs.Get(name)
		if v == "" {
			return 0, false, true
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			httputilx.Error(w, 400, name+" is a previous answer's "+what+", as it was given")
			return 0, false, false
		}
		return n, true, true
	}
	var ok bool
	if q.Since, q.HasSince, ok = cursor("since", "next"); !ok {
		return
	}
	if q.Before, q.HasBefore, ok = cursor("before", "prev"); !ok {
		return
	}
	if q.HasSince && q.HasBefore {
		httputilx.Error(w, 400, "since reads on, before reads back: one or the other")
		return
	}
	services, err := a.logServicesParam(r.Context(), qs.Get("services"))
	if err != nil {
		httputilx.Error(w, 400, err.Error())
		return
	}
	q.Services = services

	page, err := a.logs.store.Read(r.Context(), q)
	if err != nil {
		httputilx.Error(w, 500, "the log store: "+err.Error())
		return
	}
	gen, err := a.logs.store.Generation(r.Context())
	if err != nil {
		httputilx.Error(w, 500, "the log store: "+err.Error())
		return
	}
	cursors, err := a.logs.store.Cursors(r.Context())
	if err != nil {
		httputilx.Error(w, 500, "the log store: "+err.Error())
		return
	}
	dropped := map[string]int64{}
	for svc, c := range cursors {
		if c.Missed > 0 && (len(services) == 0 || slices.Contains(services, svc)) {
			dropped[svc] = c.Missed
		}
	}
	unreachable := []map[string]any{}
	a.logs.mu.Lock()
	for _, id := range a.logSourcesLive() {
		if e, failing := a.logs.errs[id]; failing && (len(services) == 0 || slices.Contains(services, id)) {
			unreachable = append(unreachable, map[string]any{"service": id, "error": e.Error, "since": e.Since})
		}
	}
	a.logs.mu.Unlock()
	kept := map[string]any{"in": a.logs.kept, "max_age": a.logs.maxAge.String(), "max_lines": a.logs.maxLines}
	if a.logs.storeErr != "" {
		kept["error"] = a.logs.storeErr
	}
	httputilx.WriteJSON(w, 200, map[string]any{
		"lines":       page.Lines,
		"next":        strconv.FormatInt(page.Next, 10),
		"prev":        strconv.FormatInt(page.Prev, 10),
		"older":       page.Older,
		"generation":  gen,
		"dropped":     dropped,
		"unreachable": unreachable,
		"kept":        kept,
	})
}

// deleteLogs is DELETE /v1/logs?services=: every line of these services,
// or of every one, gone from the store for everyone. The services' own
// rings and stdout are untouched, and the lab does not read back what they
// still hold.
func (a *app) deleteLogs(w http.ResponseWriter, r *http.Request) {
	services, err := a.logServicesParam(r.Context(), r.URL.Query().Get("services"))
	if err != nil {
		httputilx.Error(w, 400, err.Error())
		return
	}
	n, err := a.logs.store.Delete(r.Context(), services)
	if err != nil {
		httputilx.Error(w, 500, "the log store: "+err.Error())
		return
	}
	gen, _ := a.logs.store.Generation(r.Context())
	scope := "every service"
	if len(services) > 0 {
		scope = strings.Join(services, ", ")
	}
	log.Printf("lab-api: logs: deleted %d line(s) of %s", n, scope)
	httputilx.WriteJSON(w, 200, map[string]any{
		"deleted":    n,
		"services":   services,
		"generation": gen,
	})
}

// pushedSource is a platform's name for its own lines.
var pushedSource = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// pushLogs is POST /v1/logs: a platform's own lines, stored beside the
// lab's, stamped with the environment the call is in.
func (a *app) pushLogs(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Service string `json:"service"`
		Lines   []struct {
			At   *time.Time `json:"at"`
			Text string     `json:"text"`
		} `json:"lines"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		httputilx.Error(w, 400, "body: "+err.Error())
		return
	}
	switch {
	case !pushedSource.MatchString(body.Service):
		httputilx.Error(w, 400, "service is lower-case letters, digits, '.', '-' and '_', at most 64: the name the lines are shown under")
		return
	case slices.Contains(a.logSourcesLive(), body.Service):
		httputilx.Error(w, 400, body.Service+" is a lab service: its lines come from its own log, and nothing else writes them")
		return
	case len(body.Lines) == 0 || len(body.Lines) > maxPushedLines:
		httputilx.Error(w, 400, fmt.Sprintf("lines is 1 to %d lines", maxPushedLines))
		return
	}
	env := scopeOf(r.Context())
	if env == tenant.Default {
		env = ""
	}
	now := time.Now().UTC()
	lines := make([]logstore.Line, 0, len(body.Lines))
	for i, l := range body.Lines {
		if len(l.Text) > maxPushedLine {
			httputilx.Error(w, 400, fmt.Sprintf("lines[%d] is %d bytes: a line is at most %d", i, len(l.Text), maxPushedLine))
			return
		}
		at := now
		if l.At != nil {
			at = l.At.UTC()
		}
		lines = append(lines, logstore.Line{Service: body.Service, Env: env, At: at, Text: strings.TrimRight(l.Text, "\r\n")})
	}
	if err := a.logs.store.Add(r.Context(), lines, nil); err != nil {
		httputilx.Error(w, 500, "the log store: "+err.Error())
		return
	}
	httputilx.WriteJSON(w, 200, map[string]any{"stored": len(lines)})
}
