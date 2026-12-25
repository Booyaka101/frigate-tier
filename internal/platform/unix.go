//go:build !windows

package platform

import (
	"errors"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func lockFileNonBlocking(file *os.File) error {
	err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return ErrDatabaseBusy
	}
	return err
}

func unlockFile(file *os.File) {
	_ = unix.Flock(int(file.Fd()), unix.LOCK_UN)
}

// StatFS returns disk capacity and available bytes for path or its nearest existing ancestor.
func StatFS(path string) (DiskUsage, error) {
	target := ExistingAncestor(path)
	var stat unix.Statfs_t
	if err := unix.Statfs(target, &stat); err != nil {
		return DiskUsage{}, err
	}
	bsize := uint64(stat.Bsize)
	return DiskUsage{
		Total: stat.Blocks * bsize,
		Free:  stat.Bavail * bsize,
	}, nil
}

// SameFilesystem reports whether left and right reside on the same device.
func SameFilesystem(left, right string) bool {
	li, err := os.Stat(ExistingAncestor(left))
	if err != nil {
		return false
	}
	ri, err := os.Stat(ExistingAncestor(right))
	if err != nil {
		return false
	}
	ls, ok1 := li.Sys().(*syscall.Stat_t)
	rs, ok2 := ri.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return false
	}
	return ls.Dev == rs.Dev
}

// SingleLinkFile reports whether info describes a regular file with link count 1.
func SingleLinkFile(path string, info os.FileInfo) bool {
	if !info.Mode().IsRegular() {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Nlink == 1
}

// FsyncDir flushes directory metadata after atomic file replacement on POSIX systems.
func FsyncDir(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	_ = f.Sync()
}

func terminalColumns() (int, bool) {
	ws, err := unix.IoctlGetWinsize(int(os.Stderr.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 {
		return 0, false
	}
	return int(ws.Col), true
}
