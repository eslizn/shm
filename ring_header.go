package shm

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	cacheLineSize = 128

	ringHeaderSize    = 512
	workerTableOffset = ringHeaderSize
	workerEntrySize   = 32

	ringVersion     uint32 = 2
	ringEndianMagic uint32 = 0x01020304

	ringKindTyped uint32 = 1
	ringKindByte  uint32 = 2

	ringFlagOverwrite   uint32 = 1 << 0
	ringFlagPaddedSlots uint32 = 1 << 1
	ringFlagFixedSlot   uint32 = 1 << 2
	ringFlagAutoRecover uint32 = 1 << 3

	ringStateUninit       uint32 = 0
	ringStateInitializing uint32 = 1
	ringStateReady        uint32 = 2

	cl0Size = 128
)

var (
	magicTypedRing = [8]byte{'S', 'H', 'M', 'R', 'I', 'N', 'G', 0}
	magicByteRing  = [8]byte{'S', 'H', 'M', 'B', 'Y', 'T', 'E', 0}
)

// ringHeader occupies exactly 512 bytes (4 x 128B cache lines).
// CL0: immutable metadata + State + Checksum
// CL1: producer hot line (Tail, Dropped, ProducerOwner)
// CL2: consumer hot line (Head, Recovered, ConsumerOwner, consumer clear journal)
// CL3: worker allocator & diagnostics (NextWorkerEpoch, CreatedAt, CreatorPID)
type ringHeader struct {
	// CL 0 (bytes 0..127)
	Magic             [8]byte
	Version           uint32
	Kind              uint32
	Mode              uint32
	Flags             uint32
	State             atomic.Uint32
	Endian            uint32
	MaxWorkers        uint32
	Checksum          uint32
	WorkerTableOffset uint64
	Capacity          uint64
	SlotCount         uint64
	ElemSize          uint64
	ElemAlign         uint64
	SlotStride        uint64
	DataOffset        uint64
	TotalSize         uint64
	TypeHash          uint64
	Reserved          [16]byte

	// CL 1 (bytes 128..255) - Producer hot line
	Tail    atomic.Uint64
	Dropped atomic.Uint64
	// ProducerOwner is the owner token of the handle holding the SPSC producer role (0 = free).
	ProducerOwner atomic.Uint64
	_pad1         [104]byte

	// CL 2 (bytes 256..383) - Consumer hot line
	Head      atomic.Uint64
	Recovered atomic.Uint64
	// ConsumerOwner is the owner token of the handle holding the SPSC/MPSC consumer role (0 = free).
	ConsumerOwner atomic.Uint64
	// ConsClaimPos/ConsClaimSize journal an in-progress MPSC frame clear so that a consumer
	// crashing between zeroing a frame and publishing Head can be completed by its successor.
	ConsClaimPos  atomic.Uint64
	ConsClaimSize atomic.Uint64
	_pad2         [88]byte

	// CL 3 (bytes 384..511) - Diagnostics & worker epoch allocator
	NextWorkerEpoch atomic.Uint64
	CreatedAt       int64
	CreatorPID      int64
	_pad3           [104]byte
}

// workerEntry occupies 32 bytes in the cold WorkerTable region.
// ClaimPos/ClaimSize journal an MPSC producer's in-flight Tail reservation (ClaimSize == 0 means
// no claim) so that a frame whose header was never written can be reconstructed after a crash.
type workerEntry struct {
	Token     atomic.Uint64
	PID       atomic.Int64
	ClaimPos  atomic.Uint64
	ClaimSize atomic.Uint64
}

func init() {
	if unsafe.Sizeof(ringHeader{}) != ringHeaderSize {
		panic(fmt.Sprintf("shm: ringHeader size mismatch: got %d, want %d", unsafe.Sizeof(ringHeader{}), ringHeaderSize))
	}
	if unsafe.Sizeof(workerEntry{}) != workerEntrySize {
		panic(fmt.Sprintf("shm: workerEntry size mismatch: got %d, want %d", unsafe.Sizeof(workerEntry{}), workerEntrySize))
	}
	if unsafe.Offsetof(ringHeader{}.Tail) != 128 || unsafe.Offsetof(ringHeader{}.Head) != 256 {
		panic("shm: ringHeader cache line offsets misaligned")
	}
}

func alignUp(v, align uint64) uint64 {
	if align <= 1 {
		return v
	}
	mask := align - 1
	return (v + mask) &^ mask
}

func isPowerOfTwo(v uint64) bool {
	return v != 0 && (v&(v-1)) == 0
}

func calcDataOffset(maxWorkers int) uint64 {
	return alignUp(uint64(workerTableOffset)+uint64(maxWorkers)*uint64(workerEntrySize), cacheLineSize)
}

func headerAt(data []byte) *ringHeader {
	return (*ringHeader)(unsafe.Pointer(&data[0]))
}

func workerTableAt(data []byte, maxWorkers int) []workerEntry {
	base := unsafe.Add(unsafe.Pointer(&data[0]), workerTableOffset)
	return unsafe.Slice((*workerEntry)(base), maxWorkers)
}

type ringSpec struct {
	magic      [8]byte
	kind       uint32
	mode       RingMode
	flags      uint32
	maxWorkers int
	capacity   uint64
	slotCount  uint64
	elemSize   uint64
	elemAlign  uint64
	slotStride uint64
	dataOffset uint64
	totalSize  uint64
	typeHash   uint64
}

func computeCL0ChecksumBytes(cl0 []byte) uint32 {
	var tmp [cl0Size]byte
	copy(tmp[:], cl0[:cl0Size])
	// Zero State (offset 24..27) and Checksum (offset 36..39).
	tmp[24], tmp[25], tmp[26], tmp[27] = 0, 0, 0, 0
	tmp[36], tmp[37], tmp[38], tmp[39] = 0, 0, 0, 0
	return crc32.ChecksumIEEE(tmp[:])
}

func writeHeaderMeta(data []byte, spec ringSpec) {
	hdr := headerAt(data)
	hdr.State.Store(ringStateInitializing)
	hdr.Magic = spec.magic
	hdr.Version = ringVersion
	hdr.Kind = spec.kind
	hdr.Mode = uint32(spec.mode)
	hdr.Flags = spec.flags
	hdr.Endian = ringEndianMagic
	hdr.MaxWorkers = uint32(spec.maxWorkers)
	hdr.WorkerTableOffset = uint64(workerTableOffset)
	hdr.Capacity = spec.capacity
	hdr.SlotCount = spec.slotCount
	hdr.ElemSize = spec.elemSize
	hdr.ElemAlign = spec.elemAlign
	hdr.SlotStride = spec.slotStride
	hdr.DataOffset = spec.dataOffset
	hdr.TotalSize = spec.totalSize
	hdr.TypeHash = spec.typeHash
	hdr.CreatedAt = time.Now().UnixNano()
	hdr.CreatorPID = int64(os.Getpid())
	hdr.Checksum = computeCL0ChecksumBytes(data[:cl0Size])
}

func validateHeaderIntegrity(data []byte, fileSize int64, wantMagic [8]byte) (*ringHeader, error) {
	if len(data) < ringHeaderSize {
		return nil, fmt.Errorf("%w: header too short (%d bytes)", ErrCorrupted, len(data))
	}
	if _, err := parseAndValidateCL0(data[:cl0Size], fileSize, wantMagic); err != nil {
		return nil, err
	}
	return headerAt(data), nil
}

func parseAndValidateCL0(cl0 []byte, fileSize int64, wantMagic [8]byte) (discoveredHeader, error) {
	if len(cl0) < cl0Size {
		return discoveredHeader{}, fmt.Errorf("%w: header too short (%d bytes)", ErrCorrupted, len(cl0))
	}
	var magic [8]byte
	copy(magic[:], cl0[0:8])
	if magic != wantMagic {
		return discoveredHeader{}, fmt.Errorf("%w: invalid magic", ErrCorrupted)
	}
	version := binary.LittleEndian.Uint32(cl0[8:12])
	if version != ringVersion {
		return discoveredHeader{}, fmt.Errorf("%w: unsupported version %d", ErrCorrupted, version)
	}
	kind := binary.LittleEndian.Uint32(cl0[12:16])
	mode := RingMode(binary.LittleEndian.Uint32(cl0[16:20]))
	flags := binary.LittleEndian.Uint32(cl0[20:24])
	state := binary.LittleEndian.Uint32(cl0[24:28])
	endian := binary.LittleEndian.Uint32(cl0[28:32])
	if endian != ringEndianMagic {
		return discoveredHeader{}, fmt.Errorf("%w: endian mismatch 0x%x", ErrCorrupted, endian)
	}
	if state != ringStateReady {
		return discoveredHeader{}, fmt.Errorf("%w: incomplete initialization (state=%d)", ErrCorrupted, state)
	}
	maxWorkers := binary.LittleEndian.Uint32(cl0[32:36])
	checksum := binary.LittleEndian.Uint32(cl0[36:40])
	wantCRC := computeCL0ChecksumBytes(cl0[:cl0Size])
	if checksum != wantCRC {
		return discoveredHeader{}, fmt.Errorf("%w: checksum mismatch (got 0x%x, want 0x%x)", ErrCorrupted, checksum, wantCRC)
	}
	totalSize := binary.LittleEndian.Uint64(cl0[96:104])
	if fileSize > 0 && int64(totalSize) != fileSize {
		return discoveredHeader{}, fmt.Errorf("%w: total size %d != file size %d", ErrCorrupted, totalSize, fileSize)
	}
	wtOff := binary.LittleEndian.Uint64(cl0[40:48])
	if wtOff != uint64(workerTableOffset) {
		return discoveredHeader{}, fmt.Errorf("%w: invalid workerTableOffset %d", ErrCorrupted, wtOff)
	}
	return discoveredHeader{
		kind:       kind,
		mode:       mode,
		flags:      flags,
		maxWorkers: int(maxWorkers),
		capacity:   binary.LittleEndian.Uint64(cl0[48:56]),
		slotCount:  binary.LittleEndian.Uint64(cl0[56:64]),
		elemSize:   binary.LittleEndian.Uint64(cl0[64:72]),
		elemAlign:  binary.LittleEndian.Uint64(cl0[72:80]),
		slotStride: binary.LittleEndian.Uint64(cl0[80:88]),
		dataOffset: binary.LittleEndian.Uint64(cl0[88:96]),
		totalSize:  totalSize,
		typeHash:   binary.LittleEndian.Uint64(cl0[104:112]),
	}, nil
}

func validateHeaderMatch(hdr *ringHeader, spec ringSpec) error {
	if hdr.Kind != spec.kind {
		return fmt.Errorf("%w: kind %d != %d", ErrLayoutMismatch, hdr.Kind, spec.kind)
	}
	if hdr.Mode != uint32(spec.mode) {
		return fmt.Errorf("%w: mode %s != %s", ErrLayoutMismatch, RingMode(hdr.Mode), spec.mode)
	}
	if hdr.Flags != spec.flags {
		return fmt.Errorf("%w: flags 0x%x != 0x%x", ErrLayoutMismatch, hdr.Flags, spec.flags)
	}
	if hdr.MaxWorkers != uint32(spec.maxWorkers) {
		return fmt.Errorf("%w: MaxWorkers %d != %d", ErrLayoutMismatch, hdr.MaxWorkers, spec.maxWorkers)
	}
	if hdr.Capacity != spec.capacity {
		return fmt.Errorf("%w: capacity %d != %d", ErrLayoutMismatch, hdr.Capacity, spec.capacity)
	}
	if hdr.SlotCount != spec.slotCount {
		return fmt.Errorf("%w: slotCount %d != %d", ErrLayoutMismatch, hdr.SlotCount, spec.slotCount)
	}
	if hdr.ElemSize != spec.elemSize {
		return fmt.Errorf("%w: elemSize %d != %d", ErrLayoutMismatch, hdr.ElemSize, spec.elemSize)
	}
	if hdr.ElemAlign != spec.elemAlign {
		return fmt.Errorf("%w: elemAlign %d != %d", ErrLayoutMismatch, hdr.ElemAlign, spec.elemAlign)
	}
	if hdr.SlotStride != spec.slotStride {
		return fmt.Errorf("%w: slotStride %d != %d", ErrLayoutMismatch, hdr.SlotStride, spec.slotStride)
	}
	if hdr.DataOffset != spec.dataOffset {
		return fmt.Errorf("%w: dataOffset %d != %d", ErrLayoutMismatch, hdr.DataOffset, spec.dataOffset)
	}
	if hdr.TypeHash != spec.typeHash {
		return fmt.Errorf("%w: type hash 0x%x != 0x%x", ErrLayoutMismatch, hdr.TypeHash, spec.typeHash)
	}
	return nil
}

type discoveredHeader struct {
	kind       uint32
	mode       RingMode
	flags      uint32
	maxWorkers int
	capacity   uint64
	slotCount  uint64
	elemSize   uint64
	elemAlign  uint64
	slotStride uint64
	dataOffset uint64
	totalSize  uint64
	typeHash   uint64
}

func sniffRingHeader(path string, wantMagic [8]byte) (discoveredHeader, error) {
	var buf [cl0Size]byte
	n, fileSize, err := readFilePrefix(path, buf[:])
	if err != nil {
		return discoveredHeader{}, err
	}
	if n < cl0Size {
		return discoveredHeader{}, fmt.Errorf("%w: file too small for header (%d bytes)", ErrCorrupted, n)
	}
	meta, err := parseAndValidateCL0(buf[:], fileSize, wantMagic)
	if err != nil {
		return discoveredHeader{}, err
	}
	if meta.maxWorkers <= 0 || meta.maxWorkers > maxAllowedWorkers {
		return discoveredHeader{}, fmt.Errorf("%w: invalid MaxWorkers %d", ErrCorrupted, meta.maxWorkers)
	}
	wantDataOff := calcDataOffset(meta.maxWorkers)
	if meta.dataOffset != wantDataOff || meta.totalSize < wantDataOff {
		return discoveredHeader{}, fmt.Errorf("%w: invalid dataOffset %d / totalSize %d", ErrCorrupted, meta.dataOffset, meta.totalSize)
	}
	return meta, nil
}

// RingStats reports point-in-time queue state and diagnostics.
// Stats never performs system calls; use ActiveWorkers for the (syscall-based) live handle count.
type RingStats struct {
	Len            uint64
	Cap            uint64
	Head           uint64
	Tail           uint64
	Dropped        uint64
	Recovered      uint64
	Mode           RingMode
	Overwrite      bool
	MaxMessageSize int
}

// ownerToken encodes a 48-bit monotonic epoch and a 16-bit worker slot index (1..4096).
func makeOwnerToken(epoch uint64, slot int) uint64 {
	return (epoch << 16) | uint64(uint16(slot))
}

func ownerTokenSlot(tok uint64) int {
	return int(tok & 0xFFFF)
}
