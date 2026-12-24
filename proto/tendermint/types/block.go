package types

import (
	"io"

	proto "github.com/cosmos/gogoproto/proto"
)

// The fields of Block that a consensus version introduced. Below it they are
// unknown fields: nothing checked them when the block was committed, so they
// may hold anything.
const (
	// blockWitnessPartSetHeaderField is the field number of
	// Block.WitnessPartSetHeader, known from CONSENSUS_VERSION_3 on.
	blockWitnessPartSetHeaderField = 6
	// blockLastBlockSeedField is the field number of Block.LastBlockSeed, known
	// from CONSENSUS_VERSION_4 on.
	blockLastBlockSeedField = 7
)

// UnmarshalAt decodes dAtA as releases implementing consensus version decode a
// Block: a field a later version introduced is skipped unparsed, whatever its
// wire type or content, as an unknown field; the other fields decode as with
// Unmarshal, which fails wherever those releases fail.
func (m *Block) UnmarshalAt(dAtA []byte, version int32) error {
	if version >= int32(VersionParams_CONSENSUS_VERSION_4) {
		return proto.Unmarshal(dAtA, m)
	}
	return m.unmarshalSkipping(dAtA, func(field int32) bool {
		switch field {
		case blockWitnessPartSetHeaderField:
			return version < int32(VersionParams_CONSENSUS_VERSION_3)
		case blockLastBlockSeedField:
			return true
		default:
			return false
		}
	})
}

// UnmarshalLenient decodes a block before the consensus version of its height
// is known. A field a consensus version introduced is dropped if it does not
// decode, each on its own: junk in one says nothing about the other. ok reports
// whether the rest decoded. strictErr is the error of the full decoder, for
// callers to report if the block fails subsequent validation.
func (m *Block) UnmarshalLenient(data []byte) (ok bool, strictErr error) {
	strictErr = proto.Unmarshal(data, m)
	if strictErr == nil {
		return true, nil
	}
	undecodable := make(map[int32]bool, 2)
	for _, field := range []int32{blockWitnessPartSetHeaderField, blockLastBlockSeedField} {
		// Unmarshal merges repeated occurrences, so all of them are tried together.
		err := new(Block).unmarshalSkipping(data, func(other int32) bool { return other != field })
		undecodable[field] = err != nil
	}
	err := m.unmarshalSkipping(data, func(field int32) bool { return undecodable[field] })
	return err == nil, strictErr
}

// unmarshalSkipping decodes dAtA without the fields skip names, which are
// skipped unparsed.
func (m *Block) unmarshalSkipping(dAtA []byte, skip func(field int32) bool) error {
	m.Reset()
	for start := 0; start < len(dAtA); {
		n, err := skipBlock(dAtA[start:])
		if err != nil {
			return err
		}
		if n <= 0 {
			return ErrInvalidLengthBlock
		}
		if start+n > len(dAtA) {
			return io.ErrUnexpectedEOF
		}
		field := dAtA[start : start+n]
		start += n
		// skipBlock has read the tag; the truncation matches Unmarshal's.
		tag, _ := proto.DecodeVarint(field)
		if skip(int32(tag >> 3)) { //nolint:gosec // Unmarshal truncates the field number the same way
			continue
		}
		// Unmarshal merges into m, so decoding field by field equals decoding them at once.
		if err := m.Unmarshal(field); err != nil {
			return err
		}
	}
	return nil
}
