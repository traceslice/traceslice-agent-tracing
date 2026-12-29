package state

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestHelperHoldLockProcess(t *testing.T) {
	lockPath := os.Getenv("TRACESLICE_TEST_HOLD_LOCK_PATH")
	if lockPath == "" {
		return
	}
	readyFile := os.Getenv("TRACESLICE_TEST_HOLD_LOCK_READY")
	unlock, err := LockFile(context.Background(), lockPath)
	if err != nil {
		t.Fatalf("helper LockFile: %v", err)
	}
	_ = unlock // intentionally exit without calling unlock to verify OS releases lock on exit
	if readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("locked"), 0o600)
	}
	time.Sleep(250 * time.Millisecond)
	os.Exit(0)
}

func TestLockFileMutualExclusionAndAutoReleaseOnExit(t *testing.T) {
	tmp := t.TempDir()
	lockPath := filepath.Join(tmp, "opencode.lock")
	readyFile := filepath.Join(tmp, "ready")

	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLockProcess$")
	cmd.Env = append(os.Environ(),
		"TRACESLICE_TEST_HOLD_LOCK_PATH="+lockPath,
		"TRACESLICE_TEST_HOLD_LOCK_READY="+readyFile,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}

	// Wait until child holds the lock.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		_ = cmd.Process.Kill()
		t.Fatalf("helper did not acquire lock in time")
	}

	// Attempting to acquire with a short timeout must fail while child holds the lock.
	shortCtx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	if unlock, err := LockFile(shortCtx, lockPath); err == nil {
		unlock()
		t.Fatalf("expected LockFile to block while held by another process")
	}

	// Wait for child to exit (without calling unlock); OS must release the lock automatically.
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper wait: %v", err)
	}

	acquireCtx, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	unlock, err := LockFile(acquireCtx, lockPath)
	if err != nil {
		t.Fatalf("expected LockFile to succeed after holder process exited: %v", err)
	}
	unlock()
}
