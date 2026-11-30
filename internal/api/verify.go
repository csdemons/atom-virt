package api

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"atom-virt/internal/backup"
	"atom-virt/internal/virt"
)

// verifyBootWait is how long a restored copy is allowed to run before we call
// the restore good. It is a field so tests do not sleep.
const defaultVerifyBootWait = 10 * time.Second

// verifyArchive restores an archive into a throwaway directory, checks the disk
// and boots it under a temporary name, then removes everything.
//
// This is not a full functional test of the guest: it proves the archive opens,
// the image is structurally sound and the machine gets past the bootloader.
// That catches the failures that actually happen - truncated archive, corrupt
// qcow2, broken metadata.
func (s *Server) verifyArchive(ctx context.Context, file string, progress func(int, string)) (backup.Verification, error) {
	if progress == nil {
		progress = func(int, string) {}
	}
	started := time.Now()
	result := backup.Verification{At: started.UTC()}

	src := filepath.Join(s.backupDir(), file)
	if _, err := os.Stat(src); err != nil {
		return result, fmt.Errorf("%w: архив %s", virt.ErrNotFound, file)
	}

	// The temporary domain must be readable by the QEMU user. /tmp is exactly
	// where AppArmor and the qemu:///system account are denied, so the work
	// happens inside the data directory, in a subdirectory the daemon can reach.
	base := filepath.Join(s.cfg.DataDir, "verify")
	if err := os.MkdirAll(base, 0o755); err != nil {
		return result, fmt.Errorf("каталог проверки: %w", err)
	}
	progress(10, "распаковка")
	tmpDir, err := os.MkdirTemp(base, "job-")
	if err != nil {
		return result, fmt.Errorf("temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	payload, err := backup.Extract(ctx, src, tmpDir)
	if err != nil {
		result.Message = "распаковка: " + err.Error()
		return result, nil
	}
	meta := payload.Meta
	disk := payload.Disks[0]

	// Structural check on every disk: a backup with two disks is only good if
	// both of them open. Checking the first one and calling it a day was a hole.
	for i, path := range payload.Disks {
		progress(30, "проверка образов")
		if out, err := s.backupRun.Run(ctx, qemuImgPath(), "check", path); err != nil {
			result.Message = fmt.Sprintf("qemu-img check, диск %d: %s", i, strings.TrimSpace(string(out)))
			if result.Message == fmt.Sprintf("qemu-img check, диск %d: ", i) {
				result.Message = fmt.Sprintf("qemu-img check, диск %d: %v", i, err)
			}
			return result, nil
		}
	}

	name := fmt.Sprintf("verify-%d", time.Now().UnixNano())
	spec := virt.Spec{
		Name:       name,
		MemoryMiB:  512,
		VCPUs:      1,
		DiskPath:   disk,
		DiskFormat: "qcow2",
		// No interface at all: an old or untrusted copy must not appear on the
		// production network, where it could collide or spread something.
		NoNetwork: true,
		Firmware:  meta.Firmware,
	}
	// Every disk the archive carries is attached, otherwise a two-disk machine
	// "verifies" while its data disk is never opened by a guest.
	for i, path := range payload.Disks {
		if i == 0 {
			continue
		}
		spec.ExtraDisks = append(spec.ExtraDisks, virt.Disk{
			Target: fmt.Sprintf("vd%c", 'b'+i-1),
			Path:   path,
			Format: "qcow2",
		})
	}

	progress(50, "определение домена")
	d, err := s.hv.DefineExisting(ctx, spec)
	if err != nil {
		result.Message = "определение домена: " + err.Error()
		return result, nil
	}
	_ = d

	// Whatever happens next, the temporary machine must not survive.
	defer func() {
		_ = s.hv.Stop(ctx, name)
		_ = s.hv.Undefine(ctx, name, true)
	}()

	progress(60, "загрузка")
	if err := s.hv.Start(ctx, name); err != nil {
		result.Message = "запуск: " + err.Error()
		return result, nil
	}

	if s.verifyBootWait > 0 {
		select {
		case <-ctx.Done():
			result.Message = "проверка прервана"
			return result, nil
		case <-time.After(s.verifyBootWait):
		}
	}

	dom, err := s.hv.Get(ctx, name)
	if err != nil {
		result.Message = "состояние: " + err.Error()
		return result, nil
	}
	if dom.State != virt.StateRunning {
		result.Message = "машина не осталась в работе: " + string(dom.State)
		return result, nil
	}

	progress(85, "ожидание гостя")
	// A running domain is not a booted operating system. The guest agent is the
	// only proof that an OS actually came up, so a copy that starts but never
	// answers is NOT a verified copy - it is "started, unconfirmed".
	result.Started = true
	responded := false
	if ag, ok := s.hv.(virt.Agenter); ok && s.verifyBootWait > 0 {
		deadline := time.Now().Add(s.verifyBootWait)
		for time.Now().Before(deadline) {
			if _, err := ag.AgentInfo(ctx, name); err == nil {
				responded = true
				break
			}
			select {
			case <-ctx.Done():
				deadline = time.Time{}
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	result.GuestResponded = responded
	result.OK = responded
	if responded {
		result.Message = "восстановлена, гость ответил по агенту"
	} else {
		result.Message = "машина стартовала, но ОС не подтвердила загрузку " +
			"(qemu-guest-agent не установлен или не успел за " + s.verifyBootWait.String() + ")"
	}
	return result, nil
}

func (s *Server) routeVerify(w http.ResponseWriter, r *http.Request, seg []string) {
	if len(seg) != 3 || seg[2] != "verify" {
		writeError(w, http.StatusNotFound, "not_found", "unknown backup action")
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	s.handleVerifyBackup(w, r, seg[1])
}

func (s *Server) handleVerifyBackup(w http.ResponseWriter, r *http.Request, file string) {
	if !backupFileRE.MatchString(file) {
		s.failf(w, http.StatusBadRequest, "invalid", "недопустимое имя архива")
		return
	}

	task := s.startTask(r, "backup.verify", file)
	// The task shows which stage it is in: "распаковка" and "ожидание гостя" are
	// very different states, and a bare percentage cannot tell them apart.
	progress := func(percent int, stage string) {
		_ = s.st.UpdateTask(task.ID, percent, stage)
	}
	result, err := s.verifyArchive(r.Context(), file, progress)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	idx := backup.LoadIndex(s.backupDir())
	idx[file] = result
	if saveErr := idx.Save(s.backupDir()); saveErr != nil {
		// The verification itself stands; the record just did not persist.
		result.Message += " (результат не сохранён: " + saveErr.Error() + ")"
	}

	if !result.OK {
		s.finishTask(task, fmt.Errorf("%s", result.Message))
	} else {
		s.finishTask(task, nil)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"file":            file,
		"ok":              result.OK,
		"started":         result.Started,
		"message":         result.Message,
		"at":              result.At,
		"guest_responded": result.GuestResponded,
	})
}

// verifyIfScheduled runs after a schedule produced archives.
func (s *Server) verifyArchives(ctx context.Context, files []string) (checked, failed int, lastErr string) {
	for _, file := range files {
		result, err := s.verifyArchive(ctx, file, nil)
		checked++
		if err != nil || !result.OK {
			failed++
			if err != nil {
				lastErr = file + ": " + err.Error()
			} else {
				lastErr = file + ": " + result.Message
			}
		}
		idx := backup.LoadIndex(s.backupDir())
		idx[file] = result
		_ = idx.Save(s.backupDir())
	}
	return checked, failed, lastErr
}
