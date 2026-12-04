// Package org holds company-wide settings: name, time zone and business hours.
package org

import (
	"context"
	"fmt"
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
