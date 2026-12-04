package server

// A stand-in for Gemini, so tests are fast, free and repeatable.
//
// Embeddings: words are mapped to topics (Malay and English synonyms share a
// topic), so "Berapa lama penghantaran?" and "How long is delivery?" point
// the same way, and unrelated questions point elsewhere.
//
// Answers follow the same contract as the real model: hand over when there
// are no sources or the customer asks for a person, otherwise answer from
// source [1].

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wsbkhairulazryy/minochat/internal/gemini"
)

var topics = map[string]int{
	"delivery": 1, "shipping": 1, "ship": 1, "penghantaran": 1, "hantar": 1, "sampai": 1,
	"return": 2, "returns": 2, "refund": 2, "pulang": 2, "pemulangan": 2,
	"price": 3, "prices": 3, "harga": 3, "cost": 3, "rm": 3,
	"wifi": 4, "wi-fi": 4, "ghz": 4,
	"warranty": 5, "jaminan": 5,
	"hello": 6, "hi": 6, "salam": 6, "thanks": 6, "terima": 6,
}

var wordRe = regexp.MustCompile(`[\p{L}\p{N}-]+`)

func fakeEmbedding(text string) []float32 {
	v := make([]float32, gemini.Dimensions)
	found := false
	for _, w := range wordRe.FindAllString(strings.ToLower(text), -1) {
		if t, ok := topics[w]; ok {
			v[t]++
			found = true
		}
	}
	if !found {
		v[100] = 1 // "something else"
	}
	var n float64
	for _, x := range v {
		n += float64(x * x)
	}
	for i := range v {
		v[i] = float32(float64(v[i]) / math.Sqrt(n))
	}
	return v
}

type fakeGemini struct {
	srv   *httptest.Server
	down  atomic.Bool  // answer 503 to everything
	calls atomic.Int32 // generateContent calls
}

var personRe = regexp.MustCompile(`(?i)person|manusia|orang`)

func newFakeGemini(t *testing.T) *fakeGemini {
	f := &fakeGemini{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.down.Load() {
			w.WriteHeader(503)
			_, _ = io.WriteString(w, `{"error":{"code":503,"message":"The model is overloaded.","status":"UNAVAILABLE"}}`)
			return
		}
		body, _ := io.ReadAll(r.Body)
		switch {
		case strings.HasSuffix(r.URL.Path, ":batchEmbedContents"):
			var req struct {
				Requests []struct {
					Content struct {
						Parts []struct{ Text string } `json:"parts"`
					} `json:"content"`
				} `json:"requests"`
			}
			_ = json.Unmarshal(body, &req)
			var out []map[string]any
			for _, q := range req.Requests {
				out = append(out, map[string]any{"values": fakeEmbedding(q.Content.Parts[0].Text)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
		case strings.HasSuffix(r.URL.Path, ":generateContent"):
			f.calls.Add(1)
			var req struct {
				SystemInstruction struct {
					Parts []struct{ Text string } `json:"parts"`
				} `json:"systemInstruction"`
				Contents []struct {
					Parts []struct{ Text string } `json:"parts"`
				} `json:"contents"`
			}
			_ = json.Unmarshal(body, &req)
			last := req.Contents[len(req.Contents)-1].Parts[0].Text
			sys := ""
			if len(req.SystemInstruction.Parts) > 0 {
				sys = req.SystemInstruction.Parts[0].Text
			}
			answer := map[string]any{"answer": "", "handoff": false, "reason": "none", "sources": []int{}}
			src := regexp.MustCompile(`(?s)\[1\] ([^\n]+)\n(.*?)(\n\n\[2\]|\n\n$|$)`).FindStringSubmatch(sys)
			switch {
			case personRe.MatchString(last):
				answer["answer"], answer["handoff"], answer["reason"] = "Sure, I'll connect you with our team.", true, "customer_asked"
			case src == nil:
				answer["answer"], answer["handoff"], answer["reason"] = "I'm not sure, so I'll pass you to a team member.", true, "no_answer"
			default:
				first := strings.SplitN(strings.TrimSpace(src[2]), "\n", 2)
				line := first[len(first)-1]
				answer["answer"], answer["sources"] = "From our info: "+strings.TrimPrefix(line, "A: "), []int{1}
			}
			text, _ := json.Marshal(answer)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": string(text)}}}}},
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}
