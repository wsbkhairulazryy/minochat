package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newBareServer has no database: only health checks, assets and the style guide.
func newBareServer(opts Options, checks ...Check) http.Handler {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(Deps{Log: log, Version: "test", Options: opts, Checks: checks}).Routes()
}

func ok(context.Context) error   { return nil }
func fail(context.Context) error { return errors.New("down") }

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

func TestHealthz(t *testing.T) {
	rec := get(t, newBareServer(Options{}, Check{"db", fail}), "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even when a dependency is down", rec.Code)
	}
}

func TestReadyz(t *testing.T) {
	if rec := get(t, newBareServer(Options{}, Check{"db", ok}, Check{"redis", ok}), "/readyz"); rec.Code != http.StatusOK {
		t.Errorf("all up: status = %d, want 200", rec.Code)
	}
	if rec := get(t, newBareServer(Options{}, Check{"db", ok}, Check{"redis", fail}), "/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("redis down: status = %d, want 503", rec.Code)
	}
}

func TestStaticAndHeaders(t *testing.T) {
	h := newBareServer(Options{})
	for _, path := range []string{"/static/js/htmx.min.js", "/static/fonts/InterVariable.woff2", "/static/css/app.css"} {
		rec := get(t, h, path)
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d", path, rec.Code)
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Errorf("%s: missing Content-Security-Policy", path)
		}
	}
}

func TestStyleguideOnlyWhenEnabled(t *testing.T) {
	if rec := get(t, newBareServer(Options{}), "/styleguide"); rec.Code != http.StatusNotFound {
		t.Errorf("disabled: status = %d, want 404", rec.Code)
	}
	rec := get(t, newBareServer(Options{Styleguide: true}), "/styleguide")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Style guide") {
		t.Errorf("enabled: status = %d", rec.Code)
	}
}

func TestCrossSitePostRejected(t *testing.T) {
	h := newBareServer(Options{})
	req := httptest.NewRequest(http.MethodPost, "/healthz", nil)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("cross-site POST: status = %d, want 403", rec.Code)
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"":                       "/",
		"/users":                 "/users",
		"/users?x=1":             "/users?x=1",
		"https://evil.example":   "/",
		"//evil.example":         "/",
		"/\\evil.example":        "/",
		"javascript:alert(1)":    "/",
		"users":                  "/",
		"/%2F%2Fevil.example/ok": "/%2F%2Fevil.example/ok",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDescribeDevice(t *testing.T) {
	cases := map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36":                             "Chrome on Windows",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36 Edg/131.0":                   "Edge on Windows",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 14_0) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Safari/605.1.15":                      "Safari on macOS",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (Linux; Android 14) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Mobile Safari/537.36":                                "Chrome on Android",
		"Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0":                                                                  "Firefox on Linux",
		"curl/8.0": "Unknown browser",
	}
	for ua, want := range cases {
		if got := describeDevice(ua); got != want {
			t.Errorf("describeDevice(%q) = %q, want %q", ua, got, want)
		}
	}
}
