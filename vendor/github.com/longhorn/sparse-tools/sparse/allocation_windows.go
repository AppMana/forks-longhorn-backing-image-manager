package sparse

import (
	"fmt"
	"os"
	"path/filepath"
)

const (
	allocationProbeSize   = 1 << 20
	allocationProbeOffset = 8192
)

// AllocationUnit measures the unit in which the volume holding dir allocates
// sparse files: it writes one 4 KiB block into a sparse probe file and returns
// the length of the allocated range that contains it. NTFS with 4 KiB
// clusters and ReFS with 64 KiB clusters allocate 64 KiB; ReFS with 4 KiB
// clusters allocates 4 KiB.
func AllocationUnit(dir string) (int64, error) {
	probe, err := os.CreateTemp(dir, ".longhorn-allocation-probe-*")
	if err != nil {
		return 0, fmt.Errorf("failed to create the allocation probe in %v: %w", dir, err)
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return 0, err
	}
	defer os.Remove(name)

	file, err := openDirectFile(name, os.O_RDWR, 0600, false)
	if err != nil {
		return 0, err
	}
	defer file.Close()
	if err := file.Truncate(allocationProbeSize); err != nil {
		return 0, err
	}
	if _, err := file.WriteAt(AllocateAligned(BlockSize), allocationProbeOffset); err != nil {
		return 0, err
	}
	ranges, _, err := queryVolumeAllocatedRanges(file, 0, allocationProbeSize, 16)
	if err != nil {
		return 0, err
	}
	for _, r := range ranges {
		if int64(r.Logical) <= allocationProbeOffset && int64(r.Logical+r.Length) >= allocationProbeOffset+BlockSize {
			return int64(r.Length), nil
		}
	}
	return 0, fmt.Errorf("the allocation probe in %v reported %v, which does not hold the block it wrote", dir, ranges)
}

// CreateSparseFile creates name, replacing any file there, as an empty sparse
// file for a writer that writes it through its own handle.
func CreateSparseFile(name string) (*os.File, error) {
	return openLayerFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0666, 0)
}

// AdoptAllocation gives name, a sparse file a writer outside this package
// filled, the allocation map of the blocks written to it. It is exact when the
// writer started from an empty sparse file and wrote only whole blocks of
// blockSize at multiples of blockSize, allocating every block it wrote, and
// the volume allocates in a unit that divides blockSize: the volume's
// allocated ranges are then exactly the written blocks. Ranges that are not
// whole blocks mean another writer, and AdoptAllocation fails.
func AdoptAllocation(name string, blockSize int64) error {
	unit, err := AllocationUnit(filepath.Dir(name))
	if err != nil {
		return err
	}
	if blockSize%unit != 0 {
		return fmt.Errorf("the volume of %v allocates in %d-byte units, which do not divide the %d-byte blocks written to it", name, unit, blockSize)
	}
	file, err := openShareDelete(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if mapName, err := allocationMapPath(file); err != nil {
		return err
	} else if info, err := os.Stat(mapName); err == nil && info.Size() != 0 {
		return fmt.Errorf("%v already has blocks in its allocation map", name)
	} else if err != nil && !os.IsNotExist(err) {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	m := newAllocationMap(file)
	defer m.close()
	m.recovered = true
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, err := m.openStore(true); err != nil {
		return err
	}
	for start := int64(0); start < info.Size(); {
		ranges, more, err := queryVolumeAllocatedRanges(file, start, info.Size()-start, 1024)
		if err != nil {
			return err
		}
		for _, r := range ranges {
			begin, end := int64(r.Logical), int64(r.Logical+r.Length)
			if begin%blockSize != 0 || (end%blockSize != 0 && end != info.Size()) {
				return fmt.Errorf("%v has allocated range [%d, %d), which is not whole %d-byte blocks", name, begin, end, blockSize)
			}
			if err := m.update(begin/mapBlock, (end-1)/mapBlock, func(p *mapPage, i int64) {
				setBit(&p.set, i, true)
			}); err != nil {
				return err
			}
			start = end
		}
		if !more {
			break
		}
	}
	return nil
}
