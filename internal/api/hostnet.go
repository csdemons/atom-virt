package api

import (
	"net/http"

	"atom-virt/internal/netcfg"
)

// routeHost serves everything under /api/v1/host.
func (s *Server) routeHost(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 1:
		s.handleHost(w, r)
	case len(seg) == 2 && seg[1] == "maintenance":
		s.handleMaintenance(w, r)
	case len(seg) == 2 && seg[1] == "pci":
		s.handleHostPCI(w, r)
	case len(seg) == 2 && seg[1] == "interfaces":
		if s.net == nil {
			s.failf(w, http.StatusServiceUnavailable, "unavailable", "host networking is not configured")
			return
		}
		s.handleInterfaces(w, r)
	case len(seg) >= 2 && seg[1] == "network":
		if s.net == nil {
			s.failf(w, http.StatusServiceUnavailable, "unavailable", "host networking is not configured")
			return
		}
		s.routeHostNetwork(w, r, seg[2:])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func (s *Server) routeHostNetwork(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 1 && seg[0] == "plan":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleNetworkPlan(w, r)
	case len(seg) == 1 && seg[0] == "apply":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleNetworkApply(w, r)
	case len(seg) == 1 && seg[0] == "pending":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		s.handleNetworkPending(w, r)
	case len(seg) == 2 && (seg[1] == "confirm" || seg[1] == "rollback"):
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleNetworkDecision(w, r, seg[0], seg[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func (s *Server) handleInterfaces(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	ifaces, err := s.net.Interfaces(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"interfaces": ifaces,
		"managed":    s.net.Objects(),
		// The links the panel will not hand to a bond without an explicit
		// override: losing them means losing the box.
		"management": s.net.ManagementPorts(r.Context()),
	})
}

func (s *Server) handleNetworkPlan(w http.ResponseWriter, r *http.Request) {
	var req netcfg.Request
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	plan, err := s.net.Plan(r.Context(), req)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleNetworkApply(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.Privileged {
		// Saying this plainly beats a raw "Operation not permitted" from ip(8)
		// after the operator has already picked a bridge and an address.
		s.failf(w, http.StatusNotImplemented, "not_implemented",
			"изменение сети хоста требует CAP_NET_ADMIN: пакет даёт его юниту "+
				"автоматически, а при ручном запуске нужен root. Планирование доступно без прав.")
		return
	}
	var req netcfg.Request
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	task := s.startTask(r, "host.network.apply", string(req.Kind))
	tx, err := s.net.Apply(r.Context(), req)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	// The apply succeeded; the confirmation is a separate decision with its own
	// task, and it may never arrive - the window can expire on its own.
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, tx)
}

func (s *Server) handleNetworkPending(w http.ResponseWriter, r *http.Request) {
	tx, ok := s.net.Pending()
	if !ok {
		writeJSON(w, http.StatusOK, map[string]interface{}{"pending": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"pending": tx})
}

func (s *Server) handleNetworkDecision(w http.ResponseWriter, r *http.Request, id, decision string) {
	task := s.startTask(r, "host.network."+decision, id)

	var (
		tx  netcfg.Transaction
		err error
	)
	if decision == "confirm" {
		tx, err = s.net.Confirm(r.Context(), id)
	} else {
		tx, err = s.net.Rollback(r.Context(), id)
	}
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, tx)
}
