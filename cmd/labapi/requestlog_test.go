package main

import (
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/webduvet/fintechlab-simple/internal/logring"
)

// A call that fails shows in the Logs view, as the lab API's line, with
// the error the console's toast showed; the reads the console makes every
// few seconds do not.
func TestAFailedCallIsInTheLogsWithItsError(t *testing.T) {
	a := testApp(t, nil)
	f := newFakeSims(t, a, "bank")
	a.ownLogs = logring.New(100)
	h := logReq(log.New(io.Discard, "", 0), log.New(a.ownLogs, "", log.LstdFlags), a.routes())
	serve := func(method, path, body string, header ...string) int {
		var r io.Reader
		if body != "" {
			r = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, r)
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}

	if code := serve("GET", "/v1/lab", ""); code != 200 {
		t.Fatalf("GET /v1/lab = %d", code)
	}
	if code := serve("POST", "/v1/platform/poll", `{"fileType":"XR"}`); code != 400 {
		t.Fatalf("a poll for no file type = %d", code)
	}
	if code := serve("POST", "/v1/platform/poll", `{"fileType":"ER"}`, "Lab-Environment", "nowhere"); code < 400 {
		t.Fatalf("a poll in no environment = %d", code)
	}
	if code := serve("POST", "/v1/logs", `{"service":"runner","lines":[{"text":"pushed"}]}`); code != 200 {
		t.Fatalf("a push = %d", code)
	}
	_, _ = f.rings["bank"].Write([]byte("credit booked\n"))
	collect(t, a)

	got := readLogs(t, a, "?services=lab-api").texts()
	for _, want := range []string{
		"POST /v1/platform/poll",
		`POST /v1/platform/poll failed: HTTP 400: fileType is "ER" (the morning file) or "AR" (the afternoon's)`,
		"POST /v1/platform/poll in nowhere failed: HTTP 4",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lab-api's lines lack %q: %q", want, got)
		}
	}
	for _, unwanted := range []string{"GET /v1/lab", "POST /v1/logs"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("lab-api's lines hold %q, a call on a timer: %q", unwanted, got)
		}
	}
	// It is one service among the others, and a platform cannot push as it.
	if all := readLogs(t, a, "").texts(); !strings.Contains(all, "credit booked") || !strings.Contains(all, "failed: HTTP 400") {
		t.Errorf("every service's lines = %q", all)
	}
	if code := serve("POST", "/v1/logs", `{"service":"lab-api","lines":[{"text":"forged"}]}`); code != 400 {
		t.Errorf("a push as lab-api = %d", code)
	}
}

// The message is the one the console's toast shows: the error, else a
// platform's own message, else the answer's text, on one line.
func TestAFailureIsSaidInTheToastsWords(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{`{"error":"no file x.csv in this environment","status":404}`, "no file x.csv in this environment"},
		{`{"statusCode":500,"message":"Failed to download ER file \"a.csv\" from acquirer-fts: HTTP 500;\nFailed to download ER file \"b.csv\": The operation was aborted due to timeout"}`,
			`Failed to download ER file "a.csv" from acquirer-fts: HTTP 500; Failed to download ER file "b.csv": The operation was aborted due to timeout`},
		{"<html>\n<body>504 Gateway Time-out</body>\n</html>", "<html> <body>504 Gateway Time-out</body> </html>"},
		{"", "Bad Gateway"},
	} {
		w := httptest.NewRecorder()
		rec := &failureRecorder{ResponseWriter: w}
		rec.WriteHeader(http.StatusBadGateway)
		_, _ = rec.Write([]byte(c.body))
		if got := rec.message(); got != c.want {
			t.Errorf("%q: message = %q, want %q", c.body, got, c.want)
		}
		if w.Body.String() != c.body {
			t.Errorf("the answer did not pass through: %q", w.Body)
		}
	}
	long := &failureRecorder{ResponseWriter: httptest.NewRecorder()}
	long.WriteHeader(500)
	_, _ = long.Write([]byte(strings.Repeat("x", 3*maxFailureNote)))
	if got := long.message(); len(got) > maxFailureNote+len("…") {
		t.Errorf("a long answer is a %d-byte line", len(got))
	}
}
