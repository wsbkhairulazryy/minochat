// Package gemini calls Google's Gemini API (generativelanguage.googleapis.com)
// for text answers and embeddings. It only uses features available on the
// free tier, and retries the rate-limit and "busy" errors the free tier gives.
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

// Defaults: models available on the free tier.
const (
	DefaultBase       = "https://generativelanguage.googleapis.com"
	DefaultChatModel  = "gemini-3.5-flash-lite"
	DefaultEmbedModel = "gemini-embedding-001"
	// Dimensions of stored embeddings (the database column is vector(768)).
	Dimensions = 768
)

// Task types for embeddings.
const (
	TaskDocument = "RETRIEVAL_DOCUMENT"
	TaskQuery    = "RETRIEVAL_QUERY"
)

// Client talks to Gemini with one API key.
type Client struct {
	Base        string
	Key         string
	ChatModel   string
	EmbedModel  string
	HTTP        *http.Client
	MaxAttempts int           // default 4
	Backoff     time.Duration // first retry delay, default 1 s (doubles)
}

// APIError is an error reported by Gemini.
type APIError struct {
	Status  int
	Message string
	Reason  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("Gemini error %d: %s", e.Status, e.Message)
}

// Temporary reports whether trying again later might work.
func (e *APIError) Temporary() bool {
	return e.Status == 429 || e.Status == 500 || e.Status == 502 || e.Status == 503 || e.Status == 504
}

func (c Client) base() string {
	if c.Base == "" {
		return DefaultBase
	}
	return strings.TrimRight(c.Base, "/")
}

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 60 * time.Second}
}

// post sends a request, retrying temporary errors with growing delays
// (or the delay Gemini asks for, up to 20 seconds).
func (c Client) post(ctx context.Context, path string, body, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	attempts := c.MaxAttempts
	if attempts <= 0 {
		attempts = 4
	}
	delay := c.Backoff
	if delay <= 0 {
		delay = time.Second
	}
	var lastErr error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			delay *= 2
		}
		var retryAfter time.Duration
		lastErr, retryAfter = c.try(ctx, path, payload, out)
		var api *APIError
		if lastErr == nil || (errors.As(lastErr, &api) && !api.Temporary()) {
			return lastErr
		}
		if retryAfter > 0 {
			delay = min(retryAfter, 20*time.Second)
		}
	}
	return lastErr
}

func (c Client) try(ctx context.Context, path string, payload []byte, out any) (error, time.Duration) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base()+path, bytes.NewReader(payload))
	if err != nil {
		return err, 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.Key)
	res, err := c.http().Do(req)
	if err != nil {
		return err, 0
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err, 0
	}
	if res.StatusCode >= 300 {
		var e struct {
			Error struct {
				Message string `json:"message"`
				Status  string `json:"status"`
				Details []struct {
					Type       string `json:"@type"`
					RetryDelay string `json:"retryDelay"`
				} `json:"details"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		var wait time.Duration
		for _, d := range e.Error.Details {
			if d.RetryDelay != "" {
				wait, _ = time.ParseDuration(d.RetryDelay)
			}
		}
		msg := e.Error.Message
		if msg == "" {
			msg = http.StatusText(res.StatusCode)
		}
		return &APIError{Status: res.StatusCode, Message: msg, Reason: e.Error.Status}, wait
	}
	return json.Unmarshal(data, out), 0
}

// Embed turns texts into normalised 768-dimension vectors.
func (c Client) Embed(ctx context.Context, texts []string, task string) ([][]float32, error) {
	model := c.EmbedModel
	if model == "" {
		model = DefaultEmbedModel
	}
	var out [][]float32
	for start := 0; start < len(texts); start += 100 {
		end := min(start+100, len(texts))
		var reqs []map[string]any
		for _, t := range texts[start:end] {
			reqs = append(reqs, map[string]any{
				"model":                "models/" + model,
				"content":              map[string]any{"parts": []map[string]any{{"text": t}}},
				"taskType":             task,
				"outputDimensionality": Dimensions,
			})
		}
		var res struct {
			Embeddings []struct {
				Values []float32 `json:"values"`
			} `json:"embeddings"`
		}
		if err := c.post(ctx, "/v1beta/models/"+model+":batchEmbedContents", map[string]any{"requests": reqs}, &res); err != nil {
			return nil, err
		}
		if len(res.Embeddings) != end-start {
			return nil, fmt.Errorf("gemini returned %d embeddings for %d texts", len(res.Embeddings), end-start)
		}
		for _, e := range res.Embeddings {
			out = append(out, normalize(e.Values))
		}
	}
	return out, nil
}

// normalize scales a vector to length 1, as Google recommends for
// embeddings shortened below their full size.
func normalize(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	n := math.Sqrt(sum)
	if n == 0 {
		return v
	}
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(float64(x) / n)
	}
	return out
}

// VectorText formats a vector for pgvector: "[0.1,0.2,...]".
func VectorText(v []float32) string {
	var b strings.Builder
	b.Grow(len(v) * 10)
	b.WriteByte('[')
	for i, x := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%.6f", x)
	}
	b.WriteByte(']')
	return b.String()
}

// Turn is one message in the conversation sent to the model.
type Turn struct {
	Role string // "user" or "model"
	Text string
}

// Request is a text-generation request.
type Request struct {
	System      string
	Turns       []Turn
	Schema      map[string]any // JSON schema for structured output; nil for plain text
	MaxTokens   int
	Temperature float64
}

// Generate returns the model's text (JSON when a schema is given).
func (c Client) Generate(ctx context.Context, r Request) (string, error) {
	model := c.ChatModel
	if model == "" {
		model = DefaultChatModel
	}
	var contents []map[string]any
	for _, t := range r.Turns {
		contents = append(contents, map[string]any{"role": t.Role, "parts": []map[string]any{{"text": t.Text}}})
	}
	cfg := map[string]any{"temperature": r.Temperature}
	if r.MaxTokens > 0 {
		cfg["maxOutputTokens"] = r.MaxTokens
	}
	if r.Schema != nil {
		cfg["responseMimeType"] = "application/json"
		cfg["responseSchema"] = r.Schema
	}
	body := map[string]any{"contents": contents, "generationConfig": cfg}
	if r.System != "" {
		body["systemInstruction"] = map[string]any{"parts": []map[string]any{{"text": r.System}}}
	}
	var res struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text    string `json:"text"`
					Thought bool   `json:"thought"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
		PromptFeedback struct {
			BlockReason string `json:"blockReason"`
		} `json:"promptFeedback"`
	}
	if err := c.post(ctx, "/v1beta/models/"+model+":generateContent", body, &res); err != nil {
		return "", err
	}
	if res.PromptFeedback.BlockReason != "" {
		return "", fmt.Errorf("gemini blocked the request: %s", res.PromptFeedback.BlockReason)
	}
	if len(res.Candidates) == 0 {
		return "", errors.New("gemini returned no answer")
	}
	var b strings.Builder
	for _, p := range res.Candidates[0].Content.Parts {
		if !p.Thought {
			b.WriteString(p.Text)
		}
	}
	if b.Len() == 0 {
		return "", fmt.Errorf("gemini returned an empty answer (%s)", res.Candidates[0].FinishReason)
	}
	return b.String(), nil
}
