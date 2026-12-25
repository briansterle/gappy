//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package main

import (
	"os"
	"syscall"
)

// flockDir takes an exclusive lock on dir, waiting for another gappy process
// to finish with it. It locks the directory itself, so no lock file is left in
// the store. Some network filesystems can't lock a directory. There the write
// goes ahead unlocked, as it always did.
func flockDir(dir string) (unlock func()) {
	f, err := os.Open(dir)
	if err != nil {
		return func() {}
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	return func() { f.Close() } // closing drops the lock
}
