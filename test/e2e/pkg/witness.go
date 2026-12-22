package e2e

// LoadsWitnesses reports whether the transaction load sends witness envelopes:
// the testnet allows witnesses and its application accepts them.
func (t Testnet) LoadsWitnesses() bool {
	return t.MaxWitnessBytes > 0 && t.WitnessMode != "reject"
}
