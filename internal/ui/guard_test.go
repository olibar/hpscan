package ui

import (
	"net/http"
	"testing"
)

// A cross-origin page can POST a plain form to this server - forms are exempt
// from CORS - and discard someone's half-scanned document. It cannot read the
// reply, but it does not need to. The guard must refuse anything that did not
// come from the page itself.
func TestMutatingRoutesRefuseRequestsWithoutTheHeader(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})

	for _, path := range []string{"/api/scan", "/api/save", "/api/reset", "/api/undo"} {
		// Exactly what a cross-origin <form> produces: no custom header.
		resp, err := ts.Client().Post(ts.URL+path, "application/x-www-form-urlencoded", nil)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("POST %s without the header: HTTP %d, want 403", path, resp.StatusCode)
		}
	}
}

// ...and the positive control: with the header, the same routes work. Without
// this, a guard that refused EVERYTHING would pass the test above.
func TestMutatingRoutesAcceptTheHeader(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	if code, body := post(t, ts, "/api/scan"); code != http.StatusOK {
		t.Errorf("POST /api/scan with the header: HTTP %d (%v), want 200", code, body)
	}
}

// A browser on another origin sends Origin. Even with the header somehow set,
// a mismatched Origin is refused.
func TestForeignOriginIsRefused(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/reset", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(csrfHeader, "1")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign Origin: HTTP %d, want 403", resp.StatusCode)
	}
}

// The page's own requests carry a matching Origin and must pass.
func TestSameOriginIsAllowed(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/reset", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(csrfHeader, "1")
	req.Header.Set("Origin", ts.URL)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("same Origin: HTTP %d, want 200", resp.StatusCode)
	}
}

// Reading state is not state-changing, so it stays open - the page fetches it
// on load. Pin that down so nobody "hardens" it and breaks the UI.
func TestReadOnlyRoutesDoNotNeedTheHeader(t *testing.T) {
	_, ts, _ := newTestServer(t, &fakeScanner{})
	for _, path := range []string{"/", "/api/state"} {
		resp, err := ts.Client().Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s: HTTP %d, want 200", path, resp.StatusCode)
		}
	}
}
