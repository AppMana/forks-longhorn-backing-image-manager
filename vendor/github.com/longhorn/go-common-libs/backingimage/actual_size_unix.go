//go:build !windows

package backingimage

import (
	"os"
	"syscall"
)

func getFileActualSize(info os.FileInfo, _ *os.File) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return info.Size()
}
