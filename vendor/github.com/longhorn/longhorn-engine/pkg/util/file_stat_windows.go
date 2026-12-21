package util

import (
	"fmt"
	"os"
	"unsafe"

	"github.com/sirupsen/logrus"
	"golang.org/x/sys/windows"

	"github.com/longhorn/sparse-tools/sparse"
)

type fileStandardInfo struct {
	AllocationSize int64
	EndOfFile      int64
	NumberOfLinks  uint32
	DeletePending  byte
	Directory      byte
	Padding        [2]byte
}

func DuplicateDevice(src, dest string) error {
	return fmt.Errorf("block device duplication is not supported on Windows: %s to %s", src, dest)
}

// getFileAllocationSize returns the bytes allocated to a file. For a sparse
// file, a replica layer, that is its 4 KiB blocks from its allocation map, as
// st_blocks counts them on Linux; the volume allocates in larger units.
func getFileAllocationSize(path string) (int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	fiemap := sparse.NewFiemapFile(file)
	defer fiemap.Close()
	info := fileStandardInfo{}
	if err := windows.GetFileInformationByHandleEx(
		windows.Handle(file.Fd()), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)),
	); err != nil {
		return 0, err
	}
	var basic windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &basic); err != nil {
		return 0, err
	}
	if basic.FileAttributes&windows.FILE_ATTRIBUTE_SPARSE_FILE == 0 {
		return info.AllocationSize, nil
	}
	return allocatedRangesSize(fiemap, uint64(info.EndOfFile))
}

func allocatedRangesSize(file *sparse.FiemapFile, end uint64) (int64, error) {
	total := int64(0)
	for start := uint64(0); start < end; {
		_, extents, errno := file.FiemapRegion(1024, start, end-start)
		if errno != 0 {
			return 0, errno
		}
		if len(extents) == 0 {
			break
		}
		for _, e := range extents {
			total += int64(e.Length)
		}
		last := extents[len(extents)-1]
		if last.Flags&sparse.FIEMAP_EXTENT_LAST != 0 {
			break
		}
		start = last.Logical + last.Length
	}
	return total, nil
}

func GetFileActualSize(path string) int64 {
	size, err := getFileAllocationSize(path)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to get size of file %v", path)
		return -1
	}
	return size
}

// GetPlainFileActualSize returns the physical bytes allocated on disk for a
// non-layer file (such as a shared BackingImage file, which has no
// .longhorn-allocation map) without poisoning replica status on sparse files.
func GetPlainFileActualSize(path string) int64 {
	file, err := sparse.NewBufferedFileIoProcessor(path, os.O_RDONLY, 0)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to open plain file %v for size", path)
		return -1
	}
	defer func() { _ = file.Close() }()

	info := fileStandardInfo{}
	if err := windows.GetFileInformationByHandleEx(
		windows.Handle(file.GetFile().Fd()), windows.FileStandardInfo,
		(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)),
	); err != nil {
		logrus.WithError(err).Errorf("Failed to query plain file %v allocation size", path)
		return -1
	}
	return info.AllocationSize
}

func GetHeadFileModifyTimeAndSize(path string) (int64, int64, error) {
	fileInfo, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}
	size, err := getFileAllocationSize(path)
	if err != nil {
		return 0, 0, err
	}
	return int64(fileInfo.ModTime().Nanosecond()), size, nil
}
