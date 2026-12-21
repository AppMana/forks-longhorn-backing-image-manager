package backingimage

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"time"

	"github.com/longhorn/go-common-libs/exec"
)

const (
	QemuImgBinary = "qemu-img"
	qcowMagic     = 0x514649fb
)

type ImageInfo struct {
	Format string `json:"format"`

	// physical image file size on disk
	ActualSize int64 `json:"actual-size"`
	// claimed size of the guest disk.
	// For qcow2 files, VirtualSize may be larger than the physical image file size on disk.
	// For raw files, `qemu-img info` will report VirtualSize as being the same as the ActualSize.
	VirtualSize int64 `json:"virtual-size"`
}

type QemuImgExecutor struct {
	exec exec.ExecuteInterface
}

func NewQemuImgExecutor() *QemuImgExecutor {
	return newQemuImgExecutor(exec.NewExecutor())
}

func newQemuImgExecutor(exec exec.ExecuteInterface) *QemuImgExecutor {
	return &QemuImgExecutor{exec: exec}
}

func (ex *QemuImgExecutor) Exec(envs []string, args ...string) (string, error) {
	return ex.exec.Execute(envs, QemuImgBinary, args, time.Minute)
}

// InspectImageFile inspects a backing image file in pure Go without shelling out
// to qemu-img, recognizing QCOW2 v2/v3 headers and raw image files.
func InspectImageFile(filePath string) (ImageInfo, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return ImageInfo{}, err
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return ImageInfo{}, err
	}
	actualSize := getFileActualSize(stat, f)

	var hdr [72]byte
	n, readErr := io.ReadFull(f, hdr[:])
	if (readErr == nil || errors.Is(readErr, io.ErrUnexpectedEOF)) && n >= 32 {
		magic := binary.BigEndian.Uint32(hdr[0:4])
		version := binary.BigEndian.Uint32(hdr[4:8])
		if magic == qcowMagic && (version == 2 || version == 3) {
			virtualSize := int64(binary.BigEndian.Uint64(hdr[24:32]))
			return ImageInfo{
				Format:      "qcow2",
				ActualSize:  actualSize,
				VirtualSize: virtualSize,
			}, nil
		}
	}

	return ImageInfo{
		Format:      "raw",
		ActualSize:  actualSize,
		VirtualSize: stat.Size(),
	}, nil
}

func (ex *QemuImgExecutor) GetImageInfo(filePath string) (imgInfo ImageInfo, err error) {
	output, err := ex.Exec([]string{}, "info", "--output=json", filePath)
	if err != nil {
		if errors.Is(err, osexec.ErrNotFound) {
			return InspectImageFile(filePath)
		}
		return
	}
	err = json.Unmarshal([]byte(output), &imgInfo)
	return
}
