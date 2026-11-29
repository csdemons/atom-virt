package api

import (
	"context"
	"fmt"
	"net/http"

	"atom-virt/internal/hostpci"
	"atom-virt/internal/virt"
)

// handleHostPCI lists the PCI devices and the machine that owns each of them.
// Passthrough is only possible with IOMMU enabled, so that fact is reported too.
func (s *Server) handleHostPCI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	devices, err := hostpci.List(s.pciRoot())
	if err != nil {
		s.fail(w, err)
		return
	}

	owners := make(map[string]string, len(devices))
	for _, vm := range s.st.ListVMs() {
		d, err := s.hv.Get(r.Context(), vm.Name)
		if err != nil {
			continue
		}
		for _, address := range d.HostDevices {
			owners[address] = vm.Name
		}
	}

	out := make([]map[string]interface{}, 0, len(devices))
	for _, d := range devices {
		out = append(out, map[string]interface{}{
			"address":     d.Address,
			"vendor":      d.Vendor,
			"device":      d.DeviceID,
			"class":       d.Class,
			"class_label": d.ClassLabel,
			"driver":      d.Driver,
			"iommu_group": d.IOMMUGroup,
			"passthrough": d.Passthrough,
			"attached_to": owners[d.Address],
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"devices": out,
		"iommu":   hostpci.IOMMUEnabled(s.pciRoot()),
	})
}

// pciRoot is where the inventory is read from; tests point it at a fixture.
func (s *Server) pciRoot() string {
	if s.cfg.PCIRoot != "" {
		return s.cfg.PCIRoot
	}
	return hostpci.DefaultRoot
}

// validatePCI checks a passthrough list before it reaches the backend.
//
// On a host without a readable sysfs (a container, a test box) the inventory is
// empty: the address format is still enforced, the existence check is skipped
// rather than refusing every request.
func (s *Server) validatePCI(ctx context.Context, addresses []string, owner string) error {
	if len(addresses) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(addresses))
	for _, address := range addresses {
		if !hostpci.ValidAddress(address) {
			return fmt.Errorf("%w: %q не является PCI-адресом (нужно 0000:01:00.0)", virt.ErrInvalid, address)
		}
		if seen[address] {
			return fmt.Errorf("%w: адрес %s указан дважды", virt.ErrInvalid, address)
		}
		seen[address] = true
	}

	devices, err := hostpci.List(s.pciRoot())
	if err == nil && len(devices) > 0 {
		byAddress := make(map[string]hostpci.Device, len(devices))
		for _, d := range devices {
			byAddress[d.Address] = d
		}
		for _, address := range addresses {
			device, ok := byAddress[address]
			if !ok {
				return fmt.Errorf("%w: устройство %s не найдено на хосте", virt.ErrInvalid, address)
			}
			if !device.Passthrough {
				return fmt.Errorf("%w: %s — мост, его нельзя пробросить", virt.ErrInvalid, address)
			}
		}
	}

	// The same device cannot live in two guests at once.
	for _, vm := range s.st.ListVMs() {
		if vm.Name == owner {
			continue
		}
		d, err := s.hv.Get(ctx, vm.Name)
		if err != nil {
			continue
		}
		for _, address := range d.HostDevices {
			if seen[address] {
				return fmt.Errorf("%w: %s уже проброшен в машину %s", virt.ErrInvalidState, address, vm.Name)
			}
		}
	}
	return nil
}
