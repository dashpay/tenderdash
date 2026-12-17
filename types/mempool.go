package types

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// ErrTxInCache is returned to the client if we saw tx earlier
var ErrTxInCache = errors.New("tx already exists in cache")

// ErrTxDuplicateSender is returned when another transaction with the same
// non-empty sender is already pending in the mempool.
var ErrTxDuplicateSender = errors.New("tx from the same sender already exists in mempool")

// ErrTxAlreadyCommitted is returned to a local caller that submits a
// transaction committed at Height. It wraps ErrTxInCache, as the transaction
// is a duplicate.
type ErrTxAlreadyCommitted struct {
	Height int64
}

func (e ErrTxAlreadyCommitted) Error() string {
	return fmt.Sprintf("tx already committed at height %d", e.Height)
}

func (e ErrTxAlreadyCommitted) Unwrap() error { return ErrTxInCache }

// TxKey is the fixed length array key used as an index.
type TxKey [sha256.Size]byte

func (k TxKey) String() string {
	return hex.EncodeToString(k[:])
}

// ErrTxTooLarge defines an error when a transaction is too big to be sent in a
// message to other peers.
type ErrTxTooLarge struct {
	Max    int
	Actual int
}

func (e ErrTxTooLarge) Error() string {
	return fmt.Sprintf("Tx too large. Max size is %d, but got %d", e.Max, e.Actual)
}

// ErrMempoolIsFull defines an error where Tendermint and the application cannot
// handle that much load.
type ErrMempoolIsFull struct {
	NumTxs      int
	MaxTxs      int
	TxsBytes    int64
	MaxTxsBytes int64
}

func (e ErrMempoolIsFull) Error() string {
	return fmt.Sprintf(
		"mempool is full: number of txs %d (max: %d), total txs bytes %d (max: %d)",
		e.NumTxs,
		e.MaxTxs,
		e.TxsBytes,
		e.MaxTxsBytes,
	)
}

// ErrPreCheck defines an error where a transaction fails a pre-check.
type ErrPreCheck struct {
	Reason error
}

func (e ErrPreCheck) Error() string {
	return e.Reason.Error()
}

// IsPreCheckError returns true if err is due to pre check failure.
func IsPreCheckError(err error) bool {
	return errors.As(err, &ErrPreCheck{})
}
