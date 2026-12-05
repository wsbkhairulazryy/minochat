package report

import (
	"testing"
	"time"
)

func TestNiceMax(t *testing.T) {
	for v, want := range map[int64][2]int64{0: {4, 1}, 3: {4, 1}, 7: {8, 2}, 13: {15, 5}, 38: {40, 10}, 120: {150, 50}} {
		top, step := NiceMax(v)
		if top != want[0] || step != want[1] || top < v {
			t.Errorf("NiceMax(%d) = %d, %d; want %v", v, top, step, want)
		}
	}
}

func TestParsePeriod(t *testing.T) {
	kl, _ := time.LoadLocation("Asia/Kuala_Lumpur")
	now := time.Date(2026, 12, 5, 1, 0, 0, 0, time.UTC) // 09:00 in KL
	p, _ := ParsePeriod("", "", "", now, kl)
	if len(p.Days()) != 7 || p.From.Format("2006-01-02") != "2026-11-29" {
		t.Errorf("7 days: %v", p)
	}
	if p, _ = ParsePeriod("month", "", "", now, kl); p.From.Day() != 1 || len(p.Days()) != 5 {
		t.Errorf("month: %v", p)
	}
	if p, msg := ParsePeriod("custom", "2026-11-01", "2026-11-30", now, kl); msg != "" || len(p.Days()) != 30 {
		t.Errorf("custom: %v %q", p, msg)
	}
	if _, msg := ParsePeriod("custom", "2026-11-30", "2026-11-01", now, kl); msg == "" {
		t.Error("reversed dates accepted")
	}
}

func TestDuration(t *testing.T) {
	for s, want := range map[float64]string{0: "—", 42: "42 s", 600: "10 min", 3600 * 3.5: "3 h 30 min", 3 * 86400: "3 d"} {
		if got := Duration(s); got != want {
			t.Errorf("Duration(%v) = %q, want %q", s, got, want)
		}
	}
}

func TestLayoutColumns(t *testing.T) {
	days := []time.Time{time.Now(), time.Now().AddDate(0, 0, 1)}
	c := LayoutColumns(days, []int64{3, 0}, []int64{2, 0})
	if len(c.Cols) != 2 || c.Cols[0].Lower.Path == "" || c.Cols[0].Upper.Path == "" || c.Cols[1].Lower.Path != "" {
		t.Errorf("columns: %+v", c.Cols)
	}
	if c.Cols[0].W > 24 {
		t.Error("bars wider than 24")
	}
}
