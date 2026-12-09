package types

import (
	"bytes"
	"encoding/hex"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// A length varint that overflows 64 bits is refused, not sliced with a negative offset.
func TestDecodeWitnessDataRejectsOverflowingVarint(t *testing.T) {
	for _, encoded := range []string{
		"0affffffffffffffffff02",   // tenth byte above 1
		"0affffffffffffffffffff01", // eleven bytes
	} {
		t.Run(encoded, func(t *testing.T) {
			bz, err := hex.DecodeString(encoded)
			require.NoError(t, err)
			require.NotPanics(t, func() {
				_, err = DecodeWitnessData(bz, 10)
			})
			require.ErrorIs(t, err, ErrNonCanonicalWitnessData)
		})
	}
}

// The entry bound comes from the block, not from the sidecar: a huge bound must
// not size the allocation.
func TestDecodeWitnessDataHugeEntryBound(t *testing.T) {
	encoded := WitnessData{{0x01}, {}}.Encode()
	var (
		decoded WitnessData
		err     error
	)
	require.NotPanics(t, func() {
		decoded, err = DecodeWitnessData(encoded, math.MaxInt)
	})
	require.NoError(t, err)
	require.Equal(t, WitnessData{{0x01}, {}}, decoded)
}

// Accepted sidecar bytes are exactly the canonical encoding of what they decode to.
func FuzzDecodeWitnessDataIsCanonical(f *testing.F) {
	for _, seed := range []string{"", "0a00", "0a01aa0a000a00", "0a8001", "0a810001", "1201aa", "0a03aabb"} {
		bz, err := hex.DecodeString(seed)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(bz, uint16(4))
	}
	f.Fuzz(func(t *testing.T, bz []byte, maxEntries uint16) {
		wd, err := DecodeWitnessData(bz, int(maxEntries))
		if err != nil {
			return
		}
		if len(wd) > int(maxEntries) {
			t.Fatalf("%d entries above bound %d", len(wd), maxEntries)
		}
		if !bytes.Equal(wd.Encode(), bz) {
			t.Fatalf("accepted non-canonical bytes %x", bz)
		}
	})
}
