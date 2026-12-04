package org

import (
	"strings"
	"testing"
	"time"

	"github.com/wsbkhairulazryy/minochat/internal/store"
)

func TestDescribeHours(t *testing.T) {
	cases := []struct {
		days []int16
		want string
	}{
		{[]int16{1, 2, 3, 4, 5}, "Mon–Fri, 10:00–17:00"},
		{[]int16{1, 2, 3, 4, 5, 6}, "Mon–Sat, 10:00–17:00"},
		{[]int16{1, 3, 5}, "Mon, Wed, Fri, 10:00–17:00"},
		{[]int16{6, 7}, "Sat, Sun, 10:00–17:00"},
	}
	for _, c := range cases {
		if got := DescribeHours(Settings{Days: c.days, Open: "10:00", Close: "17:00"}); got != c.want {
			t.Errorf("DescribeHours(%v) = %q, want %q", c.days, got, c.want)
		}
	}
}

func TestParseMinute(t *testing.T) {
	for in, want := range map[string]int{"10:00": 600, "17:00": 1020, "00:00": 0, "24:00": 1440, "09:30": 570} {
		got, ok := parseMinute(in)
		if !ok || got != want {
			t.Errorf("parseMinute(%q) = %d, %v", in, got, ok)
		}
		if back := formatMinute(got); back != in {
			t.Errorf("formatMinute(%d) = %q, want %q", got, back, in)
		}
	}
	for _, bad := range []string{"", "25:00", "10am", "10:7"} {
		if _, ok := parseMinute(bad); ok {
			t.Errorf("parseMinute(%q) should fail", bad)
		}
	}
}

func TestLocationFallback(t *testing.T) {
	if Location("Asia/Kuala_Lumpur").String() != "Asia/Kuala_Lumpur" {
		t.Error("known zone not loaded")
	}
	if Location("Not/AZone").String() != "MYT" {
		t.Error("unknown zone should fall back to Malaysia time")
	}
}

func TestIsOpen(t *testing.T) {
	o := store.Organization{
		Timezone: "Asia/Kuala_Lumpur", BusinessDays: []int16{1, 2, 3, 4, 5},
		BusinessOpenMinute: 600, BusinessCloseMinute: 1020,
	}
	kl := Location("Asia/Kuala_Lumpur")
	cases := map[string]bool{
		"2026-12-07 10:00": true,  // Monday, opening
		"2026-12-07 16:59": true,  // Monday, just before closing
		"2026-12-07 17:00": false, // closed
		"2026-12-07 09:59": false,
		"2026-12-05 12:00": false, // Saturday
		"2026-12-06 12:00": false, // Sunday
		"2026-12-11 12:00": true,  // Friday
	}
	for when, want := range cases {
		tm, _ := time.ParseInLocation("2006-01-02 15:04", when, kl)
		if got := IsOpen(o, tm); got != want {
			t.Errorf("IsOpen(%s) = %v, want %v", when, got, want)
		}
	}
	// The same instant in UTC is judged in the company's zone.
	utc, _ := time.Parse("2006-01-02 15:04", "2026-12-07 02:30") // 10:30 in Malaysia
	if !IsOpen(o, utc) {
		t.Error("UTC time not converted to the company's zone")
	}
	if got := AwayMessage(o); !strings.Contains(got, "Mon–Fri, 10:00–17:00 (Malaysia time)") {
		t.Errorf("AwayMessage = %q", got)
	}
}

func TestParseOrigins(t *testing.T) {
	got, err := ParseOrigins("https://www.Mino.ai/, https://shop.mino.ai\nhttp://localhost:3000  https://www.mino.ai")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"https://www.mino.ai", "https://shop.mino.ai", "http://localhost:3000"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("got %v, want %v", got, want)
	}
	if got, _ := ParseOrigins("  "); len(got) != 0 {
		t.Errorf("empty input: %v", got)
	}
	for _, bad := range []string{"www.mino.ai", "ftp://mino.ai", "https://mino.ai/chat", "https://mino.ai?x=1", "https://user@mino.ai", "javascript:alert(1)"} {
		if _, err := ParseOrigins(bad); err == nil {
			t.Errorf("ParseOrigins(%q) should fail", bad)
		}
	}
}
