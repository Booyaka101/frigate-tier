//go:build windows

package platform

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func lockFileNonBlocking(file *os.File) error {
	var overlapped windows.Overlapped
	err := windows.LockFileEx(
		windows.Handle(file.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0,
		1,
		0,
		&overlapped,
	)
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return ErrDatabaseBusy
	}
	return err
}

func unlockFile(file *os.File) {
	var overlapped windows.Overlapped
	_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
}

// StatFS returns disk capacity and available bytes for path or its nearest existing ancestor.
func StatFS(path string) (DiskUsage, error) {
	target := ExistingAncestor(path)
	ptr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return DiskUsage{}, err
	}
	var freeAvail, total, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &total, &totalFree); err != nil {
		return DiskUsage{}, err
	}
	return DiskUsage{Total: total, Free: freeAvail}, nil
}

func fileInfoByPath(path string) (windows.ByHandleFileInformation, error) {
	var out windows.ByHandleFileInformation
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return out, err
	}
	handle, err := windows.CreateFile(
		ptr,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return out, err
	}
	defer windows.CloseHandle(handle)
	err = windows.GetFileInformationByHandle(handle, &out)
	return out, err
}

// SameFilesystem reports whether left and right reside on the same volume.
func SameFilesystem(left, right string) bool {
	li, err := fileInfoByPath(ExistingAncestor(left))
	if err != nil {
		return false
	}
	ri, err := fileInfoByPath(ExistingAncestor(right))
	if err != nil {
		return false
	}
	return li.VolumeSerialNumber == ri.VolumeSerialNumber
}

// SingleLinkFile reports whether info describes a regular file with link count 1.
func SingleLinkFile(path string, info os.FileInfo) bool {
	if !info.Mode().IsRegular() {
		return false
	}
	hi, err := fileInfoByPath(path)
	if err != nil {
		return false
	}
	return hi.NumberOfLinks == 1
}

// FsyncDir is a no-op on Windows because directory handles do not support fsync.
func FsyncDir(string) {}

func terminalColumns() (int, bool) {
	var info windows.ConsoleScreenBufferInfo
	err := windows.GetConsoleScreenBufferInfo(windows.Handle(os.Stderr.Fd()), &info)
	if err != nil {
		return 0, false
	}
	cols := int(info.Window.Right - info.Window.Left + 1)
	if cols <= 0 {
		return 0, false
	}
	return cols, true
}
