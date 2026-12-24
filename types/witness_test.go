package types

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"testing"

	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/crypto/merkle"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

func segwitParams(maxWitnessBytes int64) ConsensusParams {
	params := *DefaultConsensusParams()
	params.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_3)
	params.Block.MaxWitnessBytes = maxWitnessBytes
	return params
}

func TestNewWitnessEnvelope(t *testing.T) {
	witness := []byte("abc")
	const prefix = "ff01ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	tx := NewWitnessEnvelope(witness, []byte{0, 0xff})
	require.Equal(t, prefix+"00ff", hex.EncodeToString(tx))
	require.NoError(t, ValidateWitnessPair(tx, witness))
	require.Equal(t, prefix, hex.EncodeToString(NewWitnessEnvelope(witness, nil)))

	empty := NewWitnessEnvelope(nil, nil)
	require.Equal(t, "ff01e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", hex.EncodeToString(empty))
	require.ErrorIs(t, ValidateWitnessPair(empty, nil), ErrMalformedWitnessPair)
}

func TestValidateWitnessPair(t *testing.T) {
	witness := []byte("signature")
	envelope := NewWitnessEnvelope(witness, []byte("body"))
	shortEnvelope := NewWitnessEnvelope(witness, nil)[:EnvelopeMinBytes-1]
	unknownVersion := append(Tx{}, envelope...)
	unknownVersion[1] = 0x02

	testCases := []struct {
		name       string
		tx         Tx
		witness    []byte
		wellFormed bool
	}{
		{"plain tx without witness", Tx("plain"), nil, true},
		{"empty tx without witness", Tx{}, nil, true},
		{"envelope with matching witness", envelope, witness, true},
		{"envelope of 34 bytes with matching witness", NewWitnessEnvelope(witness, nil), witness, true},
		{"plain tx with witness", Tx("plain"), witness, false},
		{"empty tx with witness", Tx{}, witness, false},
		{"envelope with empty witness", envelope, nil, false},
		{"envelope with another witness", envelope, []byte("other"), false},
		{"envelope of 33 bytes", shortEnvelope, witness, false},
		{"marker byte alone", Tx{EnvelopeMarker}, witness, false},
		{"envelope of unknown version", unknownVersion, witness, false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWitnessPair(tc.tx, tc.witness)
			if tc.wellFormed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrMalformedWitnessPair)
			}
		})
	}
}

func TestWitnessDataEncodingVector(t *testing.T) {
	testCases := []struct {
		witnesses WitnessData
		encoded   string
	}{
		{WitnessData{}, ""},
		{WitnessData{{}, {0x01, 0x02}}, "0a000a020102"},
		{WitnessData{{0xaa}, {}, {}}, "0a01aa0a000a00"},
		{WitnessData{bytes.Repeat([]byte{0x01}, 128)}, "0a8001" + hex.EncodeToString(bytes.Repeat([]byte{0x01}, 128))},
	}
	for i, tc := range testCases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			encoded := tc.witnesses.Encode()
			assert.Equal(t, tc.encoded, hex.EncodeToString(encoded))

			// The canonical encoding is the protobuf encoding of WitnessData.
			pb, err := proto.Marshal(&tmproto.WitnessData{Witnesses: tc.witnesses})
			require.NoError(t, err)
			assert.Equal(t, pb, encoded)

			decoded, err := DecodeWitnessData(encoded, len(tc.witnesses))
			require.NoError(t, err)
			require.Len(t, decoded, len(tc.witnesses))
			for j := range decoded {
				assert.Equal(t, tc.witnesses[j], decoded[j])
			}
		})
	}
}

func TestDecodeWitnessDataRejectsNonCanonical(t *testing.T) {
	testCases := []struct {
		name    string
		encoded string
	}{
		{"length as non-minimal varint", "0a8000"},
		{"non-minimal varint before bytes", "0a810001"},
		{"other field number", "1201aa"},
		{"other wire type", "0801"},
		{"truncated length", "0a"},
		{"truncated varint", "0a80"},
		{"length past the end", "0a03aabb"},
		{"trailing byte", "0a01aa0a"},
		{"varint length overflowing", "0affffffffffffffffff01"},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			bz, err := hex.DecodeString(tc.encoded)
			require.NoError(t, err)
			_, err = DecodeWitnessData(bz, 10)
			require.ErrorIs(t, err, ErrNonCanonicalWitnessData)
		})
	}

	// A lenient protobuf decoder accepts a non-minimal length; the sidecar codec must not.
	nonMinimal, err := hex.DecodeString("0a810001")
	require.NoError(t, err)
	var pb tmproto.WitnessData
	require.NoError(t, proto.Unmarshal(nonMinimal, &pb))
	require.Equal(t, [][]byte{{0x01}}, pb.Witnesses)
}

func TestDecodeWitnessDataBoundsEntries(t *testing.T) {
	encoded := WitnessData{{0x01}, {}, {0x02}}.Encode()
	_, err := DecodeWitnessData(encoded, 2)
	require.ErrorIs(t, err, ErrNonCanonicalWitnessData)

	decoded, err := DecodeWitnessData(encoded, 3)
	require.NoError(t, err)
	require.Len(t, decoded, 3)
}

func TestValidateWitnesses(t *testing.T) {
	witness := bytes.Repeat([]byte{1}, 128)
	envelope := NewWitnessEnvelope(witness, nil)
	plain := Tx("plain")
	txs := Txs{plain, envelope}
	wd := WitnessData{nil, witness}
	size := int64(len(wd.Encode()))
	legacy := segwitParams(0)
	legacy.Version.ConsensusVersion = 2

	for _, tc := range []struct {
		name       string
		txs        Txs
		witnesses  WitnessData
		params     ConsensusParams
		hasWitness bool
		wantErr    error
	}{
		{"empty block", nil, nil, segwitParams(0), false, nil},
		{"legacy marker", Txs{envelope}, WitnessData{nil}, legacy, false, nil},
		{"legacy witness", txs, wd, legacy, false, ErrWitnessesForbidden},
		{"no sidecar", Txs{plain}, WitnessData{nil}, segwitParams(0), false, nil},
		{"missing witness", Txs{envelope}, WitnessData{nil}, segwitParams(0), false, ErrMalformedWitnessPair},
		{"forbidden", txs, wd, segwitParams(0), false, ErrWitnessesForbidden},
		{"negative budget", txs, wd, segwitParams(-1), false, ErrWitnessesForbidden},
		{"bad pair before budget", Txs{plain}, WitnessData{witness}, segwitParams(0), false, ErrMalformedWitnessPair},
		{"exact fit", txs, wd, segwitParams(size), true, nil},
		{"one byte over", txs, wd, segwitParams(size - 1), false, ErrSidecarTooLarge{Max: size - 1, Actual: size}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hasWitness, err := ValidateWitnesses(tc.txs, tc.witnesses, tc.params)
			require.ErrorIs(t, err, tc.wantErr)
			require.Equal(t, tc.hasWitness, hasWitness)
		})
	}
	for _, misaligned := range []WitnessData{{witness}, {nil, witness, nil}} {
		_, err := ValidateWitnesses(txs, misaligned, segwitParams(size))
		require.ErrorContains(t, err, "witnesses for 2 transactions")
	}
}

func TestValidateWitnessData(t *testing.T) {
	w1, w2 := []byte("witness-1"), []byte("witness-2")
	txs := Txs{Tx("plain"), NewWitnessEnvelope(w1, []byte("a")), NewWitnessEnvelope(w2, []byte("b"))}
	valid := WitnessData{{}, w1, w2}.Encode()

	decoded, err := ValidateWitnessData(txs, valid, int64(len(valid)))
	require.NoError(t, err)
	require.Equal(t, WitnessData{{}, w1, w2}, decoded)

	_, err = ValidateWitnessData(txs, WitnessData{{}, w2, w1}.Encode(), 1000)
	require.ErrorIs(t, err, ErrMalformedWitnessPair)
	_, err = ValidateWitnessData(txs, []byte{0xff}, 0)
	require.ErrorIs(t, err, ErrInvalidSidecar)
	require.NotErrorIs(t, err, ErrNonCanonicalWitnessData)
	_, err = ValidateWitnessData(txs, []byte{0xff}, 1)
	require.ErrorIs(t, err, ErrNonCanonicalWitnessData)

	testCases := []struct {
		name            string
		txs             Txs
		sidecar         []byte
		maxWitnessBytes int64
	}{
		{"longer than MaxWitnessBytes", txs, valid, int64(len(valid)) - 1},
		{"non-canonical", txs, append([]byte{0x0a, 0x80, 0x00}, WitnessData{w1, w2}.Encode()...), 1000},
		{"fewer entries than transactions", txs, WitnessData{{}, w1}.Encode(), 1000},
		{"more entries than transactions", txs, WitnessData{{}, w1, w2, {}}.Encode(), 1000},
		{"no non-empty entry", Txs{Tx("a"), Tx("b")}, WitnessData{{}, {}}.Encode(), 1000},
		{"empty sidecar", Txs{}, nil, 1000},
		{"witnesses swapped", txs, WitnessData{{}, w2, w1}.Encode(), 1000},
		{"witness beside a plain transaction", txs, WitnessData{w1, w1, w2}.Encode(), 1000},
		{"envelope with empty witness", txs, WitnessData{{}, {}, w2}.Encode(), 1000},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateWitnessData(tc.txs, tc.sidecar, tc.maxWitnessBytes)
			require.ErrorIs(t, err, ErrInvalidSidecar)
		})
	}
}

func TestMakeWitnessPartSetCut(t *testing.T) {
	size := int(BlockPartSizeBytes)
	testCases := []struct {
		name     string
		length   int
		partLens []int
	}{
		{"one part", 10, []int{10}},
		{"exactly one full part", size, []int{size}},
		{"several parts", 2*size + 1, []int{size, size, 1}},
		{"several full parts", 3 * size, []int{size, size, size}},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			sidecar := make([]byte, tc.length)
			for i := range sidecar {
				sidecar[i] = byte(i)
			}
			ps, err := MakeWitnessPartSet(sidecar)
			require.NoError(t, err)
			header := ps.Header()
			require.EqualValues(t, len(tc.partLens), header.Total)

			chunks := make([][]byte, 0, len(tc.partLens))
			offset := 0
			for i, n := range tc.partLens {
				part := ps.GetPart(i)
				require.Len(t, part.Bytes, n)
				require.Equal(t, sidecar[offset:offset+n], []byte(part.Bytes))
				require.NoError(t, VerifyWitnessPart(header, part))
				require.NoError(t, ValidateWitnessPartLength(header, part))
				chunks = append(chunks, part.Bytes)
				offset += n
			}
			require.Equal(t, merkle.HashFromByteSlices(chunks), []byte(header.Hash))
		})
	}

	_, err := MakeWitnessPartSet(nil)
	require.ErrorIs(t, err, ErrInvalidSidecar)
}

// proofsFor returns parts of the given chunks with their Merkle proofs.
func proofsFor(chunks [][]byte) ([]byte, []*Part) {
	root, proofs := merkle.ProofsFromByteSlices(chunks)
	parts := make([]*Part, len(chunks))
	for i := range chunks {
		parts[i] = &Part{Index: uint32(i), Bytes: chunks[i], Proof: *proofs[i]}
	}
	return root, parts
}

func TestVerifyWitnessPart(t *testing.T) {
	root, parts := proofsFor([][]byte{{1}, {2}, {3}})
	header := PartSetHeader{Total: 3, Hash: root}
	for _, part := range parts {
		require.NoError(t, VerifyWitnessPart(header, part))
	}

	relabeled := *parts[1]
	relabeled.Index = 2

	tampered := *parts[1]
	tampered.Bytes = []byte{9}

	outOfRange := *parts[2]
	outOfRange.Index, outOfRange.Proof.Index = 3, 3

	// The Merkle proof holds against the header's hash, but the tree has more
	// leaves than the header counts.
	bigRoot, bigParts := proofsFor([][]byte{{1}, {2}, {3}, {4}})
	shortHeader := PartSetHeader{Total: 3, Hash: bigRoot}
	require.NoError(t, bigParts[0].Proof.Verify(shortHeader.Hash, bigParts[0].Bytes))

	testCases := []struct {
		name   string
		header PartSetHeader
		part   *Part
	}{
		{"nil part", header, nil},
		{"part index differs from proof index", header, &relabeled},
		{"bytes do not match the proof", header, &tampered},
		{"index not below total", header, &outOfRange},
		{"proof total differs from header total", shortHeader, bigParts[0]},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.ErrorIs(t, VerifyWitnessPart(tc.header, tc.part), ErrInvalidWitnessPart)
		})
	}
}

func TestValidateWitnessPartLength(t *testing.T) {
	// The proof holds, but the parts are not cut at BlockPartSizeBytes.
	root, parts := proofsFor([][]byte{bytes.Repeat([]byte{1}, 1000), {2}})
	header := PartSetHeader{Total: 2, Hash: root}
	require.NoError(t, VerifyWitnessPart(header, parts[0]))
	require.ErrorIs(t, ValidateWitnessPartLength(header, parts[0]), ErrInvalidSidecar)
	require.NoError(t, ValidateWitnessPartLength(header, parts[1]))

	// An empty last part.
	root, parts = proofsFor([][]byte{make([]byte, BlockPartSizeBytes), {}})
	header = PartSetHeader{Total: 2, Hash: root}
	require.NoError(t, VerifyWitnessPart(header, parts[1]))
	require.NoError(t, ValidateWitnessPartLength(header, parts[0]))
	require.ErrorIs(t, ValidateWitnessPartLength(header, parts[1]), ErrInvalidSidecar)

	// A last part longer than BlockPartSizeBytes.
	root, parts = proofsFor([][]byte{make([]byte, BlockPartSizeBytes+1)})
	header = PartSetHeader{Total: 1, Hash: root}
	require.ErrorIs(t, ValidateWitnessPartLength(header, parts[0]), ErrInvalidSidecar)
}

func TestBlockValidateWitnessCommitment(t *testing.T) {
	const maxWitnessBytes = 3*int64(BlockPartSizeBytes) - 1 // up to 3 parts
	witness := []byte("witness")
	envelope := NewWitnessEnvelope(witness, []byte("body"))
	hash := bytes.Repeat([]byte{0xab}, 32)
	psh := func(total uint32, hash []byte) *PartSetHeader { return &PartSetHeader{Total: total, Hash: hash} }

	v2 := *DefaultConsensusParams()
	v2.Version.ConsensusVersion = int32(tmproto.VersionParams_CONSENSUS_VERSION_2)

	testCases := []struct {
		name   string
		params ConsensusParams
		txs    Txs
		header *PartSetHeader
		valid  bool
	}{
		{"v2: envelope-like tx without header", v2, Txs{envelope}, nil, true},
		{"v2: header present", v2, Txs{envelope}, psh(1, hash), true},
		{"v2: malformed header", v2, Txs{Tx("a")}, psh(0, hash[:31]), true},
		{"v3, witnesses forbidden: plain block", segwitParams(0), Txs{Tx("a")}, nil, true},
		{"v3, witnesses forbidden: header present", segwitParams(0), Txs{envelope}, psh(1, hash), false},
		{"v3, witnesses forbidden: malformed header", segwitParams(0), Txs{Tx("a")}, psh(0, hash[:31]), false},
		{"v3, witnesses forbidden: envelope", segwitParams(0), Txs{envelope}, nil, false},
		{"v3: plain block", segwitParams(maxWitnessBytes), Txs{Tx("a")}, nil, true},
		{"v3: envelope with header", segwitParams(maxWitnessBytes), Txs{Tx("a"), envelope}, psh(1, hash), true},
		{"v3: header at the part limit", segwitParams(maxWitnessBytes), Txs{envelope}, psh(3, hash), true},
		{"v3: envelope without header", segwitParams(maxWitnessBytes), Txs{envelope}, nil, false},
		{"v3: header without envelope", segwitParams(maxWitnessBytes), Txs{Tx("a")}, psh(1, hash), false},
		{"v3: header with zero total", segwitParams(maxWitnessBytes), Txs{envelope}, psh(0, hash), false},
		{"v3: empty header", segwitParams(maxWitnessBytes), Txs{envelope}, psh(0, nil), false},
		{"v3: header hash of 31 bytes", segwitParams(maxWitnessBytes), Txs{envelope}, psh(1, hash[:31]), false},
		{"v3: header above the part limit", segwitParams(maxWitnessBytes), Txs{envelope}, psh(4, hash), false},
		{"v3: header at MaxUint32 parts", segwitParams(maxWitnessBytes), Txs{envelope}, psh(math.MaxUint32, hash), false},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			block := MakeBlock(1, tc.txs, nil, nil)
			block.WitnessPartSetHeader = tc.header
			err := block.ValidateWitnessCommitment(tc.params)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrInvalidWitnessCommitment)
			}
		})
	}
}

func TestValidateWitnessPartSetHeader(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 32)
	require.NoError(t, ValidateWitnessPartSetHeader(nil, segwitParams(0)))
	require.NoError(t, ValidateWitnessPartSetHeader(&PartSetHeader{Total: 1, Hash: hash}, segwitParams(1)))
	require.ErrorIs(t, ValidateWitnessPartSetHeader(&PartSetHeader{Total: 2, Hash: hash}, segwitParams(int64(BlockPartSizeBytes))),
		ErrInvalidWitnessCommitment)
	require.ErrorIs(t, ValidateWitnessPartSetHeader(&PartSetHeader{Total: 1, Hash: hash}, segwitParams(0)),
		ErrInvalidWitnessCommitment)
}

func TestBlockWitnessPartSetHeaderEncoding(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 32)
	legacy := legacyVectorBlock()
	for _, header := range []*PartSetHeader{{Total: 2, Hash: hash}, {}} {
		block := legacyVectorBlock()
		block.WitnessPartSetHeader = header
		pb, err := block.ToProto()
		require.NoError(t, err)
		// Present is encoded, a zero header included.
		require.NotNil(t, pb.WitnessPartSetHeader)
		require.Equal(t, header.Total, pb.WitnessPartSetHeader.Total)
		// The field is covered by the block's part set and not by the header hash.
		require.Equal(t, legacy.Hash(), block.Hash())
		require.NotEqual(t, legacy.BlockID(nil).PartSetHeader, block.BlockID(nil).PartSetHeader)
	}
}

// BlockFromProto keeps the witness part set header, a zero one included, so
// stored blocks round-trip. UnmarshalAt below version 3 skips the field to reproduce the
// legacy block encoding and hash.
func TestBlockWitnessPartSetHeaderDecoding(t *testing.T) {
	legacyPB, err := legacyVectorBlock().ToProto()
	require.NoError(t, err)
	legacyBz, err := proto.Marshal(legacyPB)
	require.NoError(t, err)

	for _, header := range []*PartSetHeader{{Total: 2, Hash: bytes.Repeat([]byte{0xab}, 32)}, {}} {
		block := legacyVectorBlock()
		block.WitnessPartSetHeader = header
		pb, err := block.ToProto()
		require.NoError(t, err)
		bz, err := proto.Marshal(pb)
		require.NoError(t, err)

		var decodedPB tmproto.Block
		require.NoError(t, proto.Unmarshal(bz, &decodedPB))
		full, err := BlockFromProto(&decodedPB)
		require.NoError(t, err)
		require.NotNil(t, full.WitnessPartSetHeader)
		require.Equal(t, header.Total, full.WitnessPartSetHeader.Total)
		require.Equal(t, []byte(header.Hash), []byte(full.WitnessPartSetHeader.Hash))

		var legacy tmproto.Block
		require.NoError(t, legacy.UnmarshalAt(bz, 2))
		received, err := BlockFromProto(&legacy)
		require.NoError(t, err)
		require.Nil(t, received.WitnessPartSetHeader)
		reencoded, err := received.ToProto()
		require.NoError(t, err)
		reencodedBz, err := proto.Marshal(reencoded)
		require.NoError(t, err)
		require.Equal(t, legacyBz, reencodedBz)
		require.Equal(t, legacyVectorBlock().Hash(), received.Hash())
	}
}

func TestMaxWitnessPartSetHeaderBytes(t *testing.T) {
	base := legacyVectorBlock()
	pb, err := base.ToProto()
	require.NoError(t, err)
	withoutField := pb.Size()

	base.WitnessPartSetHeader = &PartSetHeader{Total: math.MaxUint32, Hash: bytes.Repeat([]byte{0xff}, 32)}
	pb, err = base.ToProto()
	require.NoError(t, err)
	require.EqualValues(t, MaxWitnessPartSetHeaderBytes, pb.Size()-withoutField)
}

func TestMaxDataBytesWithWitnesses(t *testing.T) {
	const maxBytes = 10000
	without, err := MaxDataBytes(maxBytes, nil, 0, 0, false)
	require.NoError(t, err)
	with, err := MaxDataBytes(maxBytes, nil, 0, 1, false)
	require.NoError(t, err)
	require.Equal(t, without-MaxWitnessPartSetHeaderBytes, with)

	// The reduction can make MaxBytes too small.
	_, err = MaxDataBytes(maxBytes-without, nil, 0, 0, false)
	require.NoError(t, err)
	_, err = MaxDataBytes(maxBytes-without, nil, 0, 1, false)
	require.Error(t, err)
}

func TestProposalWitnessPartSetHeader(t *testing.T) {
	hash := bytes.Repeat([]byte{0xab}, 32)
	proposal := getTestProposal(t)
	proposal.WitnessPartSetHeader = &PartSetHeader{Total: 2, Hash: hash}

	pb := proposal.ToProto()
	require.NotNil(t, pb.WitnessPartSetHeader)
	signBytes := ProposalBlockSignBytes("test_chain_id", pb)
	legacy := ProposalBlockSignBytes("test_chain_id", getTestProposal(t).ToProto())
	require.Equal(t,
		"ac01082011393000000000000019a05b00000000000020ffffffffffffffffff012a480a202d2d4a756e655f31355f323032305f616d696e6f5f7761735f72656d6f7665641224086f12202d2d4a756e655f31355f323032305f616d696e6f5f7761735f72656d6f766564320c08a2d8ffd30510c0f2e3ec023a0d746573745f636861696e5f69644224080212"+
			"20"+hex.EncodeToString(hash),
		hex.EncodeToString(signBytes))
	// Same canonical fields, plus field 8 after the chain ID.
	require.Equal(t, legacy[2:], signBytes[2:len(legacy)])

	// The proposer signs the field: a zero header is present, not absent.
	zero := getTestProposal(t)
	zero.WitnessPartSetHeader = &PartSetHeader{}
	require.NotEqual(t, legacy, ProposalBlockSignBytes("test_chain_id", zero.ToProto()))

	// ProposalFromProto keeps the field. Without it, a proposal has the legacy
	// sign bytes that earlier releases verify and relay.
	proposal.Type = tmproto.ProposalType
	proposal.Signature = []byte{1}
	bz, err := proto.Marshal(proposal.ToProto())
	require.NoError(t, err)
	var decodedPB tmproto.Proposal
	require.NoError(t, proto.Unmarshal(bz, &decodedPB))
	decoded, err := ProposalFromProto(&decodedPB)
	require.NoError(t, err)
	require.Equal(t, proposal.WitnessPartSetHeader, decoded.WitnessPartSetHeader)
	received := *decoded
	received.WitnessPartSetHeader = nil
	require.Equal(t, legacy, ProposalBlockSignBytes("test_chain_id", received.ToProto()))
	require.NotNil(t, decodedPB.WitnessPartSetHeader)

	legacyProposal := getTestProposal(t)
	legacyProposal.Type = tmproto.ProposalType
	legacyProposal.Signature = []byte{1}
	decoded, err = ProposalFromProto(legacyProposal.ToProto())
	require.NoError(t, err)
	require.Nil(t, decoded.WitnessPartSetHeader)
}

// The size of a witness in a sidecar counts its tag and length.
func TestWitnessEntrySize(t *testing.T) {
	for _, tc := range []struct {
		witnessLen int
		want       int64
	}{{0, 2}, {1, 3}, {127, 129}, {128, 131}, {16384, 16388}} {
		witness := make([]byte, tc.witnessLen)
		assert.Equal(t, tc.want, WitnessEntrySize(witness), tc.witnessLen)
		assert.Equal(t, tc.want, int64(len(WitnessData{witness}.Encode())), tc.witnessLen)
	}
}
