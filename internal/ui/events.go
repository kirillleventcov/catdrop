package ui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// heartbeat is how often an idle event stream says it is still there, so that
// the page notices a server that has gone.
var heartbeat = 15 * time.Second

// coalesce is how long the stream waits after a change for more to come, so
// that a burst of progress becomes one message.
var coalesce = 100 * time.Millisecond

// snapshot is every transfer, newest first, as a page needs it on connecting.
type snapshot struct {
	Transfers []*Transfer `json:"transfers"`
}

// sentState is what one page has been sent of one transfer.
type sentState struct{ rev, filesRev uint64 }

// collect returns every transfer that changed since sent, and the ids of
// those that went, and updates sent. The caller holds s.mu.
func (s *Server) collect(sent map[string]sentState) (changed []*Transfer, removed []string) {
	for i := len(s.order) - 1; i >= 0; i-- {
		t := s.transfers[s.order[i]]
		was, ok := sent[t.ID]
		if ok && was.rev == t.rev {
			continue
		}
		changed = append(changed, t.clone(!ok || was.filesRev != t.FilesRev))
		sent[t.ID] = sentState{rev: t.rev, filesRev: t.FilesRev}
	}
	for id := range sent {
		if _, ok := s.transfers[id]; !ok {
			removed = append(removed, id)
			delete(sent, id)
		}
	}
	return changed, removed
}

// handleEvents streams the state of every transfer to a page: a snapshot of
// everything first, then each transfer again whenever it changes. A page
// that reconnects gets a fresh snapshot, so it never has to replay anything.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming is not supported")
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	s.mu.Lock()
	s.subs++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.subs--
		s.lastBusy = time.Now()
		s.mu.Unlock()
	}()

	write := func(event string, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return false
		}
		return true
	}

	sent := map[string]sentState{}
	s.mu.Lock()
	changed, _ := s.collect(sent)
	wake := s.changed
	s.mu.Unlock()
	if changed == nil {
		changed = []*Transfer{}
	}
	if !write("snapshot", snapshot{Transfers: changed}) {
		return
	}
	fl.Flush()

	ping := time.NewTicker(heartbeat)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.quit:
			write("shutdown", struct{}{})
			fl.Flush()
			return
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": still here\n\n"); err != nil {
				return
			}
			fl.Flush()
			continue
		case <-wake:
		}
		select {
		case <-time.After(coalesce):
		case <-r.Context().Done():
			return
		}
		s.mu.Lock()
		changed, removed := s.collect(sent)
		wake = s.changed
		s.mu.Unlock()
		for _, t := range changed {
			if !write("transfer", t) {
				return
			}
		}
		for _, id := range removed {
			if !write("removed", map[string]string{"id": id}) {
				return
			}
		}
		fl.Flush()
	}
}

// handleState returns the same snapshot the event stream starts with.
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	changed, _ := s.collect(map[string]sentState{})
	s.mu.Unlock()
	if changed == nil {
		changed = []*Transfer{}
	}
	writeJSON(w, http.StatusOK, snapshot{Transfers: changed})
}
