package mempool

import (
	"fmt"

	"github.com/dashpay/tenderdash/types"
)

// witnessRules are the consensus parameters that decide which witnesses the
// mempool admits.
type witnessRules struct {
	enabled  bool  // the segregated witness rules apply
	maxBytes int64 // Block.MaxWitnessBytes
}

func newWitnessRules(params types.ConsensusParams) witnessRules {
	return witnessRules{
		enabled:  params.Version.SegregatedWitnessEnabled(),
		maxBytes: params.Block.MaxWitnessBytes,
	}
}

// check returns why the pair (tx, witness) is refused under r, or nil: first
// a pair that is not well formed, then a witness that does not fit.
func (r witnessRules) check(tx types.Tx, witness []byte) error {
	if err := r.checkWellFormed(tx, witness); err != nil {
		return err
	}
	return r.checkFits(witness)
}

// checkWellFormed returns why the pair (tx, witness) is not well formed under
// r, or nil. Before the rules apply ENVELOPE_MARKER has no meaning, so every
// pair is well formed.
func (r witnessRules) checkWellFormed(tx types.Tx, witness []byte) error {
	if !r.enabled {
		return nil
	}
	return types.ValidateWitnessPair(tx, witness)
}

// checkFits returns why witness is refused under r, or nil: a witness while
// witnesses are forbidden, then a witness above the limit.
func (r witnessRules) checkFits(witness []byte) error {
	if len(witness) != 0 && (!r.enabled || r.maxBytes <= 0) {
		return types.ErrWitnessesForbidden
	}
	if len(witness) != 0 {
		if size := types.WitnessEntrySize(witness); size > r.maxBytes {
			return types.ErrWitnessTooLarge{Max: r.maxBytes, Actual: size}
		}
	}
	return nil
}

// clearsCache reports whether cache entries made under r can block a pair
// under next: the rules come into force, or MaxWitnessBytes changes between
// zero and a positive value.
func (r witnessRules) clearsCache(next witnessRules) bool {
	return r.enabled != next.enabled || (r.maxBytes > 0) != (next.maxBytes > 0)
}

// checkWitness returns why the pair (tx, witness) is refused under the rules
// in force, or nil. The caller must hold txmp.mtx.
func (txmp *TxMempool) checkWitness(tx types.Tx, witness []byte) error {
	rules, err := txmp.rulesInForce()
	if err != nil {
		return err
	}
	return rules.check(tx, witness)
}

// rulesInForce returns the witness rules in force. The caller must hold
// txmp.mtx.
func (txmp *TxMempool) rulesInForce() (witnessRules, error) {
	if txmp.paramsSource == nil {
		return txmp.witnessRules, nil
	}
	params, err := txmp.paramsSource()
	if err != nil {
		return witnessRules{}, fmt.Errorf("cannot read the consensus parameters in force: %w", err)
	}
	return newWitnessRules(params), nil
}

// updateWitnessRules installs the rules of params, in force for the next
// height. The first call compares them with the rules read from paramsSource
// and stops reading it. The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) updateWitnessRules(params types.ConsensusParams) {
	if txmp.paramsSource != nil {
		if current, err := txmp.paramsSource(); err == nil {
			txmp.witnessRules = newWitnessRules(current)
		} else {
			txmp.logger.Error("cannot read the consensus parameters in force; clearing the mempool cache",
				"err", err)
			// Unknown previous rules: force a cache clear and a sweep.
			txmp.witnessRules = witnessRules{enabled: !params.Version.SegregatedWitnessEnabled()}
		}
		txmp.paramsSource = nil
	}
	txmp.setWitnessRules(newWitnessRules(params))
}

// setWitnessRules installs the rules in force for the next height. It clears
// the cache when the rules require it, and removes the held pairs that the
// new rules refuse when they can refuse more pairs than before.
//
// The caller must hold txmp.mtx exclusively.
func (txmp *TxMempool) setWitnessRules(next witnessRules) {
	prev := txmp.witnessRules
	txmp.witnessRules = next

	clearCache := prev.clearsCache(next)
	if clearCache {
		txmp.resetCache()
	}
	if !clearCache && next.maxBytes >= prev.maxBytes {
		return
	}

	removed := 0
	for cur := txmp.txs.Front(); cur != nil; {
		following := cur.Next()
		w := cur.Value.(*WrappedTx)
		if next.check(w.tx, w.witness) != nil {
			txmp.removeTxByElement(cur)
			txmp.cache.Remove(w.tx)
			txmp.metrics.EvictedTxs.Add(1)
			removed++
		}
		cur = following
	}
	txmp.logger.Info("mempool applied new witness rules",
		"segwit_enabled", next.enabled,
		"max_witness_bytes", next.maxBytes,
		"cache_cleared", clearCache,
		"removed_txs", removed)
}
