package e2e

import (
	"crypto/sha256"

	"github.com/dashpay/tenderdash/types"
)

// LoadsWitnesses reports whether the transaction load sends witness envelopes:
// the testnet allows witnesses and its application accepts them.
func (t Testnet) LoadsWitnesses() bool {
	return t.MaxWitnessBytes > 0 && t.WitnessMode != "reject"
}

// WitnessEnvelope returns a version-1 witness envelope of body committing to witness.
func WitnessEnvelope(witness []byte, body []byte) types.Tx {
	hash := sha256.Sum256(witness)
	tx := make([]byte, 0, types.EnvelopeMinBytes+len(body))
	tx = append(tx, types.EnvelopeMarker, types.EnvelopeVersion1)
	tx = append(tx, hash[:]...)
	return append(tx, body...)
}
