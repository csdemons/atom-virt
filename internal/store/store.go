// Package store keeps the metadata the hypervisor cannot know: who owns a VM,
// which template it came from, what it is for, and the audit trail of actions.
//
// The metadata is a single JSON document written atomically. That is deliberate
// for one node: no database to install in a closed environment, no migrations,
// and a file that is trivial to back up. When the platform grows a second node
// the same interface gets a Postgres implementation.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"atom-virt/internal/storage"
)

// ErrNotFound is returned when a record does not exist.
var ErrNotFound = errors.New("not found")

// VM is the metadata of a virtual machine. Runtime state lives in the
// hypervisor and is never cached here.
type VM struct {
	Name        string    `json:"name"`
	Template    string    `json:"template"`
	Description string    `json:"description,omitempty"`
	Owner       string    `json:"owner,omitempty"`
	MemoryMiB   int       `json:"memory_mib"`
	VCPUs       int       `json:"vcpus"`
	Datastore   string    `json:"datastore,omitempty"`
	Firmware    string    `json:"firmware,omitempty"`
	SecureBoot  bool      `json:"secure_boot,omitempty"`
	TPM         bool      `json:"tpm,omitempty"`
	PinCPUs     string    `json:"pin_cpus,omitempty"`
	HugePages   bool      `json:"hugepages,omitempty"`
	NUMANode    string    `json:"numa_node,omitempty"`
	DiskPath    string    `json:"disk_path"`
	DiskFormat  string    `json:"disk_format"`
	ClonedFrom  string    `json:"cloned_from,omitempty"`
	CreatedAt   time.Time `json:"created_at"`

	// Boot policy. Atom Virt runs the start sequence itself instead of relying
	// on libvirt's autostart: libvirt starts every flagged domain in parallel,
	// which is exactly what an ordered boot must not do. StartOrder is ascending,
	// StartDelaySeconds is how long to wait after this machine before the next.
	Autostart         bool `json:"autostart,omitempty"`
	StartOrder        int  `json:"start_order,omitempty"`
	StartDelaySeconds int  `json:"start_delay_seconds,omitempty"`

	// RunStrategy decides what the panel does with the machine on its own.
	// Empty means "manual": nothing happens without a human. The other values
	// follow the familiar vocabulary: always, once, halted, rerun-on-failure.
	RunStrategy string `json:"run_strategy,omitempty"`
	// MemoryAtBootMiB is what the guest was started with. MemoryMiB is the
	// configured size and can grow; after a hot-plug the two differ, and saying
	// so is more honest than showing one number.
	MemoryAtBootMiB int `json:"memory_at_boot_mib,omitempty"`
	// Resource caps, in the units operators think in: a percentage of one core
	// and MiB of memory.
	CPUQuotaPercent int `json:"cpu_quota_percent,omitempty"`
	MemHardLimitMiB int `json:"mem_hard_limit_mib,omitempty"`
}

// Template is a base image plus the defaults for VMs created from it.
type Template struct {
	Name        string `json:"name"`
	BaseImage   string `json:"base_image"`
	Format      string `json:"format"`
	ISO         string `json:"iso,omitempty"`
	Firmware    string `json:"firmware,omitempty"`
	SecureBoot  bool   `json:"secure_boot,omitempty"`
	TPM         bool   `json:"tpm,omitempty"`
	PinCPUs     string `json:"pin_cpus,omitempty"`
	HugePages   bool   `json:"hugepages,omitempty"`
	NUMANode    string `json:"numa_node,omitempty"`
	MemoryMiB   int    `json:"memory_mib"`
	VCPUs       int    `json:"vcpus"`
	DiskGiB     int    `json:"disk_gib"`
	Description string `json:"description,omitempty"`
}

// Task states.
const (
	TaskRunning   = "running"
	TaskDone      = "done"
	TaskFailed    = "failed"
	TaskCancelled = "cancelled"
	// TaskInterrupted marks a job that was running when the service stopped:
	// the work did not finish, and saying "running" forever would be a lie.
	TaskInterrupted = "interrupted"
)

// User is a local account. Source is "local" today; an LDAP-backed account
// would carry the directory name instead.
type User struct {
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	Salt      string    `json:"salt"`
	Hash      string    `json:"hash"`
	Disabled  bool      `json:"disabled,omitempty"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Schedule is a recurring backup job. VMs holds names or a single "*" for all
// machines; Keep is how many archives per VM to retain (0 means unlimited).
//
// A schedule runs either every Every (an interval) or daily at At (HH:MM, server
// local time), optionally restricted to Days. NextRun is stored rather than
// recomputed on every tick so that "did it already run today" needs no
// guesswork.
type Schedule struct {
	ID         string     `json:"id"`
	Name       string     `json:"name,omitempty"`
	VMs        []string   `json:"vms"`
	Every      string     `json:"every,omitempty"`
	At         string     `json:"at,omitempty"`
	Days       []string   `json:"days,omitempty"`
	Keep       int        `json:"keep"`
	Enabled    bool       `json:"enabled"`
	Verify     bool       `json:"verify,omitempty"`
	LastRun    *time.Time `json:"last_run,omitempty"`
	NextRun    *time.Time `json:"next_run,omitempty"`
	LastResult string     `json:"last_result,omitempty"`
}

// Task is one recorded operation. Every mutating API call writes one, which is
// what makes the platform auditable without a separate log pipeline.
type Task struct {
	ID         string     `json:"id"`
	Kind       string     `json:"kind"`
	Target     string     `json:"target"`
	Actor      string     `json:"actor,omitempty"`
	State      string     `json:"state"`
	Message    string     `json:"message,omitempty"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	DurationMS int64      `json:"duration_ms,omitempty"`
	// Progress is 0..100 and Stage is a short human-readable step. Long jobs set
	// them while they run so an operator can tell "still working" from "stuck".
	Progress int    `json:"progress,omitempty"`
	Stage    string `json:"stage,omitempty"`
	// Cancellable says whether this job can still be stopped.
	Cancellable bool `json:"cancellable,omitempty"`
	// Warnings are things that worked but deserve attention: a restore without
	// NVRAM, a copy that could not read a state file. They must survive into the
	// task result, otherwise a background run reports a clean success.
	Warnings []string `json:"warnings,omitempty"`
}

// maxTasks bounds the audit trail in the JSON document.
const maxTasks = 500

type document struct {
	Version   int        `json:"version"`
	VMs       []VM       `json:"vms"`
	Templates []Template `json:"templates"`
	// ISOs is the media library: uploaded images the panel can attach to a VM.
	ISOs []ISO `json:"isos,omitempty"`
	// InstanceTypes are named size classes, kept apart from the image so a
	// template does not have to be duplicated for every combination.
	InstanceTypes []InstanceType   `json:"instance_types,omitempty"`
	Datastores    []storage.Config `json:"datastores"`
	Users         []User           `json:"users"`
	Schedules     []Schedule       `json:"schedules"`
	Tasks         []Task           `json:"tasks"`
	// Maintenance blocks anything that starts a machine. It lives with the data
	// so a restart cannot silently lift it.
	Maintenance       bool   `json:"maintenance,omitempty"`
	MaintenanceReason string `json:"maintenance_reason,omitempty"`
}

// Store is a thread-safe metadata store.
type Store struct {
	mu   sync.Mutex
	path string
	doc  document
}

// CurrentVersion is the metadata schema version this build understands. Bump it
// and add a migration whenever the on-disk shape changes; refusing to open a
// newer file is much better than silently dropping fields on the next save.
const CurrentVersion = 2

// migration upgrades the document from version n to n+1.
type migration func(*document) error

var migrations = map[int]migration{
	1: migrateV1toV2,
}

// migrateV1toV2 fills in the fields that appeared after version 1: VMs created
// before datastores existed have neither a datastore nor a disk format.
func migrateV1toV2(d *document) error {
	for i := range d.VMs {
		if d.VMs[i].Datastore == "" {
			d.VMs[i].Datastore = "local"
		}
		if d.VMs[i].DiskFormat == "" {
			d.VMs[i].DiskFormat = "qcow2"
		}
	}
	return nil
}

// Open loads (or creates) the metadata document in dir, migrating it forward.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}
	s := &Store{path: filepath.Join(dir, "state.json")}
	raw, err := os.ReadFile(s.path)
	existed := err == nil
	switch {
	case err == nil:
		if err := json.Unmarshal(raw, &s.doc); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.path, err)
		}
	case errors.Is(err, os.ErrNotExist):
		s.doc.Version = CurrentVersion
	default:
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	if s.doc.Version == 0 {
		s.doc.Version = 1
	}
	if s.doc.Version > CurrentVersion {
		return nil, fmt.Errorf("%s: metadata version %d is newer than this build supports (%d); upgrade atom-virt",
			s.path, s.doc.Version, CurrentVersion)
	}

	migrated := s.doc.Version < CurrentVersion
	for v := s.doc.Version; v < CurrentVersion; v++ {
		if m, ok := migrations[v]; ok {
			if err := m(&s.doc); err != nil {
				return nil, fmt.Errorf("migrate metadata %d -> %d: %w", v, v+1, err)
			}
		}
		s.doc.Version = v + 1
	}
	if migrated && existed {
		if err := s.saveLocked(); err != nil {
			return nil, fmt.Errorf("rewrite migrated metadata: %w", err)
		}
	}
	return s, nil
}

// Path returns the metadata file location.
func (s *Store) Path() string { return s.path }

// ListVMs returns all VMs sorted by name.
func (s *Store) ListVMs() []VM {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]VM(nil), s.doc.VMs...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetVM returns one VM.
func (s *Store) GetVM(name string) (VM, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, vm := range s.doc.VMs {
		if vm.Name == name {
			return vm, true
		}
	}
	return VM{}, false
}

// PutVM inserts or replaces a VM record.
func (s *Store) PutVM(vm VM) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.VMs {
		if s.doc.VMs[i].Name == vm.Name {
			s.doc.VMs[i] = vm
			return s.saveLocked()
		}
	}
	s.doc.VMs = append(s.doc.VMs, vm)
	return s.saveLocked()
}

// DeleteVM removes a VM record.
func (s *Store) DeleteVM(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.VMs {
		if s.doc.VMs[i].Name == name {
			s.doc.VMs = append(s.doc.VMs[:i], s.doc.VMs[i+1:]...)
			return s.saveLocked()
		}
	}
	return fmt.Errorf("%w: vm %s", ErrNotFound, name)
}

// InstanceType is a named size class: a shape a machine can be created with,
// independent of the image it boots.
type InstanceType struct {
	Name        string `json:"name"`
	VCPUs       int    `json:"vcpus"`
	MemoryMiB   int    `json:"memory_mib"`
	Description string `json:"description,omitempty"`
}

// ISO is one uploaded installation image.
type ISO struct {
	Name       string    `json:"name"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	SHA256     string    `json:"sha256"`
	UploadedAt time.Time `json:"uploaded_at"`
	UploadedBy string    `json:"uploaded_by,omitempty"`
}

// ListISOs returns the library sorted by name.
func (s *Store) ListISOs() []ISO {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]ISO(nil), s.doc.ISOs...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetISO returns one image from the library.
func (s *Store) GetISO(name string) (ISO, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, iso := range s.doc.ISOs {
		if iso.Name == name {
			return iso, true
		}
	}
	return ISO{}, false
}

// PutISO records an uploaded image.
func (s *Store) PutISO(iso ISO) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.ISOs {
		if s.doc.ISOs[i].Name == iso.Name {
			s.doc.ISOs[i] = iso
			return s.saveLocked()
		}
	}
	s.doc.ISOs = append(s.doc.ISOs, iso)
	return s.saveLocked()
}

// DeleteISO removes an image from the library.
func (s *Store) DeleteISO(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.ISOs {
		if s.doc.ISOs[i].Name == name {
			s.doc.ISOs = append(s.doc.ISOs[:i], s.doc.ISOs[i+1:]...)
			return s.saveLocked()
		}
	}
	return ErrNotFound
}

// ListInstanceTypes returns the catalog sorted by name.
func (s *Store) ListInstanceTypes() []InstanceType {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]InstanceType(nil), s.doc.InstanceTypes...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetInstanceType returns one size class.
func (s *Store) GetInstanceType(name string) (InstanceType, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, t := range s.doc.InstanceTypes {
		if t.Name == name {
			return t, true
		}
	}
	return InstanceType{}, false
}

// PutInstanceType creates or replaces a size class.
func (s *Store) PutInstanceType(t InstanceType) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.InstanceTypes {
		if s.doc.InstanceTypes[i].Name == t.Name {
			s.doc.InstanceTypes[i] = t
			return s.saveLocked()
		}
	}
	s.doc.InstanceTypes = append(s.doc.InstanceTypes, t)
	return s.saveLocked()
}

// DeleteInstanceType removes a size class.
func (s *Store) DeleteInstanceType(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.InstanceTypes {
		if s.doc.InstanceTypes[i].Name == name {
			s.doc.InstanceTypes = append(s.doc.InstanceTypes[:i], s.doc.InstanceTypes[i+1:]...)
			return s.saveLocked()
		}
	}
	return ErrNotFound
}

// ListTemplates returns all templates sorted by name.
func (s *Store) ListTemplates() []Template {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]Template(nil), s.doc.Templates...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetTemplate returns one template.
func (s *Store) GetTemplate(name string) (Template, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, t := range s.doc.Templates {
		if t.Name == name {
			return t, true
		}
	}
	return Template{}, false
}

// PutTemplate inserts or replaces a template.
func (s *Store) PutTemplate(t Template) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Templates {
		if s.doc.Templates[i].Name == t.Name {
			s.doc.Templates[i] = t
			return s.saveLocked()
		}
	}
	s.doc.Templates = append(s.doc.Templates, t)
	return s.saveLocked()
}

// DeleteTemplate removes a template.
func (s *Store) DeleteTemplate(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Templates {
		if s.doc.Templates[i].Name == name {
			s.doc.Templates = append(s.doc.Templates[:i], s.doc.Templates[i+1:]...)
			return s.saveLocked()
		}
	}
	return fmt.Errorf("%w: template %s", ErrNotFound, name)
}

// ListDatastores returns configured datastores sorted by name.
func (s *Store) ListDatastores() []storage.Config {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]storage.Config(nil), s.doc.Datastores...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetDatastore returns one datastore configuration.
func (s *Store) GetDatastore(name string) (storage.Config, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, d := range s.doc.Datastores {
		if d.Name == name {
			return d, true
		}
	}
	return storage.Config{}, false
}

// PutDatastore inserts or replaces a datastore configuration.
func (s *Store) PutDatastore(d storage.Config) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Datastores {
		if s.doc.Datastores[i].Name == d.Name {
			s.doc.Datastores[i] = d
			return s.saveLocked()
		}
	}
	s.doc.Datastores = append(s.doc.Datastores, d)
	return s.saveLocked()
}

// DeleteDatastore removes a datastore configuration.
func (s *Store) DeleteDatastore(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Datastores {
		if s.doc.Datastores[i].Name == name {
			s.doc.Datastores = append(s.doc.Datastores[:i], s.doc.Datastores[i+1:]...)
			return s.saveLocked()
		}
	}
	return fmt.Errorf("%w: datastore %s", ErrNotFound, name)
}

// ListUsers returns accounts sorted by name.
func (s *Store) ListUsers() []User {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]User(nil), s.doc.Users...)
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GetUser returns one account.
func (s *Store) GetUser(name string) (User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, u := range s.doc.Users {
		if u.Name == name {
			return u, true
		}
	}
	return User{}, false
}

// PutUser inserts or replaces an account.
func (s *Store) PutUser(u User) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Users {
		if s.doc.Users[i].Name == u.Name {
			s.doc.Users[i] = u
			return s.saveLocked()
		}
	}
	s.doc.Users = append(s.doc.Users, u)
	return s.saveLocked()
}

// DeleteUser removes an account.
func (s *Store) DeleteUser(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Users {
		if s.doc.Users[i].Name == name {
			s.doc.Users = append(s.doc.Users[:i], s.doc.Users[i+1:]...)
			return s.saveLocked()
		}
	}
	return fmt.Errorf("%w: user %s", ErrNotFound, name)
}

// SetMaintenance turns maintenance mode on or off and records why.
func (s *Store) SetMaintenance(on bool, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.doc.Maintenance = on
	s.doc.MaintenanceReason = reason
	return s.saveLocked()
}

// Maintenance reports the current mode and its reason.
func (s *Store) Maintenance() (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.doc.Maintenance, s.doc.MaintenanceReason
}

// ListSchedules returns backup schedules sorted by name then id.
func (s *Store) ListSchedules() []Schedule {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]Schedule(nil), s.doc.Schedules...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name == out[j].Name {
			return out[i].ID < out[j].ID
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// GetSchedule returns one schedule.
func (s *Store) GetSchedule(id string) (Schedule, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, sch := range s.doc.Schedules {
		if sch.ID == id {
			return sch, true
		}
	}
	return Schedule{}, false
}

// PutSchedule inserts or replaces a schedule.
func (s *Store) PutSchedule(sch Schedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Schedules {
		if s.doc.Schedules[i].ID == sch.ID {
			s.doc.Schedules[i] = sch
			return s.saveLocked()
		}
	}
	s.doc.Schedules = append(s.doc.Schedules, sch)
	return s.saveLocked()
}

// DeleteSchedule removes a schedule.
func (s *Store) DeleteSchedule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Schedules {
		if s.doc.Schedules[i].ID == id {
			s.doc.Schedules = append(s.doc.Schedules[:i], s.doc.Schedules[i+1:]...)
			return s.saveLocked()
		}
	}
	return fmt.Errorf("%w: schedule %s", ErrNotFound, id)
}

// StartTask records the beginning of an operation. actor is whoever asked for
// it, which is what turns the task log into an audit trail.
func (s *Store) StartTask(kind, target, actor string) (*Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t := Task{
		ID:        fmt.Sprintf("%d-%d", time.Now().UnixNano(), len(s.doc.Tasks)+1),
		Kind:      kind,
		Target:    target,
		Actor:     actor,
		State:     TaskRunning,
		StartedAt: time.Now().UTC(),
	}
	s.doc.Tasks = append(s.doc.Tasks, t)
	if len(s.doc.Tasks) > maxTasks {
		s.doc.Tasks = s.doc.Tasks[len(s.doc.Tasks)-maxTasks:]
	}
	cp := t
	return &cp, s.saveLocked()
}

// AddTaskWarnings records non-fatal problems on a task.
func (s *Store) AddTaskWarnings(id string, warnings []string) error {
	if len(warnings) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.doc.Tasks {
		if s.doc.Tasks[i].ID == id {
			s.doc.Tasks[i].Warnings = append(s.doc.Tasks[i].Warnings, warnings...)
			return s.saveLocked()
		}
	}
	return ErrNotFound
}

// FinishTask closes a task, storing the error message when err is not nil.
func (s *Store) FinishTask(id string, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	for i := range s.doc.Tasks {
		if s.doc.Tasks[i].ID != id {
			continue
		}
		s.doc.Tasks[i].FinishedAt = &now
		s.doc.Tasks[i].DurationMS = now.Sub(s.doc.Tasks[i].StartedAt).Milliseconds()
		if err != nil {
			s.doc.Tasks[i].State = TaskFailed
			s.doc.Tasks[i].Message = err.Error()
		} else {
			s.doc.Tasks[i].State = TaskDone
		}
		return s.saveLocked()
	}
	return fmt.Errorf("%w: task %s", ErrNotFound, id)
}

// MarkTaskCancellable flags a task as one that can still be stopped.
func (s *Store) MarkTaskCancellable(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Tasks {
		if s.doc.Tasks[i].ID != id {
			continue
		}
		s.doc.Tasks[i].Cancellable = true
		return s.saveLocked()
	}
	return fmt.Errorf("%w: task %s", ErrNotFound, id)
}

// GetTask returns one task by id.
func (s *Store) GetTask(id string) (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, t := range s.doc.Tasks {
		if t.ID == id {
			return t, true
		}
	}
	return Task{}, false
}

// UpdateTask records progress without closing the task.
func (s *Store) UpdateTask(id string, progress int, stage string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.doc.Tasks {
		if s.doc.Tasks[i].ID != id {
			continue
		}
		if progress >= 0 {
			s.doc.Tasks[i].Progress = progress
		}
		if stage != "" {
			s.doc.Tasks[i].Stage = stage
		}
		return s.saveLocked()
	}
	return fmt.Errorf("%w: task %s", ErrNotFound, id)
}

// CancelTask marks a running task as cancelled. The job itself decides when it
// stops; this only records the intent and the final state.
func (s *Store) CancelTask(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	for i := range s.doc.Tasks {
		if s.doc.Tasks[i].ID != id {
			continue
		}
		if s.doc.Tasks[i].State != TaskRunning {
			return fmt.Errorf("task %s is not running", id)
		}
		s.doc.Tasks[i].State = TaskCancelled
		s.doc.Tasks[i].Message = "отменено пользователем"
		s.doc.Tasks[i].FinishedAt = &now
		s.doc.Tasks[i].DurationMS = now.Sub(s.doc.Tasks[i].StartedAt).Milliseconds()
		s.doc.Tasks[i].Cancellable = false
		return s.saveLocked()
	}
	return fmt.Errorf("%w: task %s", ErrNotFound, id)
}

// InterruptRunningTasks marks every task still "running" as interrupted. It is
// called at startup: a job cannot survive the process that ran it, and leaving
// it "running" forever would mislead whoever looks at the journal.
func (s *Store) InterruptRunningTasks() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now().UTC()
	count := 0
	for i := range s.doc.Tasks {
		if s.doc.Tasks[i].State != TaskRunning {
			continue
		}
		s.doc.Tasks[i].State = TaskInterrupted
		s.doc.Tasks[i].Message = "прервано перезапуском сервиса"
		s.doc.Tasks[i].FinishedAt = &now
		s.doc.Tasks[i].DurationMS = now.Sub(s.doc.Tasks[i].StartedAt).Milliseconds()
		s.doc.Tasks[i].Cancellable = false
		count++
	}
	if count == 0 {
		return 0, nil
	}
	return count, s.saveLocked()
}

// ListTasks returns tasks newest first, at most limit of them.
func (s *Store) ListTasks(limit int) []Task {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := append([]Task(nil), s.doc.Tasks...)
	sort.Slice(out, func(i, j int) bool { return out[i].StartedAt.After(out[j].StartedAt) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// saveLocked writes the document atomically: a crash mid-write leaves the
// previous version intact instead of a truncated file.
func (s *Store) saveLocked() error {
	raw, err := json.MarshalIndent(s.doc, "", "  ")
	if err != nil {
		return fmt.Errorf("encode metadata: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("replace %s: %w", s.path, err)
	}
	return nil
}
