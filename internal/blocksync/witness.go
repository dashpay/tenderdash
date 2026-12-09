package blocksync

import (
	sync "github.com/sasha-s/go-deadlock"

	sm "github.com/dashpay/tenderdash/internal/state"
	"github.com/dashpay/tenderdash/types"
)

// witnessBaseReport gives the witness base a node reports in its status. Before
// CONSENSUS_VERSION_3 is in force at its latest stored height it reports none,
// so that the status keeps the bytes of earlier releases.
type witnessBaseReport struct {
	store sm.BlockStore
	// params returns the consensus parameters in force at a height.
	params func(height int64) (types.ConsensusParams, error)

	mtx sync.Mutex
	// checked is the last height whose version was looked up; active stays true
	// once set, since the consensus version never goes down.
	checked int64
	active  bool
}

func (w *witnessBaseReport) base() int64 {
	if !w.witnessesActive() {
		return 0
	}
	base, ok := w.store.WitnessBase()
	if !ok {
		return 0
	}
	return base
}

// witnessesActive says CONSENSUS_VERSION_3 is in force at the latest stored height.
func (w *witnessBaseReport) witnessesActive() bool {
	return w.activeAt(w.store.Height())
}

func (w *witnessBaseReport) activeAt(height int64) bool {
	w.mtx.Lock()
	defer w.mtx.Unlock()
	if w.active || height <= 0 || height == w.checked {
		return w.active
	}
	params, err := w.params(height)
	if err != nil {
		return false
	}
	w.checked = height
	w.active = params.Version.SegregatedWitnessEnabled()
	return w.active
}
