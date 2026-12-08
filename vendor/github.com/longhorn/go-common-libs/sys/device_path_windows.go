package sys

import (
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// ioctlVolumeGetVolumeDiskExtents is IOCTL_VOLUME_GET_VOLUME_DISK_EXTENTS:
// CTL_CODE(IOCTL_VOLUME_BASE, 0, METHOD_BUFFERED, FILE_ANY_ACCESS).
const ioctlVolumeGetVolumeDiskExtents = 0x00560000

// diskExtentSize is sizeof(DISK_EXTENT): DiskNumber, padding, StartingOffset
// and ExtentLength.
const diskExtentSize = 24

// volumeDiskExtentsHeaderSize is the offset of Extents in VOLUME_DISK_EXTENTS.
const volumeDiskExtentsHeaderSize = 8

// FindBlockDeviceForPath returns the physical disk (\\.\PhysicalDriveN)
// backing the volume that contains the given path. The path does not need to
// be a volume root. A volume spanning more than one disk is an error, as a
// stacked Linux device with more than one underlying device is.
func FindBlockDeviceForPath(path string) (string, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("failed to resolve %s: %w", path, err)
	}
	pathPtr, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		return "", err
	}

	mountPoint := make([]uint16, windows.MAX_PATH+1)
	if err := windows.GetVolumePathName(pathPtr, &mountPoint[0], uint32(len(mountPoint))); err != nil {
		return "", fmt.Errorf("failed to find the volume containing %s: %w", absPath, err)
	}
	volumeName := make([]uint16, 50)
	if err := windows.GetVolumeNameForVolumeMountPoint(&mountPoint[0], &volumeName[0], uint32(len(volumeName))); err != nil {
		return "", fmt.Errorf("failed to find the volume name for %s: %w", windows.UTF16ToString(mountPoint), err)
	}

	// \\?\Volume{GUID}\ names the volume's root directory; without the
	// trailing separator it names the volume device itself.
	volumeDevice := strings.TrimSuffix(windows.UTF16ToString(volumeName), `\`)
	diskNumber, err := volumeDiskNumber(volumeDevice)
	if err != nil {
		return "", fmt.Errorf("failed to find the disk backing %s (volume %s): %w", absPath, volumeDevice, err)
	}
	return fmt.Sprintf(`\\.\PhysicalDrive%d`, diskNumber), nil
}

func volumeDiskNumber(volumeDevice string) (uint32, error) {
	devicePtr, err := windows.UTF16PtrFromString(volumeDevice)
	if err != nil {
		return 0, err
	}
	handle, err := windows.CreateFile(devicePtr, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(handle)

	// Room for exactly one extent: a volume on more than one disk does not
	// fit and is reported as ERROR_MORE_DATA.
	buf := make([]byte, volumeDiskExtentsHeaderSize+diskExtentSize)
	var returned uint32
	err = windows.DeviceIoControl(handle, ioctlVolumeGetVolumeDiskExtents, nil, 0,
		&buf[0], uint32(len(buf)), &returned, nil)
	if err == windows.ERROR_MORE_DATA {
		return 0, fmt.Errorf("volume spans %d disks", binary.LittleEndian.Uint32(buf[0:4]))
	}
	if err != nil {
		return 0, err
	}
	if count := binary.LittleEndian.Uint32(buf[0:4]); count != 1 {
		return 0, fmt.Errorf("volume has %d disk extents", count)
	}
	return binary.LittleEndian.Uint32(buf[volumeDiskExtentsHeaderSize : volumeDiskExtentsHeaderSize+4]), nil
}
