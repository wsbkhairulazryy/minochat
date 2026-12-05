// Package report works out report periods and lays out the small charts the
// reports page draws as SVG (no JavaScript needed).
package report

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Period is a range of whole days in the company's time zone: [From, To).
type Period struct {
	Key      string // 7d, 30d, month, custom
	From, To time.Time
	Label    string
}

// Days lists each day in the period.
func (p Period) Days() []time.Time {
	var out []time.Time
	for d := p.From; d.Before(p.To); d = d.AddDate(0, 0, 1) {
		out = append(out, d)
	}
	return out
}

// MaxDays limits custom periods.
const MaxDays = 366

// ParsePeriod reads the period from the request's values. Bad custom dates
// fall back to the last 7 days, with a message.
func ParsePeriod(key, from, to string, now time.Time, loc *time.Location) (Period, string) {
	local := now.In(loc)
	today := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, loc)
	tomorrow := today.AddDate(0, 0, 1)
	switch key {
	case "30d":
		return Period{Key: key, From: today.AddDate(0, 0, -29), To: tomorrow, Label: "Last 30 days"}, ""
	case "month":
		first := time.Date(today.Year(), today.Month(), 1, 0, 0, 0, 0, loc)
		return Period{Key: key, From: first, To: tomorrow, Label: today.Format("January 2006")}, ""
	case "custom":
		f, err1 := time.ParseInLocation("2006-01-02", from, loc)
		t, err2 := time.ParseInLocation("2006-01-02", to, loc)
		switch {
		case err1 != nil || err2 != nil:
			// fall through to the default below
		case t.Before(f):
			return defaultPeriod(today, tomorrow), "The end date is before the start date."
		case t.Sub(f) > MaxDays*24*time.Hour:
			return defaultPeriod(today, tomorrow), "Choose at most a year."
		default:
			end := t.AddDate(0, 0, 1)
			return Period{Key: key, From: f, To: end, Label: f.Format("2 Jan 2006") + " – " + t.Format("2 Jan 2006")}, ""
		}
		return defaultPeriod(today, tomorrow), "Choose a start and an end date."
	}
	return defaultPeriod(today, tomorrow), ""
}

func defaultPeriod(today, tomorrow time.Time) Period {
	return Period{Key: "7d", From: today.AddDate(0, 0, -6), To: tomorrow, Label: "Last 7 days"}
}

// Duration is "45 s", "12 min", "3 h 20 min" or "2.5 d" for a number of seconds.
func Duration(seconds float64) string {
	if seconds <= 0 {
		return "—"
	}
	d := time.Duration(seconds * float64(time.Second))
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		h, m := int(d.Hours()), int(d.Minutes())%60
		if m == 0 {
			return fmt.Sprintf("%d h", h)
		}
		return fmt.Sprintf("%d h %d min", h, m)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", d.Hours()/24), ".0") + " d"
}

// Percent is "64%" of part/whole, or "—" when there's nothing to divide.
func Percent(part, whole int64) string {
	if whole <= 0 {
		return "—"
	}
	return fmt.Sprintf("%d%%", int(math.Round(float64(part)*100/float64(whole))))
}

// NiceMax rounds a chart's top value up to a clean number (1, 2, 5 × 10^n)
// and returns it with the step for 4 or fewer gridlines.
func NiceMax(v int64) (top, step int64) {
	if v <= 4 {
		return 4, 1
	}
	raw := float64(v) / 4
	mag := math.Pow(10, math.Floor(math.Log10(raw)))
	var s float64
	switch f := raw / mag; {
	case f <= 1:
		s = 1
	case f <= 2:
		s = 2
	case f <= 5:
		s = 5
	default:
		s = 10
	}
	step = int64(s * mag)
	top = int64(math.Ceil(float64(v)/float64(step))) * step
	return top, step
}

// ---- the daily stacked column chart -------------------------------------------------

// Chart geometry (SVG user units).
const (
	ChartW   = 720
	ChartH   = 220
	padLeft  = 40
	padRight = 8
	padTop   = 8
	padBot   = 28
	gap      = 2  // surface gap between stacked segments
	maxBar   = 18 // about 24px once the chart is scaled to a desktop card
)

// Column is one day's stacked bar.
type Column struct {
	X, W    float64
	Label   string // "5 Dec", shown under some columns
	ShowTag bool
	Title   string // tooltip and screen-reader text
	Lower   Seg    // website chat
	Upper   Seg    // WhatsApp, drawn on top with the rounded end
}

// Seg is one stacked segment; Path draws it (rounded top only when it's the
// top of the column).
type Seg struct {
	Value int64
	Path  string
}

// Tick is a horizontal gridline with its label.
type Tick struct {
	Y     float64
	Label string
}

// Columns lays out daily columns of two stacked series.
type Columns struct {
	Cols   []Column
	Ticks  []Tick
	Base   float64 // y of the baseline
	Left   float64
	Right  float64
	Width  int
	Height int
}

// LayoutColumns builds the chart for per-day pairs (lower, upper), at the
// desktop size.
func LayoutColumns(days []time.Time, lower, upper []int64) Columns {
	return LayoutColumnsSized(days, lower, upper, ChartW, ChartH)
}

// PhoneW is the chart width on phones, so its text stays readable.
const PhoneW = 340

// LayoutColumnsSized builds the chart in a width × height box.
func LayoutColumnsSized(days []time.Time, lower, upper []int64, width, height int) Columns {
	n := len(days)
	c := Columns{Base: float64(height) - padBot, Left: padLeft, Right: float64(width) - padRight, Width: width, Height: height}
	if n == 0 {
		return c
	}
	var peak int64
	for i := range days {
		peak = max(peak, lower[i]+upper[i])
	}
	top, step := NiceMax(peak)
	plotH := c.Base - padTop
	scale := plotH / float64(top)
	for v := int64(0); v <= top; v += step {
		c.Ticks = append(c.Ticks, Tick{Y: c.Base - float64(v)*scale, Label: fmt.Sprint(v)})
	}
	slot := (c.Right - c.Left) / float64(n)
	w := math.Min(maxBar, slot*0.6)
	every := int(math.Ceil(float64(n) / float64(max(2, width/90)))) // a date label every ~90 units
	for i, d := range days {
		x := c.Left + slot*float64(i) + (slot-w)/2
		col := Column{X: x, W: w, Label: d.Format("2 Jan"), ShowTag: i%every == 0}
		col.Title = fmt.Sprintf("%s: %d website chat, %d WhatsApp", d.Format("Mon 2 Jan"), lower[i], upper[i])
		lh := float64(lower[i]) * scale
		uh := float64(upper[i]) * scale
		y := c.Base
		if lower[i] > 0 {
			col.Lower = Seg{Value: lower[i], Path: barPath(x, y-lh, w, lh, upper[i] == 0)}
			y -= lh + gap
		}
		if upper[i] > 0 {
			h := uh
			if lower[i] > 0 {
				h -= gap / 2
			}
			col.Upper = Seg{Value: upper[i], Path: barPath(x, y-h, w, h, true)}
		}
		c.Cols = append(c.Cols, col)
	}
	return c
}

// barPath is a rectangle with 4px rounded top corners when rounded.
func barPath(x, y, w, h float64, rounded bool) string {
	if h < 0.5 {
		h = 0.5
	}
	r := 0.0
	if rounded {
		r = math.Min(4, math.Min(w/2, h))
	}
	return fmt.Sprintf("M%.1f %.1fV%.1fQ%.1f %.1f %.1f %.1fH%.1fQ%.1f %.1f %.1f %.1fV%.1fZ",
		x, y+h, y+r, x, y, x+r, y, x+w-r, x+w, y, x+w, y+r, y+h)
}
