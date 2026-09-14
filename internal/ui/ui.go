// Package ui serves a small local web page for driving scans from the
// computer, for printers that cannot be driven from their own panel.
//
// # WHY THIS EXISTS
//
// hpscan's normal mode is walkup: register this PC as a destination, the user
// presses Scan at the printer, pages arrive. Entry-level models cannot do
// that at all - an HP DeskJet 2600 scans perfectly well over both LEDM and
// eSCL, but has no walkup-destination resource to register against, so the
// panel can never name this computer. See daemon.ErrNoWalkup.
//
// Multi-page is the interesting half. On a walkup printer the panel asks
// "another page or done?" and the job's ContextID ties those pages into one
// document. A pull-only flatbed has no panel session to belong to, so the
// LOOP HAS TO LIVE SOMEWHERE ELSE - here. Scan, add another page, save: one
// PDF, same outcome, driven from the other end.
//
// Bind it to a LAN address instead of localhost and a phone can drive it,
// which suits a flatbed better than the panel ever did: you are standing at
// the glass, not at the computer.
package ui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/olibar/hpscan/internal/config"
	"github.com/olibar/hpscan/internal/daemon"
	"github.com/olibar/hpscan/internal/escl"
	"github.com/olibar/hpscan/internal/ledm"
	"github.com/olibar/hpscan/internal/pdf"
)

// Scanner is the half of a printer client this package needs. Both backends
// satisfy it through the adapters below, so the handlers never branch on
// which interface the printer speaks, and tests supply a fake without a
// printer anywhere near them.
type Scanner interface {
	// ScanPage returns one JPEG from the flatbed, and the resolution actually
	// used, which the device may have clamped below the one asked for.
	ScanPage(ctx context.Context, resolution int, color bool, paper string) ([]byte, int, error)
	// Describe names the printer for the page header.
	Describe() string
}

// Server holds one scan session. A session is deliberately global to the
// server rather than per-browser: the person at the glass may well be on a
// phone while the PDF is written on the PC, and two people scanning into one
// document at once is not a case worth supporting.
type Server struct {
	cfg     config.Config
	connect func(ctx context.Context) (Scanner, error)

	mu      sync.Mutex
	pages   []pdf.Page
	busy    bool
	lastErr string
	scanner Scanner // cached after the first successful connect
}

// New builds a server that connects to the printer named in cfg.
func New(cfg config.Config) *Server {
	return &Server{cfg: cfg, connect: func(ctx context.Context) (Scanner, error) {
		return connectReal(ctx, cfg)
	}}
}

// newWithScanner is the test seam: no network, no printer.
func newWithScanner(cfg config.Config, s Scanner) *Server {
	return &Server{cfg: cfg, connect: func(context.Context) (Scanner, error) { return s, nil }}
}

// connectReal picks whichever interface the printer offers and wraps it.
func connectReal(ctx context.Context, cfg config.Config) (Scanner, error) {
	lc, ec, err := daemon.ConnectAny(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if lc != nil {
		return &ledmScanner{c: lc, host: cfg.Printer}, nil
	}
	return &esclScanner{c: ec, host: cfg.Printer}, nil
}

// ---- handlers -------------------------------------------------------------

// Handler returns the mux, exported so tests can drive it with httptest.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", s.handlePage)
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/scan", s.handleScan)
	mux.HandleFunc("POST /api/save", s.handleSave)
	mux.HandleFunc("POST /api/reset", s.handleReset)
	mux.HandleFunc("POST /api/undo", s.handleUndo)
	mux.HandleFunc("GET /api/page/{n}", s.handlePagePreview)
	return mux
}

// Serve blocks, serving the UI on addr.
func Serve(ctx context.Context, cfg config.Config, addr string) error {
	s := New(cfg)
	if err := os.MkdirAll(cfg.ExpandedOutputDir(), 0o755); err != nil {
		return fmt.Errorf("create output dir: %w", err)
	}
	srv := &http.Server{Addr: addr, Handler: s.Handler(),
		ReadHeaderTimeout: 10 * time.Second}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	slog.Info("ui: serving", "addr", "http://"+ln.Addr().String(),
		"printer", cfg.Printer, "output_dir", cfg.ExpandedOutputDir())
	// ⚠ A LAN bind has no authentication. Say so rather than let someone
	// discover it: anyone on the network can scan and read the pages.
	if !isLoopback(addr) {
		slog.Warn("ui: bound to a non-loopback address - there is NO authentication, " +
			"anyone who can reach this port can start a scan and read the result")
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	if host == "" {
		return false // ":8081" listens on every interface
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

type stateJSON struct {
	Pages   int    `json:"pages"`
	Busy    bool   `json:"busy"`
	Error   string `json:"error,omitempty"`
	Printer string `json:"printer"`
	Format  string `json:"format"`
	DPI     int    `json:"dpi"`
	Color   bool   `json:"color"`
	Output  string `json:"output_dir"`
}

func (s *Server) state() stateJSON {
	return stateJSON{
		Pages: len(s.pages), Busy: s.busy, Error: s.lastErr,
		Printer: s.cfg.Printer, Format: s.cfg.Format, DPI: s.cfg.Resolution,
		Color: s.cfg.ColorMode == "color", Output: s.cfg.ExpandedOutputDir(),
	}
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, s.state())
}

// handleScan adds one page to the session. It holds busy for the whole scan
// so a second click cannot start an overlapping job - the scanner would
// reject it, but with a far less clear error than this one.
func (s *Server) handleScan(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]string{"error": "a scan is already running"})
		return
	}
	s.busy, s.lastErr = true, ""
	sc := s.scanner
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(r.Context(), s.pageTimeout())
	defer cancel()

	if sc == nil {
		var err error
		if sc, err = s.connect(ctx); err != nil {
			s.fail(w, "connect to the printer", err)
			return
		}
		s.mu.Lock()
		s.scanner = sc
		s.mu.Unlock()
	}

	img, dpi, err := scanWithRetry(ctx, sc, s.cfg)
	if err != nil {
		// Drop the cached client: the next attempt should reconnect rather
		// than keep using one whose session the printer may have dropped.
		s.mu.Lock()
		s.scanner = nil
		s.mu.Unlock()
		s.fail(w, "scan", err)
		return
	}

	s.mu.Lock()
	s.pages = append(s.pages, pdf.Page{JPEG: img, DPI: dpi})
	// Clear busy BEFORE snapshotting, or the reply tells the client a scan is
	// still running when it has just finished - the deferred clear happens
	// after this response is already written.
	s.busy = false
	st := s.state()
	s.mu.Unlock()
	slog.Info("ui: page scanned", "page", st.Pages, "dpi", dpi, "bytes", len(img))
	writeJSON(w, http.StatusOK, st)
}

// handleSave writes the accumulated pages and clears the session.
func (s *Server) handleSave(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if len(s.pages) == 0 {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "nothing scanned yet"})
		return
	}
	pages := s.pages
	s.mu.Unlock()

	format := s.cfg.Format
	if f := r.URL.Query().Get("format"); f == "pdf" || f == "jpeg" {
		format = f
	}

	written, err := s.write(pages, format)
	if err != nil {
		s.fail(w, "save", err)
		return
	}

	s.mu.Lock()
	s.pages = nil
	st := s.state()
	s.mu.Unlock()
	slog.Info("ui: saved", "files", written, "pages", len(pages))
	writeJSON(w, http.StatusOK, map[string]any{"saved": written, "state": st})
}

// write puts the pages on disk. JPEG output writes one file per page, since a
// JPEG cannot hold more than one.
func (s *Server) write(pages []pdf.Page, format string) ([]string, error) {
	dir := s.cfg.ExpandedOutputDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create output dir: %w", err)
	}
	base := s.filename()

	if format == "jpeg" {
		var out []string
		for i, p := range pages {
			name := base
			if len(pages) > 1 {
				name = fmt.Sprintf("%s_p%d", base, i+1)
			}
			path := uniquePath(dir, name, "jpg")
			if err := os.WriteFile(path, p.JPEG, 0o644); err != nil {
				return out, fmt.Errorf("write %s: %w", path, err)
			}
			out = append(out, path)
		}
		return out, nil
	}

	path := uniquePath(dir, base, "pdf")
	f, err := os.Create(path)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", path, err)
	}
	defer f.Close()
	if err := pdf.Write(f, pages); err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return []string{path}, nil
}

// filename expands the configured template. Only {date} and {time} are
// substituted, matching the daemon's naming.
func (s *Server) filename() string {
	now := time.Now()
	name := s.cfg.Filename
	if name == "" {
		name = "scan_{date}_{time}"
	}
	name = strings.ReplaceAll(name, "{date}", now.Format("2006-01-02"))
	name = strings.ReplaceAll(name, "{time}", now.Format("150405"))
	return name
}

// uniquePath never overwrites: two scans in the same second are unusual but
// losing one of them is worse than an ugly suffix.
func uniquePath(dir, base, ext string) string {
	path := filepath.Join(dir, base+"."+ext)
	for i := 2; ; i++ {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path
		}
		path = filepath.Join(dir, fmt.Sprintf("%s_%d.%s", base, i, ext))
	}
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := len(s.pages)
	s.pages, s.lastErr = nil, ""
	st := s.state()
	s.mu.Unlock()
	slog.Info("ui: session discarded", "pages", n)
	writeJSON(w, http.StatusOK, st)
}

// handleUndo drops the last page, for the misfeed that only the person at the
// glass can see.
func (s *Server) handleUndo(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	if n := len(s.pages); n > 0 {
		s.pages = s.pages[:n-1]
	}
	st := s.state()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, st)
}

// handlePagePreview serves one scanned page as a JPEG, for the thumbnails.
func (s *Server) handlePagePreview(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil || n < 1 || n > len(s.pages) {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(s.pages[n-1].JPEG)
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(pageHTML))
}

func (s *Server) pageTimeout() time.Duration {
	if d, err := time.ParseDuration(s.cfg.PageTimeout); err == nil && d > 0 {
		return d
	}
	return 120 * time.Second
}

func (s *Server) fail(w http.ResponseWriter, what string, err error) {
	msg := what + ": " + err.Error()
	s.mu.Lock()
	s.lastErr = msg
	s.mu.Unlock()
	slog.Error("ui: "+what+" failed", "error", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": msg})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// ---- backend adapters -----------------------------------------------------

type ledmScanner struct {
	c    *ledm.Client
	host string
}

func (l *ledmScanner) Describe() string { return "LEDM " + l.host }

func (l *ledmScanner) ScanPage(ctx context.Context, resolution int, color bool, paper string) ([]byte, int, error) {
	s := ledm.ScanSettings{Resolution: resolution, Color: color, Format: "Jpeg",
		Width: ledm.A4Width, Height: ledm.A4Height}
	if paper == "letter" {
		s.Width, s.Height = ledm.LetterWidth, ledm.LetterHeight
	}
	if caps, err := l.c.Caps(ctx); err == nil {
		if caps.Platen.MaxWidth > 0 && s.Width > caps.Platen.MaxWidth {
			s.Width = caps.Platen.MaxWidth
		}
		if caps.Platen.MaxHeight > 0 && s.Height > caps.Platen.MaxHeight {
			s.Height = caps.Platen.MaxHeight
		}
	}
	img, err := l.c.ScanPage(ctx, s)
	return img, s.Resolution, err
}

type esclScanner struct {
	c    *escl.Client
	host string
}

func (e *esclScanner) Describe() string { return "eSCL " + e.host }

func (e *esclScanner) ScanPage(ctx context.Context, resolution int, color bool, paper string) ([]byte, int, error) {
	s := escl.ScanSettings{Resolution: resolution, Color: color, Format: escl.FormatJPEG,
		Width: escl.A4Width, Height: escl.A4Height}
	if paper == "letter" {
		s.Width, s.Height = escl.LetterWidth, escl.LetterHeight
	}
	if caps, err := e.c.Capabilities(ctx); err == nil {
		if caps.Platen.MaxWidth > 0 && s.Width > caps.Platen.MaxWidth {
			s.Width = caps.Platen.MaxWidth
		}
		if caps.Platen.MaxHeight > 0 && s.Height > caps.Platen.MaxHeight {
			s.Height = caps.Platen.MaxHeight
		}
		if max := caps.Platen.MaxResolution(); max > 0 && s.Resolution > max {
			s.Resolution = max
		}
	}
	img, err := e.c.ScanPage(ctx, s)
	return img, s.Resolution, err
}

// ---- device-busy retry ----------------------------------------------------

// scanBusyRetries and scanBusyWait bound how long a scan waits for a printer
// that is still finishing the previous page.
//
// MEASURED on an HP DeskJet 2600: a second scan issued immediately after the
// first returns "POST /Scan/Jobs: http 503" within 200ms, and the same
// request succeeds after a ~6 second pause. The device is not broken and the
// page is not lost - it simply has not released the previous job yet. Without
// this, the second page of every multi-page document fails, which is the one
// thing this package exists to make work.
var (
	scanBusyRetries = 6
	scanBusyWait    = 4 * time.Second
)

// isDeviceBusy reports whether err is the printer saying "not yet".
//
// 503 means the scanner is occupied; 409 means the job conflicts with one
// already running. Both clear on their own. Everything else - 404, 401, a
// read error - does not, and must surface immediately rather than after half
// a minute of silent retrying.
func isDeviceBusy(err error) bool {
	var es *escl.StatusError
	if errors.As(err, &es) {
		return es.Status == http.StatusServiceUnavailable || es.Status == http.StatusConflict
	}
	var ls *ledm.StatusError
	if errors.As(err, &ls) {
		return ls.Status == http.StatusServiceUnavailable || ls.Status == http.StatusConflict
	}
	return false
}

// scanWithRetry scans one page, waiting out a busy printer.
func scanWithRetry(ctx context.Context, sc Scanner, cfg config.Config) ([]byte, int, error) {
	var err error
	for attempt := 0; ; attempt++ {
		var img []byte
		var dpi int
		img, dpi, err = sc.ScanPage(ctx, cfg.Resolution, cfg.ColorMode == "color", cfg.Paper)
		if err == nil {
			return img, dpi, nil
		}
		if !isDeviceBusy(err) || attempt >= scanBusyRetries {
			return nil, 0, err
		}
		slog.Info("ui: printer busy, waiting", "attempt", attempt+1,
			"of", scanBusyRetries, "wait", scanBusyWait, "error", err)
		select {
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		case <-time.After(scanBusyWait):
		}
	}
}
