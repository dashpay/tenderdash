package mempool

import (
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

// check returns why the pair (tx, witness) is refused under r, or nil. Before
// the rules apply ENVELOPE_MARKER has no meaning, so only a witness is refused.
func (r witnessRules) check(tx types.Tx, witness []byte) error {
	if len(witness) != 0 && (!r.enabled || r.maxBytes <= 0) {
		return types.ErrWitnessesForbidden
	}
	if !r.enabled {
		return nil
	}
	if err := types.ValidateWitnessPair(tx, witness); err != nil {
		return err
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
		txmp.cache.Reset()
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
