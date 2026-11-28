package api

import (
	"context"
	"net/http"
	"path/filepath"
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

// handleUpdateApply installs the newest release. It needs root, and it restarts
// the service, so it answers before doing the work and the result lands in the
// task log.
func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	if s.updater == nil {
		s.failf(w, http.StatusNotImplemented, "not_implemented", "проверка обновлений не настроена")
		return
	}
	if !s.cfg.Privileged {
		s.failf(w, http.StatusNotImplemented, "not_implemented",
			"установка обновления требует прав root: запустите "+
				"`atom-virt -update` на хосте или перезапустите сервис с привилегиями")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	rel, err := s.updater.Latest(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	if update.Compare(rel.Tag, s.cfg.Version) <= 0 {
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"updated": false, "current": s.cfg.Version, "message": "установлена последняя версия",
		})
		return
	}
	asset, err := update.PickDeb(rel)
	if err != nil {
		s.fail(w, err)
		return
	}

	task := s.startTaskAs(PrincipalFrom(r.Context()).Name, "update.install", update.Version(rel.Tag))
	dir := filepath.Join(s.cfg.DataDir, "updates")
	client := s.updater

	// The download and dpkg run outside the request: the request would be cut
	// when the service restarts, and the operator still needs the outcome.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()

		path, err := client.Download(ctx, asset, dir)
		if err != nil {
			s.finishTask(task, err)
			return
		}
		if err := update.Install(ctx, s.updateRunner, path); err != nil {
			s.finishTask(task, err)
			return
		}
		s.finishTask(task, nil)
	}()

	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"updated": true, "from": s.cfg.Version, "to": update.Version(rel.Tag),
		"message": "обновление скачивается и устанавливается; сервис перезапустится",
	})
}
