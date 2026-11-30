package api

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"atom-virt/internal/hostinfo"
	"atom-virt/internal/storage"
	"atom-virt/internal/store"
	"atom-virt/internal/virt"
)

// vmView is the API representation of a VM: metadata from the store, state from
// the hypervisor. managed=false means the domain exists in libvirt but was not
// created through atom-virt (a leftover, or something defined by hand).
type vmView struct {
	store.VM
	State      virt.State       `json:"state"`
	UUID       string           `json:"uuid,omitempty"`
	Disks      []virt.Disk      `json:"disks,omitempty"`
	Interfaces []virt.Interface `json:"interfaces,omitempty"`
	ISO        string           `json:"iso,omitempty"`
	IP         string           `json:"ip,omitempty"`
	Console    *virt.Console    `json:"console,omitempty"`
	// HostDevices are PCI addresses passed through to this machine.
	HostDevices []string `json:"hostdevices,omitempty"`
	// MaxVCPUs and MaxMemoryMiB are the hot-plug ceilings declared at creation.
	MaxVCPUs     int `json:"max_vcpus,omitempty"`
	MaxMemoryMiB int `json:"max_memory_mib,omitempty"`
	// Run strategy and memory history come from store.VM (metadata), not from
	// here: redefining them would shadow the embedded fields. Only the live
	// number belongs to the domain.
	MemoryCurrentMiB int `json:"memory_current_mib,omitempty"`
	// Autostart comes from store.VM (the panel's boot policy), not from here:
	// redefining the field would shadow it and always report false.
	Managed bool `json:"managed"`
}

func mergeView(meta store.VM, d *virt.Domain) vmView {
	v := vmView{VM: meta, Managed: true, State: virt.StateUnknown}
	if d == nil {
		return v
	}
	v.State = d.State
	v.UUID = d.UUID
	v.Disks = d.Disks
	v.Interfaces = d.Interfaces
	v.ISO = d.ISO
	v.Firmware = d.Firmware
	v.SecureBoot = d.SecureBoot
	v.TPM = d.TPM
	v.PinCPUs = d.PinCPUs
	v.HugePages = d.HugePages
	v.NUMANode = d.NUMANode
	v.Console = d.Console
	v.HostDevices = d.HostDevices
	v.MaxVCPUs = d.MaxVCPUs
	v.MaxMemoryMiB = d.MaxMemoryMiB
	v.MemoryCurrentMiB = d.MemoryCurrentMiB
	// Autostart is deliberately NOT taken from the domain: the panel owns the
	// boot policy and keeps libvirt's own flag off, so the stored value is the
	// true one.
	return v
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"status":  "ok",
		"version": s.cfg.Version,
		"backend": s.hv.Name(),
		"node":    s.cfg.NodeName,
		"time":    time.Now().UTC(),
	})
}

func (s *Server) handleHost(w http.ResponseWriter, r *http.Request) {
	free, total, _ := hostinfo.DiskUsage(s.cfg.DataDir)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"name":             s.cfg.NodeName,
		"backend":          s.hv.Name(),
		"datastore":        s.cfg.DataDir,
		"disk_free_bytes":  free,
		"disk_total_bytes": total,
		"uptime_seconds":   int64(time.Since(s.started).Seconds()),
	})
}

func (s *Server) handleTasks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"tasks": s.st.ListTasks(limit)})
}

// routeTask handles /tasks/{id} and /tasks/{id}/cancel.
func (s *Server) routeTask(w http.ResponseWriter, r *http.Request, seg []string) {
	switch {
	case len(seg) == 2:
		s.handleTask(w, r, seg[1])
	case len(seg) == 3 && seg[2] == "cancel":
		s.handleTaskCancel(w, r, seg[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// --- VMs -------------------------------------------------------------------

func (s *Server) routeVMs(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			s.handleListVMs(w, r)
		case http.MethodPost:
			s.handleCreateVM(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case 2:
		name := seg[1]
		if name == "import" && r.Method == http.MethodPost {
			s.handleImportVM(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
			s.handleGetVM(w, r, name)
		case http.MethodPut:
			s.handleUpdateVM(w, r, name)
		case http.MethodDelete:
			s.handleDeleteVM(w, r, name)
		default:
			methodNotAllowed(w, "GET, PUT, DELETE")
		}
	case 3:
		name, action := seg[1], seg[2]
		switch action {
		case "start", "shutdown", "stop", "reboot":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, "POST")
				return
			}
			s.handleVMAction(w, r, name, action)
		case "clone":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, "POST")
				return
			}
			s.handleCloneVM(w, r, name)
		case "template":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, "POST")
				return
			}
			s.handleMakeTemplate(w, r, name)
		case "backup":
			if r.Method != http.MethodPost {
				methodNotAllowed(w, "POST")
				return
			}
			s.handleBackupVM(w, r, name)
		case "autostart":
			s.handleVMAutostart(w, r, name)
		case "dump":
			s.handleDumpVM(w, r, name)
		case "runstrategy":
			s.handleRunStrategy(w, r, name)
		case "hotplug":
			s.handleHotplug(w, r, name)
		case "resize":
			s.handleResizeVM(w, r, name)
		case "console":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, "GET")
				return
			}
			s.handleConsole(w, r, name)
		case "agent":
			if r.Method != http.MethodGet {
				methodNotAllowed(w, "GET")
				return
			}
			s.handleAgentInfo(w, r, name)
		case "snapshots":
			switch r.Method {
			case http.MethodGet:
				s.handleListSnapshots(w, r, name)
			case http.MethodPost:
				s.handleCreateSnapshot(w, r, name)
			default:
				methodNotAllowed(w, "GET, POST")
			}
		default:
			writeError(w, http.StatusNotFound, "not_found", "unknown vm action")
		}
	case 4:
		s.routeVMSub(w, r, seg[1], seg[2], seg[3])
	case 5:
		if seg[2] == "snapshots" && seg[4] == "revert" {
			if r.Method != http.MethodPost {
				methodNotAllowed(w, "POST")
				return
			}
			s.handleRevertSnapshot(w, r, seg[1], seg[3])
			return
		}
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// routeVMSub handles the four-segment endpoints: console/ws, agent/fsfreeze and
// snapshots/{name}.
func (s *Server) routeVMSub(w http.ResponseWriter, r *http.Request, name, area, action string) {
	switch {
	case area == "console" && action == "ws":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		s.handleConsoleWS(w, r, name)
	case area == "agent" && action == "fsfreeze":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, "POST")
			return
		}
		s.handleAgentFreeze(w, r, name)
	case area == "snapshots":
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, "DELETE")
			return
		}
		s.handleDeleteSnapshot(w, r, name, action)
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// vmAddresses returns the guest addresses from the latest metrics sample. The
// collector refreshes them every 30 seconds, so a request never waits on the
// agent.
func (s *Server) vmAddresses() map[string]string {
	out := make(map[string]string)
	if s.hub == nil {
		return out
	}
	sample, ok := s.hub.Last()
	if !ok {
		return out
	}
	for _, vm := range sample.VMs {
		if vm.IP != "" {
			out[vm.Name] = vm.IP
		}
	}
	return out
}

func (s *Server) handleListVMs(w http.ResponseWriter, r *http.Request) {
	doms, err := s.hv.List(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	byName := make(map[string]virt.Domain, len(doms))
	for _, d := range doms {
		byName[d.Name] = d
	}

	out := make([]vmView, 0, len(doms))
	seen := make(map[string]bool, len(doms))
	for _, meta := range s.st.ListVMs() {
		v := vmView{VM: meta, Managed: true, State: virt.StateUnknown}
		if d, ok := byName[meta.Name]; ok {
			dd := d
			v = mergeView(meta, &dd)
			seen[meta.Name] = true
		}
		out = append(out, v)
	}
	for _, d := range doms {
		if seen[d.Name] {
			continue
		}
		if _, ok := s.st.GetVM(d.Name); ok {
			continue
		}
		dd := d
		out = append(out, mergeView(store.VM{Name: d.Name}, &dd))
	}
	ips := s.vmAddresses()
	for i := range out {
		out[i].IP = ips[out[i].Name]
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	writeJSON(w, http.StatusOK, map[string]interface{}{"vms": out})
}

func (s *Server) handleGetVM(w http.ResponseWriter, r *http.Request, name string) {
	d, err := s.hv.Get(r.Context(), name)
	meta, ok := s.st.GetVM(name)
	ip := s.vmAddresses()[name]

	view := func(m store.VM, dom *virt.Domain) vmView {
		v := mergeView(m, dom)
		v.IP = ip
		return v
	}

	switch {
	case err == nil && ok:
		writeJSON(w, http.StatusOK, view(meta, &d))
	case err == nil:
		writeJSON(w, http.StatusOK, view(store.VM{Name: name}, &d))
	case ok && errors.Is(err, virt.ErrNotFound):
		writeJSON(w, http.StatusOK, view(meta, nil))
	default:
		s.fail(w, err)
	}
}

type createVMRequest struct {
	Name string `json:"name"`
	// Template may be empty: a blank disk is created instead, and the ISO can
	// carry the installer.
	Template    string `json:"template"`
	ISO         string `json:"iso"`
	Description string `json:"description"`
	Owner       string `json:"owner"`
	MemoryMiB   int    `json:"memory_mib"`
	VCPUs       int    `json:"vcpus"`
	DiskGiB     int    `json:"disk_gib"`
	Datastore   string `json:"datastore"`
	Network     string `json:"network"`
	Bridge      string `json:"bridge"`
	// PCI is the list of host PCI addresses to pass through (0000:01:00.0).
	PCI []string `json:"pci"`
	// Resource caps: a percentage of one core and a memory hard limit.
	CPUQuotaPercent int `json:"cpu_quota_percent"`
	MemHardLimitMiB int `json:"mem_hard_limit_mib"`
	// InstanceType names a size class from the catalog; explicit numbers win.
	InstanceType string `json:"instance_type"`
}

// firstNonEmpty returns the first non-empty string, which is how a request value
// wins over the template default.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (s *Server) handleCreateVM(w http.ResponseWriter, r *http.Request) {
	if err := s.maintenanceBlocks(); err != nil {
		s.fail(w, err)
		return
	}
	var req createVMRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if !virt.NamePattern.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid", "name must match %s", virt.NamePattern)
		return
	}
	if _, ok := s.st.GetVM(req.Name); ok {
		s.fail(w, fmt.Errorf("%w: vm %s", virt.ErrAlreadyExists, req.Name))
		return
	}
	// A machine can be created without a template: a blank disk plus an ISO is
	// how an operating system gets installed from scratch. The defaults below
	// are what the "no template" path starts from.
	blank := strings.TrimSpace(req.Template) == ""
	var tpl store.Template
	if blank {
		tpl = store.Template{
			Name:      "",
			Format:    "qcow2",
			Firmware:  virt.FirmwareBIOS,
			MemoryMiB: 2048,
			VCPUs:     2,
			DiskGiB:   20,
		}
	} else {
		var ok bool
		tpl, ok = s.st.GetTemplate(req.Template)
		if !ok {
			s.failf(w, http.StatusNotFound, "not_found", "template %q does not exist", req.Template)
			return
		}
	}

	mem := req.MemoryMiB
	if mem == 0 {
		mem = tpl.MemoryMiB
	}
	vcpus := req.VCPUs
	if vcpus == 0 {
		vcpus = tpl.VCPUs
	}
	// A size class wins over the template defaults, but explicit numbers still
	// win over the class: the operator's own value is the last word.
	if req.InstanceType != "" {
		class, ok := s.st.GetInstanceType(req.InstanceType)
		if !ok {
			s.failf(w, http.StatusBadRequest, "invalid", "тип инстанса %s не найден", req.InstanceType)
			return
		}
		if req.VCPUs == 0 {
			vcpus = class.VCPUs
		}
		if req.MemoryMiB == 0 {
			mem = class.MemoryMiB
		}
	}
	diskGiB := req.DiskGiB
	if diskGiB == 0 {
		diskGiB = tpl.DiskGiB
	}
	format := tpl.Format
	if format == "" {
		format = "qcow2"
	}

	// An empty network means the libvirt default one, the same fallback the
	// domain XML uses. Naming it here keeps the VM view honest.
	network := req.Network
	if network == "" && req.Bridge == "" {
		network = "default"
	}

	// Disks live in a datastore, not in an implicit directory. The built-in
	// "local" one is seeded at startup, so the common case needs no argument.
	dsName := req.Datastore
	if dsName == "" {
		dsName = "local"
	}
	dsCfg, ok := s.st.GetDatastore(dsName)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "datastore %q does not exist", dsName)
		return
	}
	if st := s.ds.Status(r.Context(), dsCfg); !st.Active {
		s.failf(w, http.StatusConflict, "invalid_state", "datastore %s is not attached", dsName)
		return
	}

	firmware := tpl.Firmware
	if firmware == "" {
		firmware = virt.FirmwareBIOS
	}

	maxVCPUs, maxMemoryMiB := headroom(vcpus, mem)
	spec := virt.Spec{
		Name:            req.Name,
		MemoryMiB:       mem,
		VCPUs:           vcpus,
		BaseImage:       tpl.BaseImage,
		BaseFormat:      format,
		DiskPath:        filepath.Join(dsCfg.Path, req.Name+".qcow2"),
		DiskFormat:      "qcow2",
		DiskSizeGiB:     diskGiB,
		Network:         network,
		Bridge:          req.Bridge,
		ISO:             s.resolveISO(firstNonEmpty(req.ISO, tpl.ISO)),
		Firmware:        firmware,
		SecureBoot:      tpl.SecureBoot,
		TPM:             tpl.TPM,
		PinCPUs:         tpl.PinCPUs,
		HugePages:       tpl.HugePages,
		NUMANode:        tpl.NUMANode,
		HostDevices:     req.PCI,
		MaxVCPUs:        maxVCPUs,
		MaxMemoryMiB:    maxMemoryMiB,
		CPUQuotaPercent: req.CPUQuotaPercent,
		MemHardLimitMiB: req.MemHardLimitMiB,
	}
	if err := s.attachVMState(&spec, req.Name); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.validatePCI(r.Context(), req.PCI, req.Name); err != nil {
		s.fail(w, err)
		return
	}
	if err := spec.Validate(); err != nil {
		s.fail(w, err)
		return
	}
	// Fail early with a clear message instead of letting libvirt refuse the
	// domain at start time.
	if spec.Network != "" {
		if _, err := s.hv.GetNetwork(r.Context(), spec.Network); err != nil {
			s.fail(w, err)
			return
		}
	}

	task := s.startTask(r, "vm.create", req.Name)
	d, err := s.hv.Create(r.Context(), spec)
	if err == nil {
		// The new image must be writable by QEMU even on a filesystem without a
		// default ACL inherited from the datastore directory.
		storage.SetQEMUAccessPath(r.Context(), s.backupRun, spec.DiskPath)
	}
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	meta := store.VM{
		Name:            req.Name,
		Template:        req.Template,
		Description:     req.Description,
		Owner:           req.Owner,
		MemoryMiB:       mem,
		VCPUs:           vcpus,
		Datastore:       dsName,
		Firmware:        tpl.Firmware,
		SecureBoot:      tpl.SecureBoot,
		TPM:             tpl.TPM,
		PinCPUs:         tpl.PinCPUs,
		HugePages:       tpl.HugePages,
		NUMANode:        tpl.NUMANode,
		DiskPath:        spec.DiskPath,
		DiskFormat:      spec.DiskFormat,
		CPUQuotaPercent: req.CPUQuotaPercent,
		MemHardLimitMiB: req.MemHardLimitMiB,
		CreatedAt:       time.Now().UTC(),
	}
	if err := s.st.PutVM(meta); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, mergeView(meta, &d))
}

type cloneVMRequest struct {
	Name        string `json:"name"`
	Datastore   string `json:"datastore"`
	Network     string `json:"network"`
	Description string `json:"description"`
}

// handleCloneVM copies a stopped VM into a new one. The copy is flattened: it
// inherits the disk contents but none of the parent's snapshots.
func (s *Server) handleCloneVM(w http.ResponseWriter, r *http.Request, source string) {
	if err := s.maintenanceBlocks(); err != nil {
		s.fail(w, err)
		return
	}
	var req cloneVMRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if !virt.NamePattern.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid", "name must match %s", virt.NamePattern)
		return
	}
	if req.Name == source {
		s.failf(w, http.StatusBadRequest, "invalid", "a vm cannot be cloned onto itself")
		return
	}
	if _, ok := s.st.GetVM(req.Name); ok {
		s.fail(w, fmt.Errorf("%w: vm %s", virt.ErrAlreadyExists, req.Name))
		return
	}

	dsName := req.Datastore
	if dsName == "" {
		if src, ok := s.st.GetVM(source); ok && src.Datastore != "" {
			dsName = src.Datastore
		} else {
			dsName = "local"
		}
	}
	dsCfg, ok := s.st.GetDatastore(dsName)
	if !ok {
		s.failf(w, http.StatusNotFound, "not_found", "datastore %q does not exist", dsName)
		return
	}
	if st := s.ds.Status(r.Context(), dsCfg); !st.Active {
		s.failf(w, http.StatusConflict, "invalid_state", "datastore %s is not attached", dsName)
		return
	}

	task := s.startTask(r, "vm.clone", req.Name)
	d, err := s.hv.Clone(r.Context(), source, virt.CloneSpec{
		Name:      req.Name,
		TargetDir: dsCfg.Path,
		Network:   req.Network,
	})
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	srcMeta, _ := s.st.GetVM(source)
	meta := store.VM{
		Name:        req.Name,
		Template:    srcMeta.Template,
		Description: req.Description,
		MemoryMiB:   d.MemoryMiB,
		VCPUs:       d.VCPUs,
		Datastore:   dsName,
		DiskFormat:  "qcow2",
		ClonedFrom:  source,
		CreatedAt:   time.Now().UTC(),
	}
	if len(d.Disks) > 0 {
		meta.DiskPath = d.Disks[0].Path
	}
	if err := s.st.PutVM(meta); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, mergeView(meta, &d))
}

// handleMakeTemplate turns a stopped VM's disk into a reusable template.
func (s *Server) handleMakeTemplate(w http.ResponseWriter, r *http.Request, name string) {
	if err := s.ensureDatastore(r.Context(), name); err != nil {
		s.fail(w, err)
		return
	}
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if !virt.NamePattern.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid", "name must match %s", virt.NamePattern)
		return
	}
	if _, ok := s.st.GetTemplate(req.Name); ok {
		s.fail(w, fmt.Errorf("%w: template %s", virt.ErrAlreadyExists, req.Name))
		return
	}

	d, err := s.hv.Get(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}

	target := filepath.Join(s.cfg.DataDir, "templates", req.Name+".qcow2")
	task := s.startTask(r, "template.from-vm", name)
	if err := s.hv.CopyDisk(r.Context(), name, target); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}

	tpl := store.Template{
		Name:        req.Name,
		BaseImage:   target,
		Format:      "qcow2",
		Description: req.Description,
		MemoryMiB:   d.MemoryMiB,
		VCPUs:       d.VCPUs,
	}
	if tpl.MemoryMiB <= 0 {
		tpl.MemoryMiB = 1024
	}
	if tpl.VCPUs <= 0 {
		tpl.VCPUs = 1
	}
	if err := s.st.PutTemplate(tpl); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, tpl)
}

// ensureDatastore refuses to touch a machine whose datastore is not active.
// This is the guard against the silent case: an NFS or SAN mount disappears, the
// directory under the mount point stays, and images would be written to the
// local filesystem instead of the storage the operator believes is in use.
func (s *Server) ensureDatastore(ctx context.Context, name string) error {
	vm, ok := s.st.GetVM(name)
	if !ok {
		return nil // no metadata: libvirt is the source of truth, nothing to check
	}
	cfg, ok := s.st.GetDatastore(vm.Datastore)
	if !ok {
		return nil
	}
	if st := s.ds.Status(ctx, cfg); !st.Active {
		msg := st.Message
		if msg == "" {
			msg = "датастор не подключён"
		}
		return fmt.Errorf("%w: датастор %s недоступен: %s", virt.ErrInvalidState, cfg.Name, msg)
	}
	return nil
}

func (s *Server) handleVMAction(w http.ResponseWriter, r *http.Request, name, action string) {
	if action == "start" || action == "reboot" {
		if err := s.maintenanceBlocks(); err != nil {
			s.fail(w, err)
			return
		}
		if err := s.ensureDatastore(r.Context(), name); err != nil {
			s.fail(w, err)
			return
		}
	}
	_ = action
	task := s.startTask(r, "vm."+action, name)

	var err error
	switch action {
	case "start":
		err = s.hv.Start(r.Context(), name)
		if err == nil {
			// Remember what the guest booted with: after a hot-add the configured
			// size and the booted size differ, and both are worth showing.
			if vm, ok := s.st.GetVM(name); ok {
				vm.MemoryAtBootMiB = vm.MemoryMiB
				if putErr := s.st.PutVM(vm); putErr != nil {
					log.Printf("не удалось запомнить размер памяти при старте %s: %v", name, putErr)
				}
			}
		}
	case "shutdown":
		err = s.hv.Shutdown(r.Context(), name, s.cfg.ShutdownTimeout)
	case "stop":
		err = s.hv.Stop(r.Context(), name)
	case "reboot":
		err = s.hv.Reboot(r.Context(), name)
	}
	if err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)

	d, gerr := s.hv.Get(r.Context(), name)
	if gerr != nil {
		writeJSON(w, http.StatusOK, map[string]interface{}{"name": name, "action": action})
		return
	}
	meta, _ := s.st.GetVM(name)
	writeJSON(w, http.StatusOK, mergeView(meta, &d))
}

func (s *Server) handleDeleteVM(w http.ResponseWriter, r *http.Request, name string) {
	keepDisks := r.URL.Query().Get("keep_disks")
	removeDisks := keepDisks != "1" && !strings.EqualFold(keepDisks, "true")

	task := s.startTask(r, "vm.delete", name)
	if err := s.hv.Undefine(r.Context(), name, removeDisks); err != nil && !errors.Is(err, virt.ErrNotFound) {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	if err := s.st.DeleteVM(name); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleConsole(w http.ResponseWriter, r *http.Request, name string) {
	d, err := s.hv.Get(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}
	if d.Console == nil {
		s.failf(w, http.StatusConflict, "invalid_state", "vm %s is not running", name)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"vm":  name,
		"vnc": d.Console,
		"note": "point a noVNC/websockify proxy at this endpoint, or use virt-viewer " +
			fmt.Sprintf("with vnc://%s:%d", d.Console.Host, d.Console.Port),
	})
}

func (s *Server) handleListSnapshots(w http.ResponseWriter, r *http.Request, name string) {
	snaps, err := s.hv.Snapshots(r.Context(), name)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"snapshots": snaps})
}

func (s *Server) handleCreateSnapshot(w http.ResponseWriter, r *http.Request, name string) {
	if err := s.ensureDatastore(r.Context(), name); err != nil {
		s.fail(w, err)
		return
	}
	var req struct {
		Name    string `json:"name"`
		Memory  *bool  `json:"memory"`
		Quiesce bool   `json:"quiesce"`
	}
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}

	spec := virt.SnapshotSpec{Name: req.Name, Quiesce: req.Quiesce}
	if req.Memory != nil {
		spec.Memory = *req.Memory
	}

	task := s.startTask(r, "vm.snapshot", name)
	if err := s.hv.Snapshot(r.Context(), name, spec); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"name":    req.Name,
		"memory":  spec.Memory,
		"quiesce": spec.Quiesce,
	})
}

// handleRevertSnapshot returns the VM to a snapshot. For a memory snapshot the
// guest resumes exactly where it was; for a disk-only one it is like pulling
// the power cord on the old state.
func (s *Server) handleRevertSnapshot(w http.ResponseWriter, r *http.Request, name, snapshot string) {
	task := s.startTask(r, "vm.snapshot.revert", name)
	if err := s.hv.RevertSnapshot(r.Context(), name, snapshot); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusOK, map[string]string{"reverted": snapshot})
}

func (s *Server) handleDeleteSnapshot(w http.ResponseWriter, r *http.Request, name, snapshot string) {
	task := s.startTask(r, "vm.snapshot.delete", name)
	if err := s.hv.DeleteSnapshot(r.Context(), name, snapshot); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}

// --- templates -------------------------------------------------------------

func (s *Server) routeTemplates(w http.ResponseWriter, r *http.Request, seg []string) {
	switch len(seg) {
	case 1:
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, map[string]interface{}{"templates": s.st.ListTemplates()})
		case http.MethodPost:
			s.handleCreateTemplate(w, r)
		default:
			methodNotAllowed(w, "GET, POST")
		}
	case 2:
		if r.Method != http.MethodDelete {
			methodNotAllowed(w, "DELETE")
			return
		}
		s.handleDeleteTemplate(w, r, seg[1])
	default:
		writeError(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

type createTemplateRequest struct {
	Name        string `json:"name"`
	BaseImage   string `json:"base_image"`
	Format      string `json:"format"`
	ISO         string `json:"iso"`
	Firmware    string `json:"firmware"`
	SecureBoot  bool   `json:"secure_boot"`
	TPM         bool   `json:"tpm"`
	PinCPUs     string `json:"pin_cpus"`
	HugePages   bool   `json:"hugepages"`
	NUMANode    string `json:"numa_node"`
	Description string `json:"description"`
	MemoryMiB   int    `json:"memory_mib"`
	VCPUs       int    `json:"vcpus"`
	DiskGiB     int    `json:"disk_gib"`
}

func (s *Server) handleCreateTemplate(w http.ResponseWriter, r *http.Request) {
	var req createTemplateRequest
	if err := decodeJSON(r, &req); err != nil {
		s.fail(w, err)
		return
	}
	if !virt.NamePattern.MatchString(req.Name) {
		s.failf(w, http.StatusBadRequest, "invalid", "name must match %s", virt.NamePattern)
		return
	}
	if req.BaseImage == "" {
		s.failf(w, http.StatusBadRequest, "invalid", "base_image is required")
		return
	}
	st, err := os.Stat(req.BaseImage)
	if err != nil {
		s.failf(w, http.StatusBadRequest, "invalid", "base image %s: %v", req.BaseImage, err)
		return
	}
	if st.IsDir() {
		s.failf(w, http.StatusBadRequest, "invalid", "base image %s is a directory", req.BaseImage)
		return
	}
	if _, ok := s.st.GetTemplate(req.Name); ok {
		s.fail(w, fmt.Errorf("%w: template %s", virt.ErrAlreadyExists, req.Name))
		return
	}
	format := req.Format
	if format == "" {
		format = "qcow2"
	}
	if format != "qcow2" && format != "raw" {
		s.failf(w, http.StatusBadRequest, "invalid", "format must be qcow2 or raw")
		return
	}
	if req.ISO != "" {
		iso, err := os.Stat(req.ISO)
		if err != nil {
			s.failf(w, http.StatusBadRequest, "invalid", "iso %s: %v", req.ISO, err)
			return
		}
		if iso.IsDir() {
			s.failf(w, http.StatusBadRequest, "invalid", "iso %s is a directory", req.ISO)
			return
		}
	}
	firmware := req.Firmware
	if firmware == "" {
		firmware = virt.FirmwareBIOS
	}
	if firmware != virt.FirmwareBIOS && firmware != virt.FirmwareEFI {
		s.failf(w, http.StatusBadRequest, "invalid", "firmware должен быть bios или efi")
		return
	}
	if req.SecureBoot && firmware != virt.FirmwareEFI {
		s.failf(w, http.StatusBadRequest, "invalid", "Secure Boot требует firmware=efi")
		return
	}
	// Template validation mirrors Spec.Validate: a bad pin set should fail when
	// the template is created, not when the first machine is built from it.
	if req.PinCPUs != "" {
		if _, err := virt.ParseCPUSet(req.PinCPUs); err != nil {
			s.fail(w, err)
			return
		}
	}
	if req.NUMANode != "" {
		if _, err := strconv.Atoi(req.NUMANode); err != nil {
			s.failf(w, http.StatusBadRequest, "invalid", "узел NUMA должен быть числом")
			return
		}
	}
	if req.HugePages && req.MemoryMiB != 0 && req.MemoryMiB%2 != 0 {
		s.failf(w, http.StatusBadRequest, "invalid", "память с hugepages должна быть кратна 2 МиБ")
		return
	}

	tpl := store.Template{
		Name:        req.Name,
		BaseImage:   req.BaseImage,
		Format:      format,
		ISO:         s.resolveISO(req.ISO),
		Firmware:    firmware,
		SecureBoot:  req.SecureBoot,
		TPM:         req.TPM,
		PinCPUs:     req.PinCPUs,
		HugePages:   req.HugePages,
		NUMANode:    req.NUMANode,
		Description: req.Description,
		MemoryMiB:   firstNonZero(req.MemoryMiB, 1024),
		VCPUs:       firstNonZero(req.VCPUs, 2),
		DiskGiB:     firstNonZero(req.DiskGiB, 10),
	}
	task := s.startTask(r, "template.create", req.Name)
	if err := s.st.PutTemplate(tpl); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	writeJSON(w, http.StatusCreated, tpl)
}

func (s *Server) handleDeleteTemplate(w http.ResponseWriter, r *http.Request, name string) {
	for _, vm := range s.st.ListVMs() {
		if vm.Template == name {
			s.failf(w, http.StatusConflict, "conflict", "template %s is used by vm %s", name, vm.Name)
			return
		}
	}
	task := s.startTask(r, "template.delete", name)
	if err := s.st.DeleteTemplate(name); err != nil {
		s.finishTask(task, err)
		s.fail(w, err)
		return
	}
	s.finishTask(task, nil)
	w.WriteHeader(http.StatusNoContent)
}

func firstNonZero(values ...int) int {
	for _, v := range values {
		if v != 0 {
			return v
		}
	}
	return 0
}
