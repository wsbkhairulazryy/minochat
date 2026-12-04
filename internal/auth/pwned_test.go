package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPwnedPasswords(t *testing.T) {
	// SHA-1("password") = 5BAA61E4C9B93F3F0682250B6CF8331B7EE68FD8
	var gotPath, gotPadding string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotPadding = r.URL.Path, r.Header.Get("Add-Padding")
		fmt.Fprint(w, "0018A45C4D1DEF81644B54AB7F969B88D65:1\r\n1E4C9B93F3F0682250B6CF8331B7EE68FD8:9545824\r\n00000000000000000000000000000000000:0\r\n")
	}))
	defer srv.Close()
	p := PwnedPasswords{BaseURL: srv.URL}

	breached, err := p.Breached(context.Background(), "password")
	if err != nil || !breached {
		t.Fatalf("Breached(password) = %v, %v; want true", breached, err)
	}
	if gotPath != "/range/5BAA6" {
		t.Errorf("sent %q; only the 5-character hash prefix may leave the server", gotPath)
	}
	if gotPadding != "true" {
		t.Error("Add-Padding header not sent")
	}
	if breached, _ := p.Breached(context.Background(), "a long unusual passphrase"); breached {
		t.Error("unlisted password reported as breached")
	}

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "busy", http.StatusServiceUnavailable)
	}))
	defer down.Close()
	if _, err := (PwnedPasswords{BaseURL: down.URL}).Breached(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Errorf("want an error when the service is down, got %v", err)
	}
}
