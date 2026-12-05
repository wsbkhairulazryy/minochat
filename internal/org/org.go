// Package org holds company-wide settings: name, time zone and business hours.
package org

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wsbkhairulazryy/minochat/internal/audit"
	"github.com/wsbkhairulazryy/minochat/internal/auth"
	"github.com/wsbkhairulazryy/minochat/internal/store"
)

// TimeZones offered in settings. Malaysia first; any IANA zone is accepted.
var TimeZones = []string{
	"Asia/Kuala_Lumpur", "Asia/Singapore", "Asia/Jakarta", "Asia/Bangkok",
	"Asia/Manila", "Asia/Hong_Kong", "Asia/Tokyo", "Asia/Kolkata", "Asia/Dubai",
	"Europe/London", "UTC",
}

// Weekdays in ISO order (1 = Monday).
var Weekdays = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}

// Settings is the editable part of an organization.
type Settings struct {
	Name     string
	TimeZone string
	Days     []int16 // ISO weekdays
	Open     string  // "10:00"
	Close    string  // "17:00"
}

// FromStore converts stored values for display.
func FromStore(o store.Organization) Settings {
	return Settings{
		Name: o.Name, TimeZone: o.Timezone, Days: o.BusinessDays,
		Open: formatMinute(int(o.BusinessOpenMinute)), Close: formatMinute(int(o.BusinessCloseMinute)),
	}
}

func formatMinute(m int) string {
	if m == 1440 {
		return "24:00"
	}
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

func parseMinute(s string) (int, bool) {
	if s == "24:00" {
		return 1440, true
	}
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, false
	}
	return t.Hour()*60 + t.Minute(), true
}

var zoneCache sync.Map

// Location loads a time zone, falling back to Malaysia time if it is unknown.
func Location(name string) *time.Location {
	if loc, ok := zoneCache.Load(name); ok {
		return loc.(*time.Location)
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.FixedZone("MYT", 8*60*60)
	}
	zoneCache.Store(name, loc)
	return loc
}

// Service updates settings.
type Service struct {
	pool *pgxpool.Pool
}

// NewService creates a Service.
func NewService(pool *pgxpool.Pool) *Service { return &Service{pool: pool} }

// Update validates and saves the settings, recording what changed.
func (s *Service) Update(ctx context.Context, actor store.User, current store.Organization, in Settings) (store.Organization, error) {
	in.Name = strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(in.Name); n == 0 || n > 100 {
		return current, &auth.FieldError{Field: "name", Message: "Enter a company name of up to 100 characters."}
	}
	if _, err := time.LoadLocation(in.TimeZone); err != nil || in.TimeZone == "" || in.TimeZone == "Local" {
		return current, &auth.FieldError{Field: "timezone", Message: "Choose a time zone."}
	}
	days := slices.Clone(in.Days)
	slices.Sort(days)
	days = slices.Compact(days)
	if len(days) == 0 || days[0] < 1 || days[len(days)-1] > 7 {
		return current, &auth.FieldError{Field: "days", Message: "Choose at least one working day."}
	}
	open, ok1 := parseMinute(in.Open)
	closeAt, ok2 := parseMinute(in.Close)
	if !ok1 || !ok2 {
		return current, &auth.FieldError{Field: "hours", Message: "Enter opening and closing times like 10:00."}
	}
	if open >= closeAt {
		return current, &auth.FieldError{Field: "hours", Message: "Closing time must be after opening time."}
	}

	var updated store.Organization
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		updated, err = q.UpdateOrganizationSettings(ctx, store.UpdateOrganizationSettingsParams{
			ID: current.ID, Name: in.Name, Timezone: in.TimeZone, BusinessDays: days,
			BusinessOpenMinute: int32(open), BusinessCloseMinute: int32(closeAt),
		})
		if err != nil {
			return err
		}
		before, after := FromStore(current), FromStore(updated)
		changes := map[string]any{}
		if before.Name != after.Name {
			changes["name"] = map[string]string{"from": before.Name, "to": after.Name}
		}
		if before.TimeZone != after.TimeZone {
			changes["timezone"] = map[string]string{"from": before.TimeZone, "to": after.TimeZone}
		}
		if bh, ah := DescribeHours(before), DescribeHours(after); bh != ah {
			changes["hours"] = map[string]string{"from": bh, "to": ah}
		}
		if len(changes) == 0 {
			return nil
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: current.ID, ActorID: &actor.ID, Action: audit.SettingsUpdated, Meta: changes,
		})
	})
	return updated, err
}

// DescribeHours says "Mon–Fri, 10:00–17:00".
func DescribeHours(s Settings) string {
	return describeDays(s.Days) + ", " + s.Open + "–" + s.Close
}

func describeDays(days []int16) string {
	short := func(d int16) string { return Weekdays[d-1][:3] }
	var parts []string
	for i := 0; i < len(days); {
		j := i
		for j+1 < len(days) && days[j+1] == days[j]+1 {
			j++
		}
		switch {
		case j-i >= 2:
			parts = append(parts, short(days[i])+"–"+short(days[j]))
		case j > i:
			parts = append(parts, short(days[i]), short(days[j]))
		default:
			parts = append(parts, short(days[i]))
		}
		i = j + 1
	}
	return strings.Join(parts, ", ")
}

// IsOpen reports whether t falls within the organization's business hours.
func IsOpen(o store.Organization, t time.Time) bool {
	local := t.In(Location(o.Timezone))
	day := int16(local.Weekday())
	if day == 0 {
		day = 7 // ISO: Sunday is 7
	}
	if !slices.Contains(o.BusinessDays, day) {
		return false
	}
	m := int32(local.Hour()*60 + local.Minute())
	return m >= o.BusinessOpenMinute && m < o.BusinessCloseMinute
}

// zoneLabels are friendlier names for common time zones.
var zoneLabels = map[string]string{
	"Asia/Kuala_Lumpur": "Malaysia time",
	"Asia/Singapore":    "Singapore time",
	"Asia/Jakarta":      "Jakarta time",
	"Asia/Bangkok":      "Bangkok time",
	"Asia/Manila":       "Philippine time",
	"Asia/Hong_Kong":    "Hong Kong time",
	"Asia/Tokyo":        "Japan time",
	"Asia/Kolkata":      "India time",
	"Asia/Dubai":        "UAE time",
	"Europe/London":     "UK time",
}

// ZoneLabel names a time zone for customers: "Malaysia time".
func ZoneLabel(tz string) string {
	if l, ok := zoneLabels[tz]; ok {
		return l
	}
	return tz
}

// AwayMessage is the automatic reply sent outside business hours.
func AwayMessage(o store.Organization) string {
	return fmt.Sprintf("Thanks for your message! We're away right now. Our team is available %s (%s) and will reply as soon as we're back.",
		DescribeHours(FromStore(o)), ZoneLabel(o.Timezone))
}

// ParseOrigins turns "https://www.example.com, https://shop.example.com/"
// (commas, spaces or new lines between) into website origins.
func ParseOrigins(text string) ([]string, error) {
	fields := strings.FieldsFunc(text, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '\t' })
	var out []string
	for _, f := range fields {
		u, err := url.Parse(f)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
			(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
			return nil, fmt.Errorf("%q isn't a website address like https://www.example.com", f)
		}
		o := strings.ToLower(u.Scheme + "://" + u.Host)
		if !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	if len(out) > 20 {
		return nil, fmt.Errorf("list at most 20 websites")
	}
	return out, nil
}

// UpdateWidget saves the website chat settings.
func (s *Service) UpdateWidget(ctx context.Context, actor store.User, current store.Organization, welcome, originsText string) (store.Organization, error) {
	welcome = strings.TrimSpace(welcome)
	if n := utf8.RuneCountInString(welcome); n == 0 || n > 300 {
		return current, &auth.FieldError{Field: "welcome", Message: "Write a welcome message of up to 300 characters."}
	}
	origins, err := ParseOrigins(originsText)
	if err != nil {
		return current, &auth.FieldError{Field: "origins", Message: strings.ToUpper(err.Error()[:1]) + err.Error()[1:] + "."}
	}
	if origins == nil {
		origins = []string{}
	}

	var updated store.Organization
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if updated, err = q.UpdateWidgetSettings(ctx, store.UpdateWidgetSettingsParams{
			ID: current.ID, WidgetWelcome: welcome, WidgetAllowedOrigins: origins,
		}); err != nil {
			return err
		}
		changes := map[string]any{}
		if current.WidgetWelcome != welcome {
			changes["welcome"] = map[string]string{"from": current.WidgetWelcome, "to": welcome}
		}
		if before, after := strings.Join(current.WidgetAllowedOrigins, ", "), strings.Join(origins, ", "); before != after {
			changes["websites"] = map[string]string{"from": orNone(before), "to": orNone(after)}
		}
		if len(changes) == 0 {
			return nil
		}
		return audit.Record(ctx, q, audit.Entry{OrgID: current.ID, ActorID: &actor.ID, Action: audit.SettingsUpdated, Meta: changes})
	})
	return updated, err
}

func orNone(s string) string {
	if s == "" {
		return "any website"
	}
	return s
}

// AISettings is how the AI assistant behaves.
type AISettings struct {
	Webchat      bool
	WhatsApp     bool
	Name         string
	Instructions string
}

// UpdateAI saves the assistant's settings.
func (s *Service) UpdateAI(ctx context.Context, actor store.User, current store.Organization, in AISettings) (store.Organization, error) {
	in.Name = strings.TrimSpace(in.Name)
	in.Instructions = strings.TrimSpace(in.Instructions)
	if n := utf8.RuneCountInString(in.Name); n == 0 || n > 40 {
		return current, &auth.FieldError{Field: "ai_name", Message: "Give the assistant a name of up to 40 characters."}
	}
	if utf8.RuneCountInString(in.Instructions) > 1500 {
		return current, &auth.FieldError{Field: "ai_instructions", Message: "Keep the guidance under 1,500 characters."}
	}
	var updated store.Organization
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := store.New(tx)
		var err error
		if updated, err = q.UpdateAISettings(ctx, store.UpdateAISettingsParams{
			ID: current.ID, AiWebchat: in.Webchat, AiWhatsapp: in.WhatsApp, AiName: in.Name, AiInstructions: in.Instructions,
		}); err != nil {
			return err
		}
		onOff := func(b bool) string {
			if b {
				return "on"
			}
			return "off"
		}
		return audit.Record(ctx, q, audit.Entry{
			OrgID: current.ID, ActorID: &actor.ID, Action: audit.AISettingsUpdated,
			Meta: map[string]any{"name": fmt.Sprintf("Website chat %s, WhatsApp %s", onOff(in.Webchat), onOff(in.WhatsApp))},
		})
	})
	return updated, err
}

// ---- business-hours arithmetic (SLA targets) -------------------------------------

// businessWindow returns the business hours on t's local day, if it's a
// business day.
func businessWindow(o store.Organization, day time.Time) (open, close time.Time, ok bool) {
	wd := int16(day.Weekday())
	if wd == 0 {
		wd = 7
	}
	if !slices.Contains(o.BusinessDays, wd) || o.BusinessCloseMinute <= o.BusinessOpenMinute {
		return time.Time{}, time.Time{}, false
	}
	y, m, d := day.Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, day.Location())
	return midnight.Add(time.Duration(o.BusinessOpenMinute) * time.Minute),
		midnight.Add(time.Duration(o.BusinessCloseMinute) * time.Minute), true
}

// AddBusinessMinutes returns when n minutes of business hours have passed
// after start. With no business hours at all it counts calendar time.
func AddBusinessMinutes(o store.Organization, start time.Time, n int) time.Time {
	if n <= 0 {
		return start
	}
	if len(o.BusinessDays) == 0 || o.BusinessCloseMinute <= o.BusinessOpenMinute {
		return start.Add(time.Duration(n) * time.Minute)
	}
	loc := Location(o.Timezone)
	t := start.In(loc)
	remaining := time.Duration(n) * time.Minute
	for i := 0; i < 3660; i++ { // ten years of days at most
		if open, close, ok := businessWindow(o, t); ok {
			if t.Before(open) {
				t = open
			}
			if t.Before(close) {
				if avail := close.Sub(t); remaining <= avail {
					return t.Add(remaining)
				} else {
					remaining -= avail
				}
			}
		}
		y, m, d := t.Date()
		t = time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	}
	return start.Add(time.Duration(n) * time.Minute)
}

// BusinessMinutesBetween counts the business-hours minutes from a to b.
func BusinessMinutesBetween(o store.Organization, a, b time.Time) int {
	if !b.After(a) {
		return 0
	}
	if len(o.BusinessDays) == 0 || o.BusinessCloseMinute <= o.BusinessOpenMinute {
		return int(b.Sub(a) / time.Minute)
	}
	loc := Location(o.Timezone)
	t, end := a.In(loc), b.In(loc)
	var total time.Duration
	for i := 0; i < 3660 && t.Before(end); i++ {
		if open, close, ok := businessWindow(o, t); ok {
			from, to := t, end
			if from.Before(open) {
				from = open
			}
			if to.After(close) {
				to = close
			}
			if to.After(from) {
				total += to.Sub(from)
			}
		}
		y, m, d := t.Date()
		t = time.Date(y, m, d+1, 0, 0, 0, 0, loc)
	}
	return int(total / time.Minute)
}
