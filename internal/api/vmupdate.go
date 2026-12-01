package api

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// updateVMRequest replaces the editable part of a machine's configuration. The
// boot disk and the primary network card keep their paths and MAC; everything
// here is what an operator changes after the machine exists.
type updateVMRequest struct {
	MemoryMiB int    `json:"memory_mib"`
	VCPUs     int    `json:"vcpus"`
	ISO       string `json:"iso"` // empty detaches the CD-ROM
	// Pointers distinguish "not mentioned" from "remove everything": a nil slice
	// keeps the devices the machine already has, an empty one detaches all.
	ExtraDisks      *[]extraDisk      `json:"extra_disks"`
	ExtraInterfaces *[]extraInterface `json:"extra_interfaces"`
	// PCI is the passthrough list: nil keeps what the machine has, an explicit
	// list replaces it, an empty list detaches everything.
	PCI *[]string `json:"pci"`
	// Resource caps; zero removes the cap.
	CPUQuotaPercent int `json:"cpu_quota_percent"`
	MemHardLimitMiB int `json:"mem_hard_limit_mib"`
	// NICs replaces every network card, primary included; nil keeps them as they
	// are and an empty list detaches all of them.
	NICs *[]extraInterface `json:"nics"`
}

type extraDisk struct {
	Path    string `json:"path"`     // existing image, or empty to create one
	SizeGiB int    `json:"size_gib"` // used only when Path is empty
	Target  string `json:"target"`
}

type extraInterface struct {
	Network string `json:"network"`
	Bridge  string `json:"bridge"`
	MAC     string `json:"mac"`
}

// nextDataDiskPath returns the first free "<vm>-dataN.qcow2" in the datastore.
func (s *Server) nextDataDiskPath(vm store.VM, name string) string {
	dir := s.datastoreDir(vm)
	for i := 1; i < 100; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s-data%d.qcow2", name, i))
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return path
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s-data%d.qcow2", name, time.Now().Unix()))
}

// handleUpdateVM redefines a shut-off machine: CPU, memory, ISO, data disks and
// extra network cards.
func (s *Server) handleUpdateVM(w http.ResponseWriter, r *http.Request, name string) {
	var req updateVMRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.ensureDatastore(r.Context(), name); err != nil {
		s.fail(w, err)
		return
	}

	d, err := s.hv.Get(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}
	if d.State != virt.StateShutoff {
		s.failf(w, http.StatusConflict, "invalid_state",
			"изменение конфигурации %s требует выключенной машины (сейчас %s)", name, d.State)
		return
	}
	if len(d.Disks) == 0 {
		s.failf(w, http.StatusConflict, "invalid_state", "у машины %s нет диска", name)
		return
	}

	memory := req.MemoryMiB
	if memory == 0 {
		memory = d.MemoryMiB
	}
	if memory < 128 || memory > 1<<20 {
		s.failf(w, http.StatusBadRequest, "invalid", "память от 128 МиБ до 1 ТиБ")
		return
	}
	vcpus := req.VCPUs
	if vcpus == 0 {
		vcpus = d.VCPUs
	}
	if vcpus < 1 || vcpus > 128 {
		s.failf(w, http.StatusBadRequest, "invalid", "vCPU от 1 до 128")
		return
	}

	iso := s.resolveISO(strings.TrimSpace(req.ISO))
	if iso != "" {
		info, statErr := os.Stat(iso)
		if statErr != nil || info.IsDir() {
			s.failf(w, http.StatusBadRequest, "invalid", "ISO %s недоступен", iso)
			return
		}
	}

	vm, _ := s.st.GetVM(name)
	spec := virt.Spec{
		Name:            name,
		MemoryMiB:       memory,
		VCPUs:           vcpus,
		DiskPath:        d.Disks[0].Path,
		DiskFormat:      d.Disks[0].Format,
		ISO:             iso,
		Firmware:        d.Firmware,
		SecureBoot:      d.SecureBoot,
		TPM:             d.TPM,
		PinCPUs:         d.PinCPUs,
		HugePages:       d.HugePages,
		NUMANode:        d.NUMANode,
		CPUQuotaPercent: req.CPUQuotaPercent,
		MemHardLimitMiB: req.MemHardLimitMiB,
	}
	if spec.DiskFormat == "" {
		spec.DiskFormat = "qcow2"
	}
	if len(d.Interfaces) > 0 {
		spec.Network = d.Interfaces[0].Network
		spec.Bridge = d.Interfaces[0].Bridge
		spec.MAC = d.Interfaces[0].MAC
	}

	// Without an explicit list the machine keeps the devices it already has:
	// changing memory must not quietly detach a data disk.
	if req.ExtraDisks == nil {
		if len(d.Disks) > 1 {
			spec.ExtraDisks = append(spec.ExtraDisks, d.Disks[1:]...)
		}
	} else {
		for _, disk := range *req.ExtraDisks {
			path := strings.TrimSpace(disk.Path)
			if path == "" {
				if disk.SizeGiB < 1 || disk.SizeGiB > 65536 {
					s.failf(w, http.StatusBadRequest, "invalid", "размер диска от 1 до 65536 ГиБ")
					return
				}
				// The next free name, not the index in this request: a list that
				// already contains data2 must not try to create data2 again.
				path = s.nextDataDiskPath(vm, name)
				if out, runErr := s.backupRun.Run(r.Context(), qemuImgPath(), "create",
					"-f", "qcow2", path, fmt.Sprintf("%dG", disk.SizeGiB)); runErr != nil {
					s.fail(w, fmt.Errorf("создать диск %s: %v: %s", path, runErr, strings.TrimSpace(string(out))))
					return
				}
			} else if _, statErr := os.Stat(path); statErr != nil {
				s.failf(w, http.StatusBadRequest, "invalid", "диск %s недоступен", path)
				return
			}
			spec.ExtraDisks = append(spec.ExtraDisks, virt.Disk{
				Target: strings.TrimSpace(disk.Target),
				Path:   path,
				Format: "qcow2",
			})
		}
	}

	if req.PCI == nil {
		spec.HostDevices = d.HostDevices
	} else {
		if err := s.validatePCI(r.Context(), *req.PCI, name); err != nil {
			s.fail(w, err)
			return
		}
		spec.HostDevices = *req.PCI
	}

	if req.ExtraInterfaces == nil {
		if len(d.Interfaces) > 1 {
			spec.ExtraInterfaces = append(spec.ExtraInterfaces, d.Interfaces[1:]...)
		}
	} else {
		for _, nic := range *req.ExtraInterfaces {
			if nic.Network == "" && nic.Bridge == "" {
				s.failf(w, http.StatusBadRequest, "invalid", "у сетевой карты нужен network или bridge")
				return
			}
			if nic.Network != "" {
				if _, err := s.hv.GetNetwork(r.Context(), nic.Network); err != nil {
					s.failf(w, http.StatusBadRequest, "invalid", "сеть %q не существует", nic.Network)
					return
				}
			}
			spec.ExtraInterfaces = append(spec.ExtraInterfaces, virt.Interface{
				Network: nic.Network,
				Bridge:  nic.Bridge,
				MAC:     nic.MAC,
				Model:   "virtio",
			})
		}
	}

	// nics replaces the whole interface list, including the primary one. This is
	// how a machine moves to another VLAN without being recreated, and why the
	// first device keeps its MAC: the guest sees the same hardware.
	if req.NICs != nil {
		nics := *req.NICs
		for i := range nics {
			nics[i].Network = strings.TrimSpace(nics[i].Network)
			nics[i].Bridge = strings.TrimSpace(nics[i].Bridge)
			if nics[i].Network == "" && nics[i].Bridge == "" {
				s.failf(w, http.StatusBadRequest, "invalid",
					"у сетевой карты %d нужен network или bridge", i+1)
				return
			}
			if nics[i].Network != "" {
				if _, err := s.hv.GetNetwork(r.Context(), nics[i].Network); err != nil {
					s.failf(w, http.StatusBadRequest, "invalid", "сеть %q не существует", nics[i].Network)
					return
				}
			}
		}
		spec.ExtraInterfaces = nil
		if len(nics) == 0 {
			spec.Network, spec.Bridge, spec.MAC = "", "", ""
		} else {
			primary := nics[0]
			if primary.MAC == "" && len(d.Interfaces) > 0 {
				primary.MAC = d.Interfaces[0].MAC
			}
			spec.Network = primary.Network
			spec.Bridge = primary.Bridge
			spec.MAC = primary.MAC
			for _, nic := range nics[1:] {
				spec.ExtraInterfaces = append(spec.ExtraInterfaces, virt.Interface{
					Network: nic.Network,
					Bridge:  nic.Bridge,
					MAC:     nic.MAC,
					Model:   "virtio",
				})
			}
			// An extra card that did not name a MAC keeps the one it had, so the
			// guest's configuration does not shift under it.
			for i := 1; i < len(d.Interfaces) && i-1 < len(spec.ExtraInterfaces); i++ {
				if spec.ExtraInterfaces[i-1].MAC == "" {
					spec.ExtraInterfaces[i-1].MAC = d.Interfaces[i].MAC
				}
			}
		}
	}

	if err := s.attachVMState(&spec, name); err != nil {
		s.fail(w, err)
		return
	}

	task := s.startTask(r, "vm.update", name)
	updated, err := s.hv.Update(r.Context(), spec)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	// Keep the metadata in step; the domain XML stays the source of truth for
	// everything else.
	if vm.Name != "" {
		vm.MemoryMiB = memory
		vm.CPUQuotaPercent = req.CPUQuotaPercent
		vm.MemHardLimitMiB = req.MemHardLimitMiB
		vm.VCPUs = vcpus
		if putErr := s.st.PutVM(vm); putErr != nil {
			s.finishTask(task, putErr)
			s.fail(w, putErr)
			return
		}
	}

	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, mergeView(vm, &updated))
}

// datastoreDir returns where new images for this machine belong.
func (s *Server) datastoreDir(vm store.VM) string {
	if cfg, ok := s.st.GetDatastore(vm.Datastore); ok && cfg.Path != "" {
		return cfg.Path
	}
	return filepath.Join(s.cfg.DataDir, "disks")
}
