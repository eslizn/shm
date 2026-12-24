package shm

import "errors"

var (
	// ErrInvalidType is returned when a type contains pointers/references or is zero-sized.
	ErrInvalidType = errors.New("shm: invalid type")
	// ErrInvalidSize is returned for zero/negative sizes, invalid capacities, or size mismatches.
	ErrInvalidSize = errors.New("shm: invalid size")
	// ErrInvalidOption is returned for invalid names, nil finders, unknown modes, or conflicting options.
	ErrInvalidOption = errors.New("shm: invalid option")
	// ErrBusy is returned when WithForce would rebuild a mapping that is still attached by another live handle.
	ErrBusy = errors.New("shm: mapping is in use")
	// ErrRoleTaken is returned when an SPSC producer/consumer (or MPSC consumer) role is already held
	// by another live handle.
	ErrRoleTaken = errors.New("shm: role is held by another live handle")
	// ErrSystemCall wraps underlying OS system call failures.
	ErrSystemCall = errors.New("shm: system call failed")
	// ErrClosed is returned when operating on a closed handle.
	ErrClosed = errors.New("shm: handle is closed")
	// ErrReadOnly is returned when attempting to write, reset, or flush a read-only mapping.
	ErrReadOnly = errors.New("shm: mapping is read-only")
	// ErrAlreadyExists is returned with WithCreateOnly when the target already exists.
	ErrAlreadyExists = errors.New("shm: already exists")
	// ErrNotFound is returned with WithOpenOnly or Attach* when the target does not exist.
	ErrNotFound = errors.New("shm: not found")
	// ErrCorrupted is returned when a ring header fails magic, version, endian, state, or CRC32 checks.
	ErrCorrupted = errors.New("shm: corrupted header")
	// ErrLayoutMismatch is returned when attaching to a ring with incompatible layout, mode, flags, capacity, or type hash.
	ErrLayoutMismatch = errors.New("shm: layout mismatch")
	// ErrFull is returned by non-blocking writes when the ring buffer has no space.
	ErrFull = errors.New("shm: ring is full")
	// ErrEmpty is returned by non-blocking reads when the ring buffer has no readable items.
	ErrEmpty = errors.New("shm: ring is empty")
	// ErrSlotPinned is returned in SPSC overwrite mode when the oldest slot is pinned by a live consumer.
	ErrSlotPinned = errors.New("shm: slot is pinned by consumer")
	// ErrMessageTooLarge is returned when a ByteRing message exceeds MaxMessageSize().
	ErrMessageTooLarge = errors.New("shm: message too large")
	// ErrBufferTooSmall is returned by ByteRing.TryPop/Pop when dst is smaller than the message length.
	ErrBufferTooSmall = errors.New("shm: buffer too small")
	// ErrAlreadyReserved is returned when an SPSC handle already holds an uncommitted WriteSlot/WriteReservation.
	ErrAlreadyReserved = errors.New("shm: slot already reserved")
	// ErrAlreadyPinned is returned when an SPSC handle already holds an unreleased ReadSlot/ReadView.
	ErrAlreadyPinned = errors.New("shm: slot already pinned")
	// ErrTooManyWorkers is returned when all MaxWorkers kernel liveness slots are held by live handles.
	ErrTooManyWorkers = errors.New("shm: too many active workers")
)
