package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"reflect"
	"runtime"
	"testing"
	"time"

	"github.com/cosmos/gogoproto/proto"
	gogotypes "github.com/cosmos/gogoproto/types"
	"github.com/go-kit/kit/metrics/discard"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	"github.com/dashpay/tenderdash/proto/tendermint/blocksync"
	tmcons "github.com/dashpay/tenderdash/proto/tendermint/consensus"
	tmcrypto "github.com/dashpay/tenderdash/proto/tendermint/crypto"
	tmbits "github.com/dashpay/tenderdash/proto/tendermint/libs/bits"
	"github.com/dashpay/tenderdash/proto/tendermint/mempool"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	"github.com/dashpay/tenderdash/proto/tendermint/statesync"
	tmproto "github.com/dashpay/tenderdash/proto/tendermint/types"
	"github.com/dashpay/tenderdash/types"
)

var decodedEnvelope Envelope // keeps decoded messages on the heap

// decodeAllocs returns the bytes allocated to decode bz into a domain Envelope.
// The least of a few runs excludes allocations of unrelated goroutines.
func decodeAllocs(bz []byte) (allocated int64, err error) {
	allocated = math.MaxInt64
	for i := 0; i < 3; i++ {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var pe p2pproto.Envelope
		if err = proto.Unmarshal(bz, &pe); err == nil {
			decodedEnvelope, _ = EnvelopeFromProto(pe)
		}
		runtime.ReadMemStats(&after)
		allocated = min(allocated, int64(after.TotalAlloc-before.TotalAlloc))
	}
	decodedEnvelope = Envelope{}
	return allocated, err
}

// requireDecodeCostCovers checks the estimate of bz against the decoder. Both
// must agree on whether bz is valid, as invalid messages are not decoded.
func requireDecodeCostCovers(t *testing.T, bz []byte) {
	t.Helper()
	cost, ok := envelopeDecodeCost(bz)
	allocated, err := decodeAllocs(bz)
	require.Equal(t, err == nil, ok, "decoder: %v", err)
	if ok {
		require.GreaterOrEqual(t, cost, allocated, "decoding %d bytes allocated more than estimated", len(bz))
	}
}

func appendField(b []byte, number int, wire uint64, payload []byte) []byte {
	b = binary.AppendUvarint(b, uint64(number)<<3|wire)
	if wire == 2 {
		b = binary.AppendUvarint(b, uint64(len(payload)))
	}
	return append(b, payload...)
}

// nest wraps b in the message fields listed in path, outermost first.
func nest(path []int, b []byte) []byte {
	for i := len(path) - 1; i >= 0; i-- {
		b = appendField(nil, path[i], 2, b)
	}
	return b
}

func marshalMessage(t testing.TB, msg proto.Message, attributes map[string]string) []byte {
	t.Helper()
	pe, err := (&Envelope{Message: msg, Attributes: attributes}).ToProto()
	require.NoError(t, err)
	bz, err := pe.Marshal()
	require.NoError(t, err)
	return bz
}

// eachField visits every field reachable from m with the numbers of the message
// fields leading to it.
func eachField(m *messageLayout, path []int, visit func(path []int, number int, f fieldLayout)) {
	for number, f := range m.fields {
		if f.kind == fieldUnknown {
			continue
		}
		visit(path, number, f)
		if f.kind == fieldMessage {
			eachField(f.message, append(path[:len(path):len(path)], number), visit)
		}
	}
}

// fieldOccurrences returns encodings of n consecutive occurrences of a field.
func fieldOccurrences(number int, f fieldLayout, n int) [][]byte {
	repeat := func(payload func(i int) []byte) (b []byte) {
		for i := 0; i < n; i++ {
			b = appendField(b, number, 2, payload(i))
		}
		return b
	}
	fixed := func(size int) func(int) []byte {
		return func(int) []byte { return bytes.Repeat([]byte{1}, size) }
	}
	switch f.kind {
	case fieldScalar:
		value := map[uint64][]byte{0: {1}, 1: make([]byte, 8), 5: make([]byte, 4)}[f.wire]
		single := bytes.Repeat(appendField(nil, number, f.wire, value), n)
		if !f.repeated {
			return [][]byte{single}
		}
		packed := appendField(nil, number, 2, bytes.Repeat(value, n))
		return [][]byte{single, packed, append(packed, packed...), append(packed, single...)}
	case fieldMessage:
		return [][]byte{repeat(fixed(0))}
	case fieldStdTime:
		unknown := bytes.Repeat(appendField(nil, 15, 0, []byte{1}), 20)
		outOfRange := appendField(unknown, 1, 0, binary.AppendUvarint(nil, math.MaxInt64))
		return [][]byte{repeat(fixed(0)), repeat(func(int) []byte { return unknown }),
			repeat(func(int) []byte { return outOfRange })}
	case fieldStringMap:
		return [][]byte{
			repeat(fixed(0)),
			repeat(func(i int) []byte {
				return appendField(appendField(nil, 1, 2, []byte(fmt.Sprint(i))), 2, 2, []byte{1})
			}),
			repeat(func(i int) []byte { return bytes.Repeat(appendField(nil, 1, 2, []byte(fmt.Sprint(i))), 3) }),
		}
	default:
		return [][]byte{repeat(fixed(0)), repeat(fixed(1)), repeat(fixed(33)),
			repeat(func(i int) []byte { return make([]byte, i%700) })}
	}
}

// TestDecodeCostCoversEveryField repeats every field of every p2p message, and
// the messages around it, and compares the estimate with what decoding
// allocates. It follows the schema, so new messages and fields are included.
func TestDecodeCostCoversEveryField(t *testing.T) {
	fields := 0
	eachField(envelopeLayout, nil, func(path []int, number int, f fieldLayout) {
		fields++
		for _, n := range []int{1, 2, 9, 1025} {
			for _, b := range fieldOccurrences(number, f, n) {
				requireDecodeCostCovers(t, nest(path, b))
			}
		}
		// One occurrence each in many occurrences of the innermost message.
		if len(path) > 0 {
			for _, b := range fieldOccurrences(number, f, 1) {
				last := len(path) - 1
				requireDecodeCostCovers(t, nest(path[:last], bytes.Repeat(appendField(nil, path[last], 2, b), 300)))
			}
		}
	})
	require.Greater(t, fields, 300)
}

// decodeCostSamples returns valid, unusual and malformed encodings by name.
func decodeCostSamples(t testing.TB) map[string][]byte {
	extension := appendField(nil, 6, 2, nil)
	commit := func(content []byte) []byte { return appendField(nil, 29, 2, appendField(nil, 1, 2, content)) }
	group := func(content []byte) []byte {
		return appendField(appendField(nil, 99, 3, content), 99, 4, nil)
	}
	nested := bytes.Repeat(appendField(nil, 99, 3, nil), 1000)
	nested = append(nested, bytes.Repeat(appendField(nil, 99, 4, nil), 1000)...)
	buffers := []byte{}
	for n := 1; n < 40000; n += n/2 + 1 {
		buffers = appendField(buffers, 4, 2, make([]byte, n))
	}
	extensions := func(n int) []byte { return commit(bytes.Repeat(extension, n)) }
	return map[string][]byte{
		"empty":                   nil,
		"many extensions":         extensions(1 << 18),
		"last element cut":        commit(append(bytes.Repeat(extension, 1<<12), extension[0])),
		"messages replacing sum":  bytes.Repeat(extensions(3), 1000),
		"merged commits":          appendField(nil, 29, 2, bytes.Repeat(appendField(nil, 1, 2, extension), 5000)),
		"buffers outgrown":        commit(buffers),
		"unknown fields":          commit(bytes.Repeat(appendField(nil, 99, 2, make([]byte, 5)), 1000)),
		"groups":                  bytes.Repeat(group(appendField(nil, 3, 0, []byte{1})), 1000),
		"nested groups":           nested,
		"unclosed group":          nested[:len(nested)-1],
		"wide field number":       appendField(nil, 1<<32|29, 2, appendField(nil, 1, 2, extension)),
		"attributes":              appendField(nil, 1, 2, nil),
		"attribute lengths":       {0x0a, 2, 0x0a, 4, 0x0a, 0, 0x0a, 0},
		"packed elements":         nest([]int{28, 5}, append(appendField(nil, 2, 2, bytes.Repeat([]byte{0xff}, 9)), 1)),
		"packed element cut":      nest([]int{28, 5, 2}, append(make([]byte, 5000), 0xff)),
		"wrong wire type":         appendField(nil, 29, 0, []byte{1}),
		"field number zero":       {0, 0},
		"varint too long":         bytes.Repeat([]byte{0xff}, 11),
		"many transactions":       appendField(nil, 6, 2, bytes.Repeat(appendField(nil, 1, 2, nil), 1<<17)),
		"mempool with request ID": marshalMessage(t, &mempool.Txs{Txs: [][]byte{make([]byte, 500)}}, map[string]string{RequestIDAttribute: uuid.UUID{}.String()}),
	}
}

func TestDecodeCostCoversSamples(t *testing.T) {
	for name, bz := range decodeCostSamples(t) {
		t.Run(name, func(t *testing.T) { requireDecodeCostCovers(t, bz) })
	}
	for name, msg := range representativeMessages() {
		t.Run(name, func(t *testing.T) { requireDecodeCostCovers(t, marshalMessage(t, msg.message, nil)) })
	}
}

func FuzzDecodeCost(f *testing.F) {
	for _, bz := range decodeCostSamples(f) {
		if len(bz) < 1<<14 {
			f.Add(bz)
		}
	}
	eachField(envelopeLayout, nil, func(path []int, number int, field fieldLayout) {
		for _, b := range fieldOccurrences(number, field, 2) {
			f.Add(nest(path, b))
		}
	})
	f.Fuzz(requireDecodeCostCovers)
}

func TestDecodeCostDoesNotAllocate(t *testing.T) {
	for name, bz := range decodeCostSamples(t) {
		require.Zero(t, testing.AllocsPerRun(5, func() { envelopeDecodeCost(bz) }), name)
	}
}

type recursiveMessage struct {
	Next *recursiveMessage `protobuf:"bytes,1,opt,name=next,proto3"`
}

func TestNewMessageLayoutRejectsUnmodeledTypes(t *testing.T) {
	for name, msg := range map[string]any{
		"recursive":    recursiveMessage{},
		"unknown kept": struct{ XXX_unrecognized []byte }{},
		"optional scalar": struct {
			A *int64 `protobuf:"varint,1,opt,name=a"`
		}{},
		"custom type": struct {
			A []byte `protobuf:"bytes,1,opt,name=a,proto3,customtype=Custom"`
		}{},
		"message map": struct {
			A map[string]*tmproto.Vote `protobuf:"bytes,1,rep,name=a,proto3"`
		}{},
	} {
		_, err := newMessageLayout(reflect.TypeOf(msg), map[reflect.Type]*messageLayout{})
		require.Error(t, err, name)
	}
}

type channelMessage struct {
	channel ChannelID
	message proto.Message
	// queued is how many of them the channel's cap covers, and perPeer how many
	// it covers for one peer: more than a regular peer has queued at once.
	queued, perPeer int
}

// representativeMessages returns large examples of the messages regular peers
// send on the stock channels.
func representativeMessages() map[string]channelMessage {
	const parts = int(types.MaxBlockPartsCount)
	hash := make([]byte, 32)
	signature := make([]byte, 96)
	hashes := func(n int) [][]byte {
		s := make([][]byte, n)
		for i := range s {
			s[i] = hash
		}
		return s
	}
	extensions := func(size int) []*tmproto.VoteExtension {
		s := make([]*tmproto.VoteExtension, types.MaxVoteExtensions)
		for i := range s {
			s[i] = &tmproto.VoteExtension{Type: tmproto.VoteExtensionType_THRESHOLD_RECOVER_RAW,
				Extension: make([]byte, size), Signature: signature,
				XSignRequestId: &tmproto.VoteExtension_SignRequestId{SignRequestId: make([]byte, 39)}}
		}
		return s
	}
	bitArray := func(n int) *tmbits.BitArray {
		elems := make([]uint64, (n+63)/64)
		for i := range elems {
			elems[i] = math.MaxUint64
		}
		return &tmbits.BitArray{Bits: int64(n), Elems: elems}
	}
	header := tmproto.PartSetHeader{Total: types.MaxBlockPartsCount, Hash: hash}
	blockID := tmproto.BlockID{Hash: hash, StateID: hash, PartSetHeader: header}
	commit := func(extensionSize int) *tmproto.Commit {
		return &tmproto.Commit{Height: math.MaxInt64, Round: math.MaxInt32, BlockID: blockID, QuorumHash: hash,
			ThresholdBlockSignature: signature, ThresholdVoteExtensions: extensions(extensionSize)}
	}
	vote := &tmproto.Vote{Type: tmproto.PrecommitType, Height: math.MaxInt64, Round: math.MaxInt32, BlockID: blockID,
		ValidatorProTxHash: hash, ValidatorIndex: math.MaxInt32, BlockSignature: signature, VoteExtensions: extensions(32)}
	key := &tmcrypto.PublicKey{Sum: &tmcrypto.PublicKey_Bls12381{Bls12381: make([]byte, 48)}}
	validators := make([]*tmproto.Validator, 400) // the largest LLMQ
	for i := range validators {
		validators[i] = &tmproto.Validator{PubKey: key, VotingPower: 100, ProposerPriority: math.MinInt64,
			ProTxHash: hash, NodeAddress: string(make([]byte, 256))}
	}
	part := tmproto.Part{Index: types.MaxBlockPartsCount, Bytes: make([]byte, types.BlockPartSizeBytes),
		Proof: tmcrypto.Proof{Total: int64(parts), Index: int64(parts), LeafHash: hash, Aunts: hashes(11)}}
	addresses := make([]p2pproto.PexAddress, 100)
	for i := range addresses {
		addresses[i].URL = string(make([]byte, 256))
	}
	maxTxBytes := config.DefaultConfig().Mempool.MaxTxBytes

	response := &blocksync.BlockResponse{Commit: commit(32)}
	// What the channel's message capacity leaves for the block.
	response.Block = make([]byte, blockSyncMsgSize-response.Size()-80)
	voteBuffer, dataBuffer := 4096+1, 512+1 // including the message the scheduler holds
	// A peer gossips some 20 votes or parts a second. These are a minute of votes
	// and the parts of a block of the default maximum size.
	const peerVotes, peerParts = 1200, 337
	return map[string]channelMessage{
		"block": {BlockSyncChannel, response, 1, 1},
		"block with large extensions": {BlockSyncChannel, &blocksync.BlockResponse{
			Block: make([]byte, 90<<20), Commit: commit(100_001)}, 1, 1},
		"witness": {BlockSyncChannel, &blocksync.WitnessResponse{Height: math.MaxInt64,
			Witness: make([]byte, blockSyncMsgSize-80)}, 1, 1},
		"transaction with witness": {MempoolChannel, &mempool.Txs{Txs: [][]byte{make([]byte, maxTxBytes/2)},
			Witnesses: [][]byte{make([]byte, maxTxBytes/2)}}, 2, 2},
		"snapshot":     {SnapshotChannel, &statesync.SnapshotsResponse{Hash: hash, Metadata: make([]byte, snapshotMsgSize-100)}, 3, 2},
		"chunk":        {ChunkChannel, &statesync.ChunkResponse{ChunkId: hash, Chunk: make([]byte, chunkMsgSize-100)}, 3, 2},
		"params":       {ParamsChannel, &statesync.ParamsResponse{ConsensusParams: types.DefaultConsensusParams().ToProto()}, 128, 8},
		"block part":   {ConsensusDataChannel, &tmcons.BlockPart{Height: math.MaxInt64, Round: math.MaxInt32, Part: part}, dataBuffer, peerParts},
		"witness part": {ConsensusDataChannel, &tmcons.WitnessPart{Height: math.MaxInt64, Round: math.MaxInt32, Part: part}, dataBuffer, peerParts},
		"vote":         {ConsensusVoteChannel, &tmcons.Vote{Vote: vote}, voteBuffer, peerVotes},
		"commit":       {ConsensusVoteChannel, &tmcons.Commit{Commit: commit(32)}, voteBuffer, peerVotes},
		"valid block": {ConsensusStateChannel, &tmcons.NewValidBlock{BlockPartSetHeader: header, BlockParts: bitArray(parts),
			WitnessPartSetHeader: &header, WitnessParts: bitArray(parts)}, 129, 129},
		"vote set bits": {VoteSetBitsChannel, &tmcons.VoteSetBits{BlockID: blockID, Votes: *bitArray(types.MaxVotesCount)}, 129, 129},
		"light block": {LightBlockChannel, &statesync.LightBlockResponse{LightBlock: &tmproto.LightBlock{
			SignedHeader: &tmproto.SignedHeader{Header: &tmproto.Header{ChainID: string(make([]byte, 50)), LastBlockId: blockID,
				LastCommitHash: hash, DataHash: hash, ValidatorsHash: hash, NextValidatorsHash: hash, ConsensusHash: hash,
				NextConsensusHash: hash, AppHash: hash, ResultsHash: hash, EvidenceHash: hash, ProposerProTxHash: hash},
				Commit: commit(32)},
			ValidatorSet: &tmproto.ValidatorSet{Validators: validators, Proposer: validators[0], ThresholdPublicKey: *key, QuorumHash: hash}}}, 40, 16},
		"evidence": {evidenceChannel, &tmproto.Evidence{Sum: &tmproto.Evidence_DuplicateVoteEvidence{
			DuplicateVoteEvidence: &tmproto.DuplicateVoteEvidence{VoteA: vote, VoteB: vote}}}, 10, 10},
		"peer addresses": {pexChannel, &p2pproto.PexResponse{Addresses: addresses}, 128, 8},
	}
}

// Channels described outside this package.
const (
	pexChannel      = ChannelID(0x00)
	evidenceChannel = ChannelID(0x38)
)

// requireRecvQueueBytesFit checks that the channel's cap admits n messages bz,
// perPeer of them from one peer, and one more from another peer once a peer
// holds its whole share.
func requireRecvQueueBytesFit(t *testing.T, name string, desc ChannelDescriptor, bz []byte, n, perPeer int) {
	t.Helper()
	require.LessOrEqual(t, len(bz), desc.RecvMessageCapacity, name)
	// An assembly buffer grows by doubling from one packet.
	capacity := conn.DefaultMConnConfig().MaxPacketMsgPayloadSize
	for capacity < len(bz) {
		capacity *= 2
	}
	cost, ok := envelopeDecodeCost(bz)
	require.True(t, ok, name)
	charge := int64(min(capacity, desc.RecvMessageCapacity)) + max(cost, recvChargeBytes(0, len(bz)))
	limit, err := resolveRecvQueueBytes(desc)
	require.NoError(t, err)
	share := recvPeerShare(limit, desc)
	t.Logf("%-28s channel %#02x: wire %9d, decoded %9d, charge %9d, cap %9d, fits %d, share %9d, fits %d",
		name, desc.ID, len(bz), cost, charge, limit, limit/charge, share, share/charge)
	require.GreaterOrEqual(t, limit, int64(n)*charge, name)
	require.GreaterOrEqual(t, share, int64(perPeer)*charge, name)
	if desc.ID == BlockSyncChannel {
		charge = minRecvQueueBytes // see TestBlockSyncRecvLimitsFitTwoResponses for sized limits
	}
	require.GreaterOrEqual(t, limit-share, charge, name)
}

// TestRegularMessagesFitRecvQueueBytes checks that every channel's cap admits
// large regular messages, as many as it is sized for.
func TestRegularMessagesFitRecvQueueBytes(t *testing.T) {
	descs := ChannelDescriptors(config.DefaultConfig())
	descs[pexChannel] = &ChannelDescriptor{ID: pexChannel, RecvMessageCapacity: 256 * 250}
	descs[evidenceChannel] = &ChannelDescriptor{ID: evidenceChannel, RecvMessageCapacity: 1 << 20}
	covered := map[ChannelID]bool{ErrorChannel: true} // carries no messages
	for name, msg := range representativeMessages() {
		covered[msg.channel] = true
		desc := descs[msg.channel]
		bz := marshalMessage(t, msg.message, map[string]string{RequestIDAttribute: uuid.UUID{}.String()})
		requireRecvQueueBytesFit(t, name, *desc, bz, msg.queued, msg.perPeer)
	}
	for id := range descs {
		require.True(t, covered[id], "no message for channel %v", id)
	}
	for _, n := range []int{1 << 10, 3 << 20, 4 << 20, 4<<20 + 1, 5<<20 + 1, 8 << 20, 16 << 20} {
		cfg := config.DefaultConfig()
		cfg.Mempool.MaxTxBytes = n
		txs := &mempool.Txs{Txs: [][]byte{make([]byte, n/2)}, Witnesses: [][]byte{make([]byte, n-n/2)}}
		requireRecvQueueBytesFit(t, fmt.Sprint("max-tx-bytes ", n), *ChannelDescriptors(cfg)[MempoolChannel],
			marshalMessage(t, txs, map[string]string{RequestIDAttribute: uuid.UUID{}.String()}), 3, 2)
	}
}

// TestReceivePeerChargesDecodedSize receives large messages of many elements and
// checks that the memory allocated for them is charged, up to 1 MiB of other
// allocations, and stays within the channel's inbound byte cap.
func TestReceivePeerChargesDecodedSize(t *testing.T) {
	extension := appendField(nil, 6, 2, nil)
	// Large enough that the block sync channel admits one message but not three.
	// Estimating a full 100 MiB takes over a minute with -race and coverage.
	const maxWireSize = 2 << 20
	for _, id := range []ChannelID{BlockSyncChannel, ConsensusDataChannel, ConsensusVoteChannel} {
		desc := ChannelDescriptors(config.DefaultConfig())[id]
		t.Run(desc.Name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			m := newRecvBudgetMetrics()
			r := recvBudgetTestRouter(t, ctx, queueTypeFifo, m.Metrics, false)
			_, err := r.OpenChannel(ctx, desc)
			require.NoError(t, err)
			b := recvBudgetOf(r, id)
			commit := bytes.Repeat(extension, (min(desc.RecvMessageCapacity, maxWireSize)-20)/len(extension))
			bz := appendField(nil, 29, 2, appendField(nil, 1, 2, commit))
			require.LessOrEqual(t, len(bz), desc.RecvMessageCapacity)

			const messages = 3
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			err = r.receivePeer(ctx, ctx, "peer", &channelConn{chID: id, payloads: repeatPayload(bz, messages)}, 1)
			runtime.ReadMemStats(&after)
			require.ErrorIs(t, err, io.EOF)

			allocated := int64(after.TotalAlloc - before.TotalAlloc)
			t.Logf("wire %d, allocated %d, charged %d, cap %d", len(bz), allocated, b.used(), b.limit)
			require.LessOrEqual(t, allocated, max(b.used(), 1<<20), "allocations must be charged")
			require.LessOrEqual(t, b.used(), b.limit)
			require.Positive(t, m.dropped(t, id))
		})
	}
}

// TestReceivePeerDoesNotDecode covers messages that are refused by their
// encoding alone: invalid ones are reported, and valid ones that do not fit the
// cap are dropped.
func TestReceivePeerDoesNotDecode(t *testing.T) {
	samples := decodeCostSamples(t)
	attributes := []byte{}
	for i := 0; i < 20000; i++ {
		attributes = appendField(attributes, 1, 2, appendField(nil, 1, 2, []byte(fmt.Sprint(i))))
	}
	outOfRange := appendField(appendField(nil, 1, 0, binary.AppendUvarint(nil, math.MaxInt64)), 15, 2, make([]byte, 1<<18))
	for _, tc := range []struct {
		name    string
		payload []byte
		err     error
	}{
		{name: "over the cap", payload: samples["many extensions"]},
		{name: "over the cap and malformed", payload: append(samples["many extensions"], 0xff), err: errMalformedEnvelope},
		{name: "over the cap with too many attributes", payload: attributes, err: ErrTooManyEnvelopeAttributes},
		{name: "element cut", payload: samples["packed element cut"], err: errMalformedEnvelope},
		{name: "time out of range", payload: nest([]int{31, 1, 5}, outOfRange), err: errMalformedEnvelope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			f := newPunishFixture(ctx, t, 10)
			b := newChannelRecvBudget(4<<20, 4<<20, 0, discard.NewGauge())
			f.router.chDescs[1] = &ChannelDescriptor{ID: 1, Name: "test"}
			f.router.channelQueues[1] = newFIFOQueue(1)
			f.router.channelRecvBudgets = map[ChannelID]*channelRecvBudget{1: b}

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			err := f.router.receivePeer(ctx, ctx, f.peerID, &fakeConn{payloads: [][]byte{tc.payload}}, f.connID)
			runtime.ReadMemStats(&after)
			if tc.err == nil {
				require.ErrorIs(t, err, io.EOF)
			} else {
				require.ErrorIs(t, err, ErrInvalidData)
				require.ErrorIs(t, err, tc.err)
			}
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(256<<10))
			require.Zero(t, b.used())
			require.Empty(t, f.router.channelQueues[1].dequeue())
		})
	}
}

func TestValidStdTimeMatchesDecoder(t *testing.T) {
	limits := []int64{0, 1, 999999999, 1e9, math.MaxInt64 / int64(1e9), math.MaxInt64 % int64(1e9), minTimestampSeconds, maxTimestampSeconds, math.MinInt64, math.MaxInt64}
	values := make([]int64, 0, 6*len(limits))
	for _, v := range limits {
		values = append(values, v-1, v, v+1, -v-1, -v, -v+1)
	}
	varint := func(v int64) []byte { return binary.AppendUvarint(nil, uint64(v)) }
	for _, seconds := range values {
		for _, nanos := range values {
			b := appendField(appendField(nil, 1, 0, varint(seconds)), 2, 0, varint(nanos))
			var ts time.Time
			require.Equal(t, gogotypes.StdTimeUnmarshal(&ts, b) == nil, validStdTime(b, false), "time %d %d", seconds, nanos)
			var d time.Duration
			require.Equal(t, gogotypes.StdDurationUnmarshal(&d, b) == nil, validStdTime(b, true), "duration %d %d", seconds, nanos)
		}
	}
}

// BenchmarkDecodeCost compares the estimate with the decoding it precedes.
func BenchmarkDecodeCost(b *testing.B) {
	samples := decodeCostSamples(b)
	messages := map[string][]byte{}
	for _, name := range []string{"many extensions", "many transactions", "nested groups"} {
		messages[name] = samples[name]
	}
	regular := representativeMessages()
	for _, name := range []string{"block", "block part", "vote", "light block", "transaction with witness", "vote set bits"} {
		messages[name] = marshalMessage(b, regular[name].message, nil)
	}
	for name, bz := range messages {
		b.Run(name+"/estimate", func(b *testing.B) {
			b.SetBytes(int64(len(bz)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				envelopeDecodeCost(bz)
			}
		})
		b.Run(name+"/decode", func(b *testing.B) {
			b.SetBytes(int64(len(bz)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var pe p2pproto.Envelope
				if err := proto.Unmarshal(bz, &pe); err == nil {
					decodedEnvelope, _ = EnvelopeFromProto(pe)
				}
			}
		})
	}
}
