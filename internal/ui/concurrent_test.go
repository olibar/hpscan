package ui

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ⚠ These are LOGIC tests, not race tests. The race detector needs cgo and
// there is no C toolchain on the machine this was written on, so they prove
// the invariants hold under concurrent use - not that the memory model is
// respected. Run "go test -race ./internal/ui/" anywhere gcc is available
// before trusting the locking.

// slowScanner holds each scan open long enough for other requests to pile up,
// and records the highest number of scans in flight at once.
type slowScanner struct {
	inFlight atomic.Int32
	maxSeen  atomic.Int32
	calls    atomic.Int32
	delay    time.Duration
}

func (s *slowScanner) Describe() string { return "slow" }

func (s *slowScanner) ScanPage(ctx context.Context, resolution int, color bool, paper string) ([]byte, int, error) {
	n := s.inFlight.Add(1)
	defer s.inFlight.Add(-1)
	for {
		m := s.maxSeen.Load()
		if n <= m || s.maxSeen.CompareAndSwap(m, n) {
			break
		}
	}
	s.calls.Add(1)
	select {
	case <-time.After(s.delay):
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	return onePixelJPEG, resolution, nil
}

// A phone and a PC both pressing Scan must not start two jobs on one scanner,
// and must not lose a page between them. The losers get 409, and the page
// count must equal the number of winners exactly.
func TestConcurrentScansDoNotOverlapOrLosePages(t *testing.T) {
	sc := &slowScanner{delay: 60 * time.Millisecond}
	dir := t.TempDir()
	s := newWithScanner(testConfig(dir), sc)
	ts := newHTTPTest(t, s)

	const clients = 12
	var wg sync.WaitGroup
	var ok, conflict, other atomic.Int32
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/scan", nil)
			if err != nil {
				return
			}
			req.Header.Set(csrfHeader, "1")
			resp, err := ts.Client().Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusOK:
				ok.Add(1)
			case http.StatusConflict:
				conflict.Add(1)
			default:
				other.Add(1)
			}
		}()
	}
	wg.Wait()

	if m := sc.maxSeen.Load(); m > 1 {
		t.Errorf("%d scans ran on the printer at once; the busy flag did not serialise them", m)
	}
	if other.Load() != 0 {
		t.Errorf("%d requests failed with something other than 200 or 409", other.Load())
	}
	if got := ok.Load() + conflict.Load(); got != clients {
		t.Errorf("%d of %d requests were accounted for", got, clients)
	}

	st := getState(t, ts)
	pages := int32(st["pages"].(float64))
	if pages != ok.Load() {
		t.Errorf("session holds %d pages but %d scans returned 200 - a page was lost or double-counted",
			pages, ok.Load())
	}
	if sc.calls.Load() != ok.Load() {
		t.Errorf("printer was asked for %d pages but %d requests succeeded", sc.calls.Load(), ok.Load())
	}
}

// Saving while a scan is running must not write a half-built document or drop
// the page that lands during the save.
func TestSaveDuringScanKeepsTheSessionConsistent(t *testing.T) {
	sc := &slowScanner{delay: 80 * time.Millisecond}
	dir := t.TempDir()
	s := newWithScanner(testConfig(dir), sc)
	ts := newHTTPTest(t, s)

	post(t, ts, "/api/scan") // one page banked

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); post(t, ts, "/api/scan") }()
	go func() { defer wg.Done(); post(t, ts, "/api/save") }()
	wg.Wait()

	// Whatever the interleaving, the invariant is that every page the printer
	// produced is either on disk or still in the session - never neither.
	st := getState(t, ts)
	left := int(st["pages"].(float64))
	saved := countPDFPages(t, dir)
	if total := left + saved; int32(total) != sc.calls.Load() {
		t.Errorf("printer produced %d pages; %d saved + %d still in session = %d",
			sc.calls.Load(), saved, left, total)
	}
}

// Undo racing a scan must never leave a negative or phantom page count.
func TestUndoRacingScanStaysSane(t *testing.T) {
	sc := &slowScanner{delay: 20 * time.Millisecond}
	dir := t.TempDir()
	s := newWithScanner(testConfig(dir), sc)
	ts := newHTTPTest(t, s)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); post(t, ts, "/api/scan") }()
		go func() { defer wg.Done(); post(t, ts, "/api/undo") }()
	}
	wg.Wait()

	st := getState(t, ts)
	if n := int(st["pages"].(float64)); n < 0 {
		t.Errorf("page count went negative: %d", n)
	}
	// And the previews must agree with the count, not index past the slice.
	n := int(st["pages"].(float64))
	for i := 1; i <= n; i++ {
		r, err := ts.Client().Get(ts.URL + "/api/page/" + itoa(i))
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Errorf("state says %d pages but page %d is HTTP %d", n, i, r.StatusCode)
		}
	}
}
