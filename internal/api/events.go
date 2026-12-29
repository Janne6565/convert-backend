package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

func contextWithoutCancel(r *http.Request) context.Context { return context.WithoutCancel(r.Context()) }

// hub tells open event streams to look again. It carries no data.
type hub struct {
	mu   sync.Mutex
	subs map[chan struct{}]string
}

func (h *hub) subscribe(user string) (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subs == nil {
		h.subs = map[chan struct{}]string{}
	}
	h.subs[c] = user
	return c, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subs, c)
	}
}

// Notify wakes everyone's streams, because a change in one person's files moves the queue of all.
// A stream only sends what is different for its own user.
func (s *Server) Notify(string) {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	for c := range s.hub.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

type update struct {
	// Reset means Files is the complete list.
	Reset            bool              `json:"reset"`
	AcceptingUploads bool              `json:"acceptingUploads"`
	Files            []json.RawMessage `json:"files"`
	Removed          []string          `json:"removed"`
}

func (s *Server) events(w http.ResponseWriter, r *http.Request, user string) error {
	changed, unsubscribe := s.hub.subscribe(user)
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	out := http.NewResponseController(w)

	sent := map[string][]byte{}
	first, accepting := true, false
	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()
	for {
		snap, err := s.snapshot(r.Context(), user)
		if err != nil {
			if r.Context().Err() == nil {
				s.Log.Error("event stream", "error", err)
			}
			return nil // the browser reconnects
		}
		u := update{Reset: first, AcceptingUploads: snap.AcceptingUploads, Files: []json.RawMessage{}, Removed: []string{}}
		now := make(map[string][]byte, len(snap.Files))
		for _, f := range snap.Files {
			data, err := json.Marshal(f)
			if err != nil {
				return nil
			}
			now[f.ID] = data
			if !bytes.Equal(sent[f.ID], data) {
				u.Files = append(u.Files, data)
			}
		}
		for id := range sent {
			if now[id] == nil {
				u.Removed = append(u.Removed, id)
			}
		}
		if first || len(u.Files)+len(u.Removed) > 0 || accepting != snap.AcceptingUploads {
			data, _ := json.Marshal(u)
			if _, err := fmt.Fprintf(w, "event: files\ndata: %s\n\n", data); err != nil {
				return nil
			}
			if out.Flush() != nil {
				return nil
			}
		}
		sent, first, accepting = now, false, snap.AcceptingUploads

		// Two updates a second are plenty.
		select {
		case <-time.After(500 * time.Millisecond):
		case <-r.Context().Done():
			return nil
		}
		for waiting := true; waiting; {
			select {
			case <-changed:
				waiting = false
			case <-heartbeat.C:
				if _, err := fmt.Fprint(w, ": still here\n\n"); err != nil || out.Flush() != nil {
					return nil
				}
			case <-r.Context().Done():
				return nil
			}
		}
	}
}
