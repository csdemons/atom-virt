package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"atom-virt/internal/metrics"
)

// handleStream pushes host and VM metrics to the dashboard over Server-Sent
// Events: one `metrics` event per second, plus a comment every 15 seconds so a
// idle connection survives proxies.
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if s.hub == nil {
		s.failf(w, http.StatusServiceUnavailable, "unavailable", "the metrics collector is not running")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.failf(w, http.StatusInternalServerError, "internal", "streaming is not supported here")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(sample metrics.Sample) bool {
		data, err := json.Marshal(sample)
		if err != nil {
			return true
		}
		if _, err := fmt.Fprintf(w, "event: metrics\ndata: %s\n\n", data); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Send the latest point immediately: a dashboard opened between two ticks
	// should not stare at an empty chart for a second.
	if last, ok := s.hub.Last(); ok && !send(last) {
		return
	}

	ch, unsubscribe := s.hub.Subscribe()
	defer unsubscribe()

	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case sample, ok := <-ch:
			if !ok {
				return
			}
			if !send(sample) {
				return
			}
		}
	}
}

// handleLiveMetrics returns the latest sample as plain JSON, for clients that
// prefer polling and for tests.
func (s *Server) handleLiveMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if s.hub == nil {
		s.failf(w, http.StatusServiceUnavailable, "unavailable", "the metrics collector is not running")
		return
	}
	last, ok := s.hub.Last()
	if !ok {
		s.failf(w, http.StatusServiceUnavailable, "unavailable", "no samples collected yet")
		return
	}
	writeJSON(w, http.StatusOK, last)
}
