package api

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"atom-virt/internal/update"
)

// handleUpdateCheck reports whether a newer release exists. It is a read: any
// authenticated user may look, nobody is asked about installing from here.
func (s *Server) handleUpdateCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	if s.updater == nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"current":   s.cfg.Version,
			"available": false,
			"error":     "проверка обновлений не настроена",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	rel, err := s.updater.Latest(ctx)
	if err != nil {
		// A release feed that cannot be reached is not an error of the panel:
		// report it as data so the UI can stay quiet about it.
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"current":   s.cfg.Version,
			"available": false,
			"error":     err.Error(),
		})
		return
	}

	out := map[string]interface{}{
		"current":   s.cfg.Version,
		"latest":    update.Version(rel.Tag),
		"available": update.Compare(rel.Tag, s.cfg.Version) > 0,
		"url":       rel.URL,
		"notes":     rel.Body,
		"published": rel.PublishedAt,
	}
	if asset, err := update.PickDeb(rel); err == nil {
		out["asset"] = asset.Name
		out["size"] = asset.Size
	}
	writeJSON(w, http.StatusOK, out)
}

// handleUpdateApply answers POST /update.
//
// It deliberately refuses: a process cannot verify the version that replaces it.
// The panel would restart and have no way to say "the new version did not come
// up", let alone put the old binary back. `atom-virt -update` does exactly that,
// so the panel points at it instead of pretending to self-update.
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if s.updater == nil {
		s.failf(w, http.StatusNotImplemented, "not_implemented", "проверка обновлений не настроена")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	hint := ""
	if rel, err := s.updater.Latest(ctx); err == nil {
		hint = fmt.Sprintf(" Доступна версия %s (сейчас %s).", update.Version(rel.Tag), s.cfg.Version)
	}
	s.failf(w, http.StatusConflict, "invalid_state",
		"обновление выполняется на хосте командой `atom-virt -update`: она проверяет, что новая "+
			"версия отвечает, и сама возвращает предыдущую, если нет.%s", hint)
}
