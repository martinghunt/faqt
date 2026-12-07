//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package genomedl

import "fmt"

// lockDir cannot lock on this platform, so it only warns.
func lockDir(path string, warn func(string)) (unlock func(), err error) {
	warn(fmt.Sprintf("cannot lock %s on this platform; do not run two downloads into the same directory at once", path))
	return func() {}, nil
}
