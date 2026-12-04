package realtime

import (
	"context"
	"testing"
	"time"
)

func recv(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(time.Second):
		t.Fatal("no event")
	}
	return ""
}

func TestMemoryHub(t *testing.T) {
	h := NewMemory()
	a, stopA := h.Subscribe(OrgTopic("1"), ConvTopic("x"))
	b, stopB := h.Subscribe(OrgTopic("2"))
	defer stopB()

	h.Publish(context.Background(), EventMessage, ConvTopic("x"))
	if e := recv(t, a); e != EventMessage {
		t.Errorf("got %q", e)
	}
	h.Publish(context.Background(), EventInbox, OrgTopic("2"))
	if e := recv(t, b); e != EventInbox {
		t.Errorf("got %q", e)
	}
	select {
	case e := <-a:
		t.Errorf("subscriber of org 1 got org 2's event %q", e)
	default:
	}

	stopA()
	stopA() // safe to call twice
	h.Publish(context.Background(), EventInbox, OrgTopic("1"))
	if len(h.subs) != 1 {
		t.Errorf("stopped subscriber still registered: %v", h.subs)
	}
}

func TestMemoryHubSlowSubscriberDoesNotBlock(t *testing.T) {
	h := NewMemory()
	_, stop := h.Subscribe("t")
	defer stop()
	done := make(chan struct{})
	go func() {
		for range 100 {
			h.Publish(context.Background(), "e", "t")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("publishing blocked on a subscriber that isn't reading")
	}
}
