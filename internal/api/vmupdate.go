package api

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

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

	iso := strings.TrimSpace(req.ISO)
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
		for i, disk := range *req.ExtraDisks {
			path := strings.TrimSpace(disk.Path)
			if path == "" {
				if disk.SizeGiB < 1 || disk.SizeGiB > 65536 {
					s.failf(w, http.StatusBadRequest, "invalid", "размер диска от 1 до 65536 ГиБ")
					return
				}
				path = filepath.Join(s.datastoreDir(vm), fmt.Sprintf("%s-data%d.qcow2", name, i+1))
				if _, statErr := os.Stat(path); statErr == nil {
					s.failf(w, http.StatusConflict, "invalid_state", "файл %s уже существует", path)
					return
				}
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
