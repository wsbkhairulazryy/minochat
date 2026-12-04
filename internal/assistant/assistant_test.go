package assistant

import "testing"

func TestMalayHours(t *testing.T) {
	if got := malayHours("Mon–Fri, 10:00–17:00 (Malaysia time)"); got != "Isnin–Jumaat, 10:00–17:00 (waktu Malaysia)" {
		t.Errorf("malayHours = %q", got)
	}
}

func TestWantsPerson(t *testing.T) {
	yes := []string{"Can I talk to a person?", "I want a real person", "Saya nak cakap dengan orang", "boleh bercakap dengan staf?", "manusia please"}
	no := []string{"How long is delivery?", "Berapa harga plug?", "Is the person who delivers from J&T?", "what are your hours"}
	for _, s := range yes {
		if !wantsPerson.MatchString(s) {
			t.Errorf("missed %q", s)
		}
	}
	for _, s := range no {
		if wantsPerson.MatchString(s) {
			t.Errorf("wrongly matched %q", s)
		}
	}
}
