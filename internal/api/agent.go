package api

import (
	"net/http"

	"atom-virt/internal/virt"
)

// handleAgentInfo reports what qemu-guest-agent says about the VM. An absent or
// unreachable agent is a 200 with reachable=false: it is a normal state, not a
// failure.
func (s *Server) handleAgentInfo(w http.ResponseWriter, r *http.Request, name string) {
	ag, ok := s.hv.(virt.Agenter)
	if !ok {
		s.failf(w, http.StatusNotImplemented, "unsupported", "this backend has no guest agent support")
		return
	}
	info, err := ag.AgentInfo(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

// handleAgentFreeze freezes or thaws the guest filesystem, which is what makes
// a snapshot consistent instead of merely crash-consistent.
func (s *Server) handleAgentFreeze(w http.ResponseWriter, r *http.Request, name string) {
	ag, ok := s.hv.(virt.Agenter)
	if !ok {
		s.failf(w, http.StatusNotImplemented, "unsupported", "this backend has no guest agent support")
		return
	}

	var req struct {
		Action string `json:"action"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.Action != "freeze" && req.Action != "thaw" {
		s.failf(w, http.StatusBadRequest, "invalid", "action must be freeze or thaw")
		return
	}

	task := s.startTask(r, "vm.fsfreeze."+req.Action, name)
	if err := ag.FreezeFS(r.Context(), name, req.Action == "freeze"); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, map[string]string{"action": req.Action})
}
