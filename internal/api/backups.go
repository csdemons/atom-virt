package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"atom-virt/internal/backup"
	"atom-virt/internal/hostinfo"
	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// backupFileRE keeps the archive name a plain file name: no separators, no
// leading dot, no traversal.
var backupFileRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*\.tar$`)

func (s *Server) backupDir() string {
	if s.cfg.BackupDir != "" {
		return s.cfg.BackupDir
	}
	return filepath.Join(s.cfg.DataDir, "backups")
}

// backupTarget describes where archives go: a path an administrator chose,
// typically a mount point. Its free space is the number that matters before a
// 40 GiB disk is archived.
type backupTarget struct {
	Path       string `json:"path"`
	FreeBytes  uint64 `json:"free_bytes"`
	TotalBytes uint64 `json:"total_bytes"`
	Writable   bool   `json:"writable"`
	Message    string `json:"message,omitempty"`
}

func (s *Server) backupTargetInfo() backupTarget {
	dir := s.backupDir()
	target := backupTarget{Path: dir}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		target.Message = err.Error()
		return target
	}
	free, total, err := hostinfo.DiskUsage(dir)
	if err == nil {
		target.FreeBytes, target.TotalBytes = free, total
	}
	// Write a probe file rather than trusting the mode bits: an NFS mount can
	// be read-only or fail on the first write for reasons modes do not show.
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		target.Message = "каталог недоступен для записи: " + err.Error()
		return target
	}
	probe.Close()
	os.Remove(probe.Name())
	target.Writable = true
	return target
}

func qemuImgPath() string {
	if p := os.Getenv("ATOM_VIRT_QEMU_IMG"); p != "" {
		return p
	}
	return "qemu-img"
}

func (s *Server) routeBackups(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		s.handleListBackups(w, r)
	case 2:
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, "DELETE")
			return
		}
		s.handleDeleteBackup(w, r, seg[1])
	case 3:
		switch seg[2] {
		case "restore":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, "POST")
				return
			}
			s.handleRestoreBackup(w, r, seg[1])
		case "verify":
			s.routeVerify(w, r, seg)
		default:
			writeError(w, http.StatusNotFound, "not_found", "unknown backup action")
		}
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func (s *Server) handleListBackups(w http.ResponseWriter, r *http.Request) {
	archives, err := backup.List(s.backupDir())
	if err != nil {
		s.fail(w, err)
		return
	}
	if archives == nil {
		archives = []backup.Archive{}
	}
	// Verification results live in a sidecar index, so they survive a restart
	// and do not require opening every archive to show.
	idx := backup.LoadIndex(s.backupDir())
	for i := range archives {
		if v, ok := idx[archives[i].File]; ok {
			at, verified := v.At, v.OK
			archives[i].VerifiedAt = &at
			archives[i].VerifyOK = &verified
			archives[i].VerifyMessage = v.Message
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"backups": archives,
		"target":  s.backupTargetInfo(),
	})
}

// backupVM archives one machine. It is shared by the HTTP handler and the
// scheduler, so both take exactly the same checks.
func (s *Server) backupVM(ctx context.Context, name, actor string) (backup.Archive, error) {
	if err := s.ensureDatastore(ctx, name); err != nil {
		return backup.Archive{}, err
	}
	d, err := s.hv.Get(ctx, name)
	if err != nil {
		return backup.Archive{}, err
	}
	if d.State == virt.StateRunning {
		return backup.Archive{}, fmt.Errorf("%w: остановите %s перед созданием копии", virt.ErrInvalidState, name)
	}

	vm, _ := s.st.GetVM(name)
	disk := vm.DiskPath
	if disk == "" && len(d.Disks) > 0 {
		disk = d.Disks[0].Path
	}
	if disk == "" {
		return backup.Archive{}, fmt.Errorf("%w: у машины %s нет диска", virt.ErrInvalid, name)
	}

	target := s.backupTargetInfo()
	if !target.Writable {
		return backup.Archive{}, fmt.Errorf("каталог копий %s недоступен для записи: %s", target.Path, target.Message)
	}

	network := ""
	if len(d.Interfaces) > 0 {
		network = d.Interfaces[0].Network
	}
	meta := backup.Meta{
		Name:        name,
		Template:    vm.Template,
		Description: vm.Description,
		MemoryMiB:   d.MemoryMiB,
		VCPUs:       d.VCPUs,
		Network:     network,
		DiskFormat:  "qcow2",
		Firmware:    d.Firmware,
		SecureBoot:  d.SecureBoot,
		TPM:         d.TPM,
		PinCPUs:     d.PinCPUs,
		HugePages:   d.HugePages,
		NUMANode:    d.NUMANode,
		SourceHost:  s.cfg.NodeName,
		Actor:       actor,
	}
	return backup.Create(ctx, s.backupRun, qemuImgPath(), disk, s.backupDir(), meta, time.Now())
}

// handleBackupVM writes one VM into an archive. The VM must be stopped: a disk
// copy of a running guest is the same gamble as cloning one.
func (s *Server) handleBackupVM(w http.ResponseWriter, r *http.Request, name string) {
	task := s.startTask(r, "vm.backup", name)
	archive, err := s.backupVM(r.Context(), name, PrincipalFrom(r.Context()).Name)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, archive)
}

func (s *Server) handleDeleteBackup(w http.ResponseWriter, r *http.Request, file string) {
	if !backupFileRE.MatchString(file) {
		s.failf(w, http.StatusBadRequest, "invalid", "недопустимое имя архива")
		return
	}
	task := s.startTask(r, "backup.delete", file)
	if err := backup.Delete(filepath.Join(s.backupDir(), file)); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}

// handleRestoreBackup extracts an archive into a datastore and defines the VM.
// publishNoClobber moves src to dst without ever replacing an existing file.
//
// Hard links are the only primitive used here: link(2) is atomic and fails with
// EEXIST when dst appears, so there is no window in which a file created by
// someone else could be overwritten. Filesystems without hard links get an
// explicit error instead of a Stat→Rename fallback, because that fallback is
// exactly the race this function exists to remove.
func publishNoClobber(src, dst string) error {
	err := os.Link(src, dst)
	if err == nil {
		return os.Remove(src)
	}
	if errors.Is(err, os.ErrExist) {
		return os.ErrExist
	}
	return fmt.Errorf("датастор не поддерживает атомарную публикацию без перезаписи "+
		"(нужны hard links): %w", err)
}

func (s *Server) handleRestoreBackup(w http.ResponseWriter, r *http.Request, file string) {
	if !backupFileRE.MatchString(file) {
		s.failf(w, http.StatusBadRequest, "invalid", "недопустимое имя архива")
		return
	}

	var req struct {
		Name      string `json:"name"`
		Datastore string `json:"datastore"`
		Network   string `json:"network"`
	}
	if r.ContentLength != 0 {
		if err := decodeJSON(r, &req); err != nil {
			s.fail(w, err)
			return
		}
	}

	name := req.Name
	if name == "" {
		// The archive name is <vm>-<stamp>.tar; a restore defaults to a new
		// name so it never collides with the VM it came from.
		base := strings.TrimSuffix(file, ".tar")
		const suffix = len("-20060102-150405.000000")
		if len(base) > suffix {
			base = base[:len(base)-suffix]
		}
		name = base + "-restored"
	}
	if !virt.NamePattern.MatchString(name) {
		s.failf(w, http.StatusBadRequest, "invalid", "имя должно соответствовать %s", virt.NamePattern)
		return
	}
	if _, ok := s.st.GetVM(name); ok {
		s.fail(w, fmt.Errorf("%w: vm %s", virt.ErrAlreadyExists, name))
		return
	}
	// state.json is not the authoritative list of machines: a domain can be
	// defined in libvirt with no metadata (made by hand, or after the metadata
	// file was lost). Restoring over it would overwrite a live disk.
	if _, err := s.hv.Get(r.Context(), name); err == nil {
		s.failf(w, http.StatusConflict, "invalid_state", "домен %s уже существует в libvirt", name)
		return
	} else if !errors.Is(err, virt.ErrNotFound) {
		s.fail(w, err)
		return
	}

	dsName := req.Datastore
	if dsName == "" {
		dsName = "local"
	}
	dsCfg, ok := s.st.GetDatastore(dsName)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "датастор %q не существует", dsName)
		return
	}
	if st := s.ds.Status(r.Context(), dsCfg); !st.Active {
		s.failf(w, http.StatusConflict, "invalid_state", "датастор %s не подключён", dsName)
		return
	}

	target := filepath.Join(dsCfg.Path, name+".qcow2")
	// A disk file may exist without a VM record. It is not ours to overwrite.
	if _, err := os.Stat(target); err == nil {
		s.failf(w, http.StatusConflict, "invalid_state", "файл %s уже существует", target)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		s.fail(w, err)
		return
	}

	task := s.startTask(r, "backup.restore", file)

	// Unpack next to the target and publish it atomically: a restore that fails
	// halfway must leave the datastore exactly as it was.
	tmp, err := os.CreateTemp(dsCfg.Path, ".restore-*.partial")
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpName)

	meta, err := backup.Extract(r.Context(), filepath.Join(s.backupDir(), file), tmpName)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	if err := publishNoClobber(tmpName, target); err != nil {
		s.finishTask(task, err)
		if errors.Is(err, os.ErrExist) {
			s.failf(w, http.StatusConflict, "invalid_state", "файл %s уже существует", target)
			return
		}
		s.fail(w, err)
		return
	}

	network := req.Network
	if network == "" {
		network = meta.Network
	}
	if network == "" {
		network = "default"
	}

	d, err := s.hv.DefineExisting(r.Context(), virt.Spec{
		Name:       name,
		MemoryMiB:  meta.MemoryMiB,
		VCPUs:      meta.VCPUs,
		DiskPath:   target,
		DiskFormat: "qcow2",
		Network:    network,
		Firmware:   meta.Firmware,
		SecureBoot: meta.SecureBoot,
		TPM:        meta.TPM,
		PinCPUs:    meta.PinCPUs,
		HugePages:  meta.HugePages,
		NUMANode:   meta.NUMANode,
	})
	if err != nil {
		// target was created by us on the line above, so removing it is safe and
		// puts the host back exactly where it started.
		_ = os.Remove(target)
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	record := store.VM{
		Name:        name,
		Template:    meta.Template,
		Description: meta.Description,
		MemoryMiB:   meta.MemoryMiB,
		VCPUs:       meta.VCPUs,
		Datastore:   dsName,
		DiskPath:    target,
		DiskFormat:  "qcow2",
		Firmware:    meta.Firmware,
		SecureBoot:  meta.SecureBoot,
		TPM:         meta.TPM,
		PinCPUs:     meta.PinCPUs,
		HugePages:   meta.HugePages,
		NUMANode:    meta.NUMANode,
		CreatedAt:   time.Now().UTC(),
	}
	if err := s.st.PutVM(record); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, mergeView(record, &d))
}
