package ui

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/olibar/hpscan/internal/config"
	"github.com/olibar/hpscan/internal/escl"
	"github.com/olibar/hpscan/internal/ledm"
)

// 503 and 409 clear on their own. Nothing else does, and retrying those just
// delays a failure the user needs to see - the worst case being a 404, which
// would be retried for half a minute before reporting a condition that was
// permanent from the first attempt.
func TestIsDeviceBusy(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"escl 503 is busy", &escl.StatusError{Status: http.StatusServiceUnavailable}, true},
		{"escl 409 is busy", &escl.StatusError{Status: http.StatusConflict}, true},
		{"ledm 503 is busy", &ledm.StatusError{Status: http.StatusServiceUnavailable}, true},
		{"ledm 409 is busy", &ledm.StatusError{Status: http.StatusConflict}, true},
		{"404 is not busy", &escl.StatusError{Status: http.StatusNotFound}, false},
		{"401 is not busy", &escl.StatusError{Status: http.StatusUnauthorized}, false},
		{"500 is not busy", &escl.StatusError{Status: http.StatusInternalServerError}, false},
		{"a plain error is not busy", errors.New("connection reset"), false},
		{"nil is not busy", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isDeviceBusy(c.err); got != c.want {
				t.Errorf("isDeviceBusy(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}

// queueScanner fails with the queued errors, then succeeds.
type queueScanner struct {
	mu     sync.Mutex
	errs   []error // consumed one per call
	calls  int
	pageOK []byte
}

func (q *queueScanner) Describe() string { return "queue" }

func (q *queueScanner) ScanPage(ctx context.Context, resolution int, color bool, paper string) ([]byte, int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	if len(q.errs) > 0 {
		e := q.errs[0]
		q.errs = q.errs[1:]
		if e != nil {
			return nil, 0, e
		}
	}
	return q.pageOK, resolution, nil
}

func shortWait(t *testing.T) {
	t.Helper()
	old := scanBusyWait
	scanBusyWait = time.Millisecond
	t.Cleanup(func() { scanBusyWait = old })
}

// The case measured on the DeskJet: the second page 503s, then works.
func TestScanWithRetrySurvivesABusyPrinter(t *testing.T) {
	shortWait(t)
	busy := &escl.StatusError{Method: "POST", Path: "/Scan/Jobs", Status: http.StatusServiceUnavailable}
	q := &queueScanner{errs: []error{busy, busy}, pageOK: onePixelJPEG}

	img, dpi, err := scanWithRetry(context.Background(), q, config.Config{Resolution: 300})
	if err != nil {
		t.Fatalf("scan should have succeeded after the printer freed up: %v", err)
	}
	if len(img) == 0 || dpi != 300 {
		t.Errorf("got %d bytes at %d dpi", len(img), dpi)
	}
	if q.calls != 3 {
		t.Errorf("scanner called %d times, want 3 (two busy, one good)", q.calls)
	}
}

// ⛔ The one that must not regress: a permanent error is reported at once.
// Retrying a 404 would turn an instant, clear failure into a long silent one.
func TestScanWithRetryDoesNotRetryARealFailure(t *testing.T) {
	shortWait(t)
	q := &queueScanner{errs: []error{&escl.StatusError{Status: http.StatusNotFound}}, pageOK: onePixelJPEG}
	if _, _, err := scanWithRetry(context.Background(), q, config.Config{Resolution: 300}); err == nil {
		t.Fatal("a 404 should have been returned, not retried into a success")
	}
	if q.calls != 1 {
		t.Errorf("scanner called %d times for a 404, want exactly 1", q.calls)
	}
}

// A printer that is busy forever must still give up and say so.
func TestScanWithRetryGivesUp(t *testing.T) {
	shortWait(t)
	busy := &escl.StatusError{Status: http.StatusServiceUnavailable}
	errs := make([]error, scanBusyRetries+5)
	for i := range errs {
		errs[i] = busy
	}
	q := &queueScanner{errs: errs, pageOK: onePixelJPEG}

	_, _, err := scanWithRetry(context.Background(), q, config.Config{Resolution: 300})
	if err == nil {
		t.Fatal("expected failure after the retry budget was spent")
	}
	if want := scanBusyRetries + 1; q.calls != want {
		t.Errorf("scanner called %d times, want %d (the first try plus %d retries)",
			q.calls, want, scanBusyRetries)
	}
}

// A cancelled request must abandon the wait rather than hold the session.
func TestScanWithRetryHonoursContext(t *testing.T) {
	old := scanBusyWait
	scanBusyWait = 30 * time.Second
	t.Cleanup(func() { scanBusyWait = old })

	q := &queueScanner{errs: []error{&escl.StatusError{Status: http.StatusServiceUnavailable}}, pageOK: onePixelJPEG}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, _, err := scanWithRetry(ctx, q, config.Config{Resolution: 300}); err == nil {
			t.Error("expected the cancelled context to end the wait")
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("scanWithRetry ignored a cancelled context and kept waiting")
	}
}

// The reply to a finished scan must not claim one is still running: the
// deferred clear happens after the response is written, so the snapshot has
// to be taken with busy already false.
func TestScanReplyReportsNotBusy(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	code, st := post(t, ts, "/api/scan")
	if code != http.StatusOK {
		t.Fatalf("scan: HTTP %d", code)
	}
	// Check the field EXISTS and is a bool. `st["busy"].(bool)` with the
	// comma-ok discarded reports false for a missing field, so deleting
	// Busy from the response entirely would have passed.
	raw, ok := st["busy"]
	if !ok {
		t.Fatal("the scan reply has no busy field at all")
	}
	busy, ok := raw.(bool)
	if !ok {
		t.Fatalf("busy is %T, want bool", raw)
	}
	if busy {
		t.Error("the scan reply says busy=true after the scan finished")
	}
}
