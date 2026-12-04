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

func newTestServer(checks ...Check) http.Handler {
	return newTestServerWith(Options{}, checks...)
}

func newTestServerWith(opts Options, checks ...Check) http.Handler {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(log, "test", opts, checks...).Routes()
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
	rec := get(t, newTestServer(Check{"db", fail}), "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 even when a dependency is down", rec.Code)
	}
}

func TestReadyz(t *testing.T) {
	if rec := get(t, newTestServer(Check{"db", ok}, Check{"redis", ok}), "/readyz"); rec.Code != http.StatusOK {
		t.Errorf("all up: status = %d, want 200", rec.Code)
	}
	if rec := get(t, newTestServer(Check{"db", ok}, Check{"redis", fail}), "/readyz"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("redis down: status = %d, want 503", rec.Code)
	}
}

func TestStatusPartial(t *testing.T) {
	rec := get(t, newTestServer(Check{"PostgreSQL", ok}, Check{"Redis", fail}), "/partials/status")
	body := rec.Body.String()
	for _, want := range []string{"PostgreSQL", "Redis", "Running", "Down"} {
		if !strings.Contains(body, want) {
			t.Errorf("status partial missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<html") {
		t.Error("partial should be a fragment, not a full page")
	}
}

func TestHomeAndStatic(t *testing.T) {
	h := newTestServer()
	rec := get(t, h, "/")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "MinoChat") {
		t.Errorf("home: status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("missing Content-Security-Policy header")
	}
	if rec := get(t, h, "/static/js/htmx.min.js"); rec.Code != http.StatusOK {
		t.Errorf("htmx asset: status = %d", rec.Code)
	}
}

func TestStyleguideOnlyWhenEnabled(t *testing.T) {
	if rec := get(t, newTestServer(), "/styleguide"); rec.Code != http.StatusNotFound {
		t.Errorf("disabled: status = %d, want 404", rec.Code)
	}
	rec := get(t, newTestServerWith(Options{Styleguide: true}), "/styleguide")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Style guide") {
		t.Errorf("enabled: status = %d", rec.Code)
	}
}

func TestFontServed(t *testing.T) {
	if rec := get(t, newTestServer(), "/static/fonts/InterVariable.woff2"); rec.Code != http.StatusOK {
		t.Errorf("font: status = %d", rec.Code)
	}
}
