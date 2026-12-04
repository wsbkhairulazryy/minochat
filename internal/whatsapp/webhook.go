package whatsapp

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
)

// VerifySignature checks Meta's X-Hub-Signature-256 header: an HMAC-SHA256
// of the raw request body, keyed with the app secret.
func VerifySignature(appSecret string, body []byte, header string) bool {
	sig, ok := strings.CutPrefix(header, "sha256=")
	if !ok || appSecret == "" {
		return false
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// Sign makes an X-Hub-Signature-256 header value (used by the simulator).
func Sign(appSecret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(appSecret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// Payload is a webhook delivery. Only the parts MinoChat uses are listed.
type Payload struct {
	Object string  `json:"object"`
	Entry  []Entry `json:"entry"`
}

// Entry is one business account's changes.
type Entry struct {
	ID      string   `json:"id"`
	Changes []Change `json:"changes"`
}

// Change is one batch of messages or statuses.
type Change struct {
	Field string `json:"field"`
	Value Value  `json:"value"`
}

// Value holds the messages, statuses and senders.
type Value struct {
	MessagingProduct string `json:"messaging_product"`
	Metadata         struct {
		DisplayPhoneNumber string `json:"display_phone_number"`
		PhoneNumberID      string `json:"phone_number_id"`
	} `json:"metadata"`
	Contacts []struct {
		Profile struct {
			Name string `json:"name"`
		} `json:"profile"`
		WaID string `json:"wa_id"`
	} `json:"contacts"`
	Messages []Message `json:"messages"`
	Statuses []Status  `json:"statuses"`
}

// Media is an attachment in an incoming message.
type Media struct {
	ID       string `json:"id"`
	MimeType string `json:"mime_type"`
	Caption  string `json:"caption"`
	Filename string `json:"filename"`
}

// Message is one incoming message.
type Message struct {
	From      string `json:"from"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Text      *struct {
		Body string `json:"body"`
	} `json:"text"`
	Image    *Media `json:"image"`
	Document *Media `json:"document"`
	Audio    *Media `json:"audio"`
	Video    *Media `json:"video"`
	Sticker  *Media `json:"sticker"`
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Name      string  `json:"name"`
		Address   string  `json:"address"`
	} `json:"location"`
	Button *struct {
		Text string `json:"text"`
	} `json:"button"`
	Interactive *struct {
		Type        string `json:"type"`
		ButtonReply *struct {
			Title string `json:"title"`
		} `json:"button_reply"`
		ListReply *struct {
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"list_reply"`
	} `json:"interactive"`
	Reaction *struct {
		Emoji string `json:"emoji"`
	} `json:"reaction"`
	Contacts []struct {
		Name struct {
			FormattedName string `json:"formatted_name"`
		} `json:"name"`
		Phones []struct {
			Phone string `json:"phone"`
		} `json:"phones"`
	} `json:"contacts"`
}

// Status is a delivery update for a message we sent.
type Status struct {
	ID          string `json:"id"`
	Status      string `json:"status"` // sent, delivered, read, failed
	RecipientID string `json:"recipient_id"`
	Errors      []struct {
		Code      int    `json:"code"`
		Title     string `json:"title"`
		Message   string `json:"message"`
		ErrorData struct {
			Details string `json:"details"`
		} `json:"error_data"`
	} `json:"errors"`
}

// ErrorText summarises a failed status for agents.
func (s Status) ErrorText() string {
	if len(s.Errors) == 0 {
		return "WhatsApp couldn't deliver this message."
	}
	e := s.Errors[0]
	msg := e.Title
	if e.ErrorData.Details != "" {
		msg = e.ErrorData.Details
	} else if e.Message != "" && msg == "" {
		msg = e.Message
	}
	return fmt.Sprintf("%s (code %d)", msg, e.Code)
}

// Incoming is a message turned into what MinoChat stores.
type Incoming struct {
	Body      string
	MediaKind string // image, document, audio, video, sticker, or ""
	Media     *Media
}

// Read turns any message type into text plus an optional attachment.
// ok is false for messages that don't belong in the thread (reactions).
func (m Message) Read() (in Incoming, ok bool) {
	media := func(kind string, md *Media) Incoming {
		return Incoming{Body: md.Caption, MediaKind: kind, Media: md}
	}
	switch {
	case m.Text != nil:
		return Incoming{Body: m.Text.Body}, true
	case m.Image != nil:
		return media("image", m.Image), true
	case m.Document != nil:
		return media("document", m.Document), true
	case m.Audio != nil:
		return media("audio", m.Audio), true
	case m.Video != nil:
		return media("video", m.Video), true
	case m.Sticker != nil:
		return media("sticker", m.Sticker), true
	case m.Location != nil:
		l := m.Location
		label := strings.TrimSpace(strings.Join([]string{l.Name, l.Address}, ", "))
		label = strings.Trim(label, ", ")
		body := fmt.Sprintf("📍 Shared a location: https://maps.google.com/?q=%f,%f", l.Latitude, l.Longitude)
		if label != "" {
			body = "📍 " + label + "\nhttps://maps.google.com/?q=" + fmt.Sprintf("%f,%f", l.Latitude, l.Longitude)
		}
		return Incoming{Body: body}, true
	case m.Button != nil:
		return Incoming{Body: m.Button.Text}, true
	case m.Interactive != nil && m.Interactive.ButtonReply != nil:
		return Incoming{Body: m.Interactive.ButtonReply.Title}, true
	case m.Interactive != nil && m.Interactive.ListReply != nil:
		r := m.Interactive.ListReply
		return Incoming{Body: strings.TrimSpace(r.Title + "\n" + r.Description)}, true
	case len(m.Contacts) > 0:
		var parts []string
		for _, c := range m.Contacts {
			p := c.Name.FormattedName
			for _, ph := range c.Phones {
				p += " " + ph.Phone
			}
			parts = append(parts, strings.TrimSpace(p))
		}
		return Incoming{Body: "👤 Shared a contact: " + strings.Join(parts, "; ")}, true
	case m.Reaction != nil:
		return Incoming{}, false
	}
	return Incoming{Body: fmt.Sprintf("[A %s message, which MinoChat can't show yet]", m.Type)}, true
}
