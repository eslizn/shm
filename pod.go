package shm

import (
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"reflect"
)

// ValidateType verifies that T is a non-zero-sized Plain Old Data (POD) type
// containing no Go pointers, references, or pointer-sized handles.
func ValidateType[T any]() error {
	t := reflect.TypeFor[T]()
	return validatePODType(t)
}

func validatePODType(t reflect.Type) error {
	if t == nil {
		return fmt.Errorf("%w: nil type", ErrInvalidType)
	}
	if t.Size() == 0 {
		return fmt.Errorf("%w: zero-sized type %s is unsupported", ErrInvalidType, t.String())
	}
	return validatePODRecursive(t)
}

func validatePODRecursive(t reflect.Type) error {
	if t == nil {
		return fmt.Errorf("%w: nil type", ErrInvalidType)
	}
	switch t.Kind() {
	case reflect.Bool,
		reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64,
		reflect.Complex64, reflect.Complex128:
		return nil
	case reflect.Array:
		return validatePODRecursive(t.Elem())
	case reflect.Struct:
		for i := 0; i < t.NumField(); i++ {
			if err := validatePODRecursive(t.Field(i).Type); err != nil {
				return fmt.Errorf("%w: field %s.%s: %s", ErrInvalidType, t.String(), t.Field(i).Name, err.Error())
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: type %s (%s) is unsupported", ErrInvalidType, t.String(), t.Kind().String())
	}
}

// Sizeof validates that T is a POD type and returns its exact compiler-computed byte size.
func Sizeof[T any]() (int, error) {
	t := reflect.TypeFor[T]()
	if err := validatePODType(t); err != nil {
		return 0, err
	}
	return int(t.Size()), nil
}

// TypeHash computes a deterministic structural FNV-1a 64-bit hash of T's memory layout.
// Package paths and top-level type names are intentionally excluded so separate Go binaries
// declaring isomorphic structs can share rings safely while rejecting mismatched layouts.
func TypeHash[T any]() uint64 {
	return typeHashOf(reflect.TypeFor[T]())
}

func typeHashOf(t reflect.Type) uint64 {
	h := fnv.New64a()
	hashTypeRecursive(h, t)
	return h.Sum64()
}

func hashUint64(h interface{ Write([]byte) (int, error) }, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

func hashString(h interface{ Write([]byte) (int, error) }, s string) {
	hashUint64(h, uint64(len(s)))
	_, _ = h.Write([]byte(s))
}

func hashTypeRecursive(h interface{ Write([]byte) (int, error) }, t reflect.Type) {
	hashUint64(h, uint64(t.Kind()))
	hashUint64(h, uint64(t.Size()))
	hashUint64(h, uint64(t.Align()))

	switch t.Kind() {
	case reflect.Array:
		hashUint64(h, uint64(t.Len()))
		hashTypeRecursive(h, t.Elem())
	case reflect.Struct:
		hashUint64(h, uint64(t.NumField()))
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			hashString(h, f.Name)
			hashUint64(h, uint64(f.Offset))
			hashTypeRecursive(h, f.Type)
		}
	}
}
