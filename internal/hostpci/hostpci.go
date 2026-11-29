// Package hostpci reads the host's PCI inventory from sysfs.
//
// It exists for passthrough: before a device can be handed to a guest, the
// panel has to know it is there, what it is, and whether something already owns
// it. Everything here is plain file reading, so it can be tested against a
// fixture directory instead of a real machine.
package hostpci

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// DefaultRoot is where the kernel exposes PCI devices.
const DefaultRoot = "/sys/bus/pci/devices"

// Device is one PCI function.
type Device struct {
	Address    string `json:"address"` // 0000:01:00.0
	Vendor     string `json:"vendor"`  // 8086
	DeviceID   string `json:"device"`  // 1533
	Class      string `json:"class"`   // 020000
	ClassLabel string `json:"class_label,omitempty"`
	Driver     string `json:"driver,omitempty"`
	IOMMUGroup int    `json:"iommu_group,omitempty"`
	// Passthrough marks devices that are reasonable to hand over: a GPU or a
	// network card, not the CPU's own bridge.
	Passthrough bool `json:"passthrough"`
}

// List reads the inventory under root.
func List(root string) ([]Device, error) {
	if root == "" {
		root = DefaultRoot
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	out := make([]Device, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		address := entry.Name()
		if !ValidAddress(address) {
			continue
		}
		dir := filepath.Join(root, address)
		device := Device{
			Address:  address,
			Vendor:   cleanHex(readTrim(filepath.Join(dir, "vendor"))),
			DeviceID: cleanHex(readTrim(filepath.Join(dir, "device"))),
			Class:    cleanHex(readTrim(filepath.Join(dir, "class"))),
		}
		device.ClassLabel = classLabel(device.Class)
		if link, err := os.Readlink(filepath.Join(dir, "driver")); err == nil {
			device.Driver = filepath.Base(link)
		}
		if group, err := os.ReadFile(filepath.Join(dir, "iommu_group")); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(group))); err == nil {
				device.IOMMUGroup = n
			}
		}
		device.Passthrough = passthroughOK(device)
		out = append(out, device)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	return out, nil
}

// ValidAddress reports whether s looks like a PCI address (0000:01:00.0).
func ValidAddress(s string) bool {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return false
	}
	if len(parts[0]) != 4 || len(parts[1]) != 2 {
		return false
	}
	fn := strings.Split(parts[2], ".")
	return len(fn) == 2 && len(fn[0]) == 2 && len(fn[1]) == 1
}

// ParseAddress splits an address into the hex values libvirt wants.
func ParseAddress(s string) (domain, bus, slot, function string, err error) {
	if !ValidAddress(s) {
		return "", "", "", "", fmt.Errorf("%q is not a PCI address", s)
	}
	parts := strings.Split(s, ":")
	fn := strings.Split(parts[2], ".")
	return "0x" + strings.ToLower(parts[0]), "0x" + strings.ToLower(parts[1]),
		"0x" + strings.ToLower(fn[0]), "0x" + strings.ToLower(fn[1]), nil
}

func readTrim(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func cleanHex(v string) string {
	v = strings.TrimSpace(strings.ToLower(v))
	v = strings.TrimPrefix(v, "0x")
	return v
}

// classLabel turns the PCI class code into something an operator recognises.
func classLabel(class string) string {
	if len(class) < 4 {
		return ""
	}
	switch class[:4] {
	case "0300":
		return "VGA"
	case "0302":
		return "3D"
	case "0200":
		return "Ethernet"
	case "0280":
		return "Wi-Fi"
	case "0108":
		return "NVMe"
	case "0107":
		return "SAS"
	case "0c03":
		return "USB"
	case "0403":
		return "Audio"
	}
	return ""
}

// passthroughOK filters out devices that cannot usefully be handed over: host
// bridges, ISA bridges and the like bind the whole machine together.
func passthroughOK(d Device) bool {
	if len(d.Class) < 4 {
		return false
	}
	switch d.Class[:4] {
	case "0600", "0601", "0604", "0605", "0608": // host bridge, ISA, PCI bridge, ...
		return false
	}
	// A function without its own IOMMU group shares one with its siblings; the
	// panel reports the group and lets the operator decide.
	return true
}

// IOMMUEnabled reports whether the kernel exposes IOMMU groups at all.
func IOMMUEnabled(root string) bool {
	if root == "" {
		root = DefaultRoot
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() || !ValidAddress(entry.Name()) {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, entry.Name(), "iommu_group")); err == nil {
			return true
		}
	}
	return false
}
