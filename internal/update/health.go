package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// healthPollInterval is how often the checker is asked. It is a variable so\n// tests do not have to wait seconds.\nvar healthPollInterval = 2 * time.Second\n\n// healthPollInterval is how often the checker is asked. It is a variable so
// tests do not have to wait seconds.
var healthPollInterval = 2 * time.Second

// HealthChecker reports whether the freshly installed version actually serves.
type HealthChecker func(ctx context.Context) error

// InstallChecked installs a package, waits for the service to become healthy
// and rolls back to the previous binary if it does not.
//
// dpkg alone cannot tell us whether the new version starts: the package command
// returns before systemd has even tried. Without this check a broken release
// leaves a host with a dead panel and no way back except a manual download.
func InstallChecked(ctx context.Context, run Runner, debPath, binary, backup string, health HealthChecker, timeout time.Duration) error {
	if backup == "" {
		backup = filepath.Join(filepath.Dir(debPath), "atom-virt.previous")
	}
	if err := copyExecutable(binary, backup); err != nil {
		return fmt.Errorf("сохранить текущий бинарник: %w", err)
	}
	if err := Install(ctx, run, debPath); err != nil {
		return err
	}

	wait := timeout
	if wait <= 0 {
		wait = time.Minute
	}
	if err := waitHealthy(ctx, health, wait); err == nil {
		return nil
	}

	// The new version does not answer. Put the old binary back and say what
	// happened instead of leaving the host to be fixed by hand.
	if err := copyExecutable(backup, binary); err != nil {
		return fmt.Errorf("обновление не прошло проверку, и откат не удался: %w", err)
	}
	if out, err := run.Run(ctx, "systemctl", "restart", "atom-virt.service"); err != nil {
		return fmt.Errorf("обновление не прошло проверку, откат установлен, но перезапуск не удался: %v: %s",
			err, out)
	}
	if err := waitHealthy(ctx, health, wait); err != nil {
		return fmt.Errorf("обновление не прошло проверку, откат установлен, но сервис не поднялся: %w", err)
	}
	return fmt.Errorf("обновление не прошло проверку; возвращена предыдущая версия")
}

// waitHealthy polls until the checker succeeds or the timeout expires.
func waitHealthy(ctx context.Context, health HealthChecker, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var last error
	for {
		if err := health(ctx); err == nil {
			return nil
		} else {
			last = err
		}
		if time.Now().After(deadline) {
			if last == nil {
				last = fmt.Errorf("сервис не ответил за %s", timeout)
			}
			return last
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(healthPollInterval):
		}
	}
}

// copyExecutable copies a binary and keeps it executable.
func copyExecutable(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, 0o755)
}
