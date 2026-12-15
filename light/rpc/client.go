package rpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/dashpay/dashd-go/btcjson"
	sync "github.com/sasha-s/go-deadlock"

	abci "github.com/dashpay/tenderdash/abci/types"
	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/merkle"
	"github.com/dashpay/tenderdash/libs"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	tmmath "github.com/dashpay/tenderdash/libs/math"
	service "github.com/dashpay/tenderdash/libs/service"
	rpcclient "github.com/dashpay/tenderdash/rpc/client"
	"github.com/dashpay/tenderdash/rpc/coretypes"
	rpctypes "github.com/dashpay/tenderdash/rpc/jsonrpc/types"
	"github.com/dashpay/tenderdash/types"
)

const wsUnsubscribeTimeout = time.Second

var errClientNotRunning = errors.New("light client is not running")

// KeyPathFunc builds a merkle path out of the given path and key.
type KeyPathFunc func(path string, key []byte) (merkle.KeyPath, error)

// LightClient is an interface that contains functionality needed by Client from the light client.
//
//go:generate ../../scripts/mockery_generate.sh LightClient
type LightClient interface {
	ChainID() string
	Update(ctx context.Context, now time.Time) (*types.LightBlock, error)
	VerifyLightBlockAtHeight(ctx context.Context, height int64, now time.Time) (*types.LightBlock, error)
	TrustedLightBlock(height int64) (*types.LightBlock, error)
	Status(ctx context.Context) *types.LightClientInfo
}

var _ rpcclient.Client = (*Client)(nil)

// Client is an RPC client, which uses light#Client to verify data (if it can
// be proved). Note, merkle.DefaultProofRuntime is used to verify values
// returned by ABCI#Query.
type Client struct {
	service.BaseService

	next rpcclient.Client
	lc   LightClient

	// proof runtime used to verify values returned by ABCIQuery
	prt       *merkle.ProofRuntime
	keyPathFn KeyPathFunc

	serviceCtx context.Context
	// callerOwnsNext records that next was already running when this client
	// started. Lifecycle hooks never overlap, so OnStart's write precedes OnDrain.
	callerOwnsNext bool

	wsMtx sync.Mutex
	// wsForwarders holds the forwarder of each WebSocket subscription; the
	// backend never closes the channel of a subscriber it drops. Keys are per
	// connection: connections sharing a remote address (as on a unix socket)
	// share the backend subscriber, so one must not retire another's forwarder.
	wsForwarders map[rpctypes.WSRPCConnection]map[string]*wsForwarder
	// wsUnsubscribing holds, per connection, the end of its running unsubscribe.
	wsUnsubscribing map[rpctypes.WSRPCConnection]chan struct{}
}

type wsKey struct {
	conn  rpctypes.WSRPCConnection
	query string
}

type wsForwarder struct{ cancel context.CancelFunc }

var _ rpcclient.Client = (*Client)(nil)

// Option allow you to tweak Client.
type Option func(*Client)

// KeyPathFn option can be used to set a function, which parses a given path
// and builds the merkle path for the prover. It must be provided if you want
// to call ABCIQuery or ABCIQueryWithOptions.
func KeyPathFn(fn KeyPathFunc) Option {
	return func(c *Client) {
		c.keyPathFn = fn
	}
}

// DefaultMerkleKeyPathFn creates a function used to generate merkle key paths
// from a path string and a key. This is the default used by the cosmos SDK.
// This merkle key paths are required when verifying /abci_query calls
func DefaultMerkleKeyPathFn() KeyPathFunc {
	// regexp for extracting store name from /abci_query path
	storeNameRegexp := regexp.MustCompile(`\/store\/(.+)\/key`)

	return func(path string, key []byte) (merkle.KeyPath, error) {
		matches := storeNameRegexp.FindStringSubmatch(path)
		if len(matches) != 2 {
			return nil, fmt.Errorf("can't find store name in %s using %s", path, storeNameRegexp)
		}
		storeName := matches[1]

		kp := merkle.KeyPath{}
		kp = kp.AppendKey([]byte(storeName), merkle.KeyEncodingURL)
		kp = kp.AppendKey(key, merkle.KeyEncodingURL)
		return kp, nil
	}
}

// NewClient returns a new client.
func NewClient(logger log.Logger, next rpcclient.Client, lc LightClient, opts ...Option) *Client {
	c := &Client{
		next: next,
		lc:   lc,
		prt:  merkle.DefaultProofRuntime(),

		wsForwarders:    make(map[rpctypes.WSRPCConnection]map[string]*wsForwarder),
		wsUnsubscribing: make(map[rpctypes.WSRPCConnection]chan struct{}),
	}
	c.BaseService = *service.NewBaseService(logger, "Client", c)
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) OnStart(ctx context.Context) error {
	c.serviceCtx = ctx
	// A client already running, such as a local client sharing its node's event
	// bus, belongs to its caller; other clients are started here.
	running, ok := c.next.(interface{ IsRunning() bool })
	c.callerOwnsNext = ok && running.IsRunning()
	if c.callerOwnsNext {
		return nil
	}
	return c.next.Start(ctx)
}

func (c *Client) OnStop() {}

// OnDrain joins clients exposing transport shutdown in addition to the RPC API,
// unless the caller had already started them and so controls their lifetime.
func (c *Client) OnDrain() {
	if c.callerOwnsNext {
		return
	}
	if waiter, ok := c.next.(interface{ Wait() }); ok {
		waiter.Wait()
	} else if stopper, ok := c.next.(interface{ Stop() error }); ok {
		_ = stopper.Stop()
	}
}

// Returns the status of the light client. Previously this was querying the primary connected to the client
// As a consequence of this change, running /status on the light client will return nil for SyncInfo, NodeInfo
// and ValdiatorInfo.
func (c *Client) Status(ctx context.Context) (*coretypes.ResultStatus, error) {
	lightClientInfo := c.lc.Status(ctx)

	return &coretypes.ResultStatus{
		NodeInfo:        types.NodeInfo{},
		SyncInfo:        coretypes.SyncInfo{},
		ValidatorInfo:   coretypes.ValidatorInfo{},
		LightClientInfo: *lightClientInfo,
	}, nil
}

func (c *Client) ABCIInfo(ctx context.Context) (*coretypes.ResultABCIInfo, error) {
	return c.next.ABCIInfo(ctx)
}

// ABCIQuery requests proof by default.
func (c *Client) ABCIQuery(ctx context.Context, path string, data tmbytes.HexBytes) (*coretypes.ResultABCIQuery, error) {
	return c.ABCIQueryWithOptions(ctx, path, data, rpcclient.DefaultABCIQueryOptions)
}

// ABCIQueryWithOptions returns an error if opts.Prove is false.
// ABCIQueryWithOptions returns the result for the given height (opts.Height).
// If no height is provided, the results of the block preceding the latest are returned.
func (c *Client) ABCIQueryWithOptions(ctx context.Context, path string, data tmbytes.HexBytes,
	opts rpcclient.ABCIQueryOptions) (*coretypes.ResultABCIQuery, error) {

	// always request the proof
	opts.Prove = true

	// Can't return the latest block results because we won't be able to
	// prove them. Return the results for the previous block instead.
	if opts.Height == 0 {
		res, err := c.next.Status(ctx)
		if err != nil {
			return nil, fmt.Errorf("can't get latest height: %w", err)
		}
		opts.Height = res.SyncInfo.LatestBlockHeight - 1
	}

	res, err := c.next.ABCIQueryWithOptions(ctx, path, data, opts)
	if err != nil {
		return nil, err
	}
	resp := res.Response

	// Validate the response.
	if resp.IsErr() {
		return nil, fmt.Errorf("err response code: %v", resp.Code)
	}
	if len(resp.Key) == 0 {
		return nil, errors.New("empty key")
	}
	if resp.ProofOps == nil || len(resp.ProofOps.Ops) == 0 {
		return nil, errors.New("no proof ops")
	}
	if resp.Height <= 0 {
		return nil, coretypes.ErrZeroOrNegativeHeight
	}

	// Update the light client if we're behind.
	// AppHash for height H is committed in the header at height H (same-block
	// execution), so the value proof is verified against the header at resp.Height.
	queryHeight := resp.Height
	l, err := c.updateLightClientIfNeededTo(ctx, &queryHeight)
	if err != nil {
		return nil, err
	}

	// Validate the value proof against the trusted header.

	// build a Merkle key path from path and resp.Key
	if c.keyPathFn == nil {
		return nil, errors.New("please configure Client with KeyPathFn option")
	}

	kp, err := c.keyPathFn(path, resp.Key)
	if err != nil {
		return nil, fmt.Errorf("can't build merkle key path: %w", err)
	}

	// verify value
	if resp.Value != nil {
		err = c.prt.VerifyValue(resp.ProofOps, l.AppHash, kp.String(), resp.Value)
		if err != nil {
			return nil, fmt.Errorf("verify value proof: %w", err)
		}
	} else { // OR validate the absence proof against the trusted header.
		err = c.prt.VerifyAbsence(resp.ProofOps, l.AppHash, kp.String())
		if err != nil {
			return nil, fmt.Errorf("verify absence proof: %w", err)
		}
	}

	return &coretypes.ResultABCIQuery{Response: resp}, nil
}

func (c *Client) BroadcastTxCommit(ctx context.Context, tx types.Tx) (*coretypes.ResultBroadcastTxCommit, error) {
	return c.next.BroadcastTxCommit(ctx, tx)
}

func (c *Client) BroadcastTxAsync(ctx context.Context, tx types.Tx) (*coretypes.ResultBroadcastTx, error) {
	return c.next.BroadcastTxAsync(ctx, tx)
}

func (c *Client) BroadcastTxSync(ctx context.Context, tx types.Tx) (*coretypes.ResultBroadcastTx, error) {
	return c.next.BroadcastTxSync(ctx, tx)
}

func (c *Client) BroadcastTx(ctx context.Context, tx types.Tx) (*coretypes.ResultBroadcastTx, error) {
	return c.next.BroadcastTx(ctx, tx)
}

func (c *Client) UnconfirmedTxs(ctx context.Context, page, perPage *int) (*coretypes.ResultUnconfirmedTxs, error) {
	return c.next.UnconfirmedTxs(ctx, page, perPage)
}

func (c *Client) UnconfirmedTx(ctx context.Context, txHash []byte) (*coretypes.ResultUnconfirmedTx, error) {
	return c.next.UnconfirmedTx(ctx, txHash)
}

func (c *Client) NumUnconfirmedTxs(ctx context.Context) (*coretypes.ResultUnconfirmedTxs, error) {
	return c.next.NumUnconfirmedTxs(ctx)
}

func (c *Client) CheckTx(ctx context.Context, tx types.Tx) (*coretypes.ResultCheckTx, error) {
	return c.next.CheckTx(ctx, tx)
}

func (c *Client) RemoveTx(ctx context.Context, txKey types.TxKey) error {
	return c.next.RemoveTx(ctx, txKey)
}

func (c *Client) NetInfo(ctx context.Context) (*coretypes.ResultNetInfo, error) {
	return c.next.NetInfo(ctx)
}

func (c *Client) DumpConsensusState(ctx context.Context) (*coretypes.ResultDumpConsensusState, error) {
	return c.next.DumpConsensusState(ctx)
}

func (c *Client) ConsensusState(ctx context.Context) (*coretypes.ResultConsensusState, error) {
	return c.next.ConsensusState(ctx)
}

func (c *Client) ConsensusParams(ctx context.Context, height *int64) (*coretypes.ResultConsensusParams, error) {
	res, err := c.next.ConsensusParams(ctx, height)
	if err != nil {
		return nil, err
	}

	// Validate res.
	if err := res.ConsensusParams.ValidateConsensusParams(); err != nil {
		return nil, err
	}
	if res.BlockHeight <= 0 {
		return nil, coretypes.ErrZeroOrNegativeHeight
	}

	// Update the light client if we're behind.
	l, err := c.updateLightClientIfNeededTo(ctx, &res.BlockHeight)
	if err != nil {
		return nil, err
	}

	// Verify hash.
	cH, err := res.ConsensusParams.Hash()
	if err != nil {
		return nil, err
	}
	if tH := l.ConsensusHash; !bytes.Equal(cH, tH) {
		return nil, fmt.Errorf("params hash %X does not match trusted hash %X",
			cH, tH)
	}

	return res, nil
}

func (c *Client) Events(ctx context.Context, req *coretypes.RequestEvents) (*coretypes.ResultEvents, error) {
	return c.next.Events(ctx, req)
}

func (c *Client) Health(ctx context.Context) (*coretypes.ResultHealth, error) {
	return c.next.Health(ctx)
}

// BlockchainInfo calls rpcclient#BlockchainInfo and then verifies every header
// returned.
func (c *Client) BlockchainInfo(ctx context.Context, minHeight, maxHeight int64) (*coretypes.ResultBlockchainInfo, error) {
	res, err := c.next.BlockchainInfo(ctx, minHeight, maxHeight)
	if err != nil {
		return nil, err
	}

	// Validate res.
	for i, meta := range res.BlockMetas {
		if meta == nil {
			return nil, fmt.Errorf("nil block meta %d", i)
		}
		if err := meta.ValidateBasic(); err != nil {
			return nil, fmt.Errorf("invalid block meta %d: %w", i, err)
		}
	}

	// Update the light client if we're behind.
	if len(res.BlockMetas) > 0 {
		lastHeight := res.BlockMetas[len(res.BlockMetas)-1].Header.Height
		if _, err := c.updateLightClientIfNeededTo(ctx, &lastHeight); err != nil {
			return nil, err
		}
	}

	// Verify each of the BlockMetas.
	for _, meta := range res.BlockMetas {
		h, err := c.lc.TrustedLightBlock(meta.Header.Height)
		if err != nil {
			return nil, fmt.Errorf("trusted header %d: %w", meta.Header.Height, err)
		}
		if !meta.Header.Equals(h.Header) {
			return nil, fmt.Errorf("block meta header %X does not match with trusted header %X",
				meta.Header.Hash(), h.Hash())
		}
		if !meta.BlockID.Equals(h.Commit.BlockID) {
			return nil, fmt.Errorf("block meta blockID %v does not match with trusted blockID %v",
				meta.BlockID, h.Commit.BlockID)
		}
	}

	return res, nil
}

func (c *Client) Genesis(ctx context.Context) (*coretypes.ResultGenesis, error) {
	return c.next.Genesis(ctx)
}

func (c *Client) GenesisChunked(ctx context.Context, id uint) (*coretypes.ResultGenesisChunk, error) {
	return c.next.GenesisChunked(ctx, id)
}

// Block calls rpcclient#Block and then verifies the result.
func (c *Client) Block(ctx context.Context, height *int64) (*coretypes.ResultBlock, error) {
	res, err := c.next.Block(ctx, height)
	if err != nil {
		return nil, err
	}

	// Validate res.
	if err := res.BlockID.ValidateBasic(); err != nil {
		return nil, err
	}
	if err := res.Block.ValidateBasic(); err != nil {
		return nil, err
	}
	if bmH, bH := res.BlockID.Hash, res.Block.Hash(); !bytes.Equal(bmH, bH) {
		return nil, fmt.Errorf("blockID %X does not match with block %X",
			bmH, bH)
	}

	// Update the light client if we're behind.
	l, err := c.updateLightClientIfNeededTo(ctx, &res.Block.Height)
	if err != nil {
		return nil, err
	}

	// Verify block.
	if !res.Block.Equals(l.Header) {
		return nil, fmt.Errorf("block header %X does not match with trusted header %X",
			res.Block.Hash(), l.Hash())
	}
	if !res.BlockID.Equals(l.Commit.BlockID) {
		return nil, fmt.Errorf("blockID %v does not match with trusted blockID %v",
			res.BlockID, l.Commit.BlockID)
	}
	// The advertised BlockID is the primary's word; the returned block must
	// itself reproduce the trusted one, parts included (the chain lock sits
	// outside the header).
	if !res.Block.IsIdentifiedBy(nil, l.Commit.BlockID) {
		return nil, fmt.Errorf("block %X does not reproduce the trusted blockID %v",
			res.Block.Hash(), l.Commit.BlockID)
	}

	return res, nil
}

// BlockByHash calls rpcclient#BlockByHash and then verifies the result.
func (c *Client) BlockByHash(ctx context.Context, hash tmbytes.HexBytes) (*coretypes.ResultBlock, error) {
	res, err := c.next.BlockByHash(ctx, hash)
	if err != nil {
		return nil, err
	}

	// Validate res.
	if err := res.BlockID.ValidateBasic(); err != nil {
		return nil, err
	}
	if err := res.Block.ValidateBasic(); err != nil {
		return nil, err
	}
	if bmH, bH := res.BlockID.Hash, res.Block.Hash(); !bytes.Equal(bmH, bH) {
		return nil, fmt.Errorf("blockID %X does not match with block %X",
			bmH, bH)
	}

	// Update the light client if we're behind.
	l, err := c.updateLightClientIfNeededTo(ctx, &res.Block.Height)
	if err != nil {
		return nil, err
	}

	// Verify block.
	if !res.Block.Equals(l.Header) {
		return nil, fmt.Errorf("block header %X does not match with trusted header %X",
			res.Block.Hash(), l.Hash())
	}
	if !res.BlockID.Equals(l.Commit.BlockID) {
		return nil, fmt.Errorf("blockID %v does not match with trusted blockID %v",
			res.BlockID, l.Commit.BlockID)
	}
	// The advertised BlockID is the primary's word; the returned block must
	// itself reproduce the trusted one, parts included (the chain lock sits
	// outside the header).
	if !res.Block.IsIdentifiedBy(nil, l.Commit.BlockID) {
		return nil, fmt.Errorf("block %X does not reproduce the trusted blockID %v",
			res.Block.Hash(), l.Commit.BlockID)
	}

	return res, nil
}

// BlockResults returns the block results for the given height. If no height is
// provided, the results of the block preceding the latest are returned.
func (c *Client) BlockResults(ctx context.Context, height *int64) (*coretypes.ResultBlockResults, error) {
	var h int64
	if height == nil {
		res, err := c.next.Status(ctx)
		if err != nil {
			return nil, fmt.Errorf("can't get latest height: %w", err)
		}
		// Can't return the latest block results here because we won't be able to
		// prove them. Return the results for the previous block instead.
		h = res.SyncInfo.LatestBlockHeight - 1
	} else {
		h = *height
	}

	res, err := c.next.BlockResults(ctx, &h)
	if err != nil {
		return nil, err
	}

	// Validate res.
	if res.Height <= 0 {
		return nil, coretypes.ErrZeroOrNegativeHeight
	}

	// Update the light client if we're behind.
	// ResultsHash for height h is committed in the header at height h (same-block
	// execution), so the results are verified against the header at h.
	trustedBlock, err := c.updateLightClientIfNeededTo(ctx, &h)
	if err != nil {
		return nil, err
	}
	mh, err := abci.TxResultsHash(res.TxsResults)
	if err != nil {
		return nil, err
	}

	// Verify block results.
	if !bytes.Equal(mh, trustedBlock.ResultsHash) {
		return nil, fmt.Errorf("results hash %X does not match with trusted last results %X",
			mh, trustedBlock.ResultsHash)
	}

	return res, nil
}

// Header fetches and verifies the header directly via the light client
func (c *Client) Header(ctx context.Context, height *int64) (*coretypes.ResultHeader, error) {
	lb, err := c.updateLightClientIfNeededTo(ctx, height)
	if err != nil {
		return nil, err
	}

	return &coretypes.ResultHeader{Header: lb.Header}, nil
}

// HeaderByHash calls rpcclient#HeaderByHash and updates the client if it's falling behind.
func (c *Client) HeaderByHash(ctx context.Context, hash tmbytes.HexBytes) (*coretypes.ResultHeader, error) {
	res, err := c.next.HeaderByHash(ctx, hash)
	if err != nil {
		return nil, err
	}

	if err := res.Header.ValidateBasic(); err != nil {
		return nil, err
	}

	lb, err := c.updateLightClientIfNeededTo(ctx, &res.Header.Height)
	if err != nil {
		return nil, err
	}

	if !lb.Equals(res.Header) {
		return nil, fmt.Errorf("primary header does not match trusted header. (%X != %X)",
			lb.Header.Hash(), res.Header.Hash())
	}

	return res, nil
}

func (c *Client) Commit(ctx context.Context, height *int64) (*coretypes.ResultCommit, error) {
	// Update the light client if we're behind and retrieve the light block at the requested height
	// or at the latest height if no height is provided.
	l, err := c.updateLightClientIfNeededTo(ctx, height)
	if err != nil {
		return nil, err
	}

	return &coretypes.ResultCommit{
		SignedHeader:    *l.SignedHeader,
		CanonicalCommit: true,
	}, nil
}

// Tx calls rpcclient#Tx method and then verifies the proof if such was
// requested.
func (c *Client) Tx(ctx context.Context, hash tmbytes.HexBytes, prove bool) (*coretypes.ResultTx, error) {
	res, err := c.next.Tx(ctx, hash, prove)
	if err != nil || !prove {
		return res, err
	}

	// Validate res.
	if res.Height <= 0 {
		return nil, coretypes.ErrZeroOrNegativeHeight
	}

	// Update the light client if we're behind.
	l, err := c.updateLightClientIfNeededTo(ctx, &res.Height)
	if err != nil {
		return nil, err
	}

	// Validate the proof.
	return res, res.Proof.Validate(l.DataHash)
}

func (c *Client) TxSearch(
	ctx context.Context,
	query string,
	prove bool,
	page, perPage *int,
	orderBy string,
) (*coretypes.ResultTxSearch, error) {
	return c.next.TxSearch(ctx, query, prove, page, perPage, orderBy)
}

func (c *Client) BlockSearch(
	ctx context.Context,
	query string,
	page, perPage *int,
	orderBy string,
) (*coretypes.ResultBlockSearch, error) {
	return c.next.BlockSearch(ctx, query, page, perPage, orderBy)
}

// Validators fetches and verifies validators.
func (c *Client) Validators(
	ctx context.Context,
	height *int64,
	pagePtr, perPagePtr *int,
	requestQuorumInfo *bool,
) (*coretypes.ResultValidators, error) {

	// Update the light client if we're behind and retrieve the light block at the
	// requested height or at the latest height if no height is provided.
	l, err := c.updateLightClientIfNeededTo(ctx, height)
	if err != nil {
		return nil, err
	}

	totalCount := len(l.ValidatorSet.Validators)
	perPage := validatePerPage(perPagePtr)
	page, err := validatePage(pagePtr, perPage, totalCount)
	if err != nil {
		return nil, err
	}

	skipCount := validateSkipCount(page, perPage)
	v := l.ValidatorSet.Validators[skipCount : skipCount+tmmath.MinInt(int(perPage), totalCount-skipCount)]
	var (
		thresholdPublicKey crypto.PubKey
		quorumHash         crypto.QuorumHash
		quorumType         btcjson.LLMQType
	)
	if libs.BoolValue(requestQuorumInfo) {
		thresholdPublicKey = l.ValidatorSet.ThresholdPublicKey
		quorumHash = l.ValidatorSet.QuorumHash
		quorumType = l.ValidatorSet.QuorumType
	}

	return &coretypes.ResultValidators{
		BlockHeight: l.Height,
		Validators:  v,
		Count:       len(v),
		Total:       totalCount,

		ThresholdPublicKey: &thresholdPublicKey,
		QuorumHash:         &quorumHash,
		QuorumType:         quorumType,
	}, nil
}

func (c *Client) BroadcastEvidence(ctx context.Context, ev types.Evidence) (*coretypes.ResultBroadcastEvidence, error) {
	return c.next.BroadcastEvidence(ctx, ev)
}

func (c *Client) Subscribe(ctx context.Context, subscriber, query string,
	outCapacity ...int) (out <-chan coretypes.ResultEvent, err error) {
	return c.next.Subscribe(ctx, subscriber, query, outCapacity...) //nolint:staticcheck
}

func (c *Client) Unsubscribe(ctx context.Context, subscriber, query string) error {
	return c.next.Unsubscribe(ctx, subscriber, query) //nolint:staticcheck
}

func (c *Client) UnsubscribeAll(ctx context.Context, subscriber string) error {
	return c.next.UnsubscribeAll(ctx, subscriber) //nolint:staticcheck
}

func (c *Client) updateLightClientIfNeededTo(ctx context.Context, height *int64) (*types.LightBlock, error) {
	var (
		l   *types.LightBlock
		err error
	)
	if height == nil {
		l, err = c.lc.Update(ctx, time.Now())
	} else {
		l, err = c.lc.VerifyLightBlockAtHeight(ctx, *height, time.Now())
	}
	if err != nil {
		return nil, fmt.Errorf("failed to update light client: %w", err)
	}
	return l, nil
}

func (c *Client) RegisterOpDecoder(typ string, dec merkle.OpDecoder) {
	c.prt.RegisterOpDecoder(typ, dec)
}

// SubscribeWS subscribes for events using the given query and remote address as
// a subscriber, but does not verify responses (UNSAFE)!
// TODO: verify data
func (c *Client) SubscribeWS(ctx context.Context, query string) (*coretypes.ResultSubscribe, error) {
	if !c.IsRunning() {
		return nil, fmt.Errorf("light RPC client is not running")
	}
	// Join the entire transaction, including rollback after either admission fails.
	transactionDone := make(chan struct{})
	if !c.Go(c.serviceCtx, func(context.Context) { <-transactionDone }) {
		return nil, fmt.Errorf("light RPC client is stopping")
	}
	defer close(transactionDone)

	bctx, cancel := context.WithCancel(c.serviceCtx)

	callInfo := rpctypes.GetCallInfo(ctx)
	stopCancel := context.AfterFunc(callInfo.WSConn.Context(), cancel)
	out, err := c.next.Subscribe(bctx, callInfo.RemoteAddr(), query) //nolint:staticcheck
	if err != nil {
		stopCancel()
		cancel()
		return nil, err
	}

	key, fwd := wsKey{callInfo.WSConn, query}, &wsForwarder{cancel: cancel}
	c.setWSForwarder(key, fwd)
	unsubscribe := func() {
		ctx, cancel := context.WithTimeout(context.Background(), wsUnsubscribeTimeout)
		defer cancel()
		_ = c.next.Unsubscribe(ctx, callInfo.RemoteAddr(), query) //nolint:staticcheck
	}
	done := make(chan struct{})
	if !c.Go(bctx, func(bctx context.Context) {
		defer close(done)
		defer c.dropWSForwarder(key, fwd)
		defer cancel()
		defer stopCancel()
		for {
			select {
			case resultEvent, ok := <-out:
				if !ok {
					return
				}
				// We should have a switch here that performs a validation
				// depending on the event's type.
				callInfo.WSConn.TryWriteRPCResponse(bctx, callInfo.RPCRequest.MakeResponse(resultEvent))
			case <-bctx.Done():
				return
			}
		}
	}) {
		c.dropWSForwarder(key, fwd)
		stopCancel()
		cancel()
		unsubscribe()
		return nil, fmt.Errorf("light RPC client is stopping")
	}

	if !callInfo.WSConn.Go(func(context.Context) { <-done }) {
		cancel()
		<-done
		unsubscribe()
		return nil, fmt.Errorf("websocket session is stopping")
	}

	return &coretypes.ResultSubscribe{}, nil
}

// UnsubscribeWS calls original client's Unsubscribe using remote address as a
// subscriber, waiting at most wsUnsubscribeTimeout once the client has started
// (see unsubscribeWS). Once the
// backend call starts, the caller's forwarder for query is retired even when an
// error is returned.
func (c *Client) UnsubscribeWS(ctx context.Context, query string) (*coretypes.ResultUnsubscribe, error) {
	callInfo := rpctypes.GetCallInfo(ctx)
	var conn rpctypes.WSRPCConnection
	if callInfo != nil {
		conn = callInfo.WSConn
	}
	started, err := c.unsubscribeWS(ctx, conn, func(ctx context.Context) error {
		return c.next.Unsubscribe(ctx, callInfo.RemoteAddr(), query) //nolint:staticcheck
	})
	// The backend forgets the subscription even on error.
	if started && conn != nil {
		c.retireWSForwarder(wsKey{conn, query})
	}
	if err != nil {
		return nil, err
	}
	return &coretypes.ResultUnsubscribe{}, nil
}

// UnsubscribeAllWS calls original client's UnsubscribeAll using remote address
// as a subscriber, waiting at most wsUnsubscribeTimeout once the client has
// started (see unsubscribeWS).
// Once the backend call starts, the caller's forwarders are retired even when an
// error is returned.
func (c *Client) UnsubscribeAllWS(ctx context.Context) (*coretypes.ResultUnsubscribe, error) {
	callInfo := rpctypes.GetCallInfo(ctx)
	var conn rpctypes.WSRPCConnection
	if callInfo != nil {
		conn = callInfo.WSConn
	}
	started, err := c.unsubscribeWS(ctx, conn, func(ctx context.Context) error {
		return c.next.UnsubscribeAll(ctx, callInfo.RemoteAddr()) //nolint:staticcheck
	})
	if started && conn != nil {
		c.retireWSForwarders(conn)
	}
	if err != nil {
		return nil, err
	}
	return &coretypes.ResultUnsubscribe{}, nil
}

// unsubscribeWS runs call as a client worker and waits for it at most
// wsUnsubscribeTimeout or until ctx ends; started reports whether call ran. The
// backend forgets a subscription before sending its upstream removal, so a retry
// cannot resend it: the call keeps running for the client's lifetime after the
// caller stops waiting. A connection runs one such call at a time; a later one
// waits for it within the same bound and otherwise does not start. Before Start
// the call runs inline; once the client has stopped it fails.
func (c *Client) unsubscribeWS(
	ctx context.Context,
	conn rpctypes.WSRPCConnection,
	call func(context.Context) error,
) (started bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, wsUnsubscribeTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if !c.IsRunning() {
		if c.Stopping() != nil {
			return false, errClientNotRunning
		}
		return true, call(ctx)
	}
	var done chan struct{}
	if conn != nil {
		if done, err = c.claimWSUnsubscribe(ctx, conn); err != nil {
			return false, err
		}
	}
	release := func() {
		if done != nil {
			c.releaseWSUnsubscribe(conn, done)
		}
	}
	result := make(chan error, 1)
	if !c.Go(c.serviceCtx, func(ctx context.Context) {
		defer release()
		result <- call(ctx)
	}) {
		release()
		return false, errClientNotRunning
	}
	select {
	case err := <-result:
		return true, err
	case <-ctx.Done():
		return true, ctx.Err()
	}
}

// claimWSUnsubscribe waits until conn has no unsubscribe running, then records
// one whose end closes the returned channel.
func (c *Client) claimWSUnsubscribe(ctx context.Context, conn rpctypes.WSRPCConnection) (chan struct{}, error) {
	for {
		c.wsMtx.Lock()
		if err := ctx.Err(); err != nil {
			c.wsMtx.Unlock()
			return nil, err
		}
		running := c.wsUnsubscribing[conn]
		if running == nil {
			done := make(chan struct{})
			c.wsUnsubscribing[conn] = done
			c.wsMtx.Unlock()
			return done, nil
		}
		c.wsMtx.Unlock()
		select {
		case <-running:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (c *Client) releaseWSUnsubscribe(conn rpctypes.WSRPCConnection, done chan struct{}) {
	c.wsMtx.Lock()
	if c.wsUnsubscribing[conn] == done {
		delete(c.wsUnsubscribing, conn)
	}
	c.wsMtx.Unlock()
	close(done)
}

// setWSForwarder records fwd as serving key, retiring the forwarder it replaces.
func (c *Client) setWSForwarder(key wsKey, fwd *wsForwarder) {
	c.wsMtx.Lock()
	forwarders := c.wsForwarders[key.conn]
	if forwarders == nil {
		forwarders = make(map[string]*wsForwarder)
		c.wsForwarders[key.conn] = forwarders
	}
	old := forwarders[key.query]
	forwarders[key.query] = fwd
	c.wsMtx.Unlock()
	if old != nil {
		old.cancel()
	}
}

// dropWSForwarder forgets fwd unless a replacement already took its key.
func (c *Client) dropWSForwarder(key wsKey, fwd *wsForwarder) {
	c.wsMtx.Lock()
	defer c.wsMtx.Unlock()
	forwarders := c.wsForwarders[key.conn]
	if forwarders[key.query] == fwd {
		delete(forwarders, key.query)
		if len(forwarders) == 0 {
			delete(c.wsForwarders, key.conn)
		}
	}
}

// retireWSForwarder cancels key's forwarder, which then forgets itself.
func (c *Client) retireWSForwarder(key wsKey) {
	c.wsMtx.Lock()
	defer c.wsMtx.Unlock()
	if fwd := c.wsForwarders[key.conn][key.query]; fwd != nil {
		fwd.cancel()
	}
}

// retireWSForwarders cancels conn's forwarders; each then forgets itself.
func (c *Client) retireWSForwarders(conn rpctypes.WSRPCConnection) {
	c.wsMtx.Lock()
	defer c.wsMtx.Unlock()
	for _, fwd := range c.wsForwarders[conn] {
		fwd.cancel()
	}
}

// XXX: Copied from rpc/core/env.go
const (
	// see README
	defaultPerPage = 30
	maxPerPage     = 100
)

func validatePage(pagePtr *int, perPage uint, totalCount int) (int, error) {

	if pagePtr == nil { // no page parameter
		return 1, nil
	}

	pages := ((totalCount - 1) / int(perPage)) + 1
	if pages == 0 {
		pages = 1 // one page (even if it's empty)
	}
	page := *pagePtr
	if page <= 0 || page > pages {
		return 1, fmt.Errorf("%w expected range: [1, %d], given %d", coretypes.ErrPageOutOfRange, pages, page)
	}

	return page, nil
}

func validatePerPage(perPagePtr *int) uint {
	if perPagePtr == nil { // no per_page parameter
		return defaultPerPage
	}

	perPage := *perPagePtr
	if perPage < 1 {
		return defaultPerPage
	} else if perPage > maxPerPage {
		return maxPerPage
	}
	return uint(perPage)
}

func validateSkipCount(page int, perPage uint) int {
	skipCount := (page - 1) * int(perPage)
	if skipCount < 0 {
		return 0
	}

	return skipCount
}
