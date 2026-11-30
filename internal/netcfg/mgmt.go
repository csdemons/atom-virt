package netcfg

import "context"

// managementSet returns the links that carry the host's own connectivity.
//
// Losing them is losing the box: the panel lives behind one of these addresses,
// so a bond that swallows the management port cuts the branch it is sitting on.
// The set includes every device with an address, the default-route device and
// every master above them (bridge, VLAN, bond), because the address usually sits
// on a bridge built on the very port you are about to enslave.
func (m *Manager) managementSet(ctx context.Context) map[string]bool {
	out := make(map[string]bool)

	ifaces, err := m.Interfaces(ctx)
	if err != nil {
		return out
	}
	masters := make(map[string]string, len(ifaces))
	for _, iface := range ifaces {
		masters[iface.Name] = iface.Master
		if len(iface.Addresses) > 0 {
			out[iface.Name] = true
		}
	}
	if _, dev := m.defaultRoute(ctx); dev != "" {
		out[dev] = true
	}

	// Walk up the master chain: enslaving eno1 breaks br0, not eno1.
	for changed := true; changed; {
		changed = false
		for dev := range out {
			if master := masters[dev]; master != "" && !out[master] {
				out[master] = true
				changed = true
			}
		}
	}
	return out
}

// protectedPorts reports which of the requested ports carry management traffic,
// directly or through a master device above them.
func (m *Manager) protectedPorts(ctx context.Context, ports []string) []string {
	mgmt := m.managementSet(ctx)
	var hit []string
	for _, port := range ports {
		if mgmt[port] {
			hit = append(hit, port)
		}
	}
	return hit
}

// ManagementPorts exposes the same answer to the API: the panel shows which
// interfaces it refuses to hand to a bond without an explicit override.
func (m *Manager) ManagementPorts(ctx context.Context) []string {
	set := m.managementSet(ctx)
	out := make([]string, 0, len(set))
	for name := range set {
		if name == "lo" {
			continue
		}
		out = append(out, name)
	}
	return out
}
