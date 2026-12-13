package ui

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/olibar/hpscan/internal/config"
)

func testConfig(dir string) config.Config {
	return config.Config{
		Printer: "192.0.2.1", OutputDir: dir, Format: "pdf", Resolution: 300,
		ColorMode: "color", Paper: "a4", Filename: "scan_{date}_{time}", PageTimeout: "30s",
	}
}

func newHTTPTest(t *testing.T, s *Server) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func itoa(n int) string { return strconv.Itoa(n) }

// countPDFPages totals the page objects across every pdf written to dir.
func countPDFPages(t *testing.T, dir string) int {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*.pdf"))
	total := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		total += strings.Count(string(b), "/Type /Page /Parent")
	}
	return total
}

// getState reads /api/state, which is a GET route. Using post() on it returns
// 405 with an empty body, and every field read out of that map is nil.
func getState(t *testing.T, ts *httptest.Server) map[string]any {
	t.Helper()
	resp, err := ts.Client().Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatalf("GET /api/state: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /api/state: HTTP %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	return m
}
