package conversation

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/store"
)

func TestCleanBody(t *testing.T) {
	if got, err := CleanBody("  hello\r\nthere  "); err != nil || got != "hello\nthere" {
		t.Errorf("CleanBody = %q, %v", got, err)
	}
	for _, bad := range []string{"", "   \n ", strings.Repeat("x", MaxMessageLength+1)} {
		if _, err := CleanBody(bad); err == nil {
			t.Errorf("CleanBody(%d chars) should fail", len(bad))
		}
	}
}

func TestPreview(t *testing.T) {
	if got := preview("a\n\n  b"); got != "a b" {
		t.Errorf("preview collapses whitespace: %q", got)
	}
	long := preview(strings.Repeat("é", 300))
	if r := []rune(long); len(r) != previewLength || !strings.HasSuffix(long, "…") {
		t.Errorf("long preview: %d runes", len(r))
	}
}

func TestVisitorToken(t *testing.T) {
	good := "abcdefghijABCDEFGHIJ0123456789-_abcdefghij"
	good += "k" // 43 characters
	if !ValidVisitorToken(good) {
		t.Error("valid token rejected")
	}
	for _, bad := range []string{"", "short", good + "x", strings.Replace(good, "a", "+", 1), strings.Replace(good, "a", "=", 1)} {
		if ValidVisitorToken(bad) {
			t.Errorf("ValidVisitorToken(%q) = true", bad)
		}
	}
	if VisitorID(good) == good || len(VisitorID(good)) != 64 {
		t.Error("visitor id should be a hash")
	}
}

func TestCanAssign(t *testing.T) {
	me, other := uuid.New(), uuid.New()
	agent := store.User{ID: me, Role: store.UserRoleAgent}
	sup := store.User{ID: me, Role: store.UserRoleSupervisor}
	cases := []struct {
		who             store.User
		current, target *uuid.UUID
		want            bool
	}{
		{agent, nil, &me, true},     // take an unassigned one
		{agent, &other, &me, false}, // can't take a colleague's conversation
		{agent, &me, nil, true},     // let go of my own
		{agent, nil, &other, false}, // can't give to someone else
		{agent, &other, nil, false}, // can't unassign someone else's
		{sup, &other, nil, true},    // supervisors can
		{sup, nil, &other, true},
	}
	for i, c := range cases {
		if got := CanAssign(c.who, c.current, c.target); got != c.want {
			t.Errorf("case %d: CanAssign = %v, want %v", i, got, c.want)
		}
	}
}

func TestDisplayName(t *testing.T) {
	id := uuid.MustParse("3f2a0000-0000-0000-0000-000000000000")
	if DisplayName("", id) != "Visitor 3f2a" || DisplayName("Siti", id) != "Siti" {
		t.Error("DisplayName")
	}
}
