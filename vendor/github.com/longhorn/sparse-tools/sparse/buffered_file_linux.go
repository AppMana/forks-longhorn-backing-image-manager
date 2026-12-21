//go:build !windows

package sparse

import "os"

func openBufferedFile(name string, flag int, perm os.FileMode, create bool) (*os.File, error) {
	file, err := os.OpenFile(name, flag, perm)
	if err != nil && create {
		file, err = os.Create(name)
	}
	return file, err
}
