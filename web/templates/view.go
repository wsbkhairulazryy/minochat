package templates

import (
	"context"
	"strconv"
	"strings"
	"unicode"
)

// Viewer is the logged-in person, as the templates need them.
type Viewer struct {
	Name         string
	Email        string
	RoleLabel    string
	CanUsers     bool
	CanAudit     bool
	CanSystem    bool
	CanSettings  bool
	CanKnowledge bool
	CanReplies   bool // manage saved replies
	CanReports   bool
	// Available: takes new conversations automatically.
	Available bool
	// Must2FA is set until the person sets up two-step login; the
	// navigation is hidden because nothing else is open to them yet.
	Must2FA bool
}

type viewerKey struct{}
type flashKey struct{}
type liveKey struct{}

// WithLiveURL picks the event stream the page listens to (default /live).
func WithLiveURL(ctx context.Context, url string) context.Context {
	return context.WithValue(ctx, liveKey{}, url)
}

func liveURL(ctx context.Context) string {
	if u, ok := ctx.Value(liveKey{}).(string); ok {
		return u
	}
	return "/live"
}

// WithViewer stores the logged-in person for the layout.
func WithViewer(ctx context.Context, v *Viewer) context.Context {
	return context.WithValue(ctx, viewerKey{}, v)
}

func viewerFrom(ctx context.Context) *Viewer {
	v, _ := ctx.Value(viewerKey{}).(*Viewer)
	return v
}

// WithFlash stores a one-time message shown at the top of the next page.
func WithFlash(ctx context.Context, msg string) context.Context {
	return context.WithValue(ctx, flashKey{}, msg)
}

func flashFrom(ctx context.Context) string {
	s, _ := ctx.Value(flashKey{}).(string)
	return s
}

// Nav identifies the current section for highlighting in the header.
type Nav string

// Sections of the app.
const (
	NavInbox         Nav = "inbox"
	NavContacts      Nav = "contacts"
	NavUsers         Nav = "users"
	NavAudit         Nav = "audit"
	NavStatus        Nav = "status"
	NavAccount       Nav = "account"
	NavSettings      Nav = "settings"
	NavKnowledge     Nav = "knowledge"
	NavReplies       Nav = "replies"
	NavTickets       Nav = "tickets"
	NavNotifications Nav = "notifications"
	NavReports       Nav = "reports"
)

// Form holds submitted values and their errors for re-displaying a form.
type Form struct {
	Values map[string]string
	Errors map[string]string
	Error  string // a problem with the whole form
}

// Value returns a submitted value.
func (f Form) Value(name string) string { return f.Values[name] }

// Err returns the error for a field.
func (f Form) Err(name string) string { return f.Errors[name] }

// Invalid is "true" when the field has an error, for aria-invalid.
func (f Form) Invalid(name string) string {
	if f.Errors[name] != "" {
		return "true"
	}
	return "false"
}

// SetError records an error for a field.
func (f *Form) SetError(name, msg string) {
	if f.Errors == nil {
		f.Errors = map[string]string{}
	}
	f.Errors[name] = msg
}

// HasErrors reports whether anything is wrong.
func (f Form) HasErrors() bool { return f.Error != "" || len(f.Errors) > 0 }

// initials returns up to two letters for an avatar: "Amina Rahman" -> "AR".
func initials(name string) string {
	var out []rune
	for _, word := range strings.Fields(name) {
		for _, r := range word {
			out = append(out, unicode.ToUpper(r))
			break
		}
		if len(out) == 2 {
			break
		}
	}
	if len(out) == 0 {
		return "?"
	}
	return string(out)
}

func inputType(t string) string {
	if t == "" {
		return "text"
	}
	return t
}

func itoa(n int) string { return strconv.Itoa(n) }

func i64toa(n int64) string { return strconv.FormatInt(n, 10) }
