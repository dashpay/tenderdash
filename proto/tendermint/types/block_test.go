package types

import (
	"testing"

	proto "github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
)

func legacyTestBlock(t *testing.T) (*Block, []byte) {
	t.Helper()
	block := &Block{
		Header:        Header{ChainID: "chain", Height: 5, DataHash: []byte{1, 2, 3}},
		Data:          Data{Txs: [][]byte{{1}, {2, 3}}},
		LastCommit:    &Commit{Height: 4, Round: 1},
		CoreChainLock: &CoreChainLock{CoreBlockHeight: 7, CoreBlockHash: []byte{9}},
	}
	bz, err := block.Marshal()
	require.NoError(t, err)
	return block, bz
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// UnmarshalAt below CONSENSUS_VERSION_3 reads a Block as a decoder without
// field 6 does: every
// occurrence is skipped, wherever it is and whatever it holds.
func TestBlockUnmarshalAtVersion2SkipsWitnessField(t *testing.T) {
	want, bz := legacyTestBlock(t)
	header, err := want.Header.Marshal()
	require.NoError(t, err)
	headerField := concat([]byte{0x0a}, proto.EncodeVarint(uint64(len(header))), header)
	wellFormed, err := (&PartSetHeader{Total: 1, Hash: []byte{0xab}}).Marshal()
	require.NoError(t, err)

	fields := map[string][]byte{
		"well formed":      concat([]byte{0x32}, proto.EncodeVarint(uint64(len(wellFormed))), wellFormed),
		"empty":            {0x32, 0x00},
		"varint":           {0x30, 0x01},
		"fixed64":          {0x31, 1, 2, 3, 4, 5, 6, 7, 8},
		"fixed32":          {0x35, 1, 2, 3, 4},
		"group":            {0x33, 0x08, 0x01, 0x34},
		"nested wire type": {0x32, 0x02, 0x0a, 0x00},
		"nested truncated": {0x32, 0x01, 0x08},
		"wide tag":         append(proto.EncodeVarint((6+1<<32)<<3), 0x01),
	}
	// nil marks where the field goes; the header twice merges, as Unmarshal merges it.
	layouts := [][][]byte{{bz, nil}, {nil, bz}, {nil, bz, nil, nil}, {bz, nil, headerField}}
	for name, field := range fields {
		t.Run(name, func(t *testing.T) {
			for _, layout := range layouts {
				var in, without []byte
				for _, segment := range layout {
					if segment == nil {
						in = append(in, field...)
						continue
					}
					in = append(in, segment...)
					without = append(without, segment...)
				}
				var strict Block
				require.NoError(t, proto.Unmarshal(without, &strict))
				got := new(Block)
				require.NoError(t, got.UnmarshalAt(in, 2))
				require.Equal(t, &strict, got)
				require.Equal(t, want.Data, got.Data)
			}
		})
	}
}

// A field 6 that a decoder without it cannot skip fails as it fails there.
func TestBlockUnmarshalAtVersion2FailsWhereSkippingFails(t *testing.T) {
	_, bz := legacyTestBlock(t)
	for name, field := range map[string][]byte{
		"length beyond the end": {0x32, 0x05, 0x01},
		"end group":             {0x34},
		"wire type 6":           {0x36, 0x00},
		"unterminated group":    {0x33, 0x08, 0x01},
		"truncated tag":         {0xb2},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, new(Block).UnmarshalAt(concat(bz, field), 2))
		})
	}
	require.Error(t, new(Block).UnmarshalAt([]byte{0x00, 0x00}, 2), "tag 0")
	require.Error(t, new(Block).UnmarshalAt([]byte{0x08, 0x01}, 2), "header as a varint")
}
