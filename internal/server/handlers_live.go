package server

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/wsbkhairulazryy/minochat/internal/realtime"
)

// heartbeat keeps proxies from closing quiet streams, and is when a stream
// re-checks that its login is still valid.
const heartbeat = 25 * time.Second

// stream sends server-sent events for the topics until the browser leaves,
// or until stillValid reports false.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, topics []string, stillValid func(context.Context) bool) {
	defer s.streamOpened()()
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no") // ask nginx not to buffer
	w.WriteHeader(http.StatusOK)
	// retry: reconnect after 3 s if the connection drops.
	if _, err := fmt.Fprint(w, "retry: 3000\n: connected\n\n"); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		s.Log.Error("streaming not supported", "err", err)
		return
	}

	events, stop := s.Hub.Subscribe(topics...)
	defer stop()
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()

	ctx := r.Context()
	for {
		var err error
		select {
		case <-ctx.Done():
			return
		case e := <-events:
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", e, e)
		case <-tick.C:
			if stillValid != nil && !stillValid(ctx) {
				return
			}
			_, err = fmt.Fprint(w, ": ping\n\n")
		}
		if err == nil {
			err = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// handleLive streams inbox changes to a logged-in agent, plus one
// conversation's changes when ?conversation= names one.
func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	u := currentUser(ctx)
	topics := []string{realtime.OrgTopic(u.OrganizationID.String()), realtime.UserTopic(u.ID.String())}
	if idStr := r.URL.Query().Get("conversation"); idStr != "" {
		id, err := uuid.Parse(idStr)
		if err != nil {
			http.Error(w, "bad conversation", http.StatusBadRequest)
			return
		}
		if _, err := s.Conversations.Get(ctx, u, id); err != nil {
			http.Error(w, "conversation not found", http.StatusNotFound)
			return
		}
		topics = append(topics, realtime.ConvTopic(id.String()))
	}

	// While the stream is open the person counts as online, for automatic
	// assignment. Coming online hands out waiting conversations.
	sessionID := currentSession(ctx).ID
	if err := s.Conversations.CheckIn(ctx, u); err != nil {
		s.Log.Warn("check-in failed", "err", err)
	}
	s.stream(w, r, topics, func(ctx context.Context) bool {
		su, err := s.Queries.GetSessionUser(ctx, sessionID)
		if err != nil {
			return false
		}
		if err := s.Conversations.CheckIn(ctx, su.User); err != nil {
			s.Log.Warn("check-in failed", "err", err)
		}
		return true
	})
}
