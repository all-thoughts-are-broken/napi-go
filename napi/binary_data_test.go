package napi

import "testing"

// TestElementSizeCoversEveryKnownKind guards the table that turns a typed
// array's element count into the length of the []byte GetTypedArrayInfo hands
// out. A kind missing from it used to fall through to one byte per element,
// which described a Float16Array as half its real size.
func TestElementSizeCoversEveryKnownKind(t *testing.T) {
	cases := []struct {
		kind TypedArrayType
		size uint64
	}{
		{Int8Array, 1},
		{Uint8Array, 1},
		{Uint8ClampedArray, 1},
		{Int16Array, 2},
		{Uint16Array, 2},
		{Float16Array, 2},
		{Int32Array, 4},
		{Uint32Array, 4},
		{Float32Array, 4},
		{Float64Array, 8},
		{BigInt64Array, 8},
		{BigUint64Array, 8},
	}
	for _, c := range cases {
		got, ok := elementSize(c.kind)
		if !ok {
			t.Errorf("elementSize(%d): reported the kind as unknown", uint32(c.kind))
			continue
		}
		if got != c.size {
			t.Errorf("elementSize(%d) = %d bytes, want %d", uint32(c.kind), got, c.size)
		}
	}

	// Everything else must be refused rather than guessed: the size is what
	// turns Length into the length of the view.
	for _, kind := range []TypedArrayType{TypedArrayType(11 + 1), TypedArrayType(200)} {
		if size, ok := elementSize(kind); ok {
			t.Errorf("elementSize(%d) = %d, true; want an unknown kind to be refused", uint32(kind), size)
		}
	}
}
