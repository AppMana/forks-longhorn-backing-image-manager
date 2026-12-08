package sparse

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows volumes allocate sparse files in units of their own choosing: NTFS
// in 64 KiB units with 4 KiB clusters, ReFS in clusters of 4 KiB or 64 KiB.
// A replica layer is the set of 4 KiB blocks written to it, as Linux reports
// them through FIEMAP, so on Windows each layer file has that set in an
// allocation map. The layer's bytes stay as upstream stores them; the map
// replaces FSCTL_QUERY_ALLOCATED_RANGES for every reader of the layer's
// extents. The map is a file in the layer's directory named after the
// layer's volume serial number and file ID, so it follows the layer through
// renames and hard links. ReFS limits alternate data streams to 128 KiB, too
// little for the map of a large layer.
//
// The map is a sequence of 4 KiB pages. A page holds, for mapBlocksPerPage
// consecutive blocks, a set bit (the block is the layer's) and a pending bit
// (the block's bytes are being changed), a page index and a CRC-32C. Pages are
// written with FILE_FLAG_NO_BUFFERING | FILE_FLAG_WRITE_THROUGH.
//
// A write to blocks the layer does not hold marks them pending, writes the
// data through to the volume, then marks them set and not pending; only then
// does it return. Punching blocks the layer holds marks them pending and not
// set, zeroes them, then clears pending. A block that is pending and not set
// was being written or punched when the writer stopped: its upstream content
// is zeros, either the hole before the write or the hole the punch made, so
// recovery zeroes it and clears pending. Only the layer's writer recovers, on
// its first change to the layer or when asked, since another process may be
// in the middle of writing it. A page that fails its check, or a map that is
// missing from a file the volume has allocated space to, cannot be recovered
// exactly; every operation on such a layer fails.

const (
	allocationMapDir       = ".longhorn-allocation"
	mapBlock               = BlockSize
	mapPageSize            = 4096
	mapPageHeader          = 16
	mapBitmapBytes         = (mapPageSize - mapPageHeader) / 2
	mapBlocksPerPage       = mapBitmapBytes * 8
)

var mapMagic = [4]byte{'L', 'H', 'A', 'M'}

var crc32c = crc32.MakeTable(crc32.Castagnoli)

// ErrAllocationMapInvalid reports a layer whose allocation map is missing or
// damaged. Its allocation cannot be reconstructed exactly.
var ErrAllocationMapInvalid = errors.New("allocation map invalid")

type mapPage struct {
	index uint32
	set   [mapBitmapBytes]byte
	pend  [mapBitmapBytes]byte
}

func bit(b *[mapBitmapBytes]byte, i int64) bool { return b[i/8]&(1<<(i%8)) != 0 }
func setBit(b *[mapBitmapBytes]byte, i int64, v bool) {
	if v {
		b[i/8] |= 1 << (i % 8)
	} else {
		b[i/8] &^= 1 << (i % 8)
	}
}

func (p *mapPage) empty() bool {
	for i := range p.set {
		if p.set[i] != 0 || p.pend[i] != 0 {
			return false
		}
	}
	return true
}

func (p *mapPage) encode(buf []byte) {
	copy(buf[0:4], mapMagic[:])
	binary.LittleEndian.PutUint32(buf[4:8], p.index)
	binary.LittleEndian.PutUint32(buf[8:12], 0)
	copy(buf[mapPageHeader:], p.set[:])
	copy(buf[mapPageHeader+mapBitmapBytes:], p.pend[:])
	binary.LittleEndian.PutUint32(buf[12:16], pageChecksum(buf))
}

func pageChecksum(buf []byte) uint32 {
	c := crc32.Update(0, crc32c, buf[0:12])
	return crc32.Update(c, crc32c, buf[mapPageHeader:mapPageSize])
}

func decodePage(buf []byte, index uint32) (*mapPage, error) {
	p := &mapPage{index: index}
	zero := true
	for _, c := range buf {
		if c != 0 {
			zero = false
			break
		}
	}
	if zero {
		return p, nil
	}
	if !equal4(buf[0:4], mapMagic) || binary.LittleEndian.Uint32(buf[4:8]) != index ||
		binary.LittleEndian.Uint32(buf[12:16]) != pageChecksum(buf) {
		return nil, fmt.Errorf("%w: page %d fails its check", ErrAllocationMapInvalid, index)
	}
	copy(p.set[:], buf[mapPageHeader:])
	copy(p.pend[:], buf[mapPageHeader+mapBitmapBytes:])
	for i := range p.set {
		if p.set[i]&p.pend[i] != 0 {
			return nil, fmt.Errorf("%w: page %d has blocks both set and pending", ErrAllocationMapInvalid, index)
		}
	}
	return p, nil
}

func equal4(b []byte, m [4]byte) bool {
	return b[0] == m[0] && b[1] == m[1] && b[2] == m[2] && b[3] == m[3]
}

// allocationMap is the map of one open layer file. Queries read the map from
// the volume every time, so they see changes other processes made; pages the
// writer changes are cached, since a layer has one writer at a time.
type allocationMap struct {
	mu        sync.Mutex
	file      *os.File
	store     *os.File
	through   *os.File
	cache     map[uint32]*mapPage
	recovered bool
}

func newAllocationMap(file *os.File) *allocationMap {
	return &allocationMap{file: file, cache: map[uint32]*mapPage{}}
}

const (
	fileFlagNoBuffering  = 0x20000000
	fileFlagWriteThrough = 0x80000000
)

var procReOpenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// allocationMapPath is the map of file's layer.
func allocationMapPath(file *os.File) (string, error) {
	var id fileIDInfo
	if err := windows.GetFileInformationByHandleEx(windows.Handle(file.Fd()), windows.FileIdInfo,
		(*byte)(unsafe.Pointer(&id)), uint32(unsafe.Sizeof(id))); err != nil {
		return "", fmt.Errorf("failed to get the file ID of %v: %w", file.Name(), err)
	}
	return filepath.Join(filepath.Dir(file.Name()), allocationMapDir, fmt.Sprintf("%016x-%x", id.VolumeSerialNumber, id.FileID)), nil
}

type fileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

func (m *allocationMap) openStore(create bool) (*os.File, error) {
	if m.store != nil {
		return m.store, nil
	}
	name, err := allocationMapPath(m.file)
	if err != nil {
		return nil, err
	}
	if create {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return nil, err
		}
	}
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	disposition := uint32(windows.OPEN_EXISTING)
	if create {
		disposition = windows.OPEN_ALWAYS
	}
	h, err := windows.CreateFile(path, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, disposition, fileFlagNoBuffering|fileFlagWriteThrough, 0)
	if errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
		err = windows.ERROR_FILE_NOT_FOUND
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) && !create {
		h, err = windows.CreateFile(path, windows.GENERIC_READ,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
			nil, disposition, fileFlagNoBuffering, 0)
	}
	if err != nil {
		return nil, err
	}
	if create {
		// A sparse stream holds only the pages written to it, so a layer
		// that writes near its end does not fill the map before them.
		var returned uint32
		if err := windows.DeviceIoControl(h, fsctlSetSparse, nil, 0, nil, 0, &returned, nil); err != nil {
			_ = windows.CloseHandle(h)
			return nil, err
		}
	}
	m.store = os.NewFile(uintptr(h), name)
	return m.store, nil
}

// throughHandle is a second handle on the layer that writes past the system
// cache and the volume's write cache, so data is on the volume before the map
// records it.
func (m *allocationMap) throughHandle() (*os.File, error) {
	if m.through != nil {
		return m.through, nil
	}
	h, _, err := procReOpenFile.Call(m.file.Fd(), uintptr(windows.GENERIC_READ|windows.GENERIC_WRITE),
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
		uintptr(fileFlagNoBuffering|fileFlagWriteThrough))
	if windows.Handle(h) == windows.InvalidHandle {
		return nil, fmt.Errorf("failed to reopen %v for write-through: %w", m.file.Name(), err)
	}
	m.through = os.NewFile(h, m.file.Name())
	return m.through, nil
}

func (m *allocationMap) close() error {
	var errs []error
	if m.store != nil {
		errs = append(errs, m.store.Close())
		m.store = nil
	}
	if m.through != nil {
		errs = append(errs, m.through.Close())
		m.through = nil
	}
	return errors.Join(errs...)
}

// storeOrEmpty opens the map for reading. A file without a map is an empty
// layer when the volume has allocated nothing to it; otherwise its blocks are
// unknown.
func (m *allocationMap) storeOrEmpty() (*os.File, error) {
	store, err := m.openStore(false)
	if err == nil {
		return store, nil
	}
	if !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil, err
	}
	allocated, err := volumeAllocated(m.file)
	if err != nil {
		return nil, err
	}
	if allocated {
		return nil, fmt.Errorf("%w: %v has data but no allocation map", ErrAllocationMapInvalid, m.file.Name())
	}
	return nil, nil
}

func volumeAllocated(file *os.File) (bool, error) {
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	if info.Size() == 0 {
		return false, nil
	}
	ranges, _, err := queryVolumeAllocatedRanges(file, 0, info.Size(), 1)
	if err != nil {
		return false, err
	}
	return len(ranges) > 0, nil
}

func (m *allocationMap) readPageFrom(store *os.File, index uint32) (*mapPage, error) {
	if store == nil {
		return &mapPage{index: index}, nil
	}
	buf := AllocateAligned(mapPageSize)
	n, err := store.ReadAt(buf, int64(index)*mapPageSize)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if n < mapPageSize {
		if n != 0 {
			return nil, fmt.Errorf("%w: page %d is short", ErrAllocationMapInvalid, index)
		}
		return &mapPage{index: index}, nil
	}
	return decodePage(buf, index)
}

// writerPage returns the writer's copy of a page.
func (m *allocationMap) writerPage(index uint32) (*mapPage, error) {
	if p, ok := m.cache[index]; ok {
		return p, nil
	}
	store, err := m.openStore(true)
	if err != nil {
		return nil, err
	}
	p, err := m.readPageFrom(store, index)
	if err != nil {
		return nil, err
	}
	m.cache[index] = p
	return p, nil
}

func (m *allocationMap) writePage(p *mapPage) error {
	store, err := m.openStore(true)
	if err != nil {
		return err
	}
	buf := AllocateAligned(mapPageSize)
	p.encode(buf)
	_, err = store.WriteAt(buf, int64(p.index)*mapPageSize)
	return err
}

// update applies change to each block in [first, last] and writes the pages
// it changed, in order.
func (m *allocationMap) update(first, last int64, change func(p *mapPage, i int64)) error {
	for page := first / mapBlocksPerPage; page <= last/mapBlocksPerPage; page++ {
		p, err := m.writerPage(uint32(page))
		if err != nil {
			return err
		}
		next := *p
		lo, hi := max64(first, page*mapBlocksPerPage), min64(last, (page+1)*mapBlocksPerPage-1)
		for b := lo; b <= hi; b++ {
			change(&next, b-page*mapBlocksPerPage)
		}
		if next == *p {
			continue
		}
		if err := m.writePage(&next); err != nil {
			return err
		}
		*p = next
	}
	return nil
}

func (m *allocationMap) isSet(block int64) (bool, error) {
	p, err := m.writerPage(uint32(block / mapBlocksPerPage))
	if err != nil {
		return false, err
	}
	return bit(&p.set, block%mapBlocksPerPage), nil
}

// recover zeroes the blocks a stopped writer left pending and not set.
func (m *allocationMap) recover() error {
	if m.recovered {
		return nil
	}
	store, err := m.storeOrEmpty()
	if err != nil {
		return err
	}
	if store != nil {
		info, err := store.Stat()
		if err != nil {
			return err
		}
		pages := (info.Size() + mapPageSize - 1) / mapPageSize
		for page := int64(0); page < pages; page++ {
			p, err := m.writerPage(uint32(page))
			if err != nil {
				return err
			}
			for i := int64(0); i < mapBlocksPerPage; i++ {
				if !bit(&p.pend, i) {
					continue
				}
				if err := m.zeroBlocks((page*mapBlocksPerPage+i)*mapBlock, mapBlock); err != nil {
					return err
				}
			}
			next := *p
			next.pend = [mapBitmapBytes]byte{}
			if next != *p {
				if err := m.writePage(&next); err != nil {
					return err
				}
				*p = next
			}
		}
	}
	m.recovered = true
	return nil
}

func (m *allocationMap) zeroBlocks(offset, length int64) error {
	info, err := m.file.Stat()
	if err != nil {
		return err
	}
	if offset >= info.Size() {
		return nil
	}
	if offset+length > info.Size() {
		length = info.Size() - offset
	}
	through, err := m.throughHandle()
	if err != nil {
		return err
	}
	return setZeroData(through, offset, length)
}

// writeAt writes data at offset. Blocks the layer already holds are written
// through write, which is the caller's handle; blocks it does not hold are
// written whole through to the volume and recorded in the map before writeAt
// returns. The parts of those blocks outside data are zeros, their upstream
// content.
func (m *allocationMap) writeAt(data []byte, offset int64, write func([]byte, int64) (int, error)) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.recover(); err != nil {
		return 0, err
	}
	first, last := offset/mapBlock, (offset+int64(len(data))-1)/mapBlock
	allSet := true
	for b := first; b <= last; b++ {
		set, err := m.isSet(b)
		if err != nil {
			return 0, err
		}
		if !set {
			allSet = false
			break
		}
	}
	if allSet {
		return write(data, offset)
	}

	begin := first * mapBlock
	span := AllocateAligned(int((last - first + 1) * mapBlock))
	through, err := m.throughHandle()
	if err != nil {
		return 0, err
	}
	for _, b := range []int64{first, last} {
		set, err := m.isSet(b)
		if err != nil {
			return 0, err
		}
		if set && (b*mapBlock < offset || (b+1)*mapBlock > offset+int64(len(data))) {
			if _, err := through.ReadAt(span[(b-first)*mapBlock:(b-first+1)*mapBlock], b*mapBlock); err != nil && !errors.Is(err, io.EOF) {
				return 0, err
			}
		}
	}
	copy(span[offset-begin:], data)

	if err := m.update(first, last, func(p *mapPage, i int64) {
		if !bit(&p.set, i) {
			setBit(&p.pend, i, true)
		}
	}); err != nil {
		return 0, err
	}
	if _, err := through.WriteAt(span, begin); err != nil {
		return 0, err
	}
	if err := m.update(first, last, func(p *mapPage, i int64) {
		if bit(&p.pend, i) {
			setBit(&p.pend, i, false)
			setBit(&p.set, i, true)
		}
	}); err != nil {
		return 0, err
	}
	return len(data), nil
}

// punchHole gives the blocks entirely inside [offset, offset+length) back to
// the layers below and zeroes the parts of the edge blocks inside the range
// that the layer holds, as FALLOC_FL_PUNCH_HOLE does.
func (m *allocationMap) punchHole(offset, length int64) error {
	if length <= 0 {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.recover(); err != nil {
		return err
	}
	return m.punchHoleLocked(offset, length)
}

func (m *allocationMap) punchHoleLocked(offset, length int64) error {
	if length <= 0 {
		return nil
	}
	end := offset + length
	full0, full1 := (offset+mapBlock-1)/mapBlock, end/mapBlock
	edges := []int64{offset / mapBlock}
	if last := (end - 1) / mapBlock; last != edges[0] {
		edges = append(edges, last)
	}
	for _, b := range edges {
		lo, hi := max64(offset, b*mapBlock), min64(end, (b+1)*mapBlock)
		if lo == b*mapBlock && hi == (b+1)*mapBlock {
			continue
		}
		set, err := m.isSet(b)
		if err != nil {
			return err
		}
		if !set {
			continue
		}
		through, err := m.throughHandle()
		if err != nil {
			return err
		}
		block := AllocateAligned(mapBlock)
		if _, err := through.ReadAt(block, b*mapBlock); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for i := lo; i < hi; i++ {
			block[i-b*mapBlock] = 0
		}
		if _, err := through.WriteAt(block, b*mapBlock); err != nil {
			return err
		}
	}
	if full0 >= full1 {
		return nil
	}
	if err := m.update(full0, full1-1, func(p *mapPage, i int64) {
		if bit(&p.set, i) {
			setBit(&p.set, i, false)
			setBit(&p.pend, i, true)
		}
	}); err != nil {
		return err
	}
	if err := m.zeroBlocks(full0*mapBlock, (full1-full0)*mapBlock); err != nil {
		return err
	}
	return m.update(full0, full1-1, func(p *mapPage, i int64) {
		setBit(&p.pend, i, false)
	})
}

// truncate punches the whole blocks a shrink cuts off before the file shrinks,
// so a writer that stops in between leaves them holes, and growing the file
// again does not bring them back.
func (m *allocationMap) truncate(size int64, truncate func(int64) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.recover(); err != nil {
		return err
	}
	info, err := m.file.Stat()
	if err != nil {
		return err
	}
	if cut := (size + mapBlock - 1) / mapBlock * mapBlock; cut < info.Size() {
		if err := m.punchHoleLocked(cut, info.Size()-cut); err != nil {
			return err
		}
	}
	return truncate(size)
}

// empty truncates the layer to nothing. Its blocks are punched first, so a
// writer that stops before the file is truncated leaves holes. A layer whose
// map is missing or invalid holds nothing anyone can read; it is truncated and
// given an empty map.
func (m *allocationMap) empty() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	info, err := m.file.Stat()
	if err != nil {
		return err
	}
	err = m.recover()
	if err == nil {
		err = m.punchHoleLocked(0, info.Size())
	}
	if err != nil && !errors.Is(err, ErrAllocationMapInvalid) {
		return err
	}
	if err := m.file.Truncate(0); err != nil {
		return err
	}
	if err := m.file.Sync(); err != nil {
		return err
	}
	store, err := m.openStore(true)
	if err != nil {
		return err
	}
	if err := store.Truncate(0); err != nil {
		return err
	}
	if err := store.Sync(); err != nil {
		return err
	}
	m.cache = map[uint32]*mapPage{}
	m.recovered = true
	return nil
}

// extents returns the runs of set blocks in [start, start+length), reading
// the map from the volume.
func (m *allocationMap) extents(start, length int64, maxExtents int) ([]Extent, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	store, err := m.storeOrEmpty()
	if err != nil {
		return nil, false, err
	}
	if length <= 0 {
		return nil, false, nil
	}
	var result []Extent
	end := start + length
	first, last := start/mapBlock, (end-1)/mapBlock
	var page *mapPage
	runStart := int64(-1)
	flush := func(b int64) bool {
		if runStart < 0 {
			return true
		}
		lo, hi := max64(runStart*mapBlock, start), min64(b*mapBlock, end)
		runStart = -1
		if len(result) == maxExtents {
			return false
		}
		result = append(result, Extent{Logical: uint64(lo), Length: uint64(hi - lo)})
		return true
	}
	for b := first; b <= last; b++ {
		if page == nil || int64(page.index) != b/mapBlocksPerPage {
			if page, err = m.readPageFrom(store, uint32(b/mapBlocksPerPage)); err != nil {
				return nil, false, err
			}
		}
		if bit(&page.set, b%mapBlocksPerPage) {
			if runStart < 0 {
				runStart = b
			}
			continue
		}
		if !flush(b) {
			return result, true, nil
		}
	}
	if !flush(last + 1) {
		return result, true, nil
	}
	return result, false, nil
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

type fileZeroDataInformation struct {
	FileOffset      int64
	BeyondFinalZero int64
}

func setZeroData(file *os.File, offset, length int64) error {
	zeroRange := fileZeroDataInformation{FileOffset: offset, BeyondFinalZero: offset + length}
	var returned uint32
	return windows.DeviceIoControl(windows.Handle(file.Fd()), fsctlSetZeroData,
		(*byte)(unsafe.Pointer(&zeroRange)), uint32(unsafe.Sizeof(zeroRange)), nil, 0, &returned, nil)
}

// queryVolumeAllocatedRanges is what the volume has allocated to file, in
// its own allocation unit.
func queryVolumeAllocatedRanges(file *os.File, start, length int64, maxRanges int) ([]Extent, bool, error) {
	input := fileAllocatedRangeBuffer{FileOffset: start, Length: length}
	output := make([]fileAllocatedRangeBuffer, maxRanges)
	var returned uint32
	err := windows.DeviceIoControl(windows.Handle(file.Fd()), fsctlQueryAllocatedRanges,
		(*byte)(unsafe.Pointer(&input)), uint32(unsafe.Sizeof(input)),
		(*byte)(unsafe.Pointer(&output[0])), uint32(uintptr(len(output))*unsafe.Sizeof(output[0])),
		&returned, nil)
	more := errors.Is(err, windows.ERROR_MORE_DATA)
	if err != nil && !more {
		return nil, false, err
	}
	count := int(returned / uint32(unsafe.Sizeof(output[0])))
	result := make([]Extent, 0, count)
	for _, r := range output[:count] {
		result = append(result, Extent{Logical: uint64(r.FileOffset), Length: uint64(r.Length)})
	}
	return result, more, nil
}
