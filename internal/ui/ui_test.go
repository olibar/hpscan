package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/olibar/hpscan/internal/config"
)

// A one-pixel JPEG. Small, but a real one: pdf.Write parses the SOF marker to
// size the page, so a bag of random bytes would not exercise the same path.
var onePixelJPEG = []byte{
	0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00,
	0x00, 0x01, 0x00, 0x01, 0x00, 0x00,
	0xFF, 0xDB, 0x00, 0x43, 0x00,
	0x08, 0x06, 0x06, 0x07, 0x06, 0x05, 0x08, 0x07, 0x07, 0x07, 0x09, 0x09, 0x08, 0x0A, 0x0C, 0x14,
	0x0D, 0x0C, 0x0B, 0x0B, 0x0C, 0x19, 0x12, 0x13, 0x0F, 0x14, 0x1D, 0x1A, 0x1F, 0x1E, 0x1D, 0x1A,
	0x1C, 0x1C, 0x20, 0x24, 0x2E, 0x27, 0x20, 0x22, 0x2C, 0x23, 0x1C, 0x1C, 0x28, 0x37, 0x29, 0x2C,
	0x30, 0x31, 0x34, 0x34, 0x34, 0x1F, 0x27, 0x39, 0x3D, 0x38, 0x32, 0x3C, 0x2E, 0x33, 0x34, 0x32,
	0xFF, 0xC0, 0x00, 0x0B, 0x08, 0x00, 0x01, 0x00, 0x01, 0x01, 0x01, 0x11, 0x00,
	0xFF, 0xC4, 0x00, 0x1F, 0x00, 0x00, 0x01, 0x05, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B,
	0xFF, 0xDA, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3F, 0x00, 0xD2, 0xCF, 0x20,
	0xFF, 0xD9,
}

type fakeScanner struct {
	mu      sync.Mutex
	calls   int
	err     error
	lastDPI int
}

func (f *fakeScanner) Describe() string { return "fake" }

func (f *fakeScanner) ScanPage(ctx context.Context, resolution int, color bool, paper string) ([]byte, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastDPI = resolution
	if f.err != nil {
		return nil, 0, f.err
	}
	return onePixelJPEG, resolution, nil
}

func newTestServer(t *testing.T, sc *fakeScanner) (*Server, *httptest.Server, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Config{
		Printer: "192.0.2.1", OutputDir: dir, Format: "pdf", Resolution: 300,
		ColorMode: "color", Paper: "a4", Filename: "scan_{date}_{time}", PageTimeout: "30s",
	}
	s := newWithScanner(cfg, sc)
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return s, ts, dir
}

func post(t *testing.T, ts *httptest.Server, path string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+path, nil)
	if err != nil {
		t.Fatalf("build POST %s: %v", path, err)
	}
	req.Header.Set(csrfHeader, "1") // the page sets this; the guard requires it
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

// The whole point of the package: several pages become ONE pdf.
func TestMultiPageSessionWritesOnePDF(t *testing.T) {
	sc := &fakeScanner{}
	_, ts, dir := newTestServer(t, sc)

	for i := 1; i <= 3; i++ {
		code, st := post(t, ts, "/api/scan")
		if code != http.StatusOK {
			t.Fatalf("scan %d: HTTP %d (%v)", i, code, st)
		}
		if got := int(st["pages"].(float64)); got != i {
			t.Fatalf("after scan %d the session holds %d pages", i, got)
		}
	}

	code, body := post(t, ts, "/api/save")
	if code != http.StatusOK {
		t.Fatalf("save: HTTP %d (%v)", code, body)
	}

	files, _ := filepath.Glob(filepath.Join(dir, "*.pdf"))
	if len(files) != 1 {
		t.Fatalf("expected exactly ONE pdf for a 3-page session, got %d: %v", len(files), files)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	// Three pages in, three page objects out. Match "/Type /Page /Parent"
	// rather than "/Type /Page": the Pages tree node is "/Type /Pages", which
	// shares that prefix and would be counted too.
	if n := strings.Count(string(b), "/Type /Page /Parent"); n != 3 {
		t.Errorf("pdf has %d page objects, want 3", n)
	}
	// And the page tree agrees, so the count is not just three orphaned
	// objects the reader never reaches.
	if !strings.Contains(string(b), "/Count 3") {
		t.Errorf("the pdf page tree does not say /Count 3")
	}
	if sc.calls != 3 {
		t.Errorf("scanner called %d times, want 3", sc.calls)
	}
}

// After saving, the session must be empty - otherwise the next document
// silently inherits the previous one's pages.
func TestSaveClearsTheSession(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	post(t, ts, "/api/scan")
	if code, body := post(t, ts, "/api/save"); code != http.StatusOK {
		t.Fatalf("save: HTTP %d (%v)", code, body)
	}
	// ⛔ Read the state directly. Asking /api/reset would clear the session
	// itself, so this test passed even with the save's clear deleted.
	st := getState(t, ts)
	if n := int(st["pages"].(float64)); n != 0 {
		t.Errorf("session still holds %d pages after save", n)
	}
}

// Saving nothing is a user error, not a zero-page PDF on disk.
func TestSaveWithNoPagesIsRefused(t *testing.T) {
	_, ts, dir := newTestServer(t, &fakeScanner{})
	code, body := post(t, ts, "/api/save")
	if code != http.StatusBadRequest {
		t.Errorf("save with no pages: HTTP %d, want 400 (%v)", code, body)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if len(files) != 0 {
		t.Errorf("an empty save wrote files: %v", files)
	}
}

// A failed scan must not leave a blank page in the document.
func TestFailedScanAddsNoPage(t *testing.T) {
	sc := &fakeScanner{err: errors.New("lamp failed to warm up")}
	_, ts, _ := newTestServer(t, sc)
	code, body := post(t, ts, "/api/scan")
	if code != http.StatusInternalServerError {
		t.Fatalf("failed scan: HTTP %d, want 500", code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "lamp failed") {
		t.Errorf("the cause was not reported to the user: %q", msg)
	}
	// Read state directly: /api/reset would have cleared the page this test
	// is looking for, so the old version passed even when a failed scan
	// appended one.
	st := getState(t, ts)
	if n := int(st["pages"].(float64)); n != 0 {
		t.Errorf("a failed scan added %d page(s)", n)
	}
}

func TestUndoRemovesOnlyTheLastPage(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	post(t, ts, "/api/scan")
	post(t, ts, "/api/scan")
	_, st := post(t, ts, "/api/undo")
	if n := int(st["pages"].(float64)); n != 1 {
		t.Errorf("after undo: %d pages, want 1", n)
	}
	// Undo on an empty session must not panic or go negative.
	post(t, ts, "/api/undo")
	_, st = post(t, ts, "/api/undo")
	if n := int(st["pages"].(float64)); n != 0 {
		t.Errorf("undo past empty: %d pages, want 0", n)
	}
}

// JPEG cannot hold several pages, so it must write one file per page rather
// than silently keeping only the first.
func TestJPEGSaveWritesOneFilePerPage(t *testing.T) {
	_, ts, dir := newTestServer(t, &fakeScanner{})
	post(t, ts, "/api/scan")
	post(t, ts, "/api/scan")
	code, body := post(t, ts, "/api/save?format=jpeg")
	if code != http.StatusOK {
		t.Fatalf("save jpeg: HTTP %d (%v)", code, body)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.jpg"))
	if len(files) != 2 {
		t.Fatalf("expected 2 jpgs for a 2-page session, got %d: %v", len(files), files)
	}
}

// Two documents saved in the same second must not overwrite one another.
func TestSaveNeverOverwrites(t *testing.T) {
	_, ts, dir := newTestServer(t, &fakeScanner{})
	for i := 0; i < 3; i++ {
		post(t, ts, "/api/scan")
		if code, body := post(t, ts, "/api/save"); code != http.StatusOK {
			t.Fatalf("save %d: HTTP %d (%v)", i, code, body)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.pdf"))
	if len(files) != 3 {
		t.Errorf("3 saves produced %d files, want 3 (something was overwritten): %v", len(files), files)
	}
}

func TestPagePreviewServesTheScannedBytes(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	post(t, ts, "/api/scan")

	resp, err := ts.Client().Get(ts.URL + "/api/page/1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preview page 1: HTTP %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("content-type %q, want image/jpeg", ct)
	}
	// Compare the body. Checking only the status and content-type passed
	// even with the w.Write deleted.
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, onePixelJPEG) {
		t.Errorf("preview served %d bytes, want the %d scanned bytes", len(got), len(onePixelJPEG))
	}

	// Out-of-range and rubbish indexes must 404, not panic.
	for _, p := range []string{"/api/page/2", "/api/page/0", "/api/page/-1", "/api/page/x"} {
		r, err := ts.Client().Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: HTTP %d, want 404", p, r.StatusCode)
		}
	}
}

func TestIndexServesTheApp(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	resp, err := ts.Client().Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /: HTTP %d", resp.StatusCode)
	}
	b := make([]byte, 64)
	n, _ := resp.Body.Read(b)
	if !strings.Contains(strings.ToLower(string(b[:n])), "<!doctype html") {
		t.Errorf("GET / did not serve the page: %q", string(b[:n]))
	}
}

// The LAN-bind warning hinges on this, so it is worth pinning down.
func TestIsLoopback(t *testing.T) {
	cases := map[string]bool{
		"127.0.0.1:8081":    true,
		"localhost:8081":    true,
		"[::1]:8081":        true,
		"0.0.0.0:8081":      false,
		"192.168.0.49:8081": false,
		":8081":             false, // every interface
	}
	for addr, want := range cases {
		if got := isLoopback(addr); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", addr, got, want)
		}
	}
}
