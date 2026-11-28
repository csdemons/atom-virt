package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestTaskLifecycle covers progress, cancellation and the restart case: a job
// that was running when the service stopped must not stay "running" forever.
func TestTaskLifecycle(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	task, err := st.StartTask("vm.backup", "db-01", "dmitry")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := st.MarkTaskCancellable(task.ID); err != nil {
		t.Fatalf("cancellable: %v", err)
	}
	if err := st.UpdateTask(task.ID, 40, "копирование диска"); err != nil {
		t.Fatalf("progress: %v", err)
	}

	got, ok := st.GetTask(task.ID)
	if !ok {
		t.Fatal("task not found")
	}
	if got.Progress != 40 || got.Stage != "копирование диска" || !got.Cancellable {
		t.Fatalf("progress not recorded: %+v", got)
	}

	if err := st.CancelTask(task.ID); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	got, _ = st.GetTask(task.ID)
	if got.State != TaskCancelled || got.FinishedAt == nil {
		t.Fatalf("task not cancelled: %+v", got)
	}

	running, err := st.StartTask("vm.import", "legacy", "dmitry")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	n, err := st.InterruptRunningTasks()
	if err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if n != 1 {
		t.Fatalf("interrupted %d tasks, want 1", n)
	}
	got, _ = st.GetTask(running.ID)
	if got.State != TaskInterrupted || got.Message == "" {
		t.Fatalf("task not marked interrupted: %+v", got)
	}
}

func TestPersistence(t *testing.T) {
	dir := t.TempDir()

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	vm := VM{
		Name:       "web-01",
		Template:   "debian-12",
		MemoryMiB:  2048,
		VCPUs:      2,
		DiskPath:   filepath.Join(dir, "disks", "web-01.qcow2"),
		DiskFormat: "qcow2",
		CreatedAt:  time.Now().UTC().Truncate(time.Second),
	}
	if err := s.PutVM(vm); err != nil {
		t.Fatalf("put vm: %v", err)
	}
	if err := s.PutTemplate(Template{Name: "debian-12", BaseImage: "/tmp/base.qcow2", MemoryMiB: 1024, VCPUs: 2, DiskGiB: 10}); err != nil {
		t.Fatalf("put template: %v", err)
	}
	task, err := s.StartTask("vm.create", "web-01", "dmitry")
	if err != nil {
		t.Fatalf("start task: %v", err)
	}
	if err := s.FinishTask(task.ID, nil); err != nil {
		t.Fatalf("finish task: %v", err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	got, ok := reopened.GetVM("web-01")
	if !ok {
		t.Fatal("vm did not survive the restart")
	}
	if got.MemoryMiB != 2048 || got.Template != "debian-12" {
		t.Fatalf("vm metadata lost: %+v", got)
	}
	if _, ok := reopened.GetTemplate("debian-12"); !ok {
		t.Fatal("template did not survive the restart")
	}
	tasks := reopened.ListTasks(10)
	if len(tasks) != 1 || tasks[0].State != TaskDone {
		t.Fatalf("task state lost: %+v", tasks)
	}
	if tasks[0].Actor != "dmitry" {
		t.Fatalf("task actor lost: %q", tasks[0].Actor)
	}
	if tasks[0].FinishedAt == nil {
		t.Fatal("finished task has no finish time")
	}
}

func TestDeleteMissing(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := s.DeleteVM("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestMigrationFromV1(t *testing.T) {
	dir := t.TempDir()
	legacy := `{
	  "version": 1,
	  "vms": [{"name": "old-vm", "disk_path": "/x/old-vm.qcow2", "memory_mib": 1024, "vcpus": 2}],
	  "templates": [],
	  "tasks": []
	}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(legacy), 0o644); err != nil {
		t.Fatalf("write legacy: %v", err)
	}

	s, err := Open(dir)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	vm, ok := s.GetVM("old-vm")
	if !ok {
		t.Fatal("the migrated vm is gone")
	}
	if vm.Datastore != "local" {
		t.Fatalf("datastore was not filled in: %q", vm.Datastore)
	}
	if vm.DiskFormat != "qcow2" {
		t.Fatalf("disk format was not filled in: %q", vm.DiskFormat)
	}

	// The migrated document is written back, so the next open is a no-op.
	raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse back: %v", err)
	}
	if doc.Version != CurrentVersion {
		t.Fatalf("version = %d, want %d", doc.Version, CurrentVersion)
	}
}

func TestRefusesNewerMetadata(t *testing.T) {
	dir := t.TempDir()
	future := `{"version": 99, "vms": []}`
	if err := os.WriteFile(filepath.Join(dir, "state.json"), []byte(future), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("a document from a newer build must be refused, not silently downgraded")
	}
}

func TestVMListSorted(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, name := range []string{"c", "a", "b"} {
		if err := s.PutVM(VM{Name: name}); err != nil {
			t.Fatalf("put: %v", err)
		}
	}
	vms := s.ListVMs()
	for i, want := range []string{"a", "b", "c"} {
		if vms[i].Name != want {
			t.Fatalf("position %d: want %s, got %s", i, want, vms[i].Name)
		}
	}
}
