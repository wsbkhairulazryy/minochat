// Package realtime tells open browsers that something changed, so they can
// refresh the part of the page that shows it.
//
// Events carry only a name ("inbox", "message", "conversation") on a topic
// ("org:<id>", "conv:<id>", "contact:<id>"). Browsers then fetch the fresh
// HTML themselves, so each person sees only what they're allowed to see.
package realtime

import (
	"context"
	"log/slog"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

// Event names.
const (
	EventInbox        = "inbox"        // the conversation list changed
	EventMessage      = "message"      // a conversation has a new message
	EventConversation = "conversation" // status or assignee changed
	EventNotification = "notification" // someone has a new notification
	EventTicket       = "ticket"       // a ticket changed
)

// Topic names.
func OrgTopic(id string) string     { return "org:" + id }
func ConvTopic(id string) string    { return "conv:" + id }
func ContactTopic(id string) string { return "contact:" + id }
func UserTopic(id string) string    { return "user:" + id }

// Hub publishes events and lets connections subscribe to topics.
type Hub interface {
	Publish(ctx context.Context, event string, topics ...string)
	// Subscribe returns a channel of event names and a function to stop.
	Subscribe(topics ...string) (<-chan string, func())
}

// Memory delivers events within this process.
type Memory struct {
	mu   sync.Mutex
	subs map[string]map[chan string]struct{}
}

// NewMemory creates an in-process hub.
func NewMemory() *Memory { return &Memory{subs: map[string]map[chan string]struct{}{}} }

// Publish implements Hub.
func (m *Memory) Publish(_ context.Context, event string, topics ...string) {
	for _, t := range topics {
		m.deliver(t, event)
	}
}

func (m *Memory) deliver(topic, event string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for ch := range m.subs[topic] {
		select {
		case ch <- event:
		default:
			// The browser is behind; it already has refreshes queued that
			// will show this change too.
		}
	}
}

// Subscribe implements Hub.
func (m *Memory) Subscribe(topics ...string) (<-chan string, func()) {
	ch := make(chan string, 16)
	m.mu.Lock()
	for _, t := range topics {
		if m.subs[t] == nil {
			m.subs[t] = map[chan string]struct{}{}
		}
		m.subs[t][ch] = struct{}{}
	}
	m.mu.Unlock()

	var once sync.Once
	return ch, func() {
		once.Do(func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			for _, t := range topics {
				delete(m.subs[t], ch)
				if len(m.subs[t]) == 0 {
					delete(m.subs, t)
				}
			}
		})
	}
}

const redisPrefix = "minochat:rt:"

// Redis shares events between every app server through Redis pub/sub.
// Each server keeps one Redis subscription and hands events to its own
// connections.
type Redis struct {
	local  *Memory
	client *redis.Client
	log    *slog.Logger
}

// NewRedis creates a Redis-backed hub. Call Run to start receiving.
func NewRedis(client *redis.Client, log *slog.Logger) *Redis {
	return &Redis{local: NewMemory(), client: client, log: log}
}

// Publish implements Hub.
func (r *Redis) Publish(ctx context.Context, event string, topics ...string) {
	for _, t := range topics {
		if err := r.client.Publish(ctx, redisPrefix+t, event).Err(); err != nil {
			r.log.Warn("realtime publish failed; delivering locally only", "err", err)
			r.local.deliver(t, event)
		}
	}
}

// Subscribe implements Hub.
func (r *Redis) Subscribe(topics ...string) (<-chan string, func()) {
	return r.local.Subscribe(topics...)
}

// Run receives events from Redis until ctx ends.
func (r *Redis) Run(ctx context.Context) {
	ps := r.client.PSubscribe(ctx, redisPrefix+"*")
	defer ps.Close()
	ch := ps.Channel()
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			r.local.deliver(strings.TrimPrefix(msg.Channel, redisPrefix), msg.Payload)
		}
	}
}
