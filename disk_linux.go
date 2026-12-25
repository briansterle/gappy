package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// seeksSlowly reports whether path is on an optical or spinning disk, where
// parallel reads cost more in head movement than they gain. Filesystems with
// no block device behind them, such as NFS, btrfs and tmpfs, report false.
func seeksSlowly(path string) bool {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return false
	}
	dev := uint64(st.Dev)
	major := (dev>>8)&0xfff | (dev>>32)&0xfffff000
	minor := dev&0xff | (dev>>12)&0xffffff00
	sys, err := filepath.EvalSymlinks(fmt.Sprintf("/sys/dev/block/%d:%d", major, minor))
	if err != nil {
		return false
	}
	// A partition has no queue of its own; its parent disk does.
	for _, dir := range []string{sys, filepath.Dir(sys)} {
		if b, err := os.ReadFile(filepath.Join(dir, "queue", "rotational")); err == nil {
			return strings.TrimSpace(string(b)) == "1"
		}
	}
	return false
}
