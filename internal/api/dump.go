package api

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"atom-virt/internal/virt"
)

// handleDumpVM writes the guest's memory to a file for analysis.
//
// A dump is taken on a running machine, which means it pauses nothing: the guest
// keeps running while its memory is copied. That is the honest trade - a live
// dump is not a crash-consistent image.
func (s *Server) handleDumpVM(w http.ResponseWriter, r *http.Request, name string) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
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
			"дамп памяти снимается только с работающей машины %s", name)
		return
	}

	dir := filepath.Join(s.cfg.DataDir, "dumps")
	path := filepath.Join(dir, fmt.Sprintf("%s-%d.dump", name, time.Now().Unix()))

	task := s.startTask(r, "vm.dump", name)
	if err := s.hv.DumpMemory(r.Context(), name, path); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)

	size := int64(0)
	if st, err := os.Stat(path); err == nil {
		size = st.Size()
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"file":    filepath.Base(path),
		"path":    path,
		"size":    size,
		"message": "дамп памяти снят с работающей машины: он не согласован, как в момент падения",
	})
}
