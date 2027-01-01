// Package storagelock stops two bot processes from using one storage folder.
// The Go bot and the Python bot both take an exclusive flock on the same
// file, so a second start of either one fails while the first still runs.
package storagelock

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// FileName is the lock file inside the storage folder. skypixel/app.py locks
// the same name.
const FileName string = "skypixel.lock"

// ErrInUse means another process holds the lock on the storage folder.
var ErrInUse = errors.New("the storage folder is in use")

// InUseError is the error Acquire returns when another process holds the
// lock. Its message is one line for the operator and matches the Python bot.
type InUseError struct {
	Dir string
}

func (e *InUseError) Error() string {
	return fmt.Sprintf("Another Skypixel bot is already using the storage folder %s. Stop it before you start this one.", e.Dir)
}

// Is makes errors.Is(err, ErrInUse) true for an InUseError.
func (e *InUseError) Is(target error) bool {
	return target == ErrInUse
}

// Lock is a held lock on a storage folder.
type Lock struct {
	file *os.File
}

// Acquire creates dir if it does not exist and takes a non-blocking
// exclusive lock on its lock file. It returns an *InUseError when another
// process holds the lock. The lock lasts until Close or until the process
// exits.
func Acquire(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create the storage folder %s: %w", dir, err)
	}
	path := filepath.Join(dir, FileName)
	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open the storage lock %s: %w", path, err)
	}
	if err := flock(file, syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		closeErr := file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &InUseError{Dir: dir}
		}
		return nil, errors.Join(fmt.Errorf("lock the storage folder %s: %w", dir, err), closeErr)
	}
	return &Lock{file: file}, nil
}

// flock calls flock(2) on the file, retrying when a signal interrupts it.
func flock(file *os.File, how int) error {
	raw, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var lockErr error
	if err := raw.Control(func(fd uintptr) {
		for {
			lockErr = syscall.Flock(int(fd), how)
			if !errors.Is(lockErr, syscall.EINTR) {
				return
			}
		}
	}); err != nil {
		return err
	}
	return lockErr
}

// Close releases the lock. The lock file stays, so the next start reuses it.
func (l *Lock) Close() error {
	return l.file.Close()
}
