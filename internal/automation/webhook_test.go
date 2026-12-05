package automation

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWebhookClientRefusesPrivateAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	if _, err := webhookClient(false).Do(req); !errors.Is(err, errPrivateAddress) {
		t.Fatalf("private address: got %v", err)
	}
	req, _ = http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	res, err := webhookClient(true).Do(req)
	if err != nil || res.StatusCode != 204 {
		t.Fatalf("allowed: %v", err)
	}
}

func TestValidURL(t *testing.T) {
	for _, c := range []struct {
		url   string
		https bool
		ok    bool
	}{
		{"https://hooks.example.com/x", true, true},
		{"http://hooks.example.com/x", true, false},
		{"http://hooks.example.com/x", false, true},
		{"https://user:pw@example.com/", false, false},
		{"ftp://example.com", false, false},
		{"not a url", false, false},
	} {
		if got := validURL(c.url, c.https); got != c.ok {
			t.Errorf("%s (https only %v) = %v", c.url, c.https, got)
		}
	}
}

func TestSignature(t *testing.T) {
	// Fixed values, so other systems can check their code against it.
	if got := WebhookSignature("secret", 1700000000, []byte(`{"a":1}`)); got != "t=1700000000,v1="+hmacHex("secret", "1700000000.{\"a\":1}") {
		t.Errorf("got %s", got)
	}
}

func hmacHex(secret, msg string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}
