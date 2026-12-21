//go:build windows

package backingimage

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  byte
	Directory      byte
	Padding        [2]byte
}

func getFileActualSize(info os.FileInfo, f *os.File) int64 {
	if f == nil {
		return info.Size()
	}
	var std fileStandardInfo
	err := windows.GetFileInformationByHandleEx(
		windows.Handle(f.Fd()),
		windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&std)),
		uint32(unsafe.Sizeof(std)),
	)
	if err != nil {
		return info.Size()
	}
	return std.AllocationSize
}
