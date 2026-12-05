package conversation

import "testing"

func TestTicketLookup(t *testing.T) {
	for in, want := range map[string]int64{
		"#1042": 1042, " #1042? ": 1042, "ticket #1042": 1042, "Ticket 1042": 1042, "tiket no. 1042": 1042,
		"semak tiket #1042": 1042, "status #1042": 1042, "check ticket 1042": 1042,
	} {
		if n, ok := ticketLookup(in); !ok || n != want {
			t.Errorf("%q: got %d %v", in, n, ok)
		}
	}
	for _, in := range []string{"my order #1042 didn't arrive", "#12", "1042", "hello", "ticket", "#1042 and #1043"} {
		if _, ok := ticketLookup(in); ok {
			t.Errorf("%q should not be a lookup", in)
		}
	}
}
