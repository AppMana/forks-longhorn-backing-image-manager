package backupstore

import (
	"os"
)

// fillZeros writes a block of zeros, allocating it as fallocate does on
// Linux: the zeros are the restored delta's data for that block.
func fillZeros(volume *os.File, offset, length int64) error {
	zeros := make([]byte, 1<<20)
	for written := int64(0); written < length; {
		n := min(int64(len(zeros)), length-written)
		if _, err := volume.WriteAt(zeros[:n], offset+written); err != nil {
			return err
		}
		written += n
	}
	return nil
}
