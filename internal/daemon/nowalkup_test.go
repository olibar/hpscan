package daemon

import (
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/olibar/hpscan/internal/escl"
	"github.com/olibar/hpscan/internal/ledm"
)

// A 404 from the walkup-destination resource is not a fault and not
// transient: the model has no panel destination to register against. It must
// be distinguishable so the daemon can stop retrying that printer.
//
// The negative cases matter more than the positive one. If any non-404 were
// folded in here, a printer that is merely rebooting, busy or unauthorised
// would be written off permanently and silently - which is a worse failure
// than the log noise this replaces.
func TestNoWalkupIfNotFound(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil stays nil", nil, false},
		{"escl 404 is no-walkup",
			&escl.StatusError{Method: "POST", Path: "/WalkupSubscriptions", Status: http.StatusNotFound}, true},
		{"ledm 404 is no-walkup",
			&ledm.StatusError{Status: http.StatusNotFound}, true},
		{"escl 404 wrapped is still no-walkup",
			fmt.Errorf("register as a scan destination: %w",
				&escl.StatusError{Path: "/WalkupSubscriptions", Status: http.StatusNotFound}), true},
		// Everything below says the resource EXISTS and something else went
		// wrong. These must stay retryable.
		{"401 is retryable", &escl.StatusError{Status: http.StatusUnauthorized}, false},
		{"403 is retryable", &escl.StatusError{Status: http.StatusForbidden}, false},
		{"500 is retryable", &escl.StatusError{Status: http.StatusInternalServerError}, false},
		{"503 is retryable", &escl.StatusError{Status: http.StatusServiceUnavailable}, false},
		{"ledm 500 is retryable", &ledm.StatusError{Status: http.StatusInternalServerError}, false},
		{"a plain error is retryable", errors.New("connection reset"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := errors.Is(noWalkupIfNotFound(c.err), ErrNoWalkup)
			if got != c.want {
				t.Errorf("noWalkupIfNotFound(%v): ErrNoWalkup=%v, want %v", c.err, got, c.want)
			}
		})
	}
}

// The original error must survive, or the log line loses the path and status
// that say WHICH resource was missing.
func TestNoWalkupKeepsTheCause(t *testing.T) {
	in := &escl.StatusError{Method: "POST", Path: "/WalkupSubscriptions", Status: http.StatusNotFound}
	out := noWalkupIfNotFound(in)
	var se *escl.StatusError
	if !errors.As(out, &se) {
		t.Fatalf("the original StatusError was lost: %v", out)
	}
	if se.Path != "/WalkupSubscriptions" || se.Status != http.StatusNotFound {
		t.Errorf("cause altered: %+v", se)
	}
}

// nil in, nil out - so callers can pass a success through unchanged.
func TestNoWalkupPassesNilThrough(t *testing.T) {
	if err := noWalkupIfNotFound(nil); err != nil {
		t.Errorf("noWalkupIfNotFound(nil) = %v, want nil", err)
	}
}
