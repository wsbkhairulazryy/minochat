package org

import (
	"testing"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/store"
)

func TestBusinessMinutes(t *testing.T) {
	// Mon–Fri 10:00–17:00, Kuala Lumpur.
	o := store.Organization{Timezone: "Asia/Kuala_Lumpur", BusinessDays: []int16{1, 2, 3, 4, 5}, BusinessOpenMinute: 600, BusinessCloseMinute: 1020}
	kl := Location(o.Timezone)
	at := func(day, h, m int) time.Time { return time.Date(2026, 12, day, h, m, 0, 0, kl) } // 7 Dec 2026 is a Monday

	cases := []struct {
		name  string
		start time.Time
		mins  int
		want  time.Time
	}{
		{"within the day", at(7, 11, 0), 60, at(7, 12, 0)},
		{"before opening", at(7, 8, 0), 30, at(7, 10, 30)},
		{"spills to the next day", at(7, 16, 0), 120, at(8, 11, 0)},
		{"Friday evening to Monday", at(11, 18, 0), 60, at(14, 11, 0)},
		{"weekend start", at(12, 12, 0), 420, at(14, 17, 0)},
		{"three business days", at(7, 10, 0), 3 * 420, at(9, 17, 0)},
	}
	for _, c := range cases {
		if got := AddBusinessMinutes(o, c.start, c.mins); !got.Equal(c.want) {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
		if got := BusinessMinutesBetween(o, c.start, c.want); got != c.mins {
			t.Errorf("%s: between = %d, want %d", c.name, got, c.mins)
		}
	}
	// No business hours: calendar time.
	none := store.Organization{Timezone: "Asia/Kuala_Lumpur"}
	if got := AddBusinessMinutes(none, at(7, 11, 0), 90); !got.Equal(at(7, 12, 30)) {
		t.Errorf("no hours: %s", got)
	}
}
