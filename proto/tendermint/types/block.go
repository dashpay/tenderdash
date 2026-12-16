package types

import (
	"io"

	proto "github.com/cosmos/gogoproto/proto"
)

// blockWitnessPartSetHeaderField is the field number of
// Block.WitnessPartSetHeader.
const blockWitnessPartSetHeaderField = 6

// UnmarshalLegacy decodes dAtA as releases without segregated witness decode a
// Block: every witness_part_set_header field is skipped unparsed, whatever its
// wire type or content, as an unknown field; the other fields decode as with
// Unmarshal, which fails wherever those releases fail.
func (m *Block) UnmarshalLegacy(dAtA []byte) error {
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
		if int32(tag>>3) == blockWitnessPartSetHeaderField { //nolint:gosec // Unmarshal truncates the field number the same way
			continue
		}
		// Unmarshal merges into m, so decoding field by field equals decoding them at once.
		if err := m.Unmarshal(field); err != nil {
			return err
		}
	}
	return nil
}
