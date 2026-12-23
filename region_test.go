package shm

import (
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
)

func tempFinder(t *testing.T) Finder {
	t.Helper()
	dir := t.TempDir()
	return func(name string) string {
		return filepath.Join(dir, name)
	}
}

type testPODChild struct {
	I8  int8
	I16 int16
	I32 int32
	I64 int64
}

type testPOD struct {
	IntVal     int
	UintVal    uint
	I8         int8
	I16        int16
	I32        int32
	I64        int64
	U8         uint8
	U16        uint16
	U32        uint32
	U64        uint64
	F32        float32
	F64        float64
	C64        complex64
	C128       complex128
	Flag       bool
	Counter    atomic.Uint64
	ArrayInt   [8]int64
	Children   [4]testPODChild
	Bytes      [32]byte
	Trailing0  struct{} // Forces Go trailing zero-sized field padding check.
}

type trailingZeroStruct struct {
	A int64
	_ struct{}
}

type isoStructA struct {
	X int64
	Y uint32
	Z [4]byte
}

type isoStructB struct {
	X int64
	Y uint32
	Z [4]byte
}

type diffFieldTypeStruct struct {
	X uint64
	Y uint32
	Z [4]byte
}

func TestPODValidationAndSizeof(t *testing.T) {
	sz, err := Sizeof[testPOD]()
	require.NoError(t, err)
	require.Equal(t, int(unsafe.Sizeof(testPOD{})), sz)

	tzSize, err := Sizeof[trailingZeroStruct]()
	require.NoError(t, err)
	require.Equal(t, int(unsafe.Sizeof(trailingZeroStruct{})), tzSize)

	// Invalid types must be rejected with ErrInvalidType.
	_, err = Sizeof[string]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[[]byte]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[*int]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[unsafe.Pointer]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[uintptr]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[map[string]int]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[chan int]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[func()]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[any]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[struct{}]()
	require.ErrorIs(t, err, ErrInvalidType)
	_, err = Sizeof[struct{ S string }]()
	require.ErrorIs(t, err, ErrInvalidType)

	// Structural TypeHash ignores top-level type name, rejects field differences.
	require.Equal(t, TypeHash[isoStructA](), TypeHash[isoStructB]())
	require.NotEqual(t, TypeHash[isoStructA](), TypeHash[diffFieldTypeStruct]())
}

func TestRegionLifecycleAndOptions(t *testing.T) {
	finder := tempFinder(t)

	// Invalid options.
	_, err := OpenRegion(0, WithName("r0"), WithFinder(finder))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = OpenRegion(64, WithName(""), WithFinder(finder))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = OpenRegion(64, WithName("r1"), WithFinder(nil))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = OpenRegion(64, WithName("r2"), WithFinder(finder), WithCreateOnly(true), WithOpenOnly(true))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = OpenRegion(64, WithName("r3"), WithFinder(finder), WithReadOnly(true), WithForce(true))
	require.ErrorIs(t, err, ErrInvalidSize)
	_, err = OpenRegion(64, WithName("r4"), WithFinder(finder), WithOpenOnly(true))
	require.ErrorIs(t, err, ErrNotFound)

	// Create region.
	r, err := OpenRegion(256, WithName("reg"), WithFinder(finder), WithCreateOnly(true), WithPerm(0o660))
	require.NoError(t, err)
	require.True(t, r.Created())
	require.Equal(t, 256, r.Size())
	require.Len(t, r.Bytes(), 256)

	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(r.Path())
		require.NoError(t, statErr)
		require.Equal(t, os.FileMode(0o660), info.Mode().Perm())
	}

	// Duplicate CreateOnly fails.
	_, err = OpenRegion(256, WithName("reg"), WithFinder(finder), WithCreateOnly(true))
	require.ErrorIs(t, err, ErrAlreadyExists)

	// Size mismatch without force fails.
	_, err = OpenRegion(512, WithName("reg"), WithFinder(finder))
	require.ErrorIs(t, err, ErrInvalidSize)

	copy(r.Bytes(), []byte("hello-shm"))
	require.NoError(t, r.Flush())

	// Read-only mapping sees data and rejects mutations.
	ro, err := OpenRegion(256, WithName("reg"), WithFinder(finder), WithReadOnly(true))
	require.NoError(t, err)
	require.Equal(t, "hello-shm", string(ro.Bytes()[:9]))
	require.ErrorIs(t, ro.Reset(), ErrReadOnly)
	require.ErrorIs(t, ro.Flush(), ErrReadOnly)
	require.NoError(t, ro.Close())

	// Reset zeroes in place.
	require.NoError(t, r.Reset())
	require.Equal(t, byte(0), r.Bytes()[0])

	// Idempotent Close.
	require.NoError(t, r.Close())
	require.NoError(t, r.Close())
	require.Nil(t, r.Bytes())
	require.ErrorIs(t, r.Reset(), ErrClosed)
	require.ErrorIs(t, r.Flush(), ErrClosed)

	// Force resize creates a clean region.
	r2, err := OpenRegion(512, WithName("reg"), WithFinder(finder), WithForce(true), WithPreallocate(false))
	require.NoError(t, err)
	require.True(t, r2.Created())
	require.Equal(t, 512, r2.Size())
	require.NoError(t, r2.Close())

	// Remove / Unlink.
	require.NoError(t, Remove("reg", WithFinder(finder)))
	require.ErrorIs(t, Remove("reg", WithFinder(finder)), ErrNotFound)
}

func TestObjectLifecycle(t *testing.T) {
	finder := tempFinder(t)

	// Anonymous struct requires explicit WithName.
	_, err := New[struct{ V int64 }](WithFinder(finder))
	require.ErrorIs(t, err, ErrInvalidSize)

	obj, err := New[testPOD](WithFinder(finder), WithSyncOnClose(true))
	require.NoError(t, err)
	require.True(t, obj.Created())
	require.Equal(t, int(unsafe.Sizeof(testPOD{})), obj.Size())
	require.NotNil(t, obj.Region())

	obj.Data().IntVal = 42
	obj.Data().Counter.Store(99)
	require.Equal(t, 42, obj.Data().IntVal)
	require.Equal(t, uint64(99), obj.Data().Counter.Load())

	require.NoError(t, obj.Flush())
	require.NoError(t, obj.Reset())
	require.Equal(t, 0, obj.Data().IntVal)
	require.Equal(t, uint64(0), obj.Data().Counter.Load())

	require.NoError(t, obj.Close())
	require.NoError(t, obj.Close())
	require.Nil(t, obj.Data())
	require.NoError(t, obj.Unlink())
}
