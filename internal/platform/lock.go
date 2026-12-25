package platform

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrDatabaseBusy signals another frigate-tier writer holds the sidecar lock.
var ErrDatabaseBusy = errors.New("database writer lock is busy")

// Lock represents an OS-managed exclusive writer lock on <db>.frigate-tier.lock.
// The sidecar file is intentionally never unlinked so concurrent writers cannot
// lock distinct inodes at the same path.
type Lock struct {
	file *os.File
	path string
}

// AcquireWriterLock acquires a non-blocking exclusive lock for dbPath.
// The OS releases the lock automatically on process exit or SIGKILL.
func AcquireWriterLock(dbPath string) (*Lock, error) {
	resolved, err := filepath.EvalSymlinks(dbPath)
	if err != nil {
		abs, absErr := filepath.Abs(dbPath)
		if absErr != nil {
			return nil, fmt.Errorf("resolve lock target %s: %w", dbPath, absErr)
		}
		resolved = abs
	}
	lockPath := resolved + ".frigate-tier.lock"
	file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, fmt.Errorf("open writer lock %s: %w", lockPath, err)
	}
	if err := lockFileNonBlocking(file); err != nil {
		_ = file.Close()
		if errors.Is(err, ErrDatabaseBusy) {
			return nil, fmt.Errorf("another frigate-tier writer is using %s; try again later: %w", resolved, ErrDatabaseBusy)
		}
		return nil, fmt.Errorf("lock writer sidecar %s: %w", lockPath, err)
	}
	return &Lock{file: file, path: lockPath}, nil
}

// Close releases the OS lock and closes the sidecar handle without unlinking it.
func (l *Lock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockFile(l.file)
	err := l.file.Close()
	l.file = nil
	return err
}
