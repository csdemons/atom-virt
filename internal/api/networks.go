package api

import (
	"net/http"
	"sort"

	"atom-virt/internal/virt"
)

// networkView adds the one thing libvirt does not tell us: how many VMs are
// attached. That is derived from the domains, not stored.
type networkView struct {
	virt.Network
	VMs int `json:"vms"`
}

func (s *Server) routeNetworks(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			s.handleListNetworks(w, r)
		case http.MethodPost:
			s.handleCreateNetwork(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case 2:
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, "DELETE")
			return
		}
		s.handleDeleteNetwork(w, r, seg[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// attachments counts how many domains hang off each network and host bridge.
func (s *Server) attachments(r *http.Request) map[string]int {
	counts := make(map[string]int)
	doms, err := s.hv.List(r.Context())
	if err != nil {
		return counts
	}
	for _, d := range doms {
		for _, iface := range d.Interfaces {
			if iface.Network != "" {
				counts[iface.Network]++
			}
			if iface.Bridge != "" {
				counts["bridge:"+iface.Bridge]++
			}
		}
	}
	return counts
}

func (s *Server) handleListNetworks(w http.ResponseWriter, r *http.Request) {
	nets, err := s.hv.ListNetworks(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	counts := s.attachments(r)

	out := make([]networkView, 0, len(nets))
	for _, n := range nets {
		v := networkView{Network: n, VMs: counts[n.Name]}
		if n.Bridge != "" {
			v.VMs += counts["bridge:"+n.Bridge]
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, map[string]interface{}{"networks": out})
}

type createNetworkRequest struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	Bridge  string `json:"bridge"`
	Subnet  string `json:"subnet"`
	Gateway string `json:"gateway"`
	VLAN    int    `json:"vlan"`
	DHCP    *bool  `json:"dhcp"`
}

func (s *Server) handleCreateNetwork(w http.ResponseWriter, r *http.Request) {
	var req createNetworkRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}

	// NAT and routed networks serve DHCP unless the caller says otherwise; a
	// host bridge is addressed by the host, never by us.
	dhcp := req.Type != virt.NetworkBridge
	if req.DHCP != nil {
		dhcp = *req.DHCP
	}

	spec := virt.NetworkSpec{
		Name:    req.Name,
		Type:    req.Type,
		Bridge:  req.Bridge,
		Subnet:  req.Subnet,
		Gateway: req.Gateway,
		DHCP:    dhcp,
		VLAN:    req.VLAN,
	}
	if err := spec.Validate(); err != nil {
		s.fail(w, err)
		return
	}

	task := s.startTask(r, "network.create", req.Name)
	n, err := s.hv.DefineNetwork(r.Context(), spec)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, networkView{Network: n})
}

func (s *Server) handleDeleteNetwork(w http.ResponseWriter, r *http.Request, name string) {
	task := s.startTask(r, "network.delete", name)
	if err := s.hv.UndefineNetwork(r.Context(), name); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}
