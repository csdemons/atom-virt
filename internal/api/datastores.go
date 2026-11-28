package api

import (
	"net/http"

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
	status, err := s.ds.Attach(r.Context(), cfg)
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
	// A directory datastore is just a path and needs no privileges.
	if req.Kind == storage.KindISCSI && !s.cfg.Privileged {
		s.failf(w, http.StatusNotImplemented, "not_implemented",
			"подключение iSCSI требует прав root: подключите LUN средствами ОС "+
				"и укажите каталог как datastore типа dir")
		return
	}
	if req.Kind == storage.KindISCSI && req.Path == "" {
		req.Path = storage.DefaultMountPoint(s.cfg.DataDir, req.Name)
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
	status, err := s.ds.Attach(r.Context(), cfg)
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
	if err := s.ds.Detach(r.Context(), cfg); err != nil {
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
