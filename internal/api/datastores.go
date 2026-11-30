package api

import (
	"context"
	"fmt"
	"net/http"

	"atom-virt/internal/helper"
	"atom-virt/internal/storage"
)

// datastoreView adds what the store knows and the storage manager does not:
// how many VMs keep their disks here.
type datastoreView struct {
	storage.Status
	VMs int `json:"vms"`
}

func (s *Server) routeDatastores(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			s.handleListDatastores(w, r)
		case http.MethodPost:
			s.handleCreateDatastore(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case 2:
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, "DELETE")
			return
		}
		s.handleDeleteDatastore(w, r, seg[1])
	case 3:
		if seg[2] != "attach" {
			writeError(w, http.StatusNotFound, "not_found", "unknown datastore action")
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleAttachDatastore(w, r, seg[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// handleAttachDatastore reconnects a datastore whose array came back after the
// host had already started. Without it the only way back is a restart.
func (s *Server) handleAttachDatastore(w http.ResponseWriter, r *http.Request, name string) {
	cfg, ok := s.st.GetDatastore(name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "datastore %s does not exist", name)
		return
	}
	task := s.startTask(r, "datastore.attach", name)
	status, err := s.attachDatastore(r.Context(), cfg)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, datastoreView{Status: status})
}

func (s *Server) handleListDatastores(w http.ResponseWriter, r *http.Request) {
	cfgs := s.st.ListDatastores()
	counts := make(map[string]int)
	for _, vm := range s.st.ListVMs() {
		counts[vm.Datastore]++
	}

	out := make([]datastoreView, 0, len(cfgs))
	for _, c := range cfgs {
		out = append(out, datastoreView{
			Status: s.ds.Status(r.Context(), c),
			VMs:    counts[c.Name],
		})
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"datastores": out})
}

type createDatastoreRequest struct {
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	Path         string `json:"path"`
	Portal       string `json:"portal"`
	Target       string `json:"target"`
	LUN          int    `json:"lun"`
	WWID         string `json:"wwid"`
	RequireMount bool   `json:"require_mount"`
}

// helperAvailable reports whether the privileged service is listening.
func (s *Server) helperAvailable() bool {
	return s.helper != nil && s.helper.Available()
}

// attachDatastore attaches through the privileged helper when it is running,
// and otherwise through the manager - which only works for a service that has
// real root, not merely CAP_NET_ADMIN.
func (s *Server) attachDatastore(ctx context.Context, cfg storage.Config) (storage.Status, error) {
	if cfg.Kind == storage.KindISCSI && s.helperAvailable() {
		mount := cfg.Path
		if mount == "" {
			mount = storage.DefaultMountPoint(s.cfg.DataDir, cfg.Name)
		}
		if err := s.helper.Call(ctx, helper.Request{
			Op:     helper.OpISCSIAttach,
			Portal: cfg.Portal,
			Target: cfg.Target,
			LUN:    cfg.LUN,
			Mount:  mount,
		}); err != nil {
			return storage.Status{}, err
		}
		// The helper did the privileged part; the manager just reports state.
		return s.ds.Status(ctx, cfg), nil
	}
	if cfg.Kind == storage.KindISCSI && !s.cfg.Privileged {
		return storage.Status{}, fmt.Errorf("%w: подключение iSCSI требует помощника или root", storage.ErrInvalid)
	}
	return s.ds.Attach(ctx, cfg)
}

// detachDatastore is the counterpart: umount and logout need root as well.
func (s *Server) detachDatastore(ctx context.Context, cfg storage.Config) error {
	if cfg.Kind == storage.KindISCSI && s.helperAvailable() {
		return s.helper.Call(ctx, helper.Request{
			Op:     helper.OpISCSIDetach,
			Portal: cfg.Portal,
			Target: cfg.Target,
			Mount:  cfg.Path,
		})
	}
	return s.ds.Detach(ctx, cfg)
}

func (s *Server) handleCreateDatastore(w http.ResponseWriter, r *http.Request) {
	var req createDatastoreRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if req.Kind == "" {
		req.Kind = storage.KindISCSI
	}
	// Attaching an iSCSI LUN runs iscsiadm and mounts a filesystem: root-only.
	// The privileged helper does exactly that, so with it running the panel can
	// attach a LUN itself; without it the operator is told what to do instead.
	if req.Kind == storage.KindISCSI && !s.cfg.Privileged && !s.helperAvailable() {
		s.failf(w, http.StatusNotImplemented, "not_implemented",
			"подключение iSCSI требует либо привилегированного помощника (atom-virt-helper), "+
				"либо ручного подключения LUN средствами ОС с регистрацией каталога как datastore типа dir")
		return
	}
	if req.Kind == storage.KindISCSI && req.Path == "" {
		req.Path = storage.DefaultMountPoint(s.cfg.DataDir, req.Name)
	}

	// A directory datastore becomes a place where QEMU must be able to read and
	// write, so the ACL is applied as soon as it exists.
	if req.Kind == storage.KindDir && req.Path != "" {
		_ = storage.EnsureQEMUAccess(r.Context(), s.backupRun, req.Path)
	}

	cfg := storage.Config{
		Name:         req.Name,
		Kind:         req.Kind,
		Path:         req.Path,
		Portal:       req.Portal,
		Target:       req.Target,
		LUN:          req.LUN,
		WWID:         req.WWID,
		RequireMount: req.RequireMount,
	}
	if err := cfg.Validate(); err != nil {
		s.fail(w, err)
		return
	}
	if _, ok := s.st.GetDatastore(cfg.Name); ok {
		s.failf(w, http.StatusConflict, "conflict", "datastore %s already exists", cfg.Name)
		return
	}

	task := s.startTask(r, "datastore.create", cfg.Name)
	status, err := s.attachDatastore(r.Context(), cfg)
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	if err := s.st.PutDatastore(cfg); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, datastoreView{Status: status})
}

func (s *Server) handleDeleteDatastore(w http.ResponseWriter, r *http.Request, name string) {
	cfg, ok := s.st.GetDatastore(name)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "datastore %s does not exist", name)
		return
	}
	if name == "local" {
		s.failf(w, http.StatusConflict, "conflict", "the built-in local datastore cannot be removed")
		return
	}
	for _, vm := range s.st.ListVMs() {
		if vm.Datastore == name {
			s.failf(w, http.StatusConflict, "conflict", "datastore %s holds the disks of vm %s", name, vm.Name)
			return
		}
	}

	task := s.startTask(r, "datastore.delete", name)
	if err := s.detachDatastore(r.Context(), cfg); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	if err := s.st.DeleteDatastore(name); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}
