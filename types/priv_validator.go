//go:generate ../scripts/mockery_generate.sh PrivValidator

package types

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"

	"github.com/dashpay/dashd-go/btcjson"
	sync "github.com/sasha-s/go-deadlock"

	"github.com/dashpay/tenderdash/crypto"
	"github.com/dashpay/tenderdash/crypto/bls12381"
	tmbytes "github.com/dashpay/tenderdash/libs/bytes"
	"github.com/dashpay/tenderdash/libs/log"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
)

// PrivValidatorType defines the implementation types.
type PrivValidatorType uint8

const (
	MockSignerClient      = PrivValidatorType(0x00) // mock signer
	FileSignerClient      = PrivValidatorType(0x01) // signer client via file
	ErrorMockSignerClient = PrivValidatorType(0x04) // error mock signer
	DashCoreRPCClient     = PrivValidatorType(0x06) // signer client via Dash Core RPC
)

// PrivValidator defines the functionality of a local Tendermint validator
// that signs votes and proposals, and never double signs.
type PrivValidator interface {
	GetPubKey(ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PubKey, error)
	UpdatePrivateKey(
		ctx context.Context,
		privateKey crypto.PrivKey,
		quorumHash crypto.QuorumHash,
		thresholdPublicKey crypto.PubKey,
		height int64,
	)

	GetProTxHash(context.Context) (crypto.ProTxHash, error)
	GetFirstQuorumHash(context.Context) (crypto.QuorumHash, error)
	GetPrivateKey(ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PrivKey, error)
	GetThresholdPublicKey(ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PubKey, error)
	GetHeight(ctx context.Context, quorumHash crypto.QuorumHash) (int64, error)

	SignVote(
		ctx context.Context, chainID string, quorumType btcjson.LLMQType, quorumHash crypto.QuorumHash,
		vote *tmproto.Vote, logger log.Logger) error
	SignProposal(
		ctx context.Context, chainID string, quorumType btcjson.LLMQType, quorumHash crypto.QuorumHash,
		proposal *tmproto.Proposal) (tmbytes.HexBytes, error)
	// SignProposerHeartbeat signs a heartbeat this validator sends while it is the
	// proposer of a round that waits for transactions, and sets its signature.
	SignProposerHeartbeat(
		ctx context.Context, chainID string, quorumType btcjson.LLMQType, quorumHash crypto.QuorumHash,
		heartbeat *tmproto.ProposerHeartbeat) error
	// SignRoundSkipVote signs this validator's vote to skip a round whose
	// proposer went silent, and sets its signature.
	SignRoundSkipVote(
		ctx context.Context, chainID string, quorumType btcjson.LLMQType, quorumHash crypto.QuorumHash,
		vote *tmproto.RoundSkipVote) error
	// SignSeedShare signs this validator's share of the seed of blockID, which
	// the caller has committed and stored at the share's height.
	SignSeedShare(
		ctx context.Context,
		chainID string,
		quorumType btcjson.LLMQType,
		quorumHash crypto.QuorumHash,
		blockID BlockID,
		share *tmproto.SeedShare,
	) error

	ExtractIntoValidator(ctx context.Context, quorumHash crypto.QuorumHash) *Validator
}

type PrivValidatorsByProTxHash []PrivValidator

func (pvs PrivValidatorsByProTxHash) Len() int {
	return len(pvs)
}

func (pvs PrivValidatorsByProTxHash) Less(i, j int) bool {
	pvi, err := pvs[i].GetProTxHash(context.Background())
	if err != nil {
		panic(err)
	}
	pvj, err := pvs[j].GetProTxHash(context.Background())
	if err != nil {
		panic(err)
	}

	return bytes.Compare(pvi, pvj) == -1
}

func (pvs PrivValidatorsByProTxHash) Swap(i, j int) {
	pvs[i], pvs[j] = pvs[j], pvs[i]
}

//----------------------------------------
// MockPV

// MockPV implements PrivValidator without any safety or persistence.
// Only use it for testing.
type MockPV struct {
	PrivateKeys map[string]crypto.QuorumKeys
	// heightString -> quorumHash
	UpdateHeights map[string]crypto.QuorumHash
	// quorumHash -> heightString
	FirstHeightOfQuorums map[string]string
	ProTxHash            crypto.ProTxHash
	mtx                  sync.RWMutex
	breakProposalSigning bool
	breakVoteSigning     bool
}

// GenKeysForQuorumHash generates the quorum keys for passed quorum hash
func GenKeysForQuorumHash(quorumHash crypto.QuorumHash) func(pv *MockPV) {
	return func(pv *MockPV) {
		pv.PrivateKeys[quorumHash.String()] = generateQuorumKeys()
	}
}

// UseProTxHash sets pro-tx-hash to a private-validator
func UseProTxHash(proTxHash ProTxHash) func(pv *MockPV) {
	return func(pv *MockPV) {
		pv.ProTxHash = proTxHash
	}
}

func generateQuorumKeys() crypto.QuorumKeys {
	privKey := bls12381.GenPrivKey()
	return crypto.QuorumKeys{
		PrivKey:            privKey,
		PubKey:             privKey.PubKey(),
		ThresholdPublicKey: privKey.PubKey(),
	}
}

func NewMockPV(opts ...func(pv *MockPV)) *MockPV {
	pv := &MockPV{
		PrivateKeys:          make(map[string]crypto.QuorumKeys),
		UpdateHeights:        make(map[string]crypto.QuorumHash),
		FirstHeightOfQuorums: make(map[string]string),
		ProTxHash:            crypto.RandProTxHash(),
		breakProposalSigning: false,
		breakVoteSigning:     false,
	}
	for _, opt := range opts {
		opt(pv)
	}
	if len(pv.PrivateKeys) == 0 {
		quorumHash := crypto.RandQuorumHash()
		pv.PrivateKeys[quorumHash.String()] = generateQuorumKeys()
	}
	return pv
}

func NewMockPVForQuorum(quorumHash crypto.QuorumHash) *MockPV {
	return NewMockPV(GenKeysForQuorumHash(quorumHash))
}

// NewMockPVWithParams allows one to create a MockPV instance, but with finer
// grained control over the operation of the mock validator. This is useful for
// mocking test failures.
func NewMockPVWithParams(
	privKey crypto.PrivKey,
	proTxHash crypto.ProTxHash,
	quorumHash crypto.QuorumHash,
	thresholdPublicKey crypto.PubKey,
	breakProposalSigning bool,
	breakVoteSigning bool,
) *MockPV {
	quorumKeys := crypto.QuorumKeys{
		PrivKey:            privKey,
		PubKey:             privKey.PubKey(),
		ThresholdPublicKey: thresholdPublicKey,
	}
	privateKeysMap := make(map[string]crypto.QuorumKeys)
	privateKeysMap[quorumHash.String()] = quorumKeys

	updateHeightsMap := make(map[string]crypto.QuorumHash)
	firstHeightOfQuorumsMap := make(map[string]string)

	return &MockPV{
		PrivateKeys:          privateKeysMap,
		UpdateHeights:        updateHeightsMap,
		FirstHeightOfQuorums: firstHeightOfQuorumsMap,
		ProTxHash:            proTxHash,
		breakProposalSigning: breakProposalSigning,
		breakVoteSigning:     breakVoteSigning,
	}
}

// GetPubKey implements PrivValidator.
func (pv *MockPV) GetPubKey(_ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PubKey, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()
	if keys, ok := pv.PrivateKeys[quorumHash.String()]; ok {
		return keys.PubKey, nil
	}
	return nil, fmt.Errorf("mockPV: no public key for quorum hash %v", quorumHash)
}

// GetProTxHash implements PrivValidator.
func (pv *MockPV) GetProTxHash(_ctx context.Context) (crypto.ProTxHash, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()

	if len(pv.ProTxHash) != crypto.ProTxHashSize {
		return nil, fmt.Errorf("mock proTxHash is invalid size")
	}
	return pv.ProTxHash, nil
}

func (pv *MockPV) GetFirstQuorumHash(_ctx context.Context) (crypto.QuorumHash, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()
	for quorumHashString := range pv.PrivateKeys {
		return hex.DecodeString(quorumHashString)
	}
	return nil, nil
}

// GetThresholdPublicKey ...
func (pv *MockPV) GetThresholdPublicKey(_ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PubKey, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()
	return pv.PrivateKeys[quorumHash.String()].ThresholdPublicKey, nil
}

// GetPrivateKey ...
func (pv *MockPV) GetPrivateKey(_ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PrivKey, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()
	return pv.PrivateKeys[quorumHash.String()].PrivKey, nil
}

func (pv *MockPV) getPrivateKey(quorumHash crypto.QuorumHash) crypto.PrivKey {
	return pv.PrivateKeys[quorumHash.String()].PrivKey
}

// ThresholdPublicKeyForQuorumHash ...
func (pv *MockPV) ThresholdPublicKeyForQuorumHash(_ctx context.Context, quorumHash crypto.QuorumHash) (crypto.PubKey, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()
	return pv.PrivateKeys[quorumHash.String()].ThresholdPublicKey, nil
}

// GetHeight ...
func (pv *MockPV) GetHeight(_ctx context.Context, quorumHash crypto.QuorumHash) (int64, error) {
	pv.mtx.RLock()
	defer pv.mtx.RUnlock()
	if intString, ok := pv.FirstHeightOfQuorums[quorumHash.String()]; ok {
		return strconv.ParseInt(intString, 10, 64)
	}
	return -1, fmt.Errorf("quorum hash not found for GetHeight %v", quorumHash.String())
}

// SignVote implements PrivValidator.
func (pv *MockPV) SignVote(
	_ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	vote *tmproto.Vote,
	_logger log.Logger) error {
	pv.mtx.Lock()
	defer pv.mtx.Unlock()
	useChainID := chainID
	if pv.breakVoteSigning {
		useChainID = "incorrect-chain-id"
	}

	blockSignID := VoteBlockSignID(useChainID, vote, quorumType, quorumHash)

	privKey := pv.getPrivateKey(quorumHash)

	blockSignature, err := privKey.SignDigest(blockSignID)
	// fmt.Printf("validator %X signing vote of type %d at height %d with key %X blockSignBytes %X stateSignBytes %X\n",
	//  pv.ProTxHash, vote.Type, vote.Height, pv.PrivKey.PubKey().Bytes(), blockSignBytes, stateSignBytes)
	// fmt.Printf("block sign bytes are %X by %X using key %X resulting in sig %X\n", blockSignBytes, pv.ProTxHash,
	//  pv.PrivKey.PubKey().Bytes(), blockSignature)
	if err != nil {
		return err
	}
	vote.BlockSignature = blockSignature

	// We only sign vote extensions for precommits
	if vote.Type != tmproto.PrecommitType {
		if len(vote.VoteExtensions) > 0 {
			return errors.New("unexpected vote extension - vote extensions are only allowed in precommits")
		}
		return nil
	}

	extensions, err := VoteExtensionsFromProto(vote.VoteExtensions...)
	if err != nil {
		return err
	}
	signItems, err := extensions.SignItems(useChainID, quorumType, quorumHash, vote.Height, vote.Round)
	if err != nil {
		return err
	}

	for i, sign := range signItems {
		sig, err := privKey.SignDigest(sign.SignHash)
		if err != nil {
			return err
		}
		vote.VoteExtensions[i].Signature = sig
	}

	return nil
}

// SignProposal Implements PrivValidator.
func (pv *MockPV) SignProposal(
	_ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	proposal *tmproto.Proposal,
) (tmbytes.HexBytes, error) {
	pv.mtx.Lock()
	defer pv.mtx.Unlock()
	if pv.breakProposalSigning {
		chainID = "incorrect-chain-id"
	}

	signID := ProposalBlockSignID(chainID, proposal, quorumType, quorumHash)

	quorumKeys, ok := pv.PrivateKeys[quorumHash.String()]
	if !ok {
		return signID, fmt.Errorf("file private validator could not sign vote for quorum hash %v", quorumHash)
	}

	sig, err := quorumKeys.PrivKey.SignDigest(signID)
	if err != nil {
		return nil, err
	}

	proposal.Signature = sig

	return signID, nil
}

// SignProposerHeartbeat Implements PrivValidator.
func (pv *MockPV) SignProposerHeartbeat(
	_ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	heartbeat *tmproto.ProposerHeartbeat,
) error {
	sig, err := pv.signWithQuorumKey(quorumHash, ProposerHeartbeatSignItem(chainID, heartbeat, quorumType, quorumHash))
	if err != nil {
		return fmt.Errorf("mock private validator could not sign proposer heartbeat: %w", err)
	}
	heartbeat.Signature = sig
	return nil
}

// SignRoundSkipVote Implements PrivValidator.
func (pv *MockPV) SignRoundSkipVote(
	_ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	vote *tmproto.RoundSkipVote,
) error {
	sig, err := pv.signWithQuorumKey(quorumHash, RoundSkipSignItem(chainID, vote.Height, vote.Round, quorumType, quorumHash))
	if err != nil {
		return fmt.Errorf("mock private validator could not sign round skip vote: %w", err)
	}
	vote.Signature = sig
	return nil
}

// SignSeedShare Implements PrivValidator.
func (pv *MockPV) SignSeedShare(
	_ctx context.Context,
	chainID string,
	quorumType btcjson.LLMQType,
	quorumHash crypto.QuorumHash,
	blockID BlockID,
	share *tmproto.SeedShare,
) error {
	sig, err := pv.signWithQuorumKey(quorumHash, BlockSeedSignItem(chainID, share.Height, blockID, quorumType, quorumHash))
	if err != nil {
		return fmt.Errorf("mock private validator could not sign round skip vote: %w", err)
	}
	share.Signature = sig
	return nil
}

// signWithQuorumKey signs signItem with the key share for quorumHash.
func (pv *MockPV) signWithQuorumKey(quorumHash crypto.QuorumHash, signItem SignItem) ([]byte, error) {
	pv.mtx.Lock()
	defer pv.mtx.Unlock()

	quorumKeys, ok := pv.PrivateKeys[quorumHash.String()]
	if !ok {
		return nil, fmt.Errorf("no key for quorum hash %v", quorumHash)
	}
	return quorumKeys.PrivKey.SignDigest(signItem.SignHash)
}

func (pv *MockPV) UpdatePrivateKey(
	_ctx context.Context,
	privateKey crypto.PrivKey,
	quorumHash crypto.QuorumHash,
	thresholdPublicKey crypto.PubKey,
	height int64,
) {
	// fmt.Printf("mockpv node %X setting a new key %X at height %d\n", pv.ProTxHash,
	//  privateKey.PubKey().Bytes(), height)
	pv.mtx.Lock()
	defer pv.mtx.Unlock()
	pv.PrivateKeys[quorumHash.String()] = crypto.QuorumKeys{
		PrivKey:            privateKey,
		PubKey:             privateKey.PubKey(),
		ThresholdPublicKey: thresholdPublicKey,
	}
	pv.UpdateHeights[strconv.Itoa(int(height))] = quorumHash
	if _, ok := pv.FirstHeightOfQuorums[quorumHash.String()]; !ok {
		pv.FirstHeightOfQuorums[quorumHash.String()] = strconv.Itoa(int(height))
	}
}

func (pv *MockPV) ExtractIntoValidator(ctx context.Context, quorumHash crypto.QuorumHash) *Validator {
	pubKey, _ := pv.GetPubKey(ctx, quorumHash)
	if len(pv.ProTxHash) != crypto.DefaultHashSize {
		panic("proTxHash wrong length")
	}
	return &Validator{
		PubKey:      pubKey,
		VotingPower: DefaultDashVotingPower,
		ProTxHash:   pv.ProTxHash,
	}
}

// String returns a string representation of the MockPV.
func (pv *MockPV) String() string {
	proTxHash, _ := pv.GetProTxHash(context.TODO()) // mockPV will never return an error, ignored here
	return fmt.Sprintf("MockPV{%v}", proTxHash)
}

// XXX: Implement.
func (pv *MockPV) DisableChecks() {
	// Currently this does nothing,
	// as MockPV has no safety checks at all.
}

type ErroringMockPV struct {
	MockPV
}

var ErroringMockPVErr = errors.New("erroringMockPV always returns an error")

// ErrSigningNotSupported is what a PrivValidator that cannot sign a kind of
// message at all returns, or matches with errors.Is. Asking again does not help.
var ErrSigningNotSupported = errors.New("the signer does not support signing this message")

// GetPubKey Implements PrivValidator.
func (pv *ErroringMockPV) GetPubKey(_ctx context.Context, _quorumHash crypto.QuorumHash) (crypto.PubKey, error) {
	return nil, ErroringMockPVErr
}

// SignVote Implements PrivValidator.
func (pv *ErroringMockPV) SignVote(
	_ctx context.Context, _chainID string, _quorumType btcjson.LLMQType, _quorumHash crypto.QuorumHash,
	_vote *tmproto.Vote, _logger log.Logger) error {
	return ErroringMockPVErr
}

// SignProposal Implements PrivValidator.
func (pv *ErroringMockPV) SignProposal(
	_ctx context.Context, _chainID string,
	_quorumType btcjson.LLMQType,
	_quorumHash crypto.QuorumHash,
	_proposal *tmproto.Proposal,
) (tmbytes.HexBytes, error) {
	return nil, ErroringMockPVErr
}

// SignProposerHeartbeat Implements PrivValidator.
func (pv *ErroringMockPV) SignProposerHeartbeat(
	_ctx context.Context, _chainID string,
	_quorumType btcjson.LLMQType,
	_quorumHash crypto.QuorumHash,
	_heartbeat *tmproto.ProposerHeartbeat,
) error {
	return ErroringMockPVErr
}

// SignRoundSkipVote Implements PrivValidator.
func (pv *ErroringMockPV) SignRoundSkipVote(
	_ctx context.Context, _chainID string,
	_quorumType btcjson.LLMQType,
	_quorumHash crypto.QuorumHash,
	_vote *tmproto.RoundSkipVote,
) error {
	return ErroringMockPVErr
}

// NewErroringMockPV returns a MockPV that fails on each signing request. Again, for testing only.

func NewErroringMockPV() *ErroringMockPV {
	privKey := bls12381.GenPrivKey()
	quorumHash := crypto.RandQuorumHash()
	quorumKeys := crypto.QuorumKeys{
		PrivKey:            privKey,
		PubKey:             privKey.PubKey(),
		ThresholdPublicKey: privKey.PubKey(),
	}
	privateKeysMap := make(map[string]crypto.QuorumKeys)
	privateKeysMap[quorumHash.String()] = quorumKeys

	return &ErroringMockPV{
		MockPV{
			PrivateKeys:          privateKeysMap,
			UpdateHeights:        nil,
			FirstHeightOfQuorums: nil,
			ProTxHash:            crypto.RandProTxHash(),
			breakProposalSigning: false,
			breakVoteSigning:     false,
		},
	}
}

type MockPrivValidatorsByProTxHash []*MockPV

func (pvs MockPrivValidatorsByProTxHash) Len() int {
	return len(pvs)
}

func (pvs MockPrivValidatorsByProTxHash) Less(i, j int) bool {
	pvi := pvs[i].ProTxHash
	pvj := pvs[j].ProTxHash

	return bytes.Compare(pvi, pvj) == -1
}

func (pvs MockPrivValidatorsByProTxHash) Swap(i, j int) {
	pvs[i], pvs[j] = pvs[j], pvs[i]
}
