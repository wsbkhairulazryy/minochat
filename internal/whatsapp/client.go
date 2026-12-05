// Package whatsapp talks to the WhatsApp Business Cloud API (Meta Graph API):
// sending messages, reading templates and media, and understanding webhooks.
package whatsapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client calls the Graph API for one WhatsApp phone number.
type Client struct {
	Base          string // https://graph.facebook.com
	Version       string // v23.0
	PhoneNumberID string
	WABAID        string
	Token         string
	HTTP          *http.Client
}

func (c Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

func (c Client) url(parts ...string) string {
	return strings.TrimRight(c.Base, "/") + "/" + c.Version + "/" + strings.Join(parts, "/")
}

// APIError is an error reported by the Graph API.
type APIError struct {
	Status  int
	Code    int    `json:"code"`
	Message string `json:"message"`
	Details string
}

func (e *APIError) Error() string {
	msg := e.Message
	if e.Details != "" && !strings.Contains(msg, e.Details) {
		msg += ": " + e.Details
	}
	return fmt.Sprintf("WhatsApp error %d: %s", e.Code, msg)
}

// Temporary reports whether trying again later might work.
func (e *APIError) Temporary() bool {
	// 4 and 80007 are rate limits; 130429 is throughput; 131000 and 2 are
	// Meta's "something went wrong"; 5xx are server errors.
	switch e.Code {
	case 2, 4, 80007, 130429, 131000, 131016:
		return true
	}
	return e.Status >= 500
}

// IsTemporary reports whether err is worth retrying.
func IsTemporary(err error) bool {
	var api *APIError
	if errors.As(err, &api) {
		return api.Temporary()
	}
	return err != nil // network errors
}

func (c Client) do(ctx context.Context, method, u string, body any, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, r)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 {
		var e struct {
			Error struct {
				Message   string `json:"message"`
				Code      int    `json:"code"`
				ErrorData struct {
					Details string `json:"details"`
				} `json:"error_data"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error.Message
		if msg == "" {
			msg = http.StatusText(res.StatusCode)
		}
		return &APIError{Status: res.StatusCode, Code: e.Error.Code, Message: msg, Details: e.Error.ErrorData.Details}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// PhoneNumber describes the business phone number.
type PhoneNumber struct {
	ID                 string `json:"id"`
	DisplayPhoneNumber string `json:"display_phone_number"`
	VerifiedName       string `json:"verified_name"`
	QualityRating      string `json:"quality_rating"`
}

// GetPhoneNumber checks the connection and returns the number's details.
func (c Client) GetPhoneNumber(ctx context.Context) (PhoneNumber, error) {
	var p PhoneNumber
	err := c.do(ctx, http.MethodGet, c.url(c.PhoneNumberID)+"?fields=display_phone_number,verified_name,quality_rating", nil, &p)
	return p, err
}

type sendResponse struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
}

func (c Client) send(ctx context.Context, payload map[string]any) (string, error) {
	payload["messaging_product"] = "whatsapp"
	payload["recipient_type"] = "individual"
	var res sendResponse
	if err := c.do(ctx, http.MethodPost, c.url(c.PhoneNumberID, "messages"), payload, &res); err != nil {
		return "", err
	}
	if len(res.Messages) == 0 || res.Messages[0].ID == "" {
		return "", errors.New("WhatsApp accepted the message but returned no id")
	}
	return res.Messages[0].ID, nil
}

// SendText sends a free-form text message. It returns the WhatsApp message id.
func (c Client) SendText(ctx context.Context, to, body string) (string, error) {
	return c.send(ctx, map[string]any{
		"to":   to,
		"type": "text",
		"text": map[string]any{"body": body, "preview_url": true},
	})
}

// SendChoices sends a message with reply buttons (up to 3 short choices)
// or a list (up to 10). The customer's pick comes back as its title.
func (c Client) SendChoices(ctx context.Context, to, body string, choices []string) (string, error) {
	if r := []rune(body); len(r) > 1024 {
		body = string(r[:1021]) + "..."
	}
	buttons := len(choices) <= 3
	for _, ch := range choices {
		buttons = buttons && len([]rune(ch)) <= 20
	}
	var interactive map[string]any
	if buttons {
		var bs []map[string]any
		for i, ch := range choices {
			bs = append(bs, map[string]any{"type": "reply", "reply": map[string]any{"id": fmt.Sprintf("opt-%d", i+1), "title": ch}})
		}
		interactive = map[string]any{"type": "button", "body": map[string]any{"text": body}, "action": map[string]any{"buttons": bs}}
	} else {
		var rows []map[string]any
		for i, ch := range choices {
			rows = append(rows, map[string]any{"id": fmt.Sprintf("opt-%d", i+1), "title": ch})
		}
		interactive = map[string]any{"type": "list", "body": map[string]any{"text": body},
			"action": map[string]any{"button": "Choose · Pilih", "sections": []map[string]any{{"title": "Options", "rows": rows}}}}
	}
	return c.send(ctx, map[string]any{"to": to, "type": "interactive", "interactive": interactive})
}

// TemplateSend is a template message with values for its {{1}}, {{2}}...
type TemplateSend struct {
	Name     string   `json:"name"`
	Language string   `json:"language"`
	Params   []string `json:"params"`
}

// SendTemplate sends an approved template message.
func (c Client) SendTemplate(ctx context.Context, to string, t TemplateSend) (string, error) {
	tpl := map[string]any{
		"name":     t.Name,
		"language": map[string]any{"code": t.Language},
	}
	if len(t.Params) > 0 {
		params := make([]map[string]any, len(t.Params))
		for i, p := range t.Params {
			params[i] = map[string]any{"type": "text", "text": p}
		}
		tpl["components"] = []map[string]any{{"type": "body", "parameters": params}}
	}
	return c.send(ctx, map[string]any{"to": to, "type": "template", "template": tpl})
}

// Template is an approved message template.
type Template struct {
	Name     string
	Language string
	Category string
	Body     string // with {{1}} placeholders
	Params   int    // how many placeholders
}

// ListTemplates returns the approved templates of the business account.
func (c Client) ListTemplates(ctx context.Context) ([]Template, error) {
	var res struct {
		Data []struct {
			Name       string `json:"name"`
			Language   string `json:"language"`
			Status     string `json:"status"`
			Category   string `json:"category"`
			Components []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"components"`
		} `json:"data"`
	}
	u := c.url(c.WABAID, "message_templates") + "?" + url.Values{
		"fields": {"name,language,status,category,components"}, "limit": {"100"},
	}.Encode()
	if err := c.do(ctx, http.MethodGet, u, nil, &res); err != nil {
		return nil, err
	}
	var out []Template
	for _, d := range res.Data {
		if d.Status != "APPROVED" {
			continue
		}
		t := Template{Name: d.Name, Language: d.Language, Category: d.Category}
		for _, comp := range d.Components {
			if comp.Type == "BODY" {
				t.Body = comp.Text
			}
		}
		t.Params = countParams(t.Body)
		out = append(out, t)
	}
	return out, nil
}

func countParams(body string) int {
	n := 0
	for i := 1; i <= 20; i++ {
		if strings.Contains(body, fmt.Sprintf("{{%d}}", i)) {
			n = i
		}
	}
	return n
}

// FillTemplate puts the values into a template body, for showing in the thread.
func FillTemplate(body string, params []string) string {
	for i, p := range params {
		body = strings.ReplaceAll(body, fmt.Sprintf("{{%d}}", i+1), p)
	}
	return body
}

// MaxMediaSize is the largest attachment downloaded (WhatsApp allows 100 MB documents).
const MaxMediaSize = 100 << 20

// DownloadMedia fetches an attachment by its WhatsApp media id.
func (c Client) DownloadMedia(ctx context.Context, mediaID string) ([]byte, string, error) {
	var info struct {
		URL      string `json:"url"`
		MimeType string `json:"mime_type"`
		FileSize int64  `json:"file_size"`
	}
	if err := c.do(ctx, http.MethodGet, c.url(mediaID), nil, &info); err != nil {
		return nil, "", err
	}
	if info.FileSize > MaxMediaSize {
		return nil, "", fmt.Errorf("attachment is too large (%d bytes)", info.FileSize)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	res, err := c.http().Do(req)
	if err != nil {
		return nil, "", err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, "", &APIError{Status: res.StatusCode, Message: "download failed: " + res.Status}
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, MaxMediaSize+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > MaxMediaSize {
		return nil, "", errors.New("attachment is too large")
	}
	return data, info.MimeType, nil
}
