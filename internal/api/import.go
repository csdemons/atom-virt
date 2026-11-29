package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// importableExt lists what qemu-img can read. VMware gives VMDK (often split
// into -s001, -s002 files - qemu reads the descriptor and follows them).
var importableExt = map[string]bool{
	".vmdk": true, ".vhd": true, ".vhdx": true, ".vdi": true,
	".qcow2": true, ".qcow": true, ".raw": true, ".img": true,
}

type importVMRequest struct {
	Name      string `json:"name"`
	Source    string `json:"source"` // path on the host to a VMDK/RAW/qcow2
	Datastore string `json:"datastore"`
	MemoryMiB int    `json:"memory_mib"`
	VCPUs     int    `json:"vcpus"`
	Network   string `json:"network"`
	Firmware  string `json:"firmware"`
	// Verify boots the imported machine once in isolation before handing it
	// over: a VMDK that converts but does not boot is a migration that fails at
	// the worst possible moment.
	Verify bool `json:"verify"`
}

// handleImportVM turns an existing disk image into a machine.
func (s *Server) handleImportVM(w http.ResponseWriter, r *http.Request) {
	s.importVM(w, r, false)
}

// importVM is the body shared by the synchronous call and the background job.
func (s *Server) importVM(w http.ResponseWriter, r *http.Request, background bool) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if err := s.maintenanceBlocks(); err != nil {
		s.fail(w, err)
		return
	}
	if !background && wantsAsync(r) {
		// The request body is read by the handler; clone it so the background
		// call sees the same JSON.
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.runAsync(w, r, "vm.import", "import", func(w http.ResponseWriter, r *http.Request) {
			r.Body = io.NopCloser(bytes.NewReader(body))
			s.importVM(w, r, true)
		})
		return
	}
	var req importVMRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if !virt.NamePattern.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid", "имя должно соответствовать %s", virt.NamePattern)
		return
	}
	src := strings.TrimSpace(req.Source)
	info, err := os.Stat(src)
	if err != nil || info.IsDir() {
		s.failf(w, http.StatusBadRequest, "invalid", "исходный образ %s недоступен", src)
		return
	}
	if !importableExt[strings.ToLower(filepath.Ext(src))] {
		s.failf(w, http.StatusBadRequest, "invalid",
			"поддерживаются VMDK, VHD/VHDX, VDI, qcow2 и raw")
		return
	}
	if _, ok := s.st.GetVM(req.Name); ok {
		s.fail(w, fmt.Errorf("%w: vm %s", virt.ErrAlreadyExists, req.Name))
		return
	}
	if _, err := s.hv.Get(r.Context(), req.Name); err == nil {
		s.failf(w, http.StatusConflict, "invalid_state", "домен %s уже существует в libvirt", req.Name)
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
		s.failf(w, http.StatusConflict, "invalid_state", "датастор %s недоступен", dsName)
		return
	}

	target := filepath.Join(dsCfg.Path, req.Name+".qcow2")
	if _, err := os.Stat(target); err == nil {
		s.failf(w, http.StatusConflict, "invalid_state", "файл %s уже существует", target)
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		s.fail(w, err)
		return
	}

	memory := req.MemoryMiB
	if memory == 0 {
		memory = 2048
	}
	vcpus := req.VCPUs
	if vcpus == 0 {
		vcpus = 2
	}
	network := req.Network
	if network == "" {
		network = "default"
	}
	firmware := req.Firmware
	if firmware == "" {
		firmware = virt.FirmwareBIOS
	}

	task := s.startTask(r, "vm.import", req.Name)

	tmp, err := os.CreateTemp(dsCfg.Path, ".import-*.partial")
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	tmpName := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpName)

	// -c compresses: a VMDK from VMware is usually thin and converts much
	// smaller, which matters on a SAN.
	if out, err := s.backupRun.Run(r.Context(), qemuImgPath(),
		"convert", "-c", "-O", "qcow2", src, tmpName); err != nil {
		s.finishTask(task, err)
		s.fail(w, fmt.Errorf("конвертация %s: %v: %s", filepath.Base(src), err, strings.TrimSpace(string(out))))
		return
	}
	if err := publishNoClobber(tmpName, target); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	spec := virt.Spec{
		Name:       req.Name,
		MemoryMiB:  memory,
		VCPUs:      vcpus,
		DiskPath:   target,
		DiskFormat: "qcow2",
		Network:    network,
		Firmware:   firmware,
	}

	if err := s.attachVMState(&spec, req.Name); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	// Verification defines the machine without a network card first, boots it,
	// waits, stops it, and only then attaches the real network. The imported
	// guest never appears on the production network before it is known good.
	if req.Verify {
		probe := spec
		probe.NoNetwork = true
		if _, err := s.hv.DefineExisting(r.Context(), probe); err != nil {
			_ = os.Remove(target)
			s.finishTask(task, err)
			s.fail(w, err)
			return
		}
		booted := s.bootOnce(r.Context(), req.Name)
		_ = s.hv.Stop(context.Background(), req.Name)
		if !booted.ok {
			_ = s.hv.Undefine(r.Context(), req.Name, true)
			_ = os.Remove(target)
			s.finishTask(task, errors.New(booted.message))
			s.failf(w, http.StatusConflict, "invalid_state", "импорт не прошёл проверку: %s", booted.message)
			return
		}
		if _, err := s.hv.Update(r.Context(), spec); err != nil {
			_ = s.hv.Undefine(r.Context(), req.Name, true)
			_ = os.Remove(target)
			s.finishTask(task, err)
			s.fail(w, err)
			return
		}
	} else {
		if _, err := s.hv.DefineExisting(r.Context(), spec); err != nil {
			_ = os.Remove(target)
			s.finishTask(task, err)
			s.fail(w, err)
			return
		}
	}

	record := store.VM{
		Name:       req.Name,
		MemoryMiB:  memory,
		VCPUs:      vcpus,
		Datastore:  dsName,
		DiskPath:   target,
		DiskFormat: "qcow2",
		Firmware:   firmware,
		CreatedAt:  time.Now().UTC(),
	}
	if err := s.st.PutVM(record); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	d, _ := s.hv.Get(r.Context(), req.Name)
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, mergeView(record, &d))
}

type bootResult struct {
	ok      bool
	message string
}

// bootOnce starts a machine and waits for it to prove it is alive: running, and
// if the guest runs the agent, answering on it.
func (s *Server) bootOnce(ctx context.Context, name string) bootResult {
	if err := s.hv.Start(ctx, name); err != nil {
		return bootResult{message: "запуск: " + err.Error()}
	}

	wait := s.verifyBootWait
	if wait <= 0 {
		wait = defaultVerifyBootWait
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return bootResult{message: "проверка прервана"}
		case <-time.After(500 * time.Millisecond):
		}
		if ag, ok := s.hv.(virt.Agenter); ok {
			if _, err := ag.AgentInfo(ctx, name); err == nil {
				return bootResult{ok: true, message: "гость ответил по агенту"}
			}
		}
	}

	d, err := s.hv.Get(ctx, name)
	if err != nil {
		return bootResult{message: "состояние: " + err.Error()}
	}
	if d.State != virt.StateRunning {
		return bootResult{message: "машина не осталась в работе: " + string(d.State)}
	}
	return bootResult{ok: true, message: "машина запущена; агент не ответил"}
}

// handleResizeVM grows the boot disk of a shut-off machine.
func (s *Server) handleResizeVM(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		SizeGiB int `json:"size_gib"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.SizeGiB < 1 || req.SizeGiB > 65536 {
		s.failf(w, http.StatusBadRequest, "invalid", "размер от 1 до 65536 ГиБ")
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
			"расширение диска требует выключенной машины (сейчас %s)", d.State)
		return
	}
	if len(d.Disks) == 0 {
		s.failf(w, http.StatusConflict, "invalid_state", "у машины %s нет диска", name)
		return
	}

	task := s.startTask(r, "vm.resize", name)
	// qemu-img refuses to shrink without --shrink, so a smaller size is an
	// error from the tool rather than a silent truncation.
	if out, err := s.backupRun.Run(r.Context(), qemuImgPath(),
		"resize", d.Disks[0].Path, fmt.Sprintf("%dG", req.SizeGiB)); err != nil {
		s.finishTask(task, err)
		s.failf(w, http.StatusConflict, "invalid_state", "изменить размер: %v: %s",
			err, strings.TrimSpace(string(out)))
		return
	}
	s.finishTask(task, nil)

	updated, _ := s.hv.Get(r.Context(), name)
	vm, _ := s.st.GetVM(name)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"vm":       mergeView(vm, &updated),
		"size_gib": req.SizeGiB,
		"note":     "гостю нужно расширить файловую систему: в Linux — growpart и resize2fs/xfs_growfs",
	})
}
