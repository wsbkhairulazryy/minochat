package automation

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/conversation"
)

// WebhookTimeout is how long another system has to answer.
const WebhookTimeout = 10 * time.Second

// errPrivateAddress means the webhook pointed inside our own network.
var errPrivateAddress = errors.New("the address is on a private network")

// webhookClient refuses private, loopback and link-local addresses (unless
// allowed, for development and tests) and never follows redirects.
func webhookClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	if !allowPrivate {
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip := net.ParseIP(host)
			if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() ||
				ip.IsUnspecified() || ip.IsMulticast() || ip.Equal(net.IPv4bcast) {
				return errPrivateAddress
			}
			// 100.64.0.0/10 (carrier-grade NAT) and 0.0.0.0/8.
			if v4 := ip.To4(); v4 != nil && (v4[0] == 0 || (v4[0] == 100 && v4[1]&0xc0 == 64)) {
				return errPrivateAddress
			}
			return nil
		}
	}
	return &http.Client{
		Timeout: WebhookTimeout,
		Transport: &http.Transport{
			// No proxy: the address check must see the real destination.
			DialContext:         dialer.DialContext,
			TLSHandshakeTimeout: 5 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// WebhookSignature is the value of the X-MinoChat-Signature header:
// "t=<unix seconds>,v1=<hex HMAC-SHA256 of "<t>.<body>">".
func WebhookSignature(secret string, t int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(t, 10) + "."))
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", t, hex.EncodeToString(mac.Sum(nil)))
}

type payloadContact struct {
	Name   string   `json:"name"`
	Email  string   `json:"email,omitempty"`
	Phone  string   `json:"phone,omitempty"`
	Labels []string `json:"labels"`
}

type payloadConversation struct {
	ID       string   `json:"id"`
	URL      string   `json:"url"`
	Channel  string   `json:"channel"`
	Status   string   `json:"status"`
	Team     string   `json:"team,omitempty"`
	Assignee string   `json:"assignee,omitempty"`
	Labels   []string `json:"labels"`
	Message  string   `json:"last_customer_message,omitempty"`
}

type payloadTicket struct {
	Number   int64  `json:"number"`
	URL      string `json:"url"`
	Subject  string `json:"subject"`
	Priority string `json:"priority"`
	Status   string `json:"status"`
}

// WebhookPayload is the JSON another system receives.
type WebhookPayload struct {
	Event        string               `json:"event"`
	Rule         string               `json:"rule"`
	SentAt       time.Time            `json:"sent_at"`
	Contact      *payloadContact      `json:"contact,omitempty"`
	Conversation *payloadConversation `json:"conversation,omitempty"`
	Ticket       *payloadTicket       `json:"ticket,omitempty"`
}

func (s *Service) payload(r Rule, f facts) WebhookPayload {
	p := WebhookPayload{Event: r.Trigger, Rule: r.Name, SentAt: s.now().UTC()}
	if f.contact != nil {
		c := &payloadContact{Name: f.contact.Name, Labels: nonNilStrings(f.contact.Labels)}
		if f.contact.Email != nil {
			c.Email = *f.contact.Email
		}
		if f.contact.Phone != nil {
			c.Phone = *f.contact.Phone
		}
		p.Contact = c
	}
	if f.conv != nil {
		p.Conversation = &payloadConversation{
			ID: f.conv.ID.String(), URL: s.baseURL + "/inbox/" + f.conv.ID.String(),
			Channel: string(f.conv.Channel), Status: string(f.conv.Status),
			Team: f.conv.TeamName, Assignee: f.conv.AssigneeName, Labels: nonNilStrings(f.conv.Labels),
			Message: f.message,
		}
		if p.Contact != nil && p.Contact.Name == "" {
			p.Contact.Name = conversation.DisplayName("", f.conv.ContactID)
		}
	}
	if f.ticket != nil {
		p.Ticket = &payloadTicket{Number: f.ticket.Number, URL: fmt.Sprintf("%s/tickets/%d", s.baseURL, f.ticket.Number),
			Subject: f.ticket.Subject, Priority: string(f.ticket.Priority), Status: string(f.ticket.Status)}
	}
	return p
}

func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// callWebhook POSTs the payload, signed with the company's secret.
func (s *Service) callWebhook(ctx context.Context, r Rule, f facts, url string) error {
	body, err := json.Marshal(s.payload(r, f))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, WebhookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return errors.New("the address isn't valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "MinoChat-Webhook/1")
	req.Header.Set("X-MinoChat-Event", r.Trigger)
	req.Header.Set("X-MinoChat-Signature", WebhookSignature(f.org.WebhookSecret, s.now().Unix(), body))
	res, err := s.http.Do(req)
	if err != nil {
		if errors.Is(err, errPrivateAddress) {
			return errPrivateAddress
		}
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return errors.New("the other system didn't answer within 10 seconds")
		}
		return errors.New("couldn't reach the other system")
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return fmt.Errorf("the other system answered %d", res.StatusCode)
	}
	return nil
}
