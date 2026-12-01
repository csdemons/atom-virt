package api

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"atom-virt/internal/netcfg"
	"atom-virt/internal/virt"
)

// A port group is the ESXi-shaped object operators expect: an uplink plus a VLAN
// tag, presented to a VM as one network. Underneath it is a host bridge (and a
// VLAN interface when tagged) plus a libvirt network that points at that bridge,
// so a VM attaches by name and never sees the plumbing.
var portGroupRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,15}$`)

// bridgeNameFor derives a bridge name that fits IFNAMSIZ (15 characters).
func bridgeNameFor(name string) string {
	bridge := "pg-" + name
	if len(bridge) > 15 {
		bridge = bridge[:15]
	}
	return bridge
}

// vlanDeviceName is the usual "<uplink>.<vlan>" name, validated for length.
func vlanDeviceName(uplink string, vlan int) (string, error) {
	name := fmt.Sprintf("%s.%d", uplink, vlan)
	if len(name) > 15 {
		return "", fmt.Errorf("%w: имя VLAN-интерфейса %q длиннее 15 символов: "+
			"аплинк слишком длинный", virt.ErrInvalid, name)
	}
	return name, nil
}

// handlePortGroups creates ESXi-like port groups on top of a host bridge.
func (s *Server) handlePortGroups(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) != 1 {
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
		return
	}
	switch r.Method {
	case http.MethodGet:
		nets, err := s.hv.ListNetworks(r.Context())
		if err != nil {
			s.fail(w, err)
			return
		}
		out := make([]map[string]interface{}, 0, len(nets))
		for _, n := range nets {
			out = append(out, map[string]interface{}{
				"name":   n.Name,
				"type":   n.Type,
				"bridge": n.Bridge,
				"vlan":   n.VLAN,
				"active": n.Active,
			})
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"portgroups": out,
			"managed":    s.net.Objects(),
		})
	case http.MethodPost:
		s.createPortGroup(w, r)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

// createPortGroup applies the host side and defines the libvirt network.
//
// Unlike a raw host-network change this one is confirmed immediately: it creates
// a new bridge on an uplink that carries no management address, so there is no
// window in which the panel could lose its own connectivity. The management
// check still runs first and refuses otherwise.
func (s *Server) createPortGroup(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Uplink string `json:"uplink"`
		VLAN   int    `json:"vlan"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	req.Name = strings.ToLower(strings.TrimSpace(req.Name))
	req.Uplink = strings.TrimSpace(req.Uplink)
	if !portGroupRE.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid",
			"имя сети: строчные латинские буквы, цифры и дефис, до 16 символов")
		return
	}
	if req.Uplink == "" {
		s.failf(w, http.StatusBadRequest, "invalid", "нужен физический адаптер (аплинк)")
		return
	}
	if req.VLAN < 0 || req.VLAN > 4094 {
		s.failf(w, http.StatusBadRequest, "invalid", "VLAN ID от 1 до 4094, 0 — без тега")
		return
	}
	if _, err := s.hv.GetNetwork(r.Context(), req.Name); err == nil {
		s.failf(w, http.StatusConflict, "already_exists", "сеть %s уже есть", req.Name)
		return
	}

	// The uplink must not be the host's own management path.
	if hit := s.net.ManagementPorts(r.Context()); contains(hit, req.Uplink) {
		s.failf(w, http.StatusConflict, "invalid_state",
			"адаптер %s несёт адрес управления: подключите сеть через другой порт", req.Uplink)
		return
	}

	bridge := bridgeNameFor(req.Name)
	ctx := r.Context()

	// One VLAN interface per tag: reuse the existing name when it is already there.
	var ports []string
	if req.VLAN > 0 {
		dev, err := vlanDeviceName(req.Uplink, req.VLAN)
		if err != nil {
			s.fail(w, err)
			return
		}
		if !hasObject(s.net.Objects(), dev) {
			if err := s.applyAndConfirm(ctx, netcfg.Request{
				Kind: netcfg.KindVLAN, Name: dev, Parent: req.Uplink, VLANID: req.VLAN,
			}); err != nil {
				s.fail(w, err)
				return
			}
		}
		ports = []string{dev}
	} else {
		ports = []string{req.Uplink}
	}

	if err := s.applyAndConfirm(ctx, netcfg.Request{
		Kind: netcfg.KindBridge, Name: bridge, Ports: ports,
	}); err != nil {
		s.fail(w, err)
		return
	}

	// The bridge is up; now the network object the VM attaches to.
	spec := virt.NetworkSpec{Name: req.Name, Type: virt.NetworkBridge, Bridge: bridge}
	if _, err := s.hv.DefineNetwork(ctx, spec); err != nil {
		// Put the host back: a bridge with no network above it is just clutter
		// that the operator did not ask for.
		_ = s.applyAndConfirm(ctx, netcfg.Request{Kind: netcfg.KindBridge, Name: bridge, Ports: nil})
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"name":   req.Name,
		"bridge": bridge,
		"uplink": req.Uplink,
		"vlan":   req.VLAN,
		"ports":  ports,
	})
}

// applyAndConfirm runs a host-network change and closes the window at once.
func (s *Server) applyAndConfirm(ctx context.Context, req netcfg.Request) error {
	tx, err := s.net.Apply(ctx, req)
	if err != nil {
		return err
	}
	if _, err := s.net.Confirm(ctx, tx.ID); err != nil {
		return fmt.Errorf("подтверждение %s: %w", req.Name, err)
	}
	return nil
}

// hasObject reports whether a managed host-network object with this name exists.
func hasObject(objects []netcfg.Request, name string) bool {
	for _, obj := range objects {
		if obj.Name == name {
			return true
		}
	}
	return false
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
