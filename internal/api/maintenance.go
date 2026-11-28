package api

import (
	"fmt"
	"net/http"
	"strings"

	"atom-virt/internal/virt"
)

// handleMaintenance reads or changes maintenance mode.
//
// The mode exists for the hour when the host is being worked on: nobody should
// be able to start a machine into a host that is about to lose its network or
// its datastore. Stopping machines stays allowed - that is usually the point.
func (s *Server) handleMaintenance(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		on, reason := s.st.Maintenance()
		writeJSON(w, http.StatusOK, map[string]interface{}{"enabled": on, "reason": reason})
	case http.MethodPost:
		var req struct {
			Enabled bool   `json:"enabled"`
			Reason  string `json:"reason"`
		}
		if err := decodeJSON(r, &req); err != nil {
			s.fail(w, err)
			return
		}
		task := s.startTask(r, "host.maintenance", fmt.Sprint(req.Enabled))
		if err := s.st.SetMaintenance(req.Enabled, strings.TrimSpace(req.Reason)); err != nil {
			s.finishTask(task, err)
			s.fail(w, err)
			return
		}
		s.finishTask(task, nil)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"enabled": req.Enabled,
			"reason":  strings.TrimSpace(req.Reason),
		})
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

// maintenanceBlocks reports whether a start-like operation must be refused.
// Reading the mode on every call keeps the check honest even after a restart.
func (s *Server) maintenanceBlocks() error {
	if on, reason := s.st.Maintenance(); on {
		if reason == "" {
			reason = "хост в режиме обслуживания"
		}
		return fmt.Errorf("%w: %s", virt.ErrInvalidState, reason)
	}
	return nil
}
