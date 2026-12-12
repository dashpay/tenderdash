package types

import "fmt"

// WitnessStatus records how a node processed the witnesses of a stored block
// that has a witness commitment. Its values are stored on disk. It lives here,
// not in internal/store, so that state interfaces can name it without an
// import cycle.
type WitnessStatus uint8

const (
	// WitnessStatusNone means that no status is recorded.
	WitnessStatusNone WitnessStatus = 0
	// WitnessStatusValidated means that this node processed the block with its witnesses.
	WitnessStatusValidated WitnessStatus = 1
	// WitnessStatusOmitted means that this node processed the block with its witnesses omitted.
	WitnessStatusOmitted WitnessStatus = 2
)

func (s WitnessStatus) String() string {
	switch s {
	case WitnessStatusNone:
		return "none"
	case WitnessStatusValidated:
		return "validated"
	case WitnessStatusOmitted:
		return "omitted"
	default:
		return fmt.Sprintf("WitnessStatus(%d)", uint8(s))
	}
}
