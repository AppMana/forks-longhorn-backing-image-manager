package sparse

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// RemoveName removes a file name, also while the file is open, and like
// os.RemoveAll treats a missing name as removed. Every handle must grant
// FILE_SHARE_DELETE, as sparse-tools handles do. ReFS ignores POSIX delete
// semantics, so a deleted open file keeps its name until the last handle
// closes; renaming it to a tombstone in the same directory first frees the
// name on every filesystem. The tombstone name holds no part of the original
// name, so replica recovery never mistakes it for an image.
func RemoveName(name string) error {
	if _, err := os.Lstat(name); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	mapName, lastName, err := allocationMapOfLastName(name)
	if err != nil {
		return err
	}
	tombstone := filepath.Join(filepath.Dir(name), ".removed-"+hex.EncodeToString(suffix))
	if err := os.Rename(name, tombstone); err != nil {
		return fmt.Errorf("failed to move %v out of the way before removing it: %w", name, err)
	}
	if err := os.Remove(tombstone); err != nil {
		return err
	}
	if lastName {
		if err := os.Remove(mapName); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// allocationMapOfLastName returns the allocation map of the file name names
// and whether name is the file's last name, so removing it removes the file.
func allocationMapOfLastName(name string) (string, bool, error) {
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return "", false, err
	}
	file, err := openShareDelete(name, os.O_RDONLY, 0)
	if err != nil {
		return "", false, err
	}
	defer file.Close()
	var standard fileStandardInfo
	if err := windows.GetFileInformationByHandleEx(windows.Handle(file.Fd()), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&standard)), uint32(unsafe.Sizeof(standard))); err != nil {
		return "", false, err
	}
	mapName, err := allocationMapPath(file)
	if err != nil {
		return "", false, err
	}
	return mapName, standard.NumberOfLinks == 1, nil
}

type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  bool
	Directory      bool
}

// ReplaceName renames oldName to newName, replacing the file newName names,
// and removes the replaced file's allocation map when that was its last name.
func ReplaceName(oldName, newName string) error {
	mapName, lastName, err := allocationMapOfLastName(newName)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(oldName, newName); err != nil {
		return err
	}
	if lastName {
		if err := os.Remove(mapName); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}
