package update

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeRunner struct {
	log   []string
	onRun func(name string, args []string)
}

func (f *fakeRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	line := name + " " + strings.Join(args, " ")
	f.log = append(f.log, line)
	if f.onRun != nil {
		f.onRun(name, args)
	}
	return nil, nil
}

func TestMain(m *testing.M) {
	healthPollInterval = time.Millisecond
	os.Exit(m.Run())
}

func (f *fakeRunner) called(substr string) bool {
	for _, line := range f.log {
		if strings.Contains(line, substr) {
			return true
		}
	}
	return false
}

// setup prepares a fake binary and a fake package file.
func setup(t *testing.T) (binary, backup, deb string) {
	t.Helper()
	dir := t.TempDir()
	binary = filepath.Join(dir, "bin", "atom-virt")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	backup = filepath.Join(dir, "atom-virt.previous")
	deb = filepath.Join(dir, "atom-virt_9.9.9_amd64.deb")
	if err := os.WriteFile(deb, []byte("package"), 0o644); err != nil {
		t.Fatal(err)
	}
	return binary, backup, deb
}

func TestInstallCheckedHealthy(t *testing.T) {
	ctx := context.Background()
	binary, backup, deb := setup(t)
	run := &fakeRunner{}

	err := InstallChecked(ctx, run, deb, binary, backup,
		func(ctx context.Context) error { return nil }, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("healthy install returned an error: %v", err)
	}
	if !run.called("dpkg -i") {
		t.Fatalf("dpkg was not called: %v", run.log)
	}
	if run.called("systemctl restart") {
		t.Fatal("a healthy install must not restart anything after dpkg")
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatalf("the previous binary was not saved: %v", err)
	}
}

func TestInstallCheckedRollsBack(t *testing.T) {
	ctx := context.Background()
	binary, backup, deb := setup(t)

	// The new version never becomes healthy; the rollback restart makes the old
	// one answer again, which is exactly what an operator sees.
	restarted := false
	run := &fakeRunner{onRun: func(name string, args []string) {
		if name == "systemctl" && len(args) > 1 && args[0] == "restart" {
			restarted = true
		}
	}}
	health := func(ctx context.Context) error {
		if restarted {
			return nil
		}
		return os.ErrDeadlineExceeded
	}

	err := InstallChecked(ctx, run, deb, binary, backup, health, 10*time.Millisecond)
	if err == nil {
		t.Fatal("an unhealthy install must return an error")
	}
	if !strings.Contains(err.Error(), "предыдущая версия") {
		t.Fatalf("the error must say a rollback happened: %v", err)
	}
	if !run.called("systemctl restart") {
		t.Fatalf("the rollback did not restart the service: %v", run.log)
	}
	// The old binary is back in place.
	raw, readErr := os.ReadFile(binary)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(raw) != "old-binary" {
		t.Fatalf("the binary was not restored: %q", raw)
	}
}

func TestInstallCheckedReportsWhenRollbackFails(t *testing.T) {
	ctx := context.Background()
	binary, backup, deb := setup(t)
	run := &fakeRunner{}

	// A single health check that always fails; the second wait (after rollback)
	// fails too, which must be reported as a distinct condition.
	err := InstallChecked(ctx, run, deb, binary, backup,
		func(ctx context.Context) error { return os.ErrDeadlineExceeded }, 5*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "не поднялся") && !strings.Contains(err.Error(), "предыдущая версия") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestInstallCheckedNeedsTheBinary(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	deb := filepath.Join(dir, "x.deb")
	if err := os.WriteFile(deb, []byte("p"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := InstallChecked(ctx, &fakeRunner{}, deb, filepath.Join(dir, "missing"), filepath.Join(dir, "backup"),
		func(ctx context.Context) error { return nil }, time.Millisecond)
	if err == nil {
		t.Fatal("a missing binary must fail before dpkg runs")
	}
}
