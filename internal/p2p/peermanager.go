package p2p

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"sort"
	"time"

	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"
	"github.com/google/orderedcode"
	"github.com/rs/zerolog"
	sync "github.com/sasha-s/go-deadlock"

	dbm "github.com/dashpay/tenderdash/libs/db"

	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"
	"github.com/dashpay/tenderdash/libs/log"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	"github.com/dashpay/tenderdash/types"
)

const (
	// retryNever is returned by retryDelay() when retries are disabled.
	retryNever time.Duration = math.MaxInt64
	// broadcastSubscriptionChannelCapacity defines how many messages can be buffered for each subscriber
	broadcastSubscriptionChannelCapacity = 3
	// broadcastTimeout defines how long we will wait when broadcast channel is full
	broadcastTimeout time.Duration = 60 * time.Second
)

var errOnDemandReleased = errors.New("on-demand connection no longer needed")

// ErrBroadcastDeadlock is returned by broadcast when a subscriber fails to drain
// its update channel within broadcastTimeout while the PeerManager mutex is held.
// This signals a genuine deadlock that must be surfaced, as opposed to a benign
// caller context expiry.
//
// Detection is best-effort: broadcast classifies the stall by which select arm
// wins, so a genuinely wedged subscriber that races caller-context
// cancellation/expiry (caller ctx deadline < broadcastTimeout) is reported as a
// benign ctx error and skipped — a false negative. Detection is reliable only
// when the caller ctx has no deadline shorter than broadcastTimeout. Production
// callers (router.routePeer) currently pass a cancel-only ctx with no deadline,
// so the realistic miss is "shutdown racing a real stall", not a fixed deadline.
var ErrBroadcastDeadlock = errors.New("peer update broadcast deadlock: subscriber channel capacity exceeded")

// PeerStatus is a peer status.
//
// The peer manager has many more internal states for a peer (e.g. dialing,
// connected, evicting, and so on), which are tracked separately. PeerStatus is
// for external use outside of the peer manager.
type PeerStatus string

const (
	PeerStatusUp   PeerStatus = "up"   // connected and ready
	PeerStatusDown PeerStatus = "down" // disconnected
	PeerStatusGood PeerStatus = "good" // peer observed as good
	PeerStatusBad  PeerStatus = "bad"  // peer observed as bad
)

type peerConnectionDirection int

const (
	peerConnectionNone peerConnectionDirection = iota
	peerConnectionIncoming
	peerConnectionOutgoing
)

// PeerScore is a numeric score assigned to a peer (higher is better).
type PeerScore int16

const (
	PeerScorePersistent       PeerScore = math.MaxInt16 // persistent peers
	MaxPeerScoreNotPersistent PeerScore = PeerScorePersistent - 1
)

// PeerUpdate is a peer update event sent via PeerUpdates.
type PeerUpdate struct {
	NodeID   types.NodeID
	Status   PeerStatus
	Channels ChannelIDSet
	// ProTxHash is accessible only for validator
	ProTxHash types.ProTxHash
	// ConnID is the generation of the connection this update reports, set on a
	// PeerStatusUp so a subscriber can match the connection against the envelopes
	// it delivered (see Envelope.ConnID). It is monotonic across a peer's
	// connections, so a reconnect under the same NodeID reports a strictly larger
	// generation than the one it replaced. Zero on non-Up updates.
	ConnID uint64
}

// SetProTxHash copies `proTxHash` into `PeerUpdate.ProTxHash`
func (pu *PeerUpdate) SetProTxHash(proTxHash types.ProTxHash) {
	pu.ProTxHash = proTxHash.Copy()
}

// PeerUpdates is a peer update subscription with notifications about peer
// events (currently just status changes).
type PeerUpdates struct {
	lifecycleMtx     sync.Mutex
	cancel           context.CancelFunc
	done             chan struct{}
	stopped          <-chan struct{} // closes on Close; set in Register under the PeerManager mutex
	routerUpdatesCh  chan PeerUpdate
	reactorUpdatesCh chan PeerUpdate
	// subscriberName is a label used for debugging
	subscriberName string
}

// NewPeerUpdates creates a new PeerUpdates subscription. It is primarily for
// internal use, callers should typically use PeerManager.Subscribe(). The
// subscriber must call Close() when done.
func NewPeerUpdates(updatesCh chan PeerUpdate, routerUpdatesBufSize int, subscriberName string) *PeerUpdates {
	return &PeerUpdates{
		reactorUpdatesCh: updatesCh,
		routerUpdatesCh:  make(chan PeerUpdate, routerUpdatesBufSize),
		subscriberName:   subscriberName,
	}
}

// Updates returns a channel for consuming peer updates.
func (pu *PeerUpdates) Updates() <-chan PeerUpdate {
	return pu.reactorUpdatesCh
}

// Close cancels and joins the registered subscription worker.
func (pu *PeerUpdates) Close() {
	pu.lifecycleMtx.Lock()
	cancel := pu.cancel
	pu.lifecycleMtx.Unlock()
	if cancel != nil {
		cancel()
		pu.Wait()
	}
}

// Wait joins the registered subscription worker after its context is canceled.
func (pu *PeerUpdates) Wait() {
	pu.lifecycleMtx.Lock()
	done := pu.done
	pu.lifecycleMtx.Unlock()
	if done != nil {
		<-done
	}
}

// SendUpdate pushes information about a peer into the routing layer,
// presumably from a peer.
func (pu *PeerUpdates) SendUpdate(ctx context.Context, update PeerUpdate) {
	select {
	case <-ctx.Done():
	case pu.routerUpdatesCh <- update:
	}
}

// PeerManagerOptions specifies options for a PeerManager.
type PeerManagerOptions struct {
	// PersistentPeers are peers that we want to maintain persistent connections
	// to. These will be scored higher than other peers, and if
	// MaxConnectedUpgrade is non-zero any lower-scored peers will be evicted if
	// necessary to make room for these.
	PersistentPeers []types.NodeID

	// OnDemandPeers are fallback addresses. At most one is dialed on request,
	// subject to the ordinary connection limits.
	OnDemandPeers []NodeAddress

	// MaxPeers is the maximum number of peers to track information about, i.e.
	// store in the peer store. When exceeded, the lowest-scored unconnected peers
	// will be deleted. 0 means no limit.
	MaxPeers uint16

	// MaxConnected is the maximum number of connected peers (inbound and
	// outbound). 0 means no limit.
	MaxConnected uint16

	// MaxOutgoingConnections specifies how many outgoing
	// connections a node will maintain. It must not exceed MaxConnected. If it is
	// 0, then all connections can be outgoing. Once this limit is
	// reached, the node only probes reserved peers using MaxConnectedUpgrade
	// slots to replace lower-scored outgoing peers. Pending dials count toward
	// the limit, leaving the remaining slots for incoming connections.
	MaxOutgoingConnections uint16

	// MaxConnectedUpgrade is the maximum number of additional connections to
	// use for probing any better-scored peers to upgrade to when all connection
	// slots or outgoing slots are full. 0 disables peer upgrading.
	//
	// For example, if we are already connected to MaxConnected peers, but we
	// know or learn about better-scored peers (e.g. configured persistent
	// peers) that we are not connected too, then we can probe these peers by
	// using up to MaxConnectedUpgrade connections, and once connected evict the
	// lowest-scored connected peers. This also works for inbound connections,
	// i.e. if a higher-scored peer attempts to connect to us, we can accept
	// the connection and evict a lower-scored peer.
	MaxConnectedUpgrade uint16

	// MaxIncomingConnectionTime limits maximum duration after which incoming peer will be evicted.
	// Defaults to 0 which disables this mechanism.
	// Used on seed nodes to evict peers and make space for others.
	MaxIncomingConnectionTime time.Duration

	// MinRetryTime is the minimum time to wait between retries. Retry times
	// double for each retry, up to MaxRetryTime. 0 disables retries.
	MinRetryTime time.Duration

	// MaxRetryTime is the maximum time to wait between retries. 0 means
	// no maximum, in which case the retry time will keep doubling.
	MaxRetryTime time.Duration

	// MaxRetryTimePersistent is the maximum time to wait between retries for
	// peers listed in PersistentPeers. 0 uses MaxRetryTime instead.
	MaxRetryTimePersistent time.Duration

	// RetryTimeJitter is the upper bound of a random interval added to
	// retry times, to avoid thundering herds. 0 disables jitter.
	RetryTimeJitter time.Duration

	// DisconnectCooldownPeriod is the amount of time after we
	// disconnect from a peer before we'll consider dialing a new peer
	DisconnectCooldownPeriod time.Duration

	// PeerScores sets fixed scores for specific peers. It is mainly used
	// for testing. A score of 0 is ignored.
	PeerScores map[types.NodeID]PeerScore

	// PrivatePeerIDs defines a set of NodeID objects which the PEX reactor will
	// consider private and never gossip.
	PrivatePeers map[types.NodeID]struct{}

	// SelfAddress is the address that will be advertised to peers for them to dial back to us.
	// If Hostname and Port are unset, Advertise() will include no self-announcement
	SelfAddress NodeAddress

	// persistentPeers provides fast PersistentPeers lookups. It is built
	// by optimize().
	persistentPeers map[types.NodeID]bool

	// Peer Metrics
	Metrics *Metrics
}

// Validate validates the options.
func (o *PeerManagerOptions) Validate() error {
	for _, id := range o.PersistentPeers {
		if err := id.Validate(); err != nil {
			return fmt.Errorf("invalid PersistentPeer ID %q: %w", id, err)
		}
	}

	for id := range o.PrivatePeers {
		if err := id.Validate(); err != nil {
			return fmt.Errorf("invalid private peer ID %q: %w", id, err)
		}
	}

	if o.MaxConnected > 0 && len(o.PersistentPeers) > int(o.MaxConnected) {
		return fmt.Errorf("number of persistent peers %v can't exceed MaxConnected %v",
			len(o.PersistentPeers), o.MaxConnected)
	}

	if o.MaxPeers > 0 {
		if o.MaxConnected == 0 || o.MaxConnected+o.MaxConnectedUpgrade > o.MaxPeers {
			return fmt.Errorf("MaxConnected %v and MaxConnectedUpgrade %v can't exceed MaxPeers %v",
				o.MaxConnected, o.MaxConnectedUpgrade, o.MaxPeers)
		}
	}

	if o.MaxRetryTime > 0 {
		if o.MinRetryTime == 0 {
			return errors.New("can't set MaxRetryTime without MinRetryTime")
		}
		if o.MinRetryTime > o.MaxRetryTime {
			return fmt.Errorf("MinRetryTime %v is greater than MaxRetryTime %v",
				o.MinRetryTime, o.MaxRetryTime)
		}
	}

	if o.MaxRetryTimePersistent > 0 {
		if o.MinRetryTime == 0 {
			return errors.New("can't set MaxRetryTimePersistent without MinRetryTime")
		}
		if o.MinRetryTime > o.MaxRetryTimePersistent {
			return fmt.Errorf("MinRetryTime %v is greater than MaxRetryTimePersistent %v",
				o.MinRetryTime, o.MaxRetryTimePersistent)
		}
	}

	if o.MaxOutgoingConnections > 0 && o.MaxConnected < o.MaxOutgoingConnections {
		return errors.New("cannot set MaxOutgoingConnections to a value larger than MaxConnected")
	}

	return nil
}

// isPersistent checks if a peer is in PersistentPeers. It will panic
// if called before optimize().
func (o *PeerManagerOptions) isPersistent(id types.NodeID) bool {
	if o.persistentPeers == nil {
		panic("isPersistent() called before optimize()")
	}
	return o.persistentPeers[id]
}

// optimize optimizes operations by pregenerating lookup structures. It's a
// separate method instead of memoizing during calls to avoid dealing with
// concurrency and mutex overhead.
func (o *PeerManagerOptions) optimize() {
	o.persistentPeers = make(map[types.NodeID]bool, len(o.PersistentPeers))
	for _, p := range o.PersistentPeers {
		o.persistentPeers[p] = true
	}
}

// PeerManager manages peer lifecycle information, using a peerStore for
// underlying storage. Its primary purpose is to determine which peer to connect
// to next (including retry timers), make sure a peer only has a single active
// connection (either inbound or outbound), and evict peers to make room for
// higher-scored peers. It does not manage actual connections (this is handled
// by the Router), only the peer lifecycle state.
//
// For an outbound connection, the flow is as follows:
//   - DialNext: return a peer address to dial, mark peer as dialing.
//   - DialFailed: report a dial failure, unmark as dialing.
//   - Dialed: report a dial success, unmark as dialing and mark as connected
//     (errors if already connected, e.g. by Accepted).
//   - Ready: report routing is ready, mark as ready and broadcast PeerStatusUp.
//   - Disconnected: report peer disconnect, unmark as connected and broadcasts
//     PeerStatusDown.
//
// For an inbound connection, the flow is as follows:
//   - Accepted: report inbound connection success, mark as connected (errors if
//     already connected, e.g. by Dialed).
//   - Ready: report routing is ready, mark as ready and broadcast PeerStatusUp.
//   - Disconnected: report peer disconnect, unmark as connected and broadcasts
//     PeerStatusDown.
//
// When evicting peers, either because peers are explicitly scheduled for
// eviction or we are connected to too many peers, the flow is as follows:
//   - EvictNext: if marked evict and connected, unmark evict and mark evicting.
//     If beyond MaxConnected, pick lowest-scored peer and mark evicting.
//   - Disconnected: unmark connected, evicting, evict, and broadcast a
//     PeerStatusDown peer update.
//
// If all connection slots are full (at MaxConnections), we can use up to
// MaxConnectionsUpgrade additional connections to probe any higher-scored
// unconnected peers, and if we reach them (or they reach us) we allow the
// connection and evict a lower-scored peer. We mark the lower-scored peer as
// upgrading[from]=to to make sure no other higher-scored peers can claim the
// same one for an upgrade. The flow is as follows:
//   - Accepted: if upgrade is possible, mark connected and add lower-scored to evict.
//   - DialNext: if upgrade is possible, mark upgrading[from]=to and dialing.
//   - DialFailed: unmark upgrading[from]=to and dialing.
//   - Dialed: unmark upgrading[from]=to and dialing, mark as connected, add
//     lower-scored to evict.
//   - EvictNext: pick peer from evict, mark as evicting.
//   - Disconnected: unmark connected, upgrading[from]=to, evict, evicting.
type PeerManager struct {
	selfID     types.NodeID
	options    PeerManagerOptions
	metrics    *Metrics
	rand       *rand.Rand
	dialWaker  *tmsync.Waker // wakes up DialNext() on relevant peer changes
	evictWaker *tmsync.Waker // wakes up EvictNext() on relevant peer changes
	logger     log.Logger

	mtx            sync.Mutex
	store          *peerStore
	protectedPeers map[types.NodeID]bool                    // peers whose connection slot is reserved
	subscriptions  map[*PeerUpdates]*PeerUpdates            // keyed by struct identity (address)
	dialing        map[types.NodeID]bool                    // peers being dialed (DialNext → Dialed/DialFail)
	upgrading      map[types.NodeID]types.NodeID            // peers claimed for upgrade (DialNext → Dialed/DialFail)
	connected      map[types.NodeID]peerConnectionDirection // connected peers (Dialed/Accepted → Disconnected)
	ready          map[types.NodeID]bool                    // ready peers (Ready → Disconnected)
	evict          map[types.NodeID]bool                    // peers scheduled for eviction (Connected → EvictNext)
	evicting       map[types.NodeID]bool                    // peers being evicted (EvictNext → Disconnected)
	connIDs        map[types.NodeID]uint64                  // live connection generation (Ready → Disconnected)
	rotated        map[types.NodeID]peerRotation            // rotation history for known peers and outstanding delays
	// connIDCounter mints a monotonic generation for each connection as it is
	// readied, so a reconnect under the same NodeID is told apart from the
	// connection it replaced (see PeerUpdate.ConnID / Envelope.ConnID).
	connIDCounter uint64

	// Configured fallback addresses are separate from the peer store, which
	// can retain addresses for the same IDs learned through other paths.
	onDemand        map[types.NodeID]*peerInfo
	requested       bool
	onDemandID      types.NodeID // outgoing dial or connection owned by this request
	onDemandAddress *peerAddressInfo
	// Owned outgoing connections, including those retained by quorum
	// protection. The value indicates a temporary addressless record.
	onDemandOwned     map[types.NodeID]bool
	onDemandSeen      uint64 // connection generation observed on the previous renewal
	onDemandReleasing bool   // EvictNext claimed onDemandID for an idle release
}

// NewPeerManager creates a new peer manager.
func NewPeerManager(_ctx context.Context, selfID types.NodeID, peerDB dbm.DB, options PeerManagerOptions) (*PeerManager, error) {
	if selfID == "" {
		return nil, errors.New("self ID not given")
	}
	if err := options.Validate(); err != nil {
		return nil, err
	}

	options.optimize()

	store, err := newPeerStore(peerDB, log.NewNopLogger().With("module", "peerstore"))
	if err != nil {
		return nil, err
	}

	peerManager := &PeerManager{
		selfID:     selfID,
		options:    options,
		rand:       rand.New(rand.NewSource(time.Now().UnixNano())), //nolint:gosec
		dialWaker:  tmsync.NewWaker(),
		evictWaker: tmsync.NewWaker(),
		logger:     log.NewNopLogger(),
		metrics:    NopMetrics(),

		store:          store,
		protectedPeers: map[types.NodeID]bool{},

		dialing:       map[types.NodeID]bool{},
		upgrading:     map[types.NodeID]types.NodeID{},
		connected:     map[types.NodeID]peerConnectionDirection{},
		ready:         map[types.NodeID]bool{},
		evict:         map[types.NodeID]bool{},
		evicting:      map[types.NodeID]bool{},
		connIDs:       map[types.NodeID]uint64{},
		rotated:       map[types.NodeID]peerRotation{},
		subscriptions: map[*PeerUpdates]*PeerUpdates{},
	}

	peerManager.onDemand = make(map[types.NodeID]*peerInfo)
	peerManager.onDemandOwned = make(map[types.NodeID]bool)
	for _, addr := range options.OnDemandPeers {
		if err := addr.Validate(); err != nil {
			return nil, fmt.Errorf("invalid on-demand address: %w", err)
		}
		if addr.NodeID == selfID {
			return nil, fmt.Errorf("cannot dial self (%v) on demand", selfID)
		}
		if options.isPersistent(addr.NodeID) {
			continue
		}
		if peerManager.onDemand[addr.NodeID] == nil {
			peer := peerManager.newPeerInfo(addr.NodeID)
			peerManager.onDemand[addr.NodeID] = &peer
		}
		peerManager.onDemand[addr.NodeID].AddressInfo[addr] = &peerAddressInfo{Address: addr}
	}

	if options.Metrics != nil {
		peerManager.metrics = options.Metrics
	}

	if err = peerManager.configurePeers(); err != nil {
		return nil, err
	}
	if err = peerManager.prunePeers(); err != nil {
		return nil, err
	}

	return peerManager, nil
}

// SetLogger sets a logger for the PeerManager
func (m *PeerManager) SetLogger(logger log.Logger) {
	m.logger = logger
	if m.store != nil {
		m.store.logger = logger.With("module", "peerstore")
	}
}

// Close closes peer manager and frees up all resources
func (m *PeerManager) Close() error {
	m.evictWaker.Close()
	m.dialWaker.Close()
	return nil
}

// configurePeers configures peers in the peer store with ephemeral runtime
// configuration, e.g. PersistentPeers. It also removes ourself, if we're in the
// peer store. The caller must hold the mutex lock.
func (m *PeerManager) configurePeers() error {
	if err := m.store.Delete(m.selfID); err != nil {
		return err
	}

	// A shutdown during an on-demand connection can leave its addressless
	// record behind. Keep any addresses learned independently.
	for id := range m.onDemand {
		if peer, ok := m.store.Get(id); ok && len(peer.AddressInfo) == 0 {
			if err := m.store.Delete(id); err != nil {
				return err
			}
		}
	}

	configure := map[types.NodeID]bool{}
	for _, id := range m.options.PersistentPeers {
		configure[id] = true
	}
	for id := range m.options.PeerScores {
		configure[id] = true
	}
	for id := range configure {
		if peer, ok := m.store.Get(id); ok {
			if err := m.store.Set(m.configurePeer(peer)); err != nil {
				return err
			}
		}
	}

	m.metrics.PeersStored.Add(float64(m.store.Size()))

	return nil
}

// configurePeer configures a peer with ephemeral runtime configuration.
func (m *PeerManager) configurePeer(peer peerInfo) peerInfo {
	peer.Persistent = m.options.isPersistent(peer.ID)
	peer.Protected = m.protectedPeers[peer.ID]
	peer.FixedScore = m.options.PeerScores[peer.ID]
	return peer
}

// SetProtectedPeers replaces the set of peers whose connection slot is reserved.
//
// A reserved slot cannot be taken from its holder to make room for another peer,
// and cannot be lost to error scoring. The set is meant to carry the members of
// the currently active validator quorum, which this node must stay connected to
// for consensus to make progress even while every other slot is contested.
//
// Reservations are keyed on node ID, which the handshake authenticates against
// the peer's public key, and they are deliberately not written to the peer
// store: a peer that leaves the quorum loses its reservation at the next call,
// and a restart re-derives the set from the quorum then in force rather than
// reviving a stale one.
func (m *PeerManager) SetProtectedPeers(peerIDs []types.NodeID) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	var errs []error
	protected := make(map[types.NodeID]bool, len(peerIDs))
	for _, id := range peerIDs {
		if err := id.Validate(); err != nil {
			// Skip just this one; one malformed ID must not cost the whole
			// quorum its reservations.
			errs = append(errs, fmt.Errorf("invalid protected peer ID %q: %w", id, err))
			continue
		}
		if id == m.selfID {
			continue
		}
		protected[id] = true
	}

	// Reservations must stay a minority of the connection slots, counting the
	// configured persistent peers that already hold one. If every connected peer
	// held a slot, no arrival could ever find a peer to upgrade from and the node
	// would stop accepting connections altogether. A peer that is both persistent
	// and in the quorum holds one slot, not two, so it is counted once.
	//
	// A set that would breach the budget is cut down to what fits rather than
	// dropped whole. Dropping it turns every reservation off — over a
	// configuration that is otherwise legal, since the budget shrinks with each
	// persistent peer an operator adds — which is the outcome this protection
	// exists to prevent. What could not be reserved is reported: only an operator
	// can make room for it.
	//
	// The previous quorum's reservations are replaced either way. Leaving them in
	// force would hold slots for validators that have rotated out, which is
	// exactly the stale protection that keeping reservations out of the peer
	// store avoids.
	if m.options.MaxConnected > 0 && len(protected) > 0 {
		reservable := int(m.options.MaxConnected)/2 - m.persistentOutside(protected)
		if reservable < 0 {
			reservable = 0
		}
		if dropped := m.trimProtected(protected, peerIDs, reservable); dropped > 0 {
			errs = append(errs, fmt.Errorf(
				"cannot reserve %d connection slots, at most %d of %d may be reserved; %d left unreserved",
				len(protected)+dropped, reservable, m.options.MaxConnected, dropped))
		}
	}

	// Only peers that gained or lost their reservation need reconfiguring.
	changed := make([]types.NodeID, 0, len(protected)+len(m.protectedPeers))
	for id := range m.protectedPeers {
		if !protected[id] {
			changed = append(changed, id)
		}
	}
	for id := range protected {
		if !m.protectedPeers[id] {
			changed = append(changed, id)
		}
	}
	m.protectedPeers = protected
	m.wakeIdleArchiveEvictionLocked()

	// Reconfigure through a copy from the store rather than in place: the store
	// detects a rank change by comparing the stored peer against the one handed
	// back, so mutating the stored value directly would leave the ranking stale.
	for _, id := range changed {
		peer, ok := m.store.Get(id)
		if !ok {
			// Not known yet. newPeerInfo() applies the reservation if and when
			// the peer connects.
			continue
		}
		if err := m.store.Set(m.configurePeer(peer)); err != nil {
			errs = append(errs, fmt.Errorf("cannot update protected peer %q: %w", id, err))
		}
	}

	// A peer that just lost its reservation may now be evictable, and one that
	// just gained it may now be dialable.
	m.evictWaker.Wake()
	m.dialWaker.Wake()

	return errors.Join(errs...)
}

// persistentOutside counts the configured persistent peers that are not in the
// given set. Those inside it are already accounted for by the set itself: a peer
// that is both persistent and in the quorum occupies one connection slot.
func (m *PeerManager) persistentOutside(protected map[types.NodeID]bool) int {
	outside := 0
	for _, id := range m.options.PersistentPeers {
		if !protected[id] {
			outside++
		}
	}
	return outside
}

// trimProtected cuts the set down to at most keep entries, preferring the order
// in which the caller offered them, and reports how many it removed.
//
// Configured persistent peers are kept first, because they hold their slot
// whether or not they are reserved: taking the reservation away frees nothing
// and only makes the remaining budget smaller. Everything after that follows the
// caller's order, which is how the quorum's overlay is derived and therefore
// something no single member decides. Ordering by node ID instead would let a
// member choose where it lands, since a node ID is a hash of a key its owner
// picks and grinding a low one is seconds of work — the members with the lowest
// IDs would keep their reservations and the rest would lose them.
//
// Whether a member is already connected is deliberately not consulted. The set
// is replaced only when the validator set changes, so at a rotation the members
// reported connected are the ones on their way out and the ones a reservation
// would help most have not been reached yet.
//
// The caller must hold the mutex lock.
func (m *PeerManager) trimProtected(protected map[types.NodeID]bool, order []types.NodeID, keep int) int {
	if len(protected) <= keep {
		return 0
	}

	rank := make(map[types.NodeID]int, len(order))
	for i, id := range order {
		if _, seen := rank[id]; !seen {
			rank[id] = i
		}
	}
	candidates := make([]types.NodeID, 0, len(protected))
	for id := range protected {
		candidates = append(candidates, id)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		iFree, jFree := m.options.isPersistent(candidates[i]), m.options.isPersistent(candidates[j])
		if iFree != jFree {
			return iFree
		}
		return rank[candidates[i]] < rank[candidates[j]]
	})

	for _, id := range candidates[keep:] {
		delete(protected, id)
	}
	return len(candidates) - keep
}

// newPeerInfo creates a peerInfo for a new peer.
func (m *PeerManager) newPeerInfo(id types.NodeID) peerInfo {
	peerInfo := peerInfo{
		ID:          id,
		AddressInfo: map[NodeAddress]*peerAddressInfo{},
	}
	return m.configurePeer(peerInfo)
}

// storedPeerCount excludes addressless records held only for on-demand
// connections. The caller holds mtx.
func (m *PeerManager) storedPeerCount() int {
	count := m.store.Size()
	for _, temporary := range m.onDemandOwned {
		if temporary {
			count--
		}
	}
	return count
}

// prunePeers removes low-scored peers from the peer store if it contains more
// than MaxPeers peers. The caller must hold the mutex lock.
func (m *PeerManager) prunePeers() error {
	if m.options.MaxPeers == 0 || m.storedPeerCount() <= int(m.options.MaxPeers) {
		return nil
	}

	ranked := m.store.Ranked()
	for i := len(ranked) - 1; i >= 0; i-- {
		peerID := ranked[i].ID

		switch {
		case m.storedPeerCount() <= int(m.options.MaxPeers):
			return nil
		case m.dialing[peerID]:
		case m.isConnected(peerID):
		default:
			if err := m.store.Delete(peerID); err != nil {
				return err
			}
			m.metrics.PeersStored.Add(-1)
		}
	}
	return nil
}

func (m *PeerManager) isConnected(peerID types.NodeID) bool {
	_, ok := m.connected[peerID]
	return ok
}

type connectionStats struct {
	incoming uint16
	outgoing uint16
}

func (m *PeerManager) getConnectedInfo() connectionStats {
	out := connectionStats{}
	for _, direction := range m.connected {
		switch direction {
		case peerConnectionIncoming:
			out.incoming++
		case peerConnectionOutgoing:
			out.outgoing++
		}
	}
	return out
}

// Add adds a peer to the manager, given as an address. If the peer already
// exists, the address is added to it if it isn't already present. This will push
// low scoring peers out of the address book if it exceeds the maximum size.
func (m *PeerManager) Add(address NodeAddress) (bool, error) {
	if err := address.Validate(); err != nil {
		return false, err
	}
	if address.NodeID == m.selfID {
		return false, fmt.Errorf("can't add self (%v) to peer store", m.selfID)
	}

	m.mtx.Lock()
	defer m.mtx.Unlock()

	peer, ok := m.store.Get(address.NodeID)
	if !ok {
		peer = m.newPeerInfo(address.NodeID)
	}
	_, ok = peer.AddressInfo[address]
	// if we already have the peer address, there's no need to continue
	if ok {
		return false, nil
	}
	if peer.Inactive {
		return false, nil
	}
	// else add the new address
	peer.AddressInfo[address] = &peerAddressInfo{Address: address}
	if err := m.store.Set(peer); err != nil {
		return false, err
	}

	if m.onDemandOwned[address.NodeID] {
		m.onDemandOwned[address.NodeID] = false
	}
	m.metrics.PeersStored.Add(1)
	if err := m.prunePeers(); err != nil {
		return true, err
	}
	m.dialWaker.Wake()
	return true, nil
}

// PeerRatio returns the ratio of peer addresses stored to the maximum size.
func (m *PeerManager) PeerRatio() float64 {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if m.options.MaxPeers == 0 {
		return 0
	}

	return float64(m.storedPeerCount()) / float64(m.options.MaxPeers)
}

// ShouldDisconnectOnError reports whether an error reported against a peer
// should disconnect it.
//
// A fatal error always does: it is a statement about that peer alone. A
// non-fatal one only does when every connection slot is in use, where dropping
// the peer that just misbehaved is how the pressure is relieved — but a peer
// holding a reserved slot is never the one to drop, because a reservation
// exists precisely so that connection pressure cannot take the slot.
func (m *PeerManager) ShouldDisconnectOnError(peerID types.NodeID, fatal bool) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if fatal {
		return true
	}
	if m.options.MaxConnected == 0 || len(m.connected) < int(m.options.MaxConnected) {
		return false
	}
	peer, ok := m.store.Get(peerID)
	return !ok || !peer.hasReservedSlot()
}

func (m *PeerManager) HasDialedMaxPeers() bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	stats := m.getConnectedInfo()

	return stats.outgoing >= m.options.MaxOutgoingConnections
}

// OnDemandPeerID returns the outgoing connection owned by the current request.
// An inbound connection can win the race with a pending dial to the same ID.
func (m *PeerManager) OnDemandPeerID() types.NodeID {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if m.connected[m.onDemandID] == peerConnectionOutgoing {
		return m.onDemandID
	}
	return ""
}

// RequestOnDemandPeer asks the router for one fallback connection. A renewed
// request replaces an unhelpful peer. If the outbound limit blocks a dial,
// only outgoing peers in candidates can make room. False requests ordinary rotation.
func (m *PeerManager) RequestOnDemandPeer(candidates ...types.NodeID) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	if len(m.onDemand) == 0 {
		return false
	}
	first := !m.requested
	m.requested = true
	m.dialWaker.Wake()
	if id := m.onDemandID; id != "" {
		if !m.ready[id] || m.connected[id] != peerConnectionOutgoing || m.evict[id] || m.evicting[id] {
			return true
		}
		// Ready can precede status. Give a new or reused connection one
		// renewal interval to advertise coverage before rotating it.
		if first || m.onDemandSeen != m.connIDs[id] {
			m.onDemandSeen = m.connIDs[id]
			return true
		}
		if !m.protectedPeers[id] || len(m.onDemand) == 1 {
			return m.rotatePeer(id)
		}
		// Quorum protection keeps this connection alive independently of
		// the request. Disconnected will no longer track its dial history.
		if m.onDemandAddress != nil {
			m.onDemandAddress.DialFailures = 0
		}
		m.onDemandID = ""
		m.onDemandAddress = nil
		first = true
	}
	if !m.canDialOnDemandLocked() {
		return false
	}
	// Account for slots already being freed before scheduling
	// another rotation. DialNext still counts them until Disconnected.
	outgoing, leaving := len(m.dialing), 0
	for id, direction := range m.connected {
		if m.evict[id] || m.evicting[id] || m.isIdleArchiveLocked(id) {
			leaving++
		} else if direction == peerConnectionOutgoing {
			outgoing++
		}
	}
	if m.options.MaxOutgoingConnections > 0 && outgoing >= int(m.options.MaxOutgoingConnections) {
		if len(candidates) == 0 {
			// No rotation was attempted. Preserve the caller's report cadence.
			return false
		}
		for _, id := range candidates {
			if m.connected[id] == peerConnectionOutgoing && m.rotatePeer(id) {
				m.logger.Info("rotating outgoing peer for an on-demand connection", "peer", id)
				return true
			}
		}
		m.logger.Warn("on-demand connection waiting for an outgoing slot",
			"max_outgoing_connections", m.options.MaxOutgoingConnections)
		return false
	}
	room := m.options.MaxConnected == 0 || len(m.connected)+len(m.dialing)-leaving < int(m.options.MaxConnected)
	return (first || leaving > 0) && room
}

// ReleaseOnDemandPeer stops retries and disconnects only the requested outbound
// connection. Dialed and Ready handle release during a dial or before routing.
func (m *PeerManager) ReleaseOnDemandPeer() {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	m.requested = false
	m.wakeIdleArchiveEvictionLocked()
}

func (m *PeerManager) wakeIdleArchiveEvictionLocked() {
	if m.idleArchiveLocked() != "" {
		m.evictWaker.Wake()
	}
}

func (m *PeerManager) idleArchiveLocked() types.NodeID {
	for id := range m.onDemandOwned {
		if m.isIdleArchiveLocked(id) {
			return id
		}
	}
	return ""
}

func (m *PeerManager) isIdleArchiveLocked(id types.NodeID) bool {
	_, owned := m.onDemandOwned[id]
	return owned && (!m.requested || id != m.onDemandID) && m.ready[id] && !m.protectedPeers[id] && !m.evicting[id]
}

// DialNext finds an appropriate peer address to dial, and marks it as dialing.
// If no peer is found, or all connection slots are full, it blocks until one
// becomes available. The caller must call Dialed() or DialFailed() for the
// returned peer.
func (m *PeerManager) DialNext(ctx context.Context) (NodeAddress, error) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return NodeAddress{}, err
		}
		address, delay := m.tryDialNext()
		if address != (NodeAddress{}) {
			return address, nil
		}

		timer.Stop()
		var retry <-chan time.Time
		if delay != retryNever {
			timer.Reset(delay)
			retry = timer.C
		}

		select {
		case <-retry:
		case <-m.dialWaker.Sleep():
		case <-ctx.Done():
			return NodeAddress{}, ctx.Err()
		}
	}
}

// TryDialNext is equivalent to DialNext(), but immediately returns an empty
// address if no peers or connection slots are available.
func (m *PeerManager) TryDialNext() NodeAddress {
	address, _ := m.tryDialNext()
	return address
}

// tryDialNext returns the next peer address to dial and marks that peer as
// dialing, or the zero address if none is eligible. The second return value is
// the shortest disconnect-cooldown or dial-retry delay among the peers examined,
// or retryNever when no timer is pending; callers must still rely on dialWaker
// for state changes that no timer can predict.
func (m *PeerManager) tryDialNext() (NodeAddress, time.Duration) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	nextRetry := retryNever
	// We allow dialing MaxConnected+MaxConnectedUpgrade peers. Including
	// MaxConnectedUpgrade allows us to probe additional peers that have a
	// higher score than any other peers, and if successful evict it.
	if m.options.MaxConnected > 0 && len(m.connected)+len(m.dialing) >= int(m.options.MaxConnected)+int(m.options.MaxConnectedUpgrade) {
		m.logger.Trace("max connected reached, skipping dial attempt")
		return NodeAddress{}, nextRetry
	}

	cinfo := m.getConnectedInfo()
	// Unlike Dialed(), pending dials count here so in-flight probes stay bounded.
	outgoing := int(cinfo.outgoing) + len(m.dialing)
	outgoingFull := m.options.MaxOutgoingConnections > 0 && outgoing >= int(m.options.MaxOutgoingConnections)
	if outgoingFull && outgoing >= int(m.options.MaxOutgoingConnections)+int(m.options.MaxConnectedUpgrade) {
		m.logger.Trace("max outgoing connections reached, skipping dial attempt")
		return NodeAddress{}, nextRetry
	}

	ranked := m.store.Ranked()
	firstArchive := -1
	if m.requested && m.onDemandID == "" && !outgoingFull &&
		(m.options.MaxConnected == 0 || len(m.connected)+len(m.dialing) < int(m.options.MaxConnected)) {
		// Let persistent and quorum peers reconnect before using a spare
		// slot for an archive. Preserve the store's ranking within each group.
		candidates := make([]*peerInfo, 0, len(m.onDemand)+len(ranked))
		for _, peer := range ranked {
			if peer.hasReservedSlot() {
				candidates = append(candidates, peer)
			}
		}
		firstArchive = len(candidates)
		for _, peer := range m.onDemand {
			candidates = append(candidates, peer)
		}
		for _, peer := range ranked {
			if !peer.hasReservedSlot() {
				candidates = append(candidates, peer)
			}
		}
		ranked = candidates
	}
	skipArchive := false
	for i, peer := range ranked {
		// Without upgrades a reserved peer waiting for a retry cannot
		// reclaim the last slot from an archive once connected.
		if i == firstArchive && nextRetry != retryNever && m.options.MaxConnectedUpgrade == 0 {
			skipArchive = outgoing+1 == int(m.options.MaxOutgoingConnections) ||
				len(m.connected)+len(m.dialing)+1 == int(m.options.MaxConnected)
		}
		// A matching address from a previous run or PEX must not start a dial.
		fallback := m.onDemand[peer.ID]
		if skipArchive && peer == fallback {
			continue
		}
		if fallback != nil && fallback != peer && !peer.hasReservedSlot() {
			continue
		}
		if outgoingFull && !peer.hasReservedSlot() {
			continue
		}
		if m.dialing[peer.ID] || m.isConnected(peer.ID) {
			m.logger.Trace("peer dialing or connected, skipping", "peer", peer)
			continue
		}

		var upgradeFromPeer types.NodeID
		if outgoingFull || (m.options.MaxConnected > 0 && len(m.connected) >= int(m.options.MaxConnected)) {
			upgradeFromPeer = m.findUpgradeCandidate(peer.ID, peer.Score(), upgradeDirection(outgoingFull))
			if upgradeFromPeer == "" {
				// Lower-ranked peers cannot find a replacement either.
				return NodeAddress{}, nextRetry
			}
		}

		address, retry := m.dialAddressLocked(peer)
		nextRetry = min(nextRetry, retry)
		if address == (NodeAddress{}) {
			continue
		}
		if upgradeFromPeer != "" {
			m.upgrading[upgradeFromPeer] = peer.ID
		}
		if peer == fallback {
			m.onDemandID = peer.ID
		}
		m.dialing[peer.ID] = true
		return address, nextRetry
	}
	return NodeAddress{}, nextRetry
}

// Only make room for an archive if it could use the slot now.
func (m *PeerManager) canDialOnDemandLocked() bool {
	for _, peer := range m.onDemand {
		if m.dialing[peer.ID] || m.isConnected(peer.ID) {
			continue
		}
		if address, _ := m.dialAddressLocked(peer); address != (NodeAddress{}) {
			return true
		}
	}
	return false
}

// dialAddressLocked finds an eligible address for a disconnected peer.
// The caller holds mtx and checks connection limits and pending dials.
func (m *PeerManager) dialAddressLocked(peer *peerInfo) (NodeAddress, time.Duration) {
	if m.onDemand[peer.ID] == peer {
		if stored, ok := m.store.Get(peer.ID); ok && stored.LastDisconnected.After(peer.LastDisconnected) {
			peer.LastDisconnected = stored.LastDisconnected
		}
	}
	nextRetry := retryNever
	if delay := m.rotationDelay(peer.ID); delay > 0 {
		return NodeAddress{}, delay
	}

	if delay := time.Until(peer.LastDisconnected.Add(m.options.DisconnectCooldownPeriod)); delay > 0 {
		m.logger.Trace("peer within disconnect cooldown period, skipping", "peer", peer, "cooldown_period", m.options.DisconnectCooldownPeriod)
		return NodeAddress{}, delay
	}

	for _, addressInfo := range peer.AddressInfo {
		delay := m.retryDelay(addressInfo.DialFailures, peer.hasReservedSlot())
		if delay == retryNever {
			continue
		}
		if remaining := time.Until(addressInfo.LastDialFailure.Add(delay)); remaining > 0 {
			nextRetry = min(nextRetry, remaining)
			m.logger.Trace("not dialing peer due to retry delay", "peer", peer, "delay", delay, "last_failure", addressInfo.LastDialFailure)
			continue
		}

		if id, ok := m.store.Resolve(addressInfo.Address); ok && (m.isConnected(id) || m.dialing[id]) {
			m.logger.Trace("peer address already dialing", "peer", peer, "address", addressInfo.Address.String())
			continue
		}

		return addressInfo.Address, nextRetry
	}
	return NodeAddress{}, nextRetry
}

// DialFailed reports a failed dial attempt. This will make the peer available
// for dialing again when appropriate (possibly after a retry timeout).
func (m *PeerManager) DialFailed(_ctx context.Context, address NodeAddress) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	defer m.dialWaker.Wake()
	m.metrics.PeersConnectedFailure.Add(1)

	delete(m.dialing, address.NodeID)
	for from, to := range m.upgrading {
		if to == address.NodeID {
			delete(m.upgrading, from) // Unmark failed upgrade attempt.
		}
	}

	if m.onDemandID != "" && m.onDemandID == address.NodeID {
		m.onDemandID = ""
		if info := m.onDemand[address.NodeID].AddressInfo[address]; info != nil {
			info.LastDialFailure = time.Now().UTC()
			info.DialFailures++
		}
		return nil
	}
	peer, ok := m.store.Get(address.NodeID)
	if !ok { // Peer may have been removed while dialing, ignore.
		return nil
	}
	addressInfo, ok := peer.AddressInfo[address]
	if !ok {
		return nil // Assume the address has been removed, ignore.
	}

	addressInfo.LastDialFailure = time.Now().UTC()
	addressInfo.DialFailures++

	if err := m.store.Set(peer); err != nil {
		return err
	}

	return nil
}

// Dialed marks a peer as successfully dialed. Any further connections will be
// rejected, and once disconnected the peer may be dialed again.
func (m *PeerManager) Dialed(address NodeAddress, peerOpts ...func(*peerInfo)) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	defer m.dialWaker.Wake()

	delete(m.dialing, address.NodeID)

	var upgradeFromPeer types.NodeID
	for from, to := range m.upgrading {
		if to == address.NodeID {
			delete(m.upgrading, from)
			upgradeFromPeer = from
			// Don't break, just in case this peer was marked as upgrading for
			// multiple lower-scored peers (shouldn't really happen).
		}
	}
	onDemand := m.onDemandID == address.NodeID && address.NodeID != ""
	if onDemand {
		m.onDemandID = ""
		if !m.requested {
			return errOnDemandReleased
		}
	}
	m.metrics.PeersConnectedSuccess.Add(1)
	if address.NodeID == m.selfID {
		return fmt.Errorf("rejecting connection to self (%v)", address.NodeID)
	}
	if m.isConnected(address.NodeID) {
		if onDemand {
			// An inbound connection won. Await its status before trying another.
			m.requested = false
		}
		return fmt.Errorf("peer %v is already connected", address.NodeID)
	}
	if m.options.MaxConnected > 0 && len(m.connected) >= int(m.options.MaxConnected) {
		if upgradeFromPeer == "" || len(m.connected) >= int(m.options.MaxConnected)+int(m.options.MaxConnectedUpgrade) {
			return fmt.Errorf("already connected to maximum number of peers")
		}
	}

	peer, ok := m.store.Get(address.NodeID)
	if !ok {
		if !onDemand {
			return fmt.Errorf("peer %q was removed while dialing", address.NodeID)
		}
		peer = m.newPeerInfo(address.NodeID)
	}
	// Only established connections count here: this dial was already removed
	// from m.dialing, and other pending dials do not occupy a slot yet.
	outgoing := int(m.getConnectedInfo().outgoing)
	outgoingFull := m.options.MaxOutgoingConnections > 0 && outgoing >= int(m.options.MaxOutgoingConnections)
	if outgoingFull && (upgradeFromPeer == "" || !peer.hasReservedSlot() ||
		outgoing >= int(m.options.MaxOutgoingConnections)+int(m.options.MaxConnectedUpgrade)) {
		return fmt.Errorf("already connected to maximum number of outgoing peers")
	}
	if upgradeFromPeer != "" && (outgoingFull ||
		(m.options.MaxConnected > 0 && len(m.connected) >= int(m.options.MaxConnected))) {
		upgradeFromPeer = m.findUpgradeCandidate(peer.ID, peer.Score(), upgradeDirection(outgoingFull))
		if upgradeFromPeer == "" {
			return fmt.Errorf("no connected peer available to upgrade")
		}
	} else {
		upgradeFromPeer = ""
	}
	now := time.Now().UTC()
	if peer.Inactive {
		m.metrics.PeersInactivated.Add(-1)
	}
	peer.Inactive = false

	peer.LastConnected = now
	for _, opt := range peerOpts {
		opt(&peer)
	}
	if addressInfo, ok := peer.AddressInfo[address]; ok {
		addressInfo.DialFailures = 0
		addressInfo.LastDialSuccess = now
		// If not found, assume address has been removed.
	}

	if err := m.store.Set(peer); err != nil {
		return err
	}

	if upgradeFromPeer != "" {
		m.evict[upgradeFromPeer] = true
		m.evictWaker.Wake()
	}

	m.metrics.PeersConnectedOutgoing.Add(1)
	m.connected[peer.ID] = peerConnectionOutgoing
	if onDemand {
		m.onDemandOwned[peer.ID] = !ok
		m.onDemandID = peer.ID
		m.onDemandAddress = m.onDemand[peer.ID].AddressInfo[address]
		if m.onDemandAddress != nil {
			m.onDemandAddress.LastDialSuccess = now
		}
	}

	return nil
}

// Accepted marks an incoming peer connection successfully accepted. If the peer
// is already connected or we don't allow additional connections then this will
// return an error.
//
// If full but MaxConnectedUpgrade is non-zero and the incoming peer is
// better-scored than any existing peers, then we accept it and evict a
// lower-scored peer.
//
// NOTE: We can't take an address here, since e.g. TCP uses a different port
// number for outbound traffic than inbound traffic, so the peer's endpoint
// wouldn't necessarily be an appropriate address to dial.
//
// FIXME: When we accept a connection from a peer, we should register that
// peer's address in the peer store so that we can dial it later. In order to do
// that, we'll need to get the remote address after all, but as noted above that
// can't be the remote endpoint since that will usually have the wrong port
// number.
func (m *PeerManager) Accepted(peerID types.NodeID, peerOpts ...func(*peerInfo)) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if peerID == m.selfID {
		return fmt.Errorf("rejecting connection from self (%v)", peerID)
	}
	if m.isConnected(peerID) {
		return fmt.Errorf("peer %q is already connected", peerID)
	}
	if m.options.MaxConnected > 0 && len(m.connected) >= int(m.options.MaxConnected)+int(m.options.MaxConnectedUpgrade) {
		return fmt.Errorf("already connected to maximum number of peers")
	}
	if delay := m.rotationDelay(peerID); delay > 0 {
		return fmt.Errorf("peer %q was rotated out, accepted again in %v", peerID, delay)
	}

	peer, ok := m.store.Get(peerID)
	if !ok {
		peer = m.newPeerInfo(peerID)
	}

	// reset this to avoid penalizing peers for their past transgressions
	for _, addr := range peer.AddressInfo {
		addr.DialFailures = 0
	}

	// If all connections slots are full, but we allow upgrades (and we checked
	// above that we have upgrade capacity), then we can look for a lower-scored
	// peer to replace and if found accept the connection anyway and evict it.
	var upgradeFromPeer types.NodeID
	if m.options.MaxConnected > 0 && len(m.connected) >= int(m.options.MaxConnected) {
		upgradeFromPeer = m.findUpgradeCandidate(peer.ID, peer.Score(), peerConnectionNone)
		if upgradeFromPeer == "" {
			return fmt.Errorf("already connected to maximum number of peers")
		}
	}

	if peer.Inactive {
		m.metrics.PeersInactivated.Add(-1)
	}
	peer.Inactive = false
	peer.LastConnected = time.Now().UTC()
	for _, opt := range peerOpts {
		opt(&peer)
	}
	if err := m.store.Set(peer); err != nil {
		return err
	}

	m.metrics.PeersConnectedIncoming.Add(1)
	m.connected[peerID] = peerConnectionIncoming
	if upgradeFromPeer != "" {
		m.evict[upgradeFromPeer] = true
	}

	evictPeerAfterTimeout(m, peerID, peerConnectionIncoming, m.options.MaxIncomingConnectionTime)

	m.evictWaker.Wake()
	return nil
}

// Ready marks a peer as ready, broadcasting status updates to
// subscribers. The peer must already be marked as connected. This is
// separate from Dialed() and Accepted() to allow the router to set up
// its internal queues before reactors start sending messages. The
// channels set here are passed in the peer update broadcast to
// reactors, which can then mediate their own behavior based on the
// capability of the peers.
// Ready marks a connected peer as ready and broadcasts PeerStatusUp. It returns
// the monotonic generation minted for this connection, which the router stamps
// on every envelope the connection delivers so a consumer can match an inbound
// message to the connection that produced it. A peer that is not connected
// mints nothing and returns zero.
func (m *PeerManager) Ready(ctx context.Context, peerID types.NodeID, channels ChannelIDSet) uint64 {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if m.isConnected(peerID) {
		m.ready[peerID] = true
		m.connIDCounter++
		connID := m.connIDCounter
		m.connIDs[peerID] = connID
		m.wakeIdleArchiveEvictionLocked()
		pu := PeerUpdate{
			NodeID:   peerID,
			Status:   PeerStatusUp,
			Channels: channels,
			ConnID:   connID,
		}
		peer, ok := m.store.Get(peerID)
		if ok && len(peer.ProTxHash) > 0 {
			pu.SetProTxHash(peer.ProTxHash)
		}
		if err := m.broadcast(ctx, pu); err != nil {
			if errors.Is(err, ErrBroadcastDeadlock) {
				// A subscriber stalled while we hold the mutex: a real deadlock we must surface.
				panic("possible deadlock when sending ready broadcast: " + err.Error())
			}
			// Treated as benign caller-ctx expiry/cancellation; nothing was delivered, so
			// just move on. Best-effort: a real stall racing ctx cancellation can land here
			// too (see ErrBroadcastDeadlock).
			m.logger.Debug("ready broadcast skipped", "peer", peerID, "error", err)
		}
		return connID
	}
	return 0
}

// EvictNext returns the next peer to evict (i.e. disconnect). If no evictable
// peers are found, the call will block until one becomes available.
func (m *PeerManager) EvictNext(ctx context.Context) (types.NodeID, error) {
	id, _, err := m.EvictNextConn(ctx)
	return id, err
}

// EvictNextConn is EvictNext that also returns the generation of the connection
// selected for eviction (zero if it was not yet ready), so the caller can avoid
// evicting a replacement connection that took its place.
func (m *PeerManager) EvictNextConn(ctx context.Context) (types.NodeID, uint64, error) {
	for {
		id, connID, err := m.tryEvictNextConn()
		if err != nil || id != "" {
			return id, connID, err
		}
		select {
		case <-m.evictWaker.Sleep():
		case <-ctx.Done():
			return "", 0, ctx.Err()
		}
	}
}

// TryEvictNext is equivalent to EvictNext, but immediately returns an empty
// node ID if no evictable peers are found.
func (m *PeerManager) TryEvictNext() (types.NodeID, error) {
	id, _, err := m.tryEvictNextConn()
	return id, err
}

// isLiveConn reports whether connID is still peerID's live connection.
func (m *PeerManager) isLiveConn(peerID types.NodeID, connID uint64) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	return m.connIDs[peerID] == connID
}

func (m *PeerManager) tryEvictNextConn() (types.NodeID, uint64, error) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	// If any connected peers are explicitly scheduled for eviction, we return a
	// random one.
	for peerID := range m.evict {
		delete(m.evict, peerID)
		if m.isConnected(peerID) && !m.evicting[peerID] {
			m.evicting[peerID] = true
			return peerID, m.connIDs[peerID], nil
		}
	}

	// Recheck idle releases here so renewed demand can keep an archive
	// without canceling an explicit rotation, upgrade or peer error.
	if id := m.idleArchiveLocked(); id != "" {
		m.evicting[id] = true
		if id == m.onDemandID {
			m.onDemandReleasing = true
		}
		return id, m.connIDs[id], nil
	}

	// If we're below capacity, we don't need to evict anything.
	if m.options.MaxConnected == 0 ||
		len(m.connected)-len(m.evicting) <= int(m.options.MaxConnected) {
		return "", 0, nil
	}

	// If we're above capacity (shouldn't really happen), just pick the
	// lowest-ranked peer to evict.
	ranked := m.store.Ranked()
	for i := len(ranked) - 1; i >= 0; i-- {
		peer := ranked[i]
		if m.isConnected(peer.ID) && !m.evicting[peer.ID] {
			m.evicting[peer.ID] = true
			return peer.ID, m.connIDs[peer.ID], nil
		}
	}

	return "", 0, nil
}

// Disconnected unmarks a peer as connected, allowing it to be dialed or
// accepted again as appropriate.
func (m *PeerManager) Disconnected(ctx context.Context, peerID types.NodeID) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	temporary, renewed := false, false
	switch m.connected[peerID] {
	case peerConnectionIncoming:
		m.metrics.PeersConnectedIncoming.Add(-1)
	case peerConnectionOutgoing:
		temporary = m.onDemandOwned[peerID]
		delete(m.onDemandOwned, peerID)
		if m.onDemandID == peerID {
			renewed = m.onDemandReleasing && m.requested && !m.evict[peerID]
			m.onDemandReleasing = false
			// A full remote can complete the handshake and immediately close.
			// Back off just as for a failed dial, except on local release.
			if info := m.onDemandAddress; info != nil {
				if m.requested && !m.evict[peerID] && !m.evicting[peerID] && time.Since(info.LastDialSuccess) < 5*time.Second {
					info.LastDialFailure = time.Now().UTC()
					info.DialFailures++
				} else {
					info.DialFailures = 0
				}
			}
			m.onDemandAddress = nil
			m.onDemandID = ""
		}
		m.metrics.PeersConnectedOutgoing.Add(-1)
	}

	ready := m.ready[peerID]

	delete(m.connected, peerID)
	delete(m.upgrading, peerID)
	delete(m.evict, peerID)
	delete(m.evicting, peerID)
	delete(m.ready, peerID)
	delete(m.connIDs, peerID)

	peer, ok := m.store.Get(peerID)
	if ok {
		// If demand returned during a local idle release, let the archive
		// reclaim its slot before another ordinary dial fills it.
		if !renewed {
			peer.LastDisconnected = time.Now()
		}
		if temporary && len(peer.AddressInfo) == 0 {
			m.onDemand[peerID].LastDisconnected = peer.LastDisconnected
			if err := m.store.Delete(peerID); err != nil {
				m.logger.Error("failed to remove temporary peer record", "peer", peerID, "err", err)
			}
		} else {
			_ = m.store.Set(peer)
		}
	}

	if ready {
		pu := PeerUpdate{
			NodeID: peerID,
			Status: PeerStatusDown,
		}
		if ok && len(peer.ProTxHash) > 0 {
			pu.SetProTxHash(peer.ProTxHash)
		}
		if err := m.broadcast(ctx, pu); err != nil {
			if errors.Is(err, ErrBroadcastDeadlock) {
				// A subscriber stalled while we hold the mutex: a real deadlock we must surface.
				panic("possible deadlock when sending disconnected broadcast: " + err.Error())
			}
			// Treated as benign caller-ctx expiry/cancellation; nothing was delivered, so
			// just move on. Best-effort: a real stall racing ctx cancellation can land here
			// too (see ErrBroadcastDeadlock).
			m.logger.Debug("disconnected broadcast skipped", "peer", peerID, "error", err)
		}
	}

	m.dialWaker.Wake()
	m.logger.Debug("peer disconnected", "peer", peerID, "ready", ready)
}

// Errored reports a peer error, causing the peer to be evicted if it's
// currently connected.
//
// FIXME: This should probably be replaced with a peer behavior API, see
// PeerError comments for more details.
//
// FIXME: This will cause the peer manager to immediately try to reconnect to
// the peer, which is probably not always what we want.
func (m *PeerManager) Errored(peerID types.NodeID, err error) {
	m.ErroredConn(peerID, 0, err)
}

// ErroredConn is Errored fenced to one connection generation: a nonzero connID
// evicts only while it is the peer's live connection, so a report from an ended
// connection cannot evict its replacement. Zero matches any connection.
func (m *PeerManager) ErroredConn(peerID types.NodeID, connID uint64, err error) {
	if isPeerInputError(err) {
		m.logger.Debug("peer errored", "peer", peerID, "error", err)
	} else {
		m.logger.Error("peer errored", "peer", peerID, "error", err)
	}
	m.mtx.Lock()
	defer m.mtx.Unlock()

	// Disconnected clears evict, so a schedule made for the live generation
	// cannot outlive that connection.
	if m.isConnected(peerID) && (connID == 0 || m.connIDs[peerID] == connID) {
		m.evict[peerID] = true
	}

	m.evictWaker.Wake()
}

// Inactivate marks a peer as inactive which means we won't attempt to
// dial this peer again. A peer can be reactivated by successfully
// dialing and connecting to the node.
func (m *PeerManager) Inactivate(peerID types.NodeID) error {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	peer, ok := m.store.Get(peerID)
	if !ok {
		return nil
	}

	peer.Inactive = true
	m.metrics.PeersInactivated.Add(1)
	return m.store.Set(peer)
}

// Advertise returns a list of peer addresses to advertise to a peer.
//
// It sorts all peers in the peer store, and assembles a list of peers
// that is most likely to include the highest priority of peers.
func (m *PeerManager) Advertise(peerID types.NodeID, limit uint16) []NodeAddress {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	addresses := make([]NodeAddress, 0, limit)
	var numAddresses int

	// advertise ourselves, to let everyone know how to dial us back
	// and enable mutual address discovery
	if m.options.SelfAddress.Hostname != "" && m.options.SelfAddress.Port != 0 {
		addresses = append(addresses, m.options.SelfAddress)
		numAddresses++
	}

	var totalAbsScore int
	ranked := m.store.Ranked()
	seenAddresses := map[NodeAddress]struct{}{}
	scores := map[types.NodeID]int{}

	// get the total number of possible addresses
	for _, peer := range ranked {
		if peer.ID == peerID {
			continue
		}
		score := int(peer.Score())
		if score < 0 {
			totalAbsScore += -score
		} else {
			totalAbsScore += score
		}

		scores[peer.ID] = score
		for addr := range peer.AddressInfo {
			if _, ok := m.options.PrivatePeers[addr.NodeID]; !ok {
				numAddresses++
			}
		}
	}

	meanAbsScore := (totalAbsScore + 1) / (len(scores) + 1)

	var attempts uint16
	var addedLastIteration bool

	// if the number of addresses is less than the number of peers
	// to advertise, adjust the limit downwards
	if numAddresses < int(limit) {
		limit = uint16(numAddresses)
	}

	if numAddresses == 0 {
		peers := make([]string, 0, len(ranked))
		for _, p := range ranked {
			peers = append(peers, p.String())
		}
		m.logger.Error("no peer addresses to advertise", "peers", peers)
	}

	// collect addresses until we have the number requested
	// (limit), or we've added all known addresses, or we've tried
	// at least 256 times and the last time we iterated over
	// remaining addresses we added no new candidates.
	for len(addresses) < int(limit) && (attempts < (limit*2) || !addedLastIteration) {
		attempts++
		addedLastIteration = false

		for idx, peer := range ranked {
			if peer.ID == peerID {
				continue
			}

			if len(addresses) >= int(limit) {
				break
			}

			for nodeAddr, addressInfo := range peer.AddressInfo {
				if len(addresses) >= int(limit) {
					break
				}

				// only look at each address once, by
				// tracking a set of addresses seen
				if _, ok := seenAddresses[addressInfo.Address]; ok {
					continue
				}

				// only add non-private NodeIDs
				if _, ok := m.options.PrivatePeers[nodeAddr.NodeID]; !ok {
					// add the peer if the total number of ranked addresses is
					// will fit within the limit, or otherwise adding
					// addresses based on a coin flip.

					// the coinflip is based on the score, commonly, but
					// 10% of the time we'll randomly insert a "loosing"
					// peer.

					//nolint:gosec // G404: Use of weak random number generator
					if numAddresses <= int(limit) || rand.Intn((meanAbsScore*2)+1) <= scores[peer.ID]+1 || rand.Intn((idx+1)*10) <= idx+1 {
						addresses = append(addresses, addressInfo.Address)
						addedLastIteration = true
						seenAddresses[addressInfo.Address] = struct{}{}
					}
				} else {
					seenAddresses[addressInfo.Address] = struct{}{}
					// if the number of addresses
					// is the same as the limit,
					// we should remove private
					// addresses from the limit so
					// we can still return early.
					if numAddresses == int(limit) {
						limit--
					}
				}
			}
		}
	}

	return addresses
}

// PeerEventSubscriber describes the type of the subscription method, to assist
// in isolating reactors specific construction and lifecycle from the
// peer manager.
type PeerEventSubscriber func(context.Context, string) *PeerUpdates

// Subscribe subscribes to peer updates. The caller must consume the peer
// updates in a timely fashion and close the subscription when done, otherwise
// the PeerManager will halt.
func (m *PeerManager) Subscribe(ctx context.Context, subscriberName string) *PeerUpdates {
	// Note: When we broadcast a peer update we have to loop over all of
	// the subscriptions, and we want to avoid having to block and wait
	// for a context switch before continuing on to the next subscriptions.
	// This also prevents tail latencies from compounding.
	// It should be limited to ensure that the subscribers are still
	// reasonably in sync.
	peerUpdates := NewPeerUpdates(make(chan PeerUpdate, broadcastSubscriptionChannelCapacity), 1, subscriberName)
	m.Register(ctx, peerUpdates)
	return peerUpdates
}

// Unsubscribe removes subscription from subscription list
func (m *PeerManager) Unsubscribe(sub *PeerUpdates) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	delete(m.subscriptions, sub)
}

// Register allows you to inject a custom PeerUpdate instance into the
// PeerManager, rather than relying on the instance constructed by the
// Subscribe method, which wraps the functionality of the Register
// method.
//
// The caller must consume the peer updates from this PeerUpdates
// instance in a timely fashion and close the subscription when done,
// otherwise the PeerManager will halt.
func (m *PeerManager) Register(ctx context.Context, peerUpdates *PeerUpdates) {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	peerUpdates.lifecycleMtx.Lock()
	defer peerUpdates.lifecycleMtx.Unlock()
	if peerUpdates.done != nil {
		return
	}
	ctx, peerUpdates.cancel = context.WithCancel(ctx)
	peerUpdates.stopped = ctx.Done()
	peerUpdates.done = make(chan struct{})
	m.subscriptions[peerUpdates] = peerUpdates

	go func() {
		defer close(peerUpdates.done)
		defer m.Unsubscribe(peerUpdates)
		for {
			select {
			case <-ctx.Done():
				return
			case pu, ok := <-peerUpdates.routerUpdatesCh:
				if !ok {
					return
				}
				m.processPeerEvent(ctx, pu)
			}
		}
	}()
}

func (m *PeerManager) processPeerEvent(ctx context.Context, pu PeerUpdate) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	if ctx.Err() != nil {
		return
	}

	peer, ok := m.store.Get(pu.NodeID)
	if !ok {
		// Preserve identity, address storage, and reservation metadata on first sight.
		peer = m.newPeerInfo(pu.NodeID)
	}

	// A peer holding a reserved slot ranks by the reservation while it holds, but
	// the reservation ends when the quorum rotates and what the peer has banked
	// is what it is worth from that moment on. Clean service is therefore
	// recorded like anyone else's — without it, an hour of faultless work leaves
	// the peer at its starting score and makes it the lowest-ranked connected
	// peer at the exact moment its replacements may not be connected yet.
	//
	// Punishment is not recorded, because it would take effect at that same
	// moment: a reserved peer must not be able to score its way out of a slot it
	// is entitled to, and errors reported while it holds one say nothing about
	// what it is worth afterwards.
	switch pu.Status {
	case PeerStatusBad:
		if peer.hasReservedSlot() || peer.MutableScore == math.MinInt16 {
			return
		}
		peer.MutableScore--
	case PeerStatusGood:
		if peer.MutableScore == math.MaxInt16 {
			return
		}
		peer.MutableScore++
	}
	// MutableScore is not persisted, so a known peer's score change must not
	// write the database: peers can trigger these events once per frame.
	if ok {
		m.store.SetMutableScore(pu.NodeID, peer.MutableScore)
		return
	}
	if err := m.store.Set(peer); err != nil {
		m.logger.Error("cannot save peer to database", "peer", peer, "error", err)
	}
}

// broadcast broadcasts a peer update to all subscriptions. The caller must
// already hold the mutex lock, to make sure updates are sent in the same order
// as the PeerManager processes them, but this means subscribers must be
// responsive at all times or the entire PeerManager will halt.
//
// Broadcast is asynchronous, what means that returning doesn't mean successful delivery
func (m *PeerManager) broadcast(ctx context.Context, peerUpdate PeerUpdate) error {
	for pu, sub := range m.subscriptions {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(broadcastTimeout):
			return fmt.Errorf("%w: peer update %s capacity %d exceeded",
				ErrBroadcastDeadlock, pu.subscriberName, cap(sub.reactorUpdatesCh))
		case sub.reactorUpdatesCh <- peerUpdate:
		// A closing subscriber reads nothing more, and its worker cannot
		// unsubscribe while we hold the mutex.
		case <-sub.stopped:
		}
	}

	return nil
}

// Addresses returns all known addresses for a peer, primarily for testing.
// The order is arbitrary.
func (m *PeerManager) Addresses(peerID types.NodeID) []NodeAddress {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	addresses := []NodeAddress{}
	if peer, ok := m.store.Get(peerID); ok {
		for _, addressInfo := range peer.AddressInfo {
			addresses = append(addresses, addressInfo.Address)
		}
	}
	return addresses
}

// Peers returns all known peers, primarily for testing. The order is arbitrary.
func (m *PeerManager) Peers() []types.NodeID {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	peers := []types.NodeID{}
	for _, peer := range m.store.Ranked() {
		peers = append(peers, peer.ID)
	}
	return peers
}

// Scores returns the peer scores for all known peers, primarily for testing.
func (m *PeerManager) Scores() map[types.NodeID]PeerScore {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	scores := map[types.NodeID]PeerScore{}
	for _, peer := range m.store.Ranked() {
		scores[peer.ID] = peer.Score()
	}
	return scores
}

// Status returns the status for a peer, primarily for testing.
func (m *PeerManager) Status(id types.NodeID) PeerStatus {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	switch {
	case m.ready[id]:
		return PeerStatusUp
	default:
		return PeerStatusDown
	}
}

// upgradeDirection returns the connection direction an upgrade victim must
// have: outgoing when the outgoing slots are full, otherwise any direction.
func upgradeDirection(outgoingFull bool) peerConnectionDirection {
	if outgoingFull {
		return peerConnectionOutgoing
	}
	return peerConnectionNone
}

// findUpgradeCandidate looks for a lower-scored peer that we could evict
// to make room for the given peer. Returns an empty ID if none is found.
// If the peer is already being upgraded to, we return that same upgrade.
// direction restricts victims to peers connected in that direction; here (and
// only here) peerConnectionNone means any direction.
// The caller must hold the mutex lock.
func (m *PeerManager) findUpgradeCandidate(id types.NodeID, score PeerScore, direction peerConnectionDirection) types.NodeID {
	for from, to := range m.upgrading {
		if to == id {
			return from
		}
	}

	ranked := m.store.Ranked()
	for i := len(ranked) - 1; i >= 0; i-- {
		candidate := ranked[i]
		switch {
		case candidate.ID == id:
			continue
		case candidate.Score() >= score:
			return "" // no further peers can be scored lower, due to sorting
		case !m.isConnected(candidate.ID):
		case direction != peerConnectionNone && m.connected[candidate.ID] != direction:
		case m.evict[candidate.ID]:
		case m.evicting[candidate.ID]:
		case m.upgrading[candidate.ID] != "":
		default:
			return candidate.ID
		}
	}
	return ""
}

// retryDelay calculates a dial retry delay using exponential backoff, based on
// retry settings in PeerManagerOptions. If retries are disabled (i.e.
// MinRetryTime is 0), this returns retryNever (i.e. an infinite retry delay).
// The caller must hold the mutex lock (for m.rand which is not thread-safe).
func (m *PeerManager) retryDelay(failures uint32, persistent bool) time.Duration {
	if failures == 0 {
		return 0
	}
	if m.options.MinRetryTime == 0 {
		return retryNever
	}
	maxDelay := m.options.MaxRetryTime
	if persistent && m.options.MaxRetryTimePersistent > 0 {
		maxDelay = m.options.MaxRetryTimePersistent
	}

	delay := m.options.MinRetryTime * time.Duration(failures)
	if m.options.RetryTimeJitter > 0 {
		delay += time.Duration(m.rand.Int63n(int64(m.options.RetryTimeJitter)))
	}

	if maxDelay > 0 && delay > maxDelay {
		delay = maxDelay
	}

	return delay
}

// peerStore stores information about peers. It is not thread-safe, assuming it
// is only used by PeerManager which handles concurrency control. This allows
// the manager to execute multiple operations atomically via its own mutex.
//
// The entire set of peers is kept in memory, for performance. It is loaded
// from disk on initialization, and any changes are written back to disk
// (without fsync, since we can afford to lose recent writes).
type peerStore struct {
	db     dbm.DB
	peers  map[types.NodeID]*peerInfo
	index  map[NodeAddress]types.NodeID
	ranked []*peerInfo // cache for Ranked(), nil invalidates cache
	logger log.Logger
}

// newPeerStore creates a new peer store, loading all persisted peers from the
// database into memory.
func newPeerStore(db dbm.DB, logger log.Logger) (*peerStore, error) {
	if db == nil {
		return nil, errors.New("no database provided")
	}
	if logger == nil {
		logger = log.NewNopLogger()
	}
	store := &peerStore{
		db:     db,
		logger: logger,
	}
	if err := store.loadPeers(); err != nil {
		return nil, err
	}
	return store, nil
}

// loadPeers loads all peers from the database into memory.
func (s *peerStore) loadPeers() error {
	peers := map[types.NodeID]*peerInfo{}
	addrs := map[NodeAddress]types.NodeID{}

	start, end := keyPeerInfoRange()
	iter, err := s.db.Iterator(start, end)
	if err != nil {
		return err
	}
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		msg := new(p2pproto.PeerInfo)
		if err := proto.Unmarshal(iter.Value(), msg); err != nil {
			s.logger.Error("invalid peer Protobuf data, skipping", "key", fmt.Sprintf("%x", iter.Key()), "error", err)
			continue
		}
		peer, err := peerInfoFromProto(msg)
		if err != nil {
			s.logger.Error("invalid peer data, skipping", "key", fmt.Sprintf("%x", iter.Key()), "error", err)
			continue
		}
		peers[peer.ID] = peer
		for addr := range peer.AddressInfo {
			// TODO maybe check to see if we've seen this
			// addr before for a different peer, there
			// could be duplicates.
			addrs[addr] = peer.ID
		}
	}
	if iter.Error() != nil {
		return iter.Error()
	}
	s.peers = peers
	s.index = addrs
	s.ranked = nil // invalidate cache if populated
	return nil
}

// Has checks membership without copying the peer's addresses.
func (s *peerStore) Has(id types.NodeID) bool {
	_, ok := s.peers[id]
	return ok
}

// Get fetches a peer. The boolean indicates whether the peer existed or not.
// The returned peer info is a copy, and can be mutated at will.
func (s *peerStore) Get(id types.NodeID) (peerInfo, bool) {
	peer, ok := s.peers[id]
	return peer.Copy(), ok
}

// Resolve returns the peer ID for a given node address if known.
func (s *peerStore) Resolve(addr NodeAddress) (types.NodeID, bool) {
	id, ok := s.index[addr]
	return id, ok
}

// Set stores peer data. The input data will be copied, and can safely be reused
// by the caller.
func (s *peerStore) Set(peer peerInfo) error {
	if err := peer.Validate(); err != nil {
		return err
	}
	peer = peer.Copy()

	// FIXME: We may want to optimize this by avoiding saving to the database
	// if there haven't been any changes to persisted fields.
	bz, err := peer.ToProto().Marshal()
	if err != nil {
		return err
	}
	if err = s.db.Set(keyPeerInfo(peer.ID), bz); err != nil {
		return err
	}

	if current, ok := s.peers[peer.ID]; !ok || current.Score() != peer.Score() {
		// If the peer is new, or its score changes, we invalidate the Ranked() cache.
		s.peers[peer.ID] = &peer
		s.ranked = nil
	} else {
		// Otherwise, since s.ranked contains pointers to the old data and we
		// want those pointers to remain valid with the new data, we have to
		// update the existing pointer address.
		*current = peer
	}
	for addr := range peer.AddressInfo {
		s.index[addr] = peer.ID
	}

	return nil
}

// SetMutableScore updates a known peer's ephemeral score in memory only, since
// peerInfo.ToProto omits MutableScore. Unknown peers are ignored.
func (s *peerStore) SetMutableScore(id types.NodeID, score int64) {
	if peer, ok := s.peers[id]; ok && peer.MutableScore != score {
		peer.MutableScore = score
		s.ranked = nil // score changes invalidate the Ranked() cache
	}
}

// Delete deletes a peer, or does nothing if it does not exist.
func (s *peerStore) Delete(id types.NodeID) error {
	peer, ok := s.peers[id]
	if !ok {
		return nil
	}
	for _, addr := range peer.AddressInfo {
		delete(s.index, addr.Address)
	}
	delete(s.peers, id)
	s.ranked = nil

	if err := s.db.Delete(keyPeerInfo(id)); err != nil {
		return err
	}

	return nil
}

// List retrieves all peers in an arbitrary order. The returned data is a copy,
// and can be mutated at will.
func (s *peerStore) List() []peerInfo {
	peers := make([]peerInfo, 0, len(s.peers))
	for _, peer := range s.peers {
		peers = append(peers, peer.Copy())
	}
	return peers
}

// Ranked returns a list of peers ordered by score (better peers first). Peers
// with equal scores are returned in an arbitrary order. The returned list must
// not be mutated or accessed concurrently by the caller, since it returns
// pointers to internal peerStore data for performance.
//
// Ranked is used to determine both which peers to dial, which ones to evict,
// and which ones to delete completely.
//
// FIXME: For now, we simply maintain a cache in s.ranked which is invalidated
// by setting it to nil, but if necessary we should use a better data structure
// for this (e.g. a heap or ordered map).
//
// FIXME: The scoring logic is currently very naïve, see peerInfo.Score().
func (s *peerStore) Ranked() []*peerInfo {
	if len(s.ranked) > 0 {
		return s.ranked
	}
	s.ranked = make([]*peerInfo, 0, len(s.peers))
	for _, peer := range s.peers {
		s.ranked = append(s.ranked, peer)
	}
	sort.Slice(s.ranked, func(i, j int) bool {
		return s.ranked[i].Score() > s.ranked[j].Score()
	})
	return s.ranked
}

// Size returns the number of peers in the peer store.
func (s *peerStore) Size() int {
	return len(s.peers)
}

// peerInfo contains peer information stored in a peerStore.
type peerInfo struct {
	ID               types.NodeID
	AddressInfo      map[NodeAddress]*peerAddressInfo
	LastConnected    time.Time
	LastDisconnected time.Time

	// These fields are ephemeral, i.e. not persisted to the database.
	Persistent bool
	// Protected marks a peer holding a reserved connection slot: a member of the
	// currently active validator quorum. Unlike Persistent, which comes from
	// static configuration, it is derived from the quorum in force and so is
	// recomputed on every quorum change rather than stored.
	Protected  bool
	Height     int64
	FixedScore PeerScore // mainly for tests

	MutableScore int64 // updated by router
	Inactive     bool

	ProTxHash types.ProTxHash
}

// peerInfoFromProto converts a Protobuf PeerInfo message to a peerInfo,
// erroring if the data is invalid.
func peerInfoFromProto(msg *p2pproto.PeerInfo) (*peerInfo, error) {
	p := &peerInfo{
		ID:          types.NodeID(msg.ID),
		AddressInfo: map[NodeAddress]*peerAddressInfo{},
		Inactive:    msg.Inactive,
	}
	if msg.LastConnected != nil {
		p.LastConnected = *msg.LastConnected
	}
	for _, a := range msg.AddressInfo {
		addressInfo, err := peerAddressInfoFromProto(a)
		if err != nil {
			return nil, err
		}
		p.AddressInfo[addressInfo.Address] = addressInfo

	}
	return p, p.Validate()
}

// ToProto converts the peerInfo to p2pproto.PeerInfo for database storage. The
// Protobuf type only contains persisted fields, while ephemeral fields are
// discarded. The returned message may contain pointers to original data, since
// it is expected to be serialized immediately.
func (p *peerInfo) ToProto() *p2pproto.PeerInfo {
	msg := &p2pproto.PeerInfo{
		ID:            string(p.ID),
		Inactive:      p.Inactive,
		LastConnected: &p.LastConnected,
		ProTxHash:     p.ProTxHash,
	}
	for _, addressInfo := range p.AddressInfo {
		msg.AddressInfo = append(msg.AddressInfo, addressInfo.ToProto())
	}
	if msg.LastConnected.IsZero() {
		msg.LastConnected = nil
	}

	return msg
}

// Copy returns a deep copy of the peer info.
func (p *peerInfo) Copy() peerInfo {
	if p == nil {
		return peerInfo{}
	}
	c := *p
	for i, addressInfo := range c.AddressInfo {
		addressInfoCopy := addressInfo.Copy()
		c.AddressInfo[i] = &addressInfoCopy
	}
	c.ProTxHash = p.ProTxHash.Copy()
	return c
}

// LastDialed returns when the peer was last dialed, and if that dial
// attempt was successful. If the peer was never dialed the time stamp
// is zero time.
func (p *peerInfo) LastDialed() (time.Time, bool) {
	var (
		last    time.Time
		success bool
	)
	last = last.Add(-1) // so it's after the epoch

	for _, addr := range p.AddressInfo {
		if addr.LastDialFailure.Equal(addr.LastDialSuccess) {
			if addr.LastDialFailure.IsZero() {
				continue
			}
			if last.After(addr.LastDialSuccess) {
				continue
			}
			success = true
			last = addr.LastDialSuccess
		}
		if addr.LastDialFailure.After(last) {
			success = false
			last = addr.LastDialFailure
		}
		if addr.LastDialSuccess.After(last) || last.Equal(addr.LastDialSuccess) {
			success = true
			last = addr.LastDialSuccess
		}
	}

	// if we never modified last, then we should return it to the
	// zero value
	if last.Add(1).IsZero() {
		return time.Time{}, success
	}

	return last, success
}

// hasReservedSlot reports whether the peer holds its connection slot
// unconditionally, rather than having to out-rank the peers competing for it.
// Configured persistent peers and members of the active validator quorum do.
func (p *peerInfo) hasReservedSlot() bool {
	return p.Persistent || p.Protected
}

// Score calculates a score for the peer. Higher-scored peers will be
// preferred over lower scores.
func (p *peerInfo) Score() PeerScore {
	if p.FixedScore > 0 {
		return p.FixedScore
	}
	if p.hasReservedSlot() {
		return PeerScorePersistent
	}

	score := p.MutableScore
	if score > int64(MaxPeerScoreNotPersistent) {
		score = int64(MaxPeerScoreNotPersistent)
	}

	for _, addr := range p.AddressInfo {
		// DialFailures is reset when dials succeed, so this
		// is either the number of dial failures or 0.
		score -= int64(addr.DialFailures)
	}

	if score < math.MinInt16 {
		score = math.MinInt16
	}

	return PeerScore(score)
}

// Validate validates the peer info.
func (p *peerInfo) Validate() error {
	if p.ID == "" {
		return errors.New("no peer ID")
	}
	return nil
}

func (p *peerInfo) IsZero() bool {
	return p == nil || len(p.ID) == 0
}

func (p *peerInfo) String() string {
	marshaler := jsonpb.Marshaler{}

	ret, err := marshaler.MarshalToString(p.ToProto())
	if err != nil {
		b, _ := json.Marshal(map[string]string{"error": err.Error()})
		return string(b)
	}
	return ret
}

func (p *peerInfo) MarshalZerologObject(e *zerolog.Event) {
	if p == nil {
		return
	}

	e.Str("node_id", string(p.ID))
	if len(p.ProTxHash) != 0 {
		e.Str("protxhash", p.ProTxHash.ShortString())
	}
	e.Time("last_connected", p.LastConnected)
	e.Time("last_disconnected", p.LastDisconnected)
	if p.Persistent {
		e.Bool("persistent", p.Persistent)
	}
	if p.Protected {
		e.Bool("protected", p.Protected)
	}
	e.Int64("height", p.Height)
	if p.FixedScore != 0 {
		e.Int16("fixed_score", int16(p.FixedScore))
	}
	if p.MutableScore != 0 {
		e.Int64("mutable_score", p.MutableScore)
	}
	if p.Inactive {
		e.Bool("inactive", p.Inactive)
	}
	e.Int16("score", int16(p.Score()))

	addresses := zerolog.Arr()
	for address := range p.AddressInfo {
		addresses.Str(address.String())
	}
	e.Array("addresses", addresses)
}

// peerAddressInfo contains information and statistics about a peer address.
type peerAddressInfo struct {
	Address         NodeAddress
	LastDialSuccess time.Time
	LastDialFailure time.Time
	DialFailures    uint32 // since last successful dial
}

// peerAddressInfoFromProto converts a Protobuf PeerAddressInfo message
// to a peerAddressInfo.
func peerAddressInfoFromProto(msg *p2pproto.PeerAddressInfo) (*peerAddressInfo, error) {
	address, err := ParseNodeAddress(msg.Address)
	if err != nil {
		return nil, fmt.Errorf("invalid address %q: %w", address, err)
	}
	addressInfo := &peerAddressInfo{
		Address:      address,
		DialFailures: msg.DialFailures,
	}
	if msg.LastDialSuccess != nil {
		addressInfo.LastDialSuccess = *msg.LastDialSuccess
	}
	if msg.LastDialFailure != nil {
		addressInfo.LastDialFailure = *msg.LastDialFailure
	}
	return addressInfo, addressInfo.Validate()
}

// ToProto converts the address into to a Protobuf message for serialization.
func (a *peerAddressInfo) ToProto() *p2pproto.PeerAddressInfo {
	msg := &p2pproto.PeerAddressInfo{
		Address:         a.Address.String(),
		LastDialSuccess: &a.LastDialSuccess,
		LastDialFailure: &a.LastDialFailure,
		DialFailures:    a.DialFailures,
	}
	if msg.LastDialSuccess.IsZero() {
		msg.LastDialSuccess = nil
	}
	if msg.LastDialFailure.IsZero() {
		msg.LastDialFailure = nil
	}
	return msg
}

// Copy returns a copy of the address info.
func (a *peerAddressInfo) Copy() peerAddressInfo {
	return *a
}

// Validate validates the address info.
func (a *peerAddressInfo) Validate() error {
	return a.Address.Validate()
}

// Database key prefixes.
const (
	prefixPeerInfo int64 = 1
)

// keyPeerInfo generates a peerInfo database key.
func keyPeerInfo(id types.NodeID) []byte {
	key, err := orderedcode.Append(nil, prefixPeerInfo, string(id))
	if err != nil {
		panic(err)
	}
	return key
}

// keyPeerInfoRange generates start/end keys for the entire peerInfo key range.
func keyPeerInfoRange() ([]byte, []byte) {
	start, err := orderedcode.Append(nil, prefixPeerInfo, "")
	if err != nil {
		panic(err)
	}
	end, err := orderedcode.Append(nil, prefixPeerInfo, orderedcode.Infinity)
	if err != nil {
		panic(err)
	}
	return start, end
}

// peerRotation is how often a peer was rotated out, and until when it is
// neither dialed nor accepted.
type peerRotation struct {
	count uint32
	until time.Time
}

const (
	// rotationBaseDelay is how long a peer rotated out for the first time is
	// neither dialed nor accepted; each further rotation doubles it.
	rotationBaseDelay = time.Minute
	// maxRotationDoublings bounds the doubling of rotationBaseDelay.
	maxRotationDoublings = 16
)

// RotatePeer disconnects a connected peer to make room for one not tried yet,
// without lowering its score. A peer with a reserved slot, persistent or
// protected, is kept. The peer is neither dialed nor accepted for one minute
// on its first rotation. The delay doubles up to 16 times. A positive
// MaxRetryTime caps every delay. RotatePeer reports whether it rotated the peer.
func (m *PeerManager) RotatePeer(peerID types.NodeID) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	return m.rotatePeer(peerID)
}

func (m *PeerManager) rotatePeer(peerID types.NodeID) bool {
	if !m.isConnected(peerID) || m.evict[peerID] || m.evicting[peerID] ||
		m.options.isPersistent(peerID) || m.protectedPeers[peerID] {
		return false
	}
	// A pruned peer must still wait out its delay. Keep the rotation count
	// for known peers so their next delay can double.
	now := time.Now()
	for id, previous := range m.rotated {
		if !previous.until.After(now) && !m.store.Has(id) && m.onDemand[id] == nil {
			delete(m.rotated, id)
		}
	}
	rotation := m.rotated[peerID]
	delay := rotationBaseDelay << min(rotation.count, maxRotationDoublings)
	if m.options.MaxRetryTime > 0 {
		delay = min(delay, m.options.MaxRetryTime)
	}
	m.rotated[peerID] = peerRotation{count: rotation.count + 1, until: time.Now().Add(delay)}
	m.evict[peerID] = true
	m.evictWaker.Wake()
	return true
}

// rotationDelay returns how long a rotated-out peer is still neither dialed nor
// accepted. A peer that holds a reserved slot now has none. The caller must hold
// the mutex lock.
func (m *PeerManager) rotationDelay(peerID types.NodeID) time.Duration {
	rotation, ok := m.rotated[peerID]
	if !ok || m.options.isPersistent(peerID) || m.protectedPeers[peerID] {
		return 0
	}
	return time.Until(rotation.until)
}

// EvictPeer evicts a peer by a node id
func (m *PeerManager) EvictPeer(nodeID types.NodeID) {
	m.mtx.Lock()
	m.evict[nodeID] = true
	m.mtx.Unlock()
	m.evictWaker.Wake()
}

// UpdatePeerInfo modifies a peer-info using a function modificator, this operation is a transactional
func (m *PeerManager) UpdatePeerInfo(nodeID types.NodeID, modifier func(peerInfo peerInfo) peerInfo) error {
	// peerManager.store assumes that peerManager is managing it
	m.mtx.Lock()
	defer m.mtx.Unlock()
	peer, ok := m.store.Get(nodeID)
	if !ok {
		return errPeerNotFound(fmt.Errorf("peer with id %s not found", nodeID))
	}
	peer = modifier(peer)
	return m.store.Set(peer)
}

// getPeer() loads and returns peer from store, together with last connection direction, if any
func (m *PeerManager) getPeer(peerID types.NodeID) (peerInfo, peerConnectionDirection) {
	m.mtx.Lock()
	defer m.mtx.Unlock()

	p, ok := m.store.Get(peerID)
	if !ok {
		return peerInfo{}, peerConnectionNone
	}

	connType := m.connected[peerID]
	return p, connType
}

// IsDialingOrConnected returns true if dialing to a peer at the moment or already connected otherwise false
func (m *PeerManager) IsDialingOrConnected(nodeID types.NodeID) bool {
	m.mtx.Lock()
	defer m.mtx.Unlock()
	_, ok := m.connected[nodeID]
	return m.dialing[nodeID] || ok
}

// SetProTxHashToPeerInfo sets a proTxHash in peerInfo.proTxHash to keep this value in a store
func SetProTxHashToPeerInfo(proTxHash types.ProTxHash) func(info *peerInfo) {
	return func(info *peerInfo) {
		info.ProTxHash = proTxHash.Copy()
	}
}

// evictPeerAfterTimeout evicts incoming peer for which the timeout expired.
func evictPeerAfterTimeout(m *PeerManager, peerID types.NodeID, direction peerConnectionDirection, timeout time.Duration) {
	if timeout > 0 {
		time.AfterFunc(timeout, func() {
			olderThan := time.Now().Add(-timeout)
			p, connType := m.getPeer(peerID)
			if !p.IsZero() && connType == direction && !p.hasReservedSlot() && p.LastConnected.Before(olderThan) {
				m.EvictPeer(peerID)
			}
		})
	}
}
