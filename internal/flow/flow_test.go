package flow

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestMainMenuPaths(t *testing.T) {
	f := MainMenu()
	if err := f.Validate(map[uuid.UUID]string{}); err != nil {
		t.Fatal(err)
	}
	v := Vars{Name: "Siti Aminah", Company: "Mino.AI"}
	r := f.Start(v)
	if r.Outcome != Waiting || len(r.Out) != 1 || !strings.HasPrefix(r.Out[0].Text, "Hi Siti!") || len(r.Out[0].Options) != 4 {
		t.Fatalf("start: %+v", r)
	}
	// Words, any case, pick a choice; a wrong order number is asked again.
	r = f.Advance(r.State, "check MY order", v)
	if r.Outcome != Waiting || r.State.Step != "s2" {
		t.Fatalf("choice: %+v", r)
	}
	r = f.Advance(r.State, "not sure", v)
	if r.Outcome != Waiting || r.State.Tries != 1 || !strings.Contains(r.Out[0].Text, "number") {
		t.Fatalf("bad answer: %+v", r)
	}
	r = f.Advance(r.State, "#8812", v)
	if r.Outcome != Handover || len(r.State.Answers) != 2 || r.State.Answers[1] != (Answer{"Order number", "#8812"}) {
		t.Fatalf("handover: %+v", r)
	}
	// Numbers pick too; finish.
	r = f.Advance(f.Start(Vars{}).State, "4.", v)
	if r.Outcome != Finished || !strings.Contains(r.Out[0].Text, "ask away") {
		t.Fatalf("finish: %+v", r)
	}
	// Three wrong choices: a person takes over.
	st := f.Start(Vars{}).State
	for i := 0; i < 2; i++ {
		r = f.Advance(st, "banana", v)
		if r.Outcome != Waiting || len(r.Out[0].Options) != 4 {
			t.Fatalf("retry %d: %+v", i, r)
		}
		st = r.State
	}
	if r = f.Advance(st, "banana", v); r.Outcome != Handover || r.Reason == "" {
		t.Fatalf("third wrong: %+v", r)
	}
}

func TestStartWithoutName(t *testing.T) {
	if got := MainMenu().Start(Vars{}).Out[0].Text; !strings.HasPrefix(got, "Hi! How") {
		t.Errorf("got %q", got)
	}
}

func TestValidate(t *testing.T) {
	team := uuid.New()
	teams := map[uuid.UUID]string{team: "Billing"}
	cases := []struct {
		name string
		f    Flow
		want string
	}{
		{"no name", Flow{Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindFinish}}}, "name"},
		{"keyword needs words", Flow{Name: "x", Trigger: TriggerKeyword, Steps: []Step{{ID: "s1", Kind: KindFinish}}}, "words"},
		{"one choice", Flow{Name: "x", Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindMenu, Text: "?", Options: []Option{{Label: "a", Next: "s1"}}}}}, "from 2 to 10"},
		{"long choice", Flow{Name: "x", Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindMenu, Text: "?", Options: []Option{{Label: strings.Repeat("a", 25), Next: "s1"}, {Label: "b", Next: "s1"}}}}}, "24 characters"},
		{"choice leads nowhere", Flow{Name: "x", Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindMenu, Text: "?", Options: []Option{{Label: "a", Next: "s9"}, {Label: "b", Next: "s1"}}}}}, "where “a” leads"},
		{"loop", Flow{Name: "x", Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindMessage, Text: "a", Next: "s2"}, {ID: "s2", Kind: KindMessage, Text: "b", Next: "s1"}}}, "lead back"},
		{"question name", Flow{Name: "x", Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindQuestion, Text: "?"}}}, "name the answer"},
		{"bad team", Flow{Name: "x", Trigger: TriggerNew, Steps: []Step{{ID: "s1", Kind: KindHandover, Team: uuid.NewString()}}}, "choose a team"},
		{"ok", Flow{Name: "x", Trigger: TriggerKeyword, Keywords: []string{" MENU, Help ,menu"}, Steps: []Step{{ID: "s1", Kind: KindHandover, Team: team.String()}}}, ""},
	}
	for _, c := range cases {
		err := c.f.Validate(teams)
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
		if c.want == "" && strings.Join(c.f.Keywords, ",") != "menu,help" {
			t.Errorf("keywords = %v", c.f.Keywords)
		}
	}
}
