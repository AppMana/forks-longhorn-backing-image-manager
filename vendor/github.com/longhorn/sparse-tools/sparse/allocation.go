//go:build !windows

package sparse

import "os"

// AllocationUnit is the file system block size on Linux, where FIEMAP reports
// extents in it.
func AllocationUnit(dir string) (int64, error) {
	return BlockSize, nil
}

// CreateSparseFile creates name, replacing any file there.
func CreateSparseFile(name string) (*os.File, error) {
	return os.Create(name)
}

// AdoptAllocation is a no-op on Linux, where the file system records the
// blocks written to a file.
func AdoptAllocation(name string, blockSize int64) error {
	return nil
}
