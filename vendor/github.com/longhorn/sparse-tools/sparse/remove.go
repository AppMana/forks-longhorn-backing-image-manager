//go:build !windows

package sparse

import "os"

// RemoveName removes a file name, also while the file is open, and treats a
// missing name as removed.
func RemoveName(name string) error {
	return os.RemoveAll(name)
}

// ReplaceName renames oldName to newName, replacing the file newName names.
func ReplaceName(oldName, newName string) error {
	return os.Rename(oldName, newName)
}
