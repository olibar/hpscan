package ui

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ⛔ The page-losing bug, pinned down.
//
// Save used to snapshot the pages, write them, then clear s.pages
// unconditionally. A page scanned during the write was reported as scanned
// and then destroyed by the clear - no error anywhere. Save now takes the
// busy flag, so the scan is refused with 409 rather than swallowed.
func TestSaveWhileScanningDoesNotDestroyThePage(t *testing.T) {
	sc := &slowScanner{delay: 150 * time.Millisecond}
	dir := t.TempDir()
	s := newWithScanner(testConfig(dir), sc)
	ts := newHTTPTest(t, s)

	post(t, ts, "/api/scan") // page 1 banked

	var wg sync.WaitGroup
	var scanCode, saveCode int
	wg.Add(2)
	go func() { defer wg.Done(); scanCode, _ = post(t, ts, "/api/scan") }()
	go func() {
		defer wg.Done()
		time.Sleep(20 * time.Millisecond) // let the scan take the flag first
		saveCode, _ = post(t, ts, "/api/save")
	}()
	wg.Wait()

	left := int(getState(t, ts)["pages"].(float64))
	saved := countPDFPages(t, dir)

	// Whichever won, every page the printer produced must be accounted for.
	if total := left + saved; total != int(sc.calls.Load()) {
		t.Errorf("printer produced %d pages; %d on disk + %d in session = %d - one was destroyed",
			sc.calls.Load(), saved, left, total)
	}
	// And the loser must have been TOLD, not silently ignored.
	if scanCode != http.StatusOK && scanCode != http.StatusConflict {
		t.Errorf("scan returned %d, want 200 or 409", scanCode)
	}
	if saveCode != http.StatusOK && saveCode != http.StatusConflict {
		t.Errorf("save returned %d, want 200 or 409", saveCode)
	}
}

// A save that fails must not take the pages with it: they are the only copy.
func TestFailedSaveKeepsThePages(t *testing.T) {
	dir := t.TempDir()
	s := newWithScanner(testConfig(dir), &fakeScanner{})
	ts := newHTTPTest(t, s)
	post(t, ts, "/api/scan")
	post(t, ts, "/api/scan")

	// Make the output directory unusable by replacing it with a file.
	os.RemoveAll(dir)
	if err := os.WriteFile(dir, []byte("not a directory"), 0o644); err != nil {
		t.Skipf("cannot stage the failure on this platform: %v", err)
	}

	code, _ := post(t, ts, "/api/save")
	if code == http.StatusOK {
		t.Fatal("save reported success with an unusable output directory")
	}
	if n := int(getState(t, ts)["pages"].(float64)); n != 2 {
		t.Errorf("a failed save left %d pages in the session, want the original 2", n)
	}
}

// A session cannot grow without bound: the browser may simply go away.
func TestSessionPageCapIsEnforced(t *testing.T) {
	old := maxSessionPages
	maxSessionPages = 3
	t.Cleanup(func() { maxSessionPages = old })

	_, ts, _ := newTestServer(t, &fakeScanner{})
	for i := 1; i <= 3; i++ {
		if code, _ := post(t, ts, "/api/scan"); code != http.StatusOK {
			t.Fatalf("scan %d: HTTP %d, expected to fit under the cap", i, code)
		}
	}
	code, body := post(t, ts, "/api/scan")
	if code != http.StatusRequestEntityTooLarge {
		t.Errorf("scan past the cap: HTTP %d, want 413", code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "save it") {
		t.Errorf("the refusal does not tell the user what to do: %q", msg)
	}
	if n := int(getState(t, ts)["pages"].(float64)); n != 3 {
		t.Errorf("the refused scan changed the session: %d pages", n)
	}
}

// A byte cap as well, since one huge page is as fatal as many small ones.
func TestSessionByteCapIsEnforced(t *testing.T) {
	old := maxSessionBytes
	maxSessionBytes = len(onePixelJPEG) // one page is already at the limit
	t.Cleanup(func() { maxSessionBytes = old })

	_, ts, _ := newTestServer(t, &fakeScanner{})
	if code, _ := post(t, ts, "/api/scan"); code != http.StatusOK {
		t.Fatal("the first scan should fit")
	}
	if code, _ := post(t, ts, "/api/scan"); code != http.StatusRequestEntityTooLarge {
		t.Errorf("scan past the byte cap: HTTP %d, want 413", code)
	}
}

// createUnique must claim the name atomically, not stat-then-create.
func TestCreateUniqueNeverHandsOutTheSameName(t *testing.T) {
	dir := t.TempDir()
	const n = 40
	var wg sync.WaitGroup
	paths := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f, path, err := createUnique(dir, "same", "pdf")
			if err != nil {
				t.Errorf("createUnique: %v", err)
				return
			}
			f.Close()
			paths <- path
		}()
	}
	wg.Wait()
	close(paths)

	seen := map[string]bool{}
	for p := range paths {
		if seen[p] {
			t.Errorf("createUnique handed out %s twice - one document would overwrite the other", p)
		}
		seen[p] = true
	}
	if len(seen) != n {
		t.Errorf("got %d distinct names for %d callers", len(seen), n)
	}
}

// A write that fails must not leave a half-built document looking real.
func TestWriteAndCloseRemovesThePartialFile(t *testing.T) {
	dir := t.TempDir()
	f, path, err := createUnique(dir, "partial", "pdf")
	if err != nil {
		t.Fatal(err)
	}
	boom := context.DeadlineExceeded
	if err := writeAndClose(f, path, func(w io.Writer) error { return boom }); err == nil {
		t.Fatal("expected the write error to surface")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("a failed write left %s behind", filepath.Base(path))
	}
}
