//go:build windows

package genomedl

import (
	"errors"
	"fmt"
	"syscall"
)

const errorSharingViolation syscall.Errno = 32

// lockDir opens path with no sharing allowed, so that two batch downloads never
// write to the same output directory. Windows releases the handle when the
// process exits, including after a crash.
func lockDir(path string, warn func(string)) (unlock func(), err error) {
	name, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		if errors.Is(err, errorSharingViolation) {
			return nil, fmt.Errorf("another download is already using this output directory (lock held on %s)", path)
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() { _ = syscall.CloseHandle(handle) }, nil
}
