package gemini

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRetriesBusyThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "k" {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT"}}`)
			return
		}
		if calls.Add(1) < 3 {
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{"error":{"code":503,"message":"high demand","status":"UNAVAILABLE"}}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"thinking...","thought":true},{"text":"{\"answer\":\"Hi\"}"}]}}]}`)
	}))
	defer srv.Close()
	c := Client{Base: srv.URL, Key: "k", Backoff: time.Millisecond}
	got, err := c.Generate(context.Background(), Request{System: "s", Turns: []Turn{{Role: "user", Text: "hi"}}, Schema: map[string]any{"type": "OBJECT"}})
	if err != nil || got != `{"answer":"Hi"}` || calls.Load() != 3 {
		t.Fatalf("got %q, %v after %d calls", got, err, calls.Load())
	}

	bad := c
	bad.Key = "wrong"
	if _, err := bad.Generate(context.Background(), Request{Turns: []Turn{{Role: "user", Text: "x"}}}); err == nil || !strings.Contains(err.Error(), "API key not valid") {
		t.Errorf("bad key: %v", err)
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(429)
		_, _ = io.WriteString(w, `{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"0.001s"}]}}`)
	}))
	defer srv.Close()
	c := Client{Base: srv.URL, Key: "k", MaxAttempts: 3, Backoff: time.Millisecond}
	_, err := c.Embed(context.Background(), []string{"a"}, TaskQuery)
	var api *APIError
	if err == nil || !strings.Contains(err.Error(), "429") || calls.Load() != 3 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	_ = api
}

func TestEmbedBatchesAndNormalises(t *testing.T) {
	var batches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		batches.Add(1)
		var body struct {
			Requests []map[string]any `json:"requests"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var out []map[string]any
		for range body.Requests {
			v := make([]float32, Dimensions)
			v[0], v[1] = 3, 4
			out = append(out, map[string]any{"values": v})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
	}))
	defer srv.Close()
	texts := make([]string, 150)
	vecs, err := Client{Base: srv.URL, Key: "k"}.Embed(context.Background(), texts, TaskDocument)
	if err != nil || len(vecs) != 150 || batches.Load() != 2 {
		t.Fatalf("%d vectors, %d batches, %v", len(vecs), batches.Load(), err)
	}
	if math.Abs(float64(vecs[0][0])-0.6) > 1e-6 || math.Abs(float64(vecs[0][1])-0.8) > 1e-6 {
		t.Errorf("not normalised: %v", vecs[0][:2])
	}
	if got := VectorText([]float32{0.5, -1}); got != "[0.500000,-1.000000]" {
		t.Errorf("VectorText = %s", got)
	}
}

// TestLiveGemini calls the real API. It runs only when GEMINI_LIVE=1 (with a
// key in GEMINI_API_KEY, or a proxy that adds one).
func TestLiveGemini(t *testing.T) {
	if os.Getenv("GEMINI_LIVE") != "1" {
		t.Skip("set GEMINI_LIVE=1 to call the real Gemini API")
	}
	c := Client{Key: os.Getenv("GEMINI_API_KEY")}
	if c.Key == "" {
		c.Key = "proxy-supplied"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	vecs, err := c.Embed(ctx, []string{"Berapa lama penghantaran?", "How long is delivery?", "Do you sell bicycles?"}, TaskQuery)
	if err != nil {
		t.Fatal(err)
	}
	dot := func(a, b []float32) (s float64) {
		for i := range a {
			s += float64(a[i]) * float64(b[i])
		}
		return
	}
	same, different := dot(vecs[0], vecs[1]), dot(vecs[0], vecs[2])
	t.Logf("similarity: Malay/English same question %.3f, unrelated %.3f", same, different)
	if same <= different {
		t.Error("the same question in two languages should be closer than an unrelated one")
	}
	out, err := c.Generate(ctx, Request{
		System: "Reply in JSON.", Turns: []Turn{{Role: "user", Text: "Say hello in Malay."}},
		Schema: map[string]any{"type": "OBJECT", "properties": map[string]any{"answer": map[string]any{"type": "STRING"}}, "required": []string{"answer"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("answer: %s", out)
}
