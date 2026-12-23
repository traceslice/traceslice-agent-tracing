package state

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const lockPollInterval = 15 * time.Millisecond

// LockFile acquires an exclusive, cross-process OS advisory file lock on path.
// The lock is automatically released by the operating system if the process exits or crashes.
// Callers should invoke the returned unlock function when done; the lock file itself is kept
// on disk so concurrent processes always contend on the same inode/handle.
func LockFile(ctx context.Context, path string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create lock dir for %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", path, err)
	}

	for {
		locked, err := tryLockFile(f)
		if err != nil {
			_ = f.Close()
			return nil, fmt.Errorf("lock file %s: %w", path, err)
		}
		if locked {
			var once sync.Once
			return func() {
				once.Do(func() {
					_ = unlockFile(f)
					_ = f.Close()
				})
			}, nil
		}

		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("wait for lock file %s: %w", path, ctx.Err())
		case <-time.After(lockPollInterval):
		}
	}
}
