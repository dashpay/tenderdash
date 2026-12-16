package types

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWitnessStatusValues pins the on-disk values and names of the witness
// status, which the block store persists as one byte.
func TestWitnessStatusValues(t *testing.T) {
	for _, tc := range []struct {
		status WitnessStatus
		value  uint8
		name   string
	}{
		{WitnessStatusNone, 0, "none"},
		{WitnessStatusValidated, 1, "validated"},
		{WitnessStatusOmitted, 2, "omitted"},
		{WitnessStatus(7), 7, "WitnessStatus(7)"},
	} {
		require.Equal(t, tc.value, uint8(tc.status))
		require.Equal(t, tc.name, tc.status.String())
	}
}
