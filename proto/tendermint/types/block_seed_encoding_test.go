package types

import (
	"testing"

	proto "github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"
)

// From version 4 a block carries its seed in one encoding only. What a later
// version adds to BlockSeed is refused until that version is in force, by this
// release and by one that knows the addition alike.
func TestUnmarshalAtTakesOneSeedEncoding(t *testing.T) {
	v3, v4 := int32(VersionParams_CONSENSUS_VERSION_3), int32(VersionParams_CONSENSUS_VERSION_4)
	seed := &BlockSeed{Height: 7, Signature: make([]byte, 96)}
	field := func(payload []byte) []byte {
		bz := append(proto.EncodeVarint(blockLastBlockSeedField<<3|2), proto.EncodeVarint(uint64(len(payload)))...)
		return append(bz, payload...)
	}
	canonical, err := proto.Marshal(seed)
	require.NoError(t, err)
	base, err := proto.Marshal(&Block{Header: Header{Height: 8}})
	require.NoError(t, err)
	id := append([]byte{3<<3 | 2, 32}, make([]byte, 32)...) // a third field, such as a block ID hash
	signatureFirst := append(append([]byte{}, canonical[2:]...), canonical[:2]...)

	for name, tc := range map[string]struct {
		seed  []byte
		valid bool
	}{
		"absent":         {nil, true},
		"canonical":      {field(canonical), true},
		"empty":          {field(nil), true}, // refused by validation, as a seed without a signature
		"unknown field":  {field(append(append([]byte{}, canonical...), id...)), false},
		"repeated":       {append(field(canonical), field(canonical)...), false},
		"split":          {append(field(canonical[:2]), field(canonical[2:])...), false},
		"other order":    {field(signatureFirst), false},
		"explicit zero":  {field([]byte{1 << 3, 0}), false},
		"padded varint":  {field(append([]byte{1 << 3, 0x87, 0}, canonical[2:]...)), false},
		"wrong wiretype": {[]byte{blockLastBlockSeedField << 3, 1}, false},
	} {
		t.Run(name, func(t *testing.T) {
			bz := append(append([]byte{}, base...), tc.seed...)
			var block Block
			if err := block.UnmarshalAt(bz, v4); tc.valid {
				require.NoError(t, err)
				require.Equal(t, tc.seed != nil, block.LastBlockSeed != nil)
			} else {
				require.Error(t, err)
			}
			require.NoError(t, block.UnmarshalAt(bz, v3), "below version 4 the field is skipped unparsed")
			require.Nil(t, block.LastBlockSeed)
		})
	}
}

// Before the version of its height is known, junk in the field of one version
// must not cost a block the field of the other.
func TestUnmarshalLenientDropsEachFieldOnItsOwn(t *testing.T) {
	seed := &BlockSeed{Height: 7, Signature: make([]byte, 96)}
	header := &PartSetHeader{Total: 1, Hash: make([]byte, 32)}
	junk := func(field uint64) []byte { return append(proto.EncodeVarint(field<<3|2), 2, 0xff, 0xff) }

	withSeed, err := proto.Marshal(&Block{Header: Header{Height: 8}, LastBlockSeed: seed})
	require.NoError(t, err)
	var block Block
	ok, strictErr := block.UnmarshalLenient(append(withSeed, junk(blockWitnessPartSetHeaderField)...))
	require.True(t, ok)
	require.Error(t, strictErr)
	require.Equal(t, seed, block.LastBlockSeed)
	require.Nil(t, block.WitnessPartSetHeader)

	withHeader, err := proto.Marshal(&Block{Header: Header{Height: 8}, WitnessPartSetHeader: header})
	require.NoError(t, err)
	ok, strictErr = block.UnmarshalLenient(append(withHeader, junk(blockLastBlockSeedField)...))
	require.True(t, ok)
	require.Error(t, strictErr)
	require.Equal(t, header, block.WitnessPartSetHeader)
	require.Nil(t, block.LastBlockSeed)

	ok, _ = block.UnmarshalLenient(append(junk(blockWitnessPartSetHeaderField), junk(blockLastBlockSeedField)...))
	require.True(t, ok)
	require.Nil(t, block.WitnessPartSetHeader)
	require.Nil(t, block.LastBlockSeed)
}
