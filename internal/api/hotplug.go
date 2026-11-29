package api

import (
	"net/http"

	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// headroom decides how far a machine may grow without a reboot. The ceiling is
// fixed when the domain is defined, so a machine created without headroom can
// never be hot-plugged - it has to be stopped and redefined.
func headroom(vcpus, memoryMiB int) (maxVCPUs, maxMemoryMiB int) {
	maxVCPUs = vcpus * 2
	if maxVCPUs > 64 {
		maxVCPUs = 64
	}
	if maxVCPUs < vcpus {
		maxVCPUs = vcpus
	}
	maxMemoryMiB = memoryMiB * 2
	if maxMemoryMiB > 1<<20 {
		maxMemoryMiB = 1 << 20
	}
	return maxVCPUs, maxMemoryMiB
}

// handleHotplug grows vCPU and memory of a running machine.
//
// Only increases are offered: memory can be returned with a balloon, but vCPU
// unplug needs guest cooperation that most images do not provide, and pretending
// otherwise would leave the panel disagreeing with reality.
func (s *Server) handleHotplug(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	var req struct {
		VCPUs     int `json:"vcpus"`
		MemoryMiB int `json:"memory_mib"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.maintenanceBlocks(); err != nil {
		s.fail(w, err)
		return
	}

	d, err := s.hv.Get(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}
	if d.State != virt.StateRunning {
		s.failf(w, http.StatusConflict, "invalid_state",
			"машина %s не работает: меняйте конфигурацию через PUT, пока она выключена", name)
		return
	}

	vcpus := d.VCPUs
	if req.VCPUs > 0 {
		if req.VCPUs < d.VCPUs {
			s.failf(w, http.StatusBadRequest, "invalid",
				"уменьшение vCPU не поддерживается: сейчас %d, запрошено %d", d.VCPUs, req.VCPUs)
			return
		}
		if d.MaxVCPUs > 0 && req.VCPUs > d.MaxVCPUs {
			s.failf(w, http.StatusBadRequest, "invalid",
				"потолок vCPU для этой машины — %d (задан при создании); больше без перезапуска нельзя", d.MaxVCPUs)
			return
		}
		if d.MaxVCPUs == 0 && req.VCPUs > d.VCPUs {
			s.failf(w, http.StatusConflict, "invalid_state",
				"у машины не задан запас vCPU: остановите её и задайте конфигурацию через PUT")
			return
		}
		vcpus = req.VCPUs
	}

	memory := d.MemoryMiB
	if req.MemoryMiB > 0 {
		if req.MemoryMiB < d.MemoryMiB {
			s.failf(w, http.StatusBadRequest, "invalid",
				"уменьшение памяти не поддерживается: сейчас %d МиБ, запрошено %d", d.MemoryMiB, req.MemoryMiB)
			return
		}
		if d.MaxMemoryMiB > 0 && req.MemoryMiB > d.MaxMemoryMiB {
			s.failf(w, http.StatusBadRequest, "invalid",
				"потолок памяти для этой машины — %d МиБ (задан при создании)", d.MaxMemoryMiB)
			return
		}
		if d.MaxMemoryMiB == 0 && req.MemoryMiB > d.MemoryMiB {
			s.failf(w, http.StatusConflict, "invalid_state",
				"у машины не задан запас памяти: остановите её и задайте конфигурацию через PUT")
			return
		}
		memory = req.MemoryMiB
	}

	if vcpus == d.VCPUs && memory == d.MemoryMiB {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"vm":      mergeView(storeVM(s, name), &d),
			"changed": false,
			"message": "изменений нет",
		})
		return
	}

	task := s.startTask(r, "vm.hotplug", name)
	updated, err := s.hv.SetResources(r.Context(), name, vcpus, memory)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	vm := storeVM(s, name)
	vm.VCPUs = updated.VCPUs
	vm.MemoryMiB = updated.MemoryMiB
	if vm.Name != "" {
		if putErr := s.st.PutVM(vm); putErr != nil {
			s.finishTask(task, putErr)
			s.fail(w, putErr)
			return
		}
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"vm":      mergeView(vm, &updated),
		"changed": true,
	})
}

// storeVM returns the metadata record or an empty one.
func storeVM(s *Server, name string) store.VM {
	vm, _ := s.st.GetVM(name)
	return vm
}
