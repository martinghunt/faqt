//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package genomedl

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// lockDir takes an exclusive lock on path, so that two batch downloads never
// write to the same output directory. The lock is released when the process
// exits, including after a crash, so it never needs removing by hand.
//
// Some network filesystems, such as Lustre mounted without flock support, do
// not implement locking. The download then continues without the lock and
// warn is called.
func lockDir(path string, warn func(string)) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("another download is already using this output directory (lock held on %s)", path)
		}
		if errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.EOPNOTSUPP) {
			warn(fmt.Sprintf("filesystem does not support locking %s; do not run two downloads into the same directory at once", path))
			return func() { _ = f.Close() }, nil
		}
		_ = f.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
