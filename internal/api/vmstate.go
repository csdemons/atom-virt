package api

import (
	"os"
	"path/filepath"

	"atom-virt/internal/virt"
)

// vmStatePath is where a machine's UEFI variables and vTPM state live.
//
// Keeping them under the data directory instead of libvirt's root-owned
// /var/lib/libvirt/{qemu/nvram,swtpm} is what makes them ordinary files: the
// panel can read them into a backup and write them back on restore without a
// privileged helper, and a BitLocker guest keeps its keys across the round trip.
func (s *Server) vmStatePath(name string) (nvram, tpm string) {
	dir := filepath.Join(s.cfg.DataDir, "vmstate", name)
	return filepath.Join(dir, "nvram.fd"), filepath.Join(dir, "tpm")
}

// attachVMState fills the spec with our paths and creates the directories.
func (s *Server) attachVMState(spec *virt.Spec, name string) error {
	if spec.Firmware == virt.FirmwareEFI || spec.SecureBoot {
		nvram, _ := s.vmStatePath(name)
		if err := os.MkdirAll(filepath.Dir(nvram), 0o755); err != nil {
			return err
		}
		spec.NVRAMPath = nvram
	}
	if spec.TPM {
		_, tpm := s.vmStatePath(name)
		if err := os.MkdirAll(tpm, 0o755); err != nil {
			return err
		}
		spec.TPMSourceDir = tpm
	}
	return nil
}

// stateFiles reports the existing state files of a machine, falling back to the
// libvirt-managed locations for machines defined before we owned them.
func (s *Server) stateFiles(name, uuid string) (nvram, tpm string) {
	ourNVRAM, ourTPM := s.vmStatePath(name)
	if _, err := os.Stat(ourNVRAM); err == nil {
		nvram = ourNVRAM
	} else if _, err := os.Stat(libvirtNVRAMPath(name)); err == nil {
		nvram = libvirtNVRAMPath(name)
	}
	if _, err := os.Stat(ourTPM); err == nil {
		tpm = ourTPM
	} else if dir := libvirtTPMDir(uuid); dir != "" {
		if _, err := os.Stat(dir); err == nil {
			tpm = dir
		}
	}
	return nvram, tpm
}
