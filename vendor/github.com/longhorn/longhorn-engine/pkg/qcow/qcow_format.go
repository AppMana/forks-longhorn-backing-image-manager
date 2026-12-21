package qcow

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/zstd"
	"github.com/longhorn/sparse-tools/sparse"
)

const (
	qcowMagic uint32 = 0x514649fb

	qcowIncompatDirty        uint64 = 1 << 0
	qcowIncompatCorrupt      uint64 = 1 << 1
	qcowIncompatDataFile     uint64 = 1 << 2
	qcowIncompatCompression  uint64 = 1 << 3
	qcowIncompatExtendedL2   uint64 = 1 << 4
	qcowSupportedIncompatMask       = qcowIncompatDirty | qcowIncompatCompression | qcowIncompatExtendedL2

	qcowOflagCompressed uint64 = 1 << 62
	qcowOflagCopied     uint64 = 1 << 63
	qcowL1OffsetMask    uint64 = 0x00fffffffffffe00
	qcowL2OffsetMask    uint64 = 0x00fffffffffffe00

	qcowCompressionDeflate byte = 0
	qcowCompressionZstd    byte = 1

	maxCachedL2Tables  = 256
	maxCachedClusters  = 64
	defaultClusterBits = 16
	defaultClusterSize = 1 << defaultClusterBits
)

type PureQcow struct {
	file            *sparse.BufferedFileIoProcessor
	version         uint32
	clusterBits     uint
	clusterSize     int64
	virtualSize     int64
	extendedL2      bool
	compressionType byte
	l1Table         []uint64

	mu           sync.Mutex
	l2Cache      map[int64][]byte
	l2Order      []int64
	clusterCache map[int64][]byte
	clusterOrder []int64
}

func OpenPure(path string) (*PureQcow, error) {
	f, err := sparse.NewBufferedFileIoProcessor(path, os.O_RDONLY, 0444)
	if err != nil {
		return nil, err
	}
	q, err := initPureQcow(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return q, nil
}

func initPureQcow(f *sparse.BufferedFileIoProcessor) (*PureQcow, error) {
	var hdr [112]byte
	n, err := f.ReadAt(hdr[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("failed to read qcow2 header: %w", err)
	}
	if n < 72 {
		return nil, fmt.Errorf("invalid qcow2 header length %d", n)
	}

	magic := binary.BigEndian.Uint32(hdr[0:4])
	if magic != qcowMagic {
		return nil, fmt.Errorf("invalid qcow2 magic 0x%08x", magic)
	}
	version := binary.BigEndian.Uint32(hdr[4:8])
	if version != 2 && version != 3 {
		return nil, fmt.Errorf("unsupported qcow2 version %d", version)
	}
	if backingOffset := binary.BigEndian.Uint64(hdr[8:16]); backingOffset != 0 {
		return nil, fmt.Errorf("qcow2 backing file chains are unsupported")
	}

	clusterBits := uint(binary.BigEndian.Uint32(hdr[20:24]))
	if clusterBits < 9 || clusterBits > 21 {
		return nil, fmt.Errorf("invalid qcow2 cluster_bits %d", clusterBits)
	}
	clusterSize := int64(1) << clusterBits

	rawSize := binary.BigEndian.Uint64(hdr[24:32])
	if rawSize > (1<<63 - 1) {
		return nil, fmt.Errorf("qcow2 virtual size %d overflows int64", rawSize)
	}
	if cryptMethod := binary.BigEndian.Uint32(hdr[32:36]); cryptMethod != 0 {
		return nil, fmt.Errorf("encrypted qcow2 images are unsupported (crypt_method=%d)", cryptMethod)
	}

	l1Size := binary.BigEndian.Uint32(hdr[36:40])
	l1TableOffset := int64(binary.BigEndian.Uint64(hdr[40:48]))

	var extendedL2 bool
	compressionType := qcowCompressionDeflate
	if version == 3 {
		if n < 104 {
			return nil, fmt.Errorf("truncated qcow2 v3 header (%d bytes)", n)
		}
		incompat := binary.BigEndian.Uint64(hdr[72:80])
		if incompat&qcowIncompatCorrupt != 0 {
			return nil, fmt.Errorf("qcow2 image is marked corrupt")
		}
		if incompat&qcowIncompatDataFile != 0 {
			return nil, fmt.Errorf("qcow2 external data files are unsupported")
		}
		if incompat & ^qcowSupportedIncompatMask != 0 {
			return nil, fmt.Errorf("unsupported qcow2 incompatible_features 0x%x", incompat)
		}
		extendedL2 = incompat&qcowIncompatExtendedL2 != 0
		headerLen := binary.BigEndian.Uint32(hdr[100:104])
		if incompat&qcowIncompatCompression != 0 {
			if headerLen < 105 || n < 105 {
				return nil, fmt.Errorf("qcow2 compression feature set without compression_type header byte")
			}
			compressionType = hdr[104]
		} else if headerLen >= 105 && n >= 105 {
			compressionType = hdr[104]
		}
		if compressionType != qcowCompressionDeflate && compressionType != qcowCompressionZstd {
			return nil, fmt.Errorf("unsupported qcow2 compression_type %d", compressionType)
		}
	}

	var l1Table []uint64
	if l1Size > 0 {
		if l1Size > 64*1024*1024 {
			return nil, fmt.Errorf("excessive qcow2 l1_size %d", l1Size)
		}
		rawL1 := make([]byte, int64(l1Size)*8)
		if _, err := readFullAt(f, rawL1, l1TableOffset); err != nil {
			return nil, fmt.Errorf("failed to read qcow2 L1 table: %w", err)
		}
		l1Table = make([]uint64, l1Size)
		for i := range l1Table {
			l1Table[i] = binary.BigEndian.Uint64(rawL1[i*8 : i*8+8])
		}
	}

	return &PureQcow{
		file:            f,
		version:         version,
		clusterBits:     clusterBits,
		clusterSize:     clusterSize,
		virtualSize:     int64(rawSize),
		extendedL2:      extendedL2,
		compressionType: compressionType,
		l1Table:         l1Table,
		l2Cache:         make(map[int64][]byte),
		clusterCache:    make(map[int64][]byte),
	}, nil
}

func readFullAt(r io.ReaderAt, buf []byte, off int64) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.ReadAt(buf[total:], off+int64(total))
		total += n
		if err != nil {
			if errors.Is(err, io.EOF) && total == len(buf) {
				return total, nil
			}
			return total, err
		}
		if n == 0 {
			return total, io.ErrUnexpectedEOF
		}
	}
	return total, nil
}

func (q *PureQcow) WriteAt([]byte, int64) (int, error) {
	return 0, errors.New("unsupported operation")
}

func (q *PureQcow) UnmapAt(uint32, int64) (int, error) {
	return 0, errors.New("unsupported operation")
}

func (q *PureQcow) Close() error {
	if q.file == nil {
		return nil
	}
	return q.file.Close()
}

func (q PureQcow) Size() (int64, error) {
	return q.virtualSize, nil
}

func (q *PureQcow) Fd() uintptr {
	return 0
}

func (q *PureQcow) loadL2Cluster(l2Offset int64) ([]byte, error) {
	q.mu.Lock()
	if tbl, ok := q.l2Cache[l2Offset]; ok {
		q.mu.Unlock()
		return tbl, nil
	}
	q.mu.Unlock()

	tbl := make([]byte, q.clusterSize)
	if _, err := readFullAt(q.file, tbl, l2Offset); err != nil {
		return nil, fmt.Errorf("failed to read qcow2 L2 table at %d: %w", l2Offset, err)
	}

	q.mu.Lock()
	if existing, ok := q.l2Cache[l2Offset]; ok {
		q.mu.Unlock()
		return existing, nil
	}
	if len(q.l2Order) >= maxCachedL2Tables {
		evict := q.l2Order[0]
		q.l2Order = q.l2Order[1:]
		delete(q.l2Cache, evict)
	}
	q.l2Cache[l2Offset] = tbl
	q.l2Order = append(q.l2Order, l2Offset)
	q.mu.Unlock()
	return tbl, nil
}

func (q *PureQcow) loadCompressedCluster(clusterIndex int64, desc uint64) ([]byte, error) {
	q.mu.Lock()
	if data, ok := q.clusterCache[clusterIndex]; ok {
		q.mu.Unlock()
		return data, nil
	}
	q.mu.Unlock()

	csizeShift := uint(62) - (q.clusterBits - 8)
	csizeMask := (uint64(1) << (q.clusterBits - 8)) - 1
	coffset := int64(desc & ((uint64(1) << csizeShift) - 1))
	nbCsectors := int(((desc >> csizeShift) & csizeMask) + 1)
	compLen := nbCsectors*512 - int(coffset&511)
	if compLen <= 0 {
		return nil, fmt.Errorf("invalid compressed qcow2 cluster length %d", compLen)
	}

	compBuf := make([]byte, compLen)
	n, err := q.file.ReadAt(compBuf, coffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("failed to read compressed qcow2 cluster at %d: %w", coffset, err)
	}
	if n == 0 {
		return nil, io.ErrUnexpectedEOF
	}
	compBuf = compBuf[:n]

	out := make([]byte, q.clusterSize)
	switch q.compressionType {
	case qcowCompressionDeflate:
		fr := flate.NewReader(bytes.NewReader(compBuf))
		_, decErr := io.ReadFull(fr, out)
		_ = fr.Close()
		if decErr != nil {
			return nil, fmt.Errorf("failed to deflate qcow2 cluster %d: %w", clusterIndex, decErr)
		}
	case qcowCompressionZstd:
		zr, zErr := zstd.NewReader(bytes.NewReader(compBuf))
		if zErr != nil {
			return nil, fmt.Errorf("failed to init zstd reader for qcow2 cluster %d: %w", clusterIndex, zErr)
		}
		_, decErr := io.ReadFull(zr, out)
		zr.Close()
		if decErr != nil {
			return nil, fmt.Errorf("failed to zstd-decompress qcow2 cluster %d: %w", clusterIndex, decErr)
		}
	default:
		return nil, fmt.Errorf("unsupported compression_type %d", q.compressionType)
	}

	q.mu.Lock()
	if existing, ok := q.clusterCache[clusterIndex]; ok {
		q.mu.Unlock()
		return existing, nil
	}
	if len(q.clusterOrder) >= maxCachedClusters {
		evict := q.clusterOrder[0]
		q.clusterOrder = q.clusterOrder[1:]
		delete(q.clusterCache, evict)
	}
	q.clusterCache[clusterIndex] = out
	q.clusterOrder = append(q.clusterOrder, clusterIndex)
	q.mu.Unlock()
	return out, nil
}

func (q *PureQcow) ReadAt(buf []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative read offset")
	}
	if len(buf) == 0 {
		return 0, nil
	}
	if off >= q.virtualSize {
		return 0, io.EOF
	}

	want := len(buf)
	eofAtEnd := false
	if off+int64(want) > q.virtualSize {
		want = int(q.virtualSize - off)
		eofAtEnd = true
	}

	entrySize := int64(8)
	if q.extendedL2 {
		entrySize = 16
	}
	l2Entries := q.clusterSize / entrySize

	total := 0
	for total < want {
		curOff := off + int64(total)
		clusterIndex := curOff >> q.clusterBits
		inCluster := curOff & (q.clusterSize - 1)
		chunk := int(q.clusterSize - inCluster)
		if rem := want - total; chunk > rem {
			chunk = rem
		}

		dst := buf[total : total+chunk]
		l1Index := clusterIndex / l2Entries
		l2Index := clusterIndex % l2Entries

		if l1Index >= int64(len(q.l1Table)) {
			clear(dst)
			total += chunk
			continue
		}
		l2Offset := int64(q.l1Table[l1Index] & qcowL1OffsetMask)
		if l2Offset == 0 {
			clear(dst)
			total += chunk
			continue
		}

		l2Buf, err := q.loadL2Cluster(l2Offset)
		if err != nil {
			return total, err
		}

		entryPos := l2Index * entrySize
		desc1 := binary.BigEndian.Uint64(l2Buf[entryPos : entryPos+8])

		if desc1&qcowOflagCompressed != 0 {
			clusterBytes, err := q.loadCompressedCluster(clusterIndex, desc1)
			if err != nil {
				return total, err
			}
			copy(dst, clusterBytes[inCluster:inCluster+int64(chunk)])
			total += chunk
			continue
		}

		if q.extendedL2 {
			desc2 := binary.BigEndian.Uint64(l2Buf[entryPos+8 : entryPos+16])
			subSize := q.clusterSize / 32
			subIdx := uint(inCluster / subSize)
			inSub := inCluster % subSize
			subChunk := int(subSize - inSub)
			if subChunk > chunk {
				subChunk = chunk
			}
			dst = buf[total : total+subChunk]
			allocBit := (desc2 >> subIdx) & 1
			zeroBit := (desc2 >> (subIdx + 32)) & 1
			hostCluster := int64(desc1 & qcowL2OffsetMask)
			if zeroBit != 0 || allocBit == 0 || hostCluster == 0 {
				clear(dst)
			} else if err := readHostRangeOrZeroEOF(q.file, dst, hostCluster+inCluster); err != nil {
				return total, err
			}
			total += subChunk
			continue
		}

		isZero := q.version >= 3 && (desc1&1) != 0
		hostCluster := int64(desc1 & qcowL2OffsetMask)
		if isZero || hostCluster == 0 {
			clear(dst)
		} else if err := readHostRangeOrZeroEOF(q.file, dst, hostCluster+inCluster); err != nil {
			return total, err
		}
		total += chunk
	}

	if eofAtEnd {
		return total, io.EOF
	}
	return total, nil
}

func readHostRangeOrZeroEOF(r io.ReaderAt, dst []byte, hostOff int64) error {
	n, err := readFullAt(r, dst, hostOff)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			clear(dst[n:])
			return nil
		}
		return err
	}
	return nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// ConvertRawToQcow2 converts a raw image file at srcPath into a standalone
// QCOW2 v3 (compat=1.1, 64 KiB cluster, 16-bit refcount) image at dstPath in
// pure Go, skipping all-zero 64 KiB source clusters.
func ConvertRawToQcow2(srcPath, dstPath string) error {
	src, err := sparse.NewBufferedFileIoProcessor(srcPath, os.O_RDONLY, 0444)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()

	virtualSize, err := src.Size()
	if err != nil {
		return err
	}
	if virtualSize < 0 {
		return fmt.Errorf("invalid raw image size %d", virtualSize)
	}

	const (
		clusterBits     = defaultClusterBits
		clusterSize     = int64(defaultClusterSize) // 65536
		l2Entries       = clusterSize / 8           // 8192
		refcountOrder   = 4                         // 16-bit refcounts
		refblockEntries = clusterSize / 2           // 32768
		reftableEntries = clusterSize / 8           // 8192
	)

	numVirtClusters := (virtualSize + clusterSize - 1) / clusterSize
	l1Size := (numVirtClusters + l2Entries - 1) / l2Entries

	// First pass: identify non-zero 64 KiB virtual clusters and active L2 tables.
	nonZeroClusters := make([]int64, 0)
	l1HasData := make([]bool, l1Size)
	buf := make([]byte, clusterSize)
	for vc := int64(0); vc < numVirtClusters; vc++ {
		off := vc * clusterSize
		toRead := clusterSize
		if rem := virtualSize - off; rem < toRead {
			toRead = rem
		}
		clear(buf)
		if _, rErr := readFullAt(src, buf[:toRead], off); rErr != nil && !errors.Is(rErr, io.EOF) {
			return fmt.Errorf("failed reading raw image at %d: %w", off, rErr)
		}
		if !isAllZero(buf[:toRead]) {
			nonZeroClusters = append(nonZeroClusters, vc)
			l1HasData[vc/l2Entries] = true
		}
	}

	l1Clusters := int64(0)
	if l1Size > 0 {
		l1Clusters = (l1Size*8 + clusterSize - 1) / clusterSize
	}
	numL2Clusters := int64(0)
	for _, active := range l1HasData {
		if active {
			numL2Clusters++
		}
	}
	numDataClusters := int64(len(nonZeroClusters))

	// Solve fixed-point total cluster count including refcount table + refcount blocks:
	// cluster 0 = header (1)
	// L1 table = l1Clusters
	// L2 tables = numL2Clusters
	// refcount table = reftableClusters
	// refcount blocks = refblockClusters
	// data clusters = numDataClusters
	baseClusters := 1 + l1Clusters + numL2Clusters + numDataClusters
	var reftableClusters, refblockClusters, totalClusters int64
	refblockClusters = 1
	for {
		reftableClusters = (refblockClusters*8 + clusterSize - 1) / clusterSize
		if reftableClusters == 0 {
			reftableClusters = 1
		}
		totalClusters = baseClusters + reftableClusters + refblockClusters
		neededRefblocks := (totalClusters + refblockEntries - 1) / refblockEntries
		if neededRefblocks == 0 {
			neededRefblocks = 1
		}
		if neededRefblocks == refblockClusters {
			break
		}
		refblockClusters = neededRefblocks
	}

	l1ClusterStart := int64(1)
	l2ClusterStart := l1ClusterStart + l1Clusters
	reftableClusterStart := l2ClusterStart + numL2Clusters
	refblockClusterStart := reftableClusterStart + reftableClusters
	dataClusterStart := refblockClusterStart + refblockClusters

	dst, err := sparse.NewBufferedFileIoProcessor(dstPath, os.O_RDWR, 0666, true)
	if err != nil {
		return err
	}
	success := false
	defer func() {
		_ = dst.Close()
		if !success {
			_ = os.Remove(dstPath)
		}
	}()

	if err := dst.Truncate(totalClusters * clusterSize); err != nil {
		return err
	}

	// 1. Write QCOW2 v3 header at cluster 0.
	var hdr [104]byte
	binary.BigEndian.PutUint32(hdr[0:4], qcowMagic)
	binary.BigEndian.PutUint32(hdr[4:8], 3) // version 3
	binary.BigEndian.PutUint32(hdr[20:24], uint32(clusterBits))
	binary.BigEndian.PutUint64(hdr[24:32], uint64(virtualSize))
	binary.BigEndian.PutUint32(hdr[36:40], uint32(l1Size))
	if l1Size > 0 {
		binary.BigEndian.PutUint64(hdr[40:48], uint64(l1ClusterStart*clusterSize))
	}
	binary.BigEndian.PutUint64(hdr[48:56], uint64(reftableClusterStart*clusterSize))
	binary.BigEndian.PutUint32(hdr[56:60], uint32(reftableClusters))
	binary.BigEndian.PutUint32(hdr[96:100], uint32(refcountOrder))
	binary.BigEndian.PutUint32(hdr[100:104], 104)
	if _, err := dst.WriteAt(hdr[:], 0); err != nil {
		return err
	}

	// 2. Assign L2 cluster offsets and populate L1 + L2 tables.
	l1ToL2Cluster := make(map[int64]int64, numL2Clusters)
	l2Tables := make(map[int64][]byte, numL2Clusters)
	nextL2 := l2ClusterStart
	if l1Size > 0 {
		l1Bytes := make([]byte, l1Clusters*clusterSize)
		for l1Idx, active := range l1HasData {
			if !active {
				continue
			}
			c := nextL2
			nextL2++
			l1ToL2Cluster[int64(l1Idx)] = c
			l2Tables[int64(l1Idx)] = make([]byte, clusterSize)
			l1Val := qcowOflagCopied | uint64(c*clusterSize)
			binary.BigEndian.PutUint64(l1Bytes[l1Idx*8:l1Idx*8+8], l1Val)
		}
		if _, err := dst.WriteAt(l1Bytes, l1ClusterStart*clusterSize); err != nil {
			return err
		}
	}

	// 3. Copy non-zero data clusters and fill L2 entries.
	for i, vc := range nonZeroClusters {
		hostCluster := dataClusterStart + int64(i)
		l1Idx := vc / l2Entries
		l2Idx := vc % l2Entries
		l2Entry := qcowOflagCopied | uint64(hostCluster*clusterSize)
		l2Buf := l2Tables[l1Idx]
		binary.BigEndian.PutUint64(l2Buf[l2Idx*8:l2Idx*8+8], l2Entry)

		srcOff := vc * clusterSize
		toRead := clusterSize
		if rem := virtualSize - srcOff; rem < toRead {
			toRead = rem
		}
		clear(buf)
		if _, rErr := readFullAt(src, buf[:toRead], srcOff); rErr != nil && !errors.Is(rErr, io.EOF) {
			return rErr
		}
		if _, err := dst.WriteAt(buf, hostCluster*clusterSize); err != nil {
			return err
		}
	}

	for l1Idx, l2Buf := range l2Tables {
		if _, err := dst.WriteAt(l2Buf, l1ToL2Cluster[l1Idx]*clusterSize); err != nil {
			return err
		}
	}

	// 4. Write refcount table and refcount blocks (refcount = 1 for all allocated clusters 0..totalClusters-1).
	reftableBytes := make([]byte, reftableClusters*clusterSize)
	for rb := int64(0); rb < refblockClusters; rb++ {
		rbCluster := refblockClusterStart + rb
		binary.BigEndian.PutUint64(reftableBytes[rb*8:rb*8+8], uint64(rbCluster*clusterSize))

		rbBytes := make([]byte, clusterSize)
		startCluster := rb * refblockEntries
		for j := int64(0); j < refblockEntries && startCluster+j < totalClusters; j++ {
			binary.BigEndian.PutUint16(rbBytes[j*2:j*2+2], 1)
		}
		if _, err := dst.WriteAt(rbBytes, rbCluster*clusterSize); err != nil {
			return err
		}
	}
	if _, err := dst.WriteAt(reftableBytes, reftableClusterStart*clusterSize); err != nil {
		return err
	}

	success = true
	return nil
}

// ConvertQcow2ToRaw converts a QCOW2 v2/v3 image at srcPath into a sparse raw
// image file at dstPath in pure Go.
func ConvertQcow2ToRaw(srcPath, dstPath string) error {
	q, err := OpenPure(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = q.Close() }()

	virtualSize, err := q.Size()
	if err != nil {
		return err
	}

	dst, err := sparse.NewBufferedFileIoProcessor(dstPath, os.O_RDWR, 0666, true)
	if err != nil {
		return err
	}
	success := false
	defer func() {
		_ = dst.Close()
		if !success {
			_ = os.Remove(dstPath)
		}
	}()

	if err := dst.Truncate(virtualSize); err != nil {
		return err
	}

	buf := make([]byte, defaultClusterSize)
	for off := int64(0); off < virtualSize; off += defaultClusterSize {
		toRead := int64(defaultClusterSize)
		if rem := virtualSize - off; rem < toRead {
			toRead = rem
		}
		chunk := buf[:toRead]
		if _, err := q.ReadAt(chunk, off); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if !isAllZero(chunk) {
			if _, err := dst.WriteAt(chunk, off); err != nil {
				return err
			}
		}
	}

	success = true
	return nil
}
