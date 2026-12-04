package org

import "testing"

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
