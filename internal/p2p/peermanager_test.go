package p2p_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fortytw2/leaktest"
	"github.com/google/orderedcode"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dbm "github.com/dashpay/tenderdash/libs/db"

	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/libs/log"
	p2pproto "github.com/dashpay/tenderdash/proto/tendermint/p2p"
	"github.com/dashpay/tenderdash/types"
)

// FIXME: We should probably have some randomized property-based tests for the
// PeerManager too, which runs a bunch of random operations with random peers
// and ensures certain invariants always hold. The logic can be complex, with
// many interactions, and it's hard to cover all scenarios with handwritten
// tests.

func TestPeerManagerOptions_Validate(t *testing.T) {
	nodeID := types.NodeID("00112233445566778899aabbccddeeff00112233")

	testcases := map[string]struct {
		options p2p.PeerManagerOptions
		ok      bool
	}{
		"zero options is valid": {p2p.PeerManagerOptions{}, true},

		// PersistentPeers
		"valid PersistentPeers NodeID": {p2p.PeerManagerOptions{
			PersistentPeers: []types.NodeID{"00112233445566778899aabbccddeeff00112233"},
		}, true},
		"invalid PersistentPeers NodeID": {p2p.PeerManagerOptions{
			PersistentPeers: []types.NodeID{"foo"},
		}, false},
		"uppercase PersistentPeers NodeID": {p2p.PeerManagerOptions{
			PersistentPeers: []types.NodeID{"00112233445566778899AABBCCDDEEFF00112233"},
		}, false},
		"PersistentPeers at MaxConnected": {p2p.PeerManagerOptions{
			PersistentPeers: []types.NodeID{nodeID, nodeID, nodeID},
			MaxConnected:    3,
		}, true},
		"PersistentPeers above MaxConnected": {p2p.PeerManagerOptions{
			PersistentPeers: []types.NodeID{nodeID, nodeID, nodeID},
			MaxConnected:    2,
		}, false},
		"PersistentPeers above MaxConnected below MaxConnectedUpgrade": {p2p.PeerManagerOptions{
			PersistentPeers:     []types.NodeID{nodeID, nodeID, nodeID},
			MaxConnected:        2,
			MaxConnectedUpgrade: 2,
		}, false},

		// MaxPeers
		"MaxPeers without MaxConnected": {p2p.PeerManagerOptions{
			MaxPeers: 3,
		}, false},
		"MaxPeers below MaxConnected+MaxConnectedUpgrade": {p2p.PeerManagerOptions{
			MaxPeers:            2,
			MaxConnected:        2,
			MaxConnectedUpgrade: 1,
		}, false},
		"MaxPeers at MaxConnected+MaxConnectedUpgrade": {p2p.PeerManagerOptions{
			MaxPeers:            3,
			MaxConnected:        2,
			MaxConnectedUpgrade: 1,
		}, true},

		// MaxRetryTime
		"MaxRetryTime below MinRetryTime": {p2p.PeerManagerOptions{
			MinRetryTime: 7 * time.Second,
			MaxRetryTime: 5 * time.Second,
		}, false},
		"MaxRetryTime at MinRetryTime": {p2p.PeerManagerOptions{
			MinRetryTime: 5 * time.Second,
			MaxRetryTime: 5 * time.Second,
		}, true},
		"MaxRetryTime without MinRetryTime": {p2p.PeerManagerOptions{
			MaxRetryTime: 5 * time.Second,
		}, false},

		// MaxRetryTimePersistent
		"MaxRetryTimePersistent below MinRetryTime": {p2p.PeerManagerOptions{
			MinRetryTime:           7 * time.Second,
			MaxRetryTimePersistent: 5 * time.Second,
		}, false},
		"MaxRetryTimePersistent at MinRetryTime": {p2p.PeerManagerOptions{
			MinRetryTime:           5 * time.Second,
			MaxRetryTimePersistent: 5 * time.Second,
		}, true},
		"MaxRetryTimePersistent without MinRetryTime": {p2p.PeerManagerOptions{
			MaxRetryTimePersistent: 5 * time.Second,
		}, false},
	}
	for name, tc := range testcases {
		tc := tc
		t.Run(name, func(t *testing.T) {
			err := tc.options.Validate()
			if tc.ok {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func TestPeerStoreLoadPeersSkipsInvalidAddress(t *testing.T) {
	db := dbm.NewMemDB()
	logger, err := log.NewDefaultLogger(log.LogFormatText, log.LogLevelInfo)
	require.NoError(t, err)

	invalidID := types.NodeID(strings.Repeat("a", 40))
	invalidPeer := &p2pproto.PeerInfo{
		ID: string(invalidID),
		AddressInfo: []*p2pproto.PeerAddressInfo{{
			Address: "mconn://" + string(invalidID) + "@[173.199.71.83:26656]:26656",
		}},
	}
	invalidBz, err := invalidPeer.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(peerInfoKey(t, invalidID), invalidBz))

	validID := types.NodeID(strings.Repeat("b", 40))
	validAddr := p2p.NodeAddress{
		Protocol: "mconn",
		NodeID:   validID,
		Hostname: "127.0.0.1",
		Port:     26656,
	}
	validPeer := &p2pproto.PeerInfo{
		ID: string(validID),
		AddressInfo: []*p2pproto.PeerAddressInfo{{
			Address: validAddr.String(),
		}},
	}
	validBz, err := validPeer.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(peerInfoKey(t, validID), validBz))

	selfID := types.NodeID(strings.Repeat("c", 40))
	peerManager, err := p2p.NewPeerManager(context.Background(), selfID, db, p2p.PeerManagerOptions{})
	require.NoError(t, err)
	peerManager.SetLogger(logger)

	peers := peerManager.Peers()
	require.Contains(t, peers, validID)
	require.NotContains(t, peers, invalidID)
}

func peerInfoKey(t *testing.T, id types.NodeID) []byte {
	t.Helper()
	key, err := orderedcode.Append(nil, int64(1), string(id))
	require.NoError(t, err)
	return key
}

func TestNewPeerManager(t *testing.T) {
	ctx := context.TODO()
	// Zero options should be valid.
	_, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Invalid options should error.
	_, err = p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PersistentPeers: []types.NodeID{"foo"},
	})
	require.Error(t, err)

	// Invalid database should error.
	_, err = p2p.NewPeerManager(ctx, selfID, nil, p2p.PeerManagerOptions{})
	require.Error(t, err)

	// Empty self ID should error.
	_, err = p2p.NewPeerManager(ctx, "", nil, p2p.PeerManagerOptions{})
	require.Error(t, err)
}

func TestNewPeerManager_Persistence(t *testing.T) {
	ctx := context.TODO()
	aID := types.NodeID(strings.Repeat("a", 40))
	aAddresses := []p2p.NodeAddress{
		{Protocol: "tcp", NodeID: aID, Hostname: "127.0.0.1", Port: 26657, Path: "/path"},
		{Protocol: "memory", NodeID: aID},
	}

	bID := types.NodeID(strings.Repeat("b", 40))
	bAddresses := []p2p.NodeAddress{
		{Protocol: "tcp", NodeID: bID, Hostname: "b10c::1", Port: 26657, Path: "/path"},
		{Protocol: "memory", NodeID: bID},
	}

	cID := types.NodeID(strings.Repeat("c", 40))
	cAddresses := []p2p.NodeAddress{
		{Protocol: "tcp", NodeID: cID, Hostname: "host.domain", Port: 80},
		{Protocol: "memory", NodeID: cID},
	}

	// Create an initial peer manager and add the peers.
	db := dbm.NewMemDB()
	peerManager, err := p2p.NewPeerManager(ctx, selfID, db, p2p.PeerManagerOptions{
		PersistentPeers: []types.NodeID{aID},
		PeerScores:      map[types.NodeID]p2p.PeerScore{bID: 1},
	})
	require.NoError(t, err)

	for _, addr := range append(append(aAddresses, bAddresses...), cAddresses...) {
		added, err := peerManager.Add(addr)
		require.NoError(t, err)
		require.True(t, added)
	}

	require.ElementsMatch(t, aAddresses, peerManager.Addresses(aID))
	require.ElementsMatch(t, bAddresses, peerManager.Addresses(bID))
	require.ElementsMatch(t, cAddresses, peerManager.Addresses(cID))
	require.Equal(t, map[types.NodeID]p2p.PeerScore{
		aID: p2p.PeerScorePersistent,
		bID: 1,
		cID: 0,
	}, peerManager.Scores())

	// Creating a new peer manager with the same database should retain the
	// peers, but they should have updated scores from the new PersistentPeers
	// configuration.
	peerManager, err = p2p.NewPeerManager(ctx, selfID, db, p2p.PeerManagerOptions{
		PersistentPeers: []types.NodeID{bID},
		PeerScores:      map[types.NodeID]p2p.PeerScore{cID: 1},
	})
	require.NoError(t, err)

	require.ElementsMatch(t, aAddresses, peerManager.Addresses(aID))
	require.ElementsMatch(t, bAddresses, peerManager.Addresses(bID))
	require.ElementsMatch(t, cAddresses, peerManager.Addresses(cID))
	require.Equal(t, map[types.NodeID]p2p.PeerScore{
		aID: 0,
		bID: p2p.PeerScorePersistent,
		cID: 1,
	}, peerManager.Scores())
}

func TestNewPeerManager_SelfIDChange(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	db := dbm.NewMemDB()
	peerManager, err := p2p.NewPeerManager(ctx, selfID, db, p2p.PeerManagerOptions{})
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.ElementsMatch(t, []types.NodeID{a.NodeID, b.NodeID}, peerManager.Peers())

	// If we change our selfID to one of the peers in the peer store, it
	// should be removed from the store.
	peerManager, err = p2p.NewPeerManager(ctx, a.NodeID, db, p2p.PeerManagerOptions{})
	require.NoError(t, err)
	require.Equal(t, []types.NodeID{b.NodeID}, peerManager.Peers())
}

func TestPeerManager_Add(t *testing.T) {
	ctx := context.TODO()
	aID := types.NodeID(strings.Repeat("a", 40))
	bID := types.NodeID(strings.Repeat("b", 40))
	cID := types.NodeID(strings.Repeat("c", 40))

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PersistentPeers: []types.NodeID{aID, cID},
		MaxPeers:        2,
		MaxConnected:    2,
	})
	require.NoError(t, err)

	// Adding a couple of addresses should work.
	aAddresses := []p2p.NodeAddress{
		{Protocol: "tcp", NodeID: aID, Hostname: "localhost"},
		{Protocol: "memory", NodeID: aID},
	}
	for _, addr := range aAddresses {
		added, err := peerManager.Add(addr)
		require.NoError(t, err)
		require.True(t, added)
	}
	require.ElementsMatch(t, aAddresses, peerManager.Addresses(aID))

	// Adding a different peer should be fine.
	bAddress := p2p.NodeAddress{Protocol: "tcp", NodeID: bID, Hostname: "localhost"}
	added, err := peerManager.Add(bAddress)
	require.NoError(t, err)
	require.True(t, added)
	require.Equal(t, []p2p.NodeAddress{bAddress}, peerManager.Addresses(bID))
	require.ElementsMatch(t, aAddresses, peerManager.Addresses(aID))

	// Adding an existing address again should be a noop.
	added, err = peerManager.Add(aAddresses[0])
	require.NoError(t, err)
	require.False(t, added)
	require.ElementsMatch(t, aAddresses, peerManager.Addresses(aID))

	// Adding a third peer with MaxPeers=2 should cause bID, which is
	// the lowest-scored peer (not in PersistentPeers), to be removed.
	added, err = peerManager.Add(p2p.NodeAddress{
		Protocol: "tcp", NodeID: cID, Hostname: "localhost"})
	require.NoError(t, err)
	require.True(t, added)
	require.ElementsMatch(t, []types.NodeID{aID, cID}, peerManager.Peers())

	// Adding an invalid address should error.
	_, err = peerManager.Add(p2p.NodeAddress{Path: "foo"})
	require.Error(t, err)

	// Adding self should error
	_, err = peerManager.Add(p2p.NodeAddress{Protocol: "memory", NodeID: selfID})
	require.Error(t, err)
}

func TestPeerManager_OnDemand(t *testing.T) {
	ctx := t.Context()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	pm, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		OnDemandPeers:          []p2p.NodeAddress{a, b},
		MaxConnected:           2,
		MaxOutgoingConnections: 1,
		MaxConnectedUpgrade:    1,
	})
	require.NoError(t, err)
	addAddressToPeerManager(t, pm, a)
	require.Empty(t, pm.TryDialNext(), "a stored address cannot trigger a dial")
	ordinary := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}
	addAddressToPeerManager(t, pm, ordinary)
	require.Equal(t, ordinary, pm.TryDialNext())
	require.NoError(t, pm.Dialed(ordinary))
	inbound := types.NodeID(strings.Repeat("d", 40))
	require.NoError(t, pm.Accepted(inbound))
	require.True(t, pm.RequestOnDemandPeer(inbound, ordinary.NodeID))
	require.Empty(t, pm.TryDialNext(), "the outbound slot is occupied")
	evicted, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, ordinary.NodeID, evicted, "only an outbound eviction makes room for the archive")
	pm.Disconnected(ctx, ordinary.NodeID)
	first := pm.TryDialNext()
	require.NotEmpty(t, first)
	require.Empty(t, pm.TryDialNext())
	require.NoError(t, pm.DialFailed(ctx, first))
	next := pm.TryDialNext()
	require.NotEmpty(t, next)
	require.NotEqual(t, first, next)
	pm.ReleaseOnDemandPeer()
	require.Error(t, pm.Dialed(next), "the dial completed after release")
	require.Empty(t, pm.TryDialNext())
	pm.RequestOnDemandPeer()
	require.Equal(t, next, pm.TryDialNext())
	require.NoError(t, pm.Dialed(next))
	pm.ReleaseOnDemandPeer()
	pm.Ready(ctx, next.NodeID, nil)
	id, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, next.NodeID, id)
	pm.Disconnected(ctx, id)
	require.Equal(t, []p2p.NodeAddress{a}, pm.Addresses(a.NodeID))
	require.NoError(t, pm.Accepted(id))
	pm.Ready(ctx, id, nil)
	pm.ReleaseOnDemandPeer()
	id, err = pm.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "a replacement inbound connection stays up")
}

func TestPeerManager_OnDemandUnavailable(t *testing.T) {
	archive, ordinary := reconnectAddress("a"), reconnectAddress("b")
	for _, state := range []string{"inbound", "rotated", "cooldown"} {
		t.Run(state, func(t *testing.T) {
			opts := p2p.PeerManagerOptions{
				OnDemandPeers: []p2p.NodeAddress{archive}, MaxConnected: 2, MaxOutgoingConnections: 1,
			}
			if state == "cooldown" {
				opts.DisconnectCooldownPeriod = time.Minute
			}
			pm := reconnectManager(t, opts)
			addAddressToPeerManager(t, pm, ordinary)
			require.NoError(t, pm.Dialed(pm.TryDialNext()))
			require.NoError(t, pm.Accepted(archive.NodeID))
			if state == "rotated" {
				require.True(t, pm.RotatePeer(archive.NodeID))
			}
			if state != "inbound" {
				pm.Disconnected(t.Context(), archive.NodeID)
			}
			require.False(t, pm.RequestOnDemandPeer(ordinary.NodeID))
			id, err := pm.TryEvictNext()
			require.NoError(t, err)
			require.Empty(t, id)
		})
	}
}

func TestPeerManager_OnDemandRenewalBeforeRelease(t *testing.T) {
	archive, ordinary := reconnectAddress("a"), reconnectAddress("b")
	pm := reconnectManager(t, p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{archive}, MaxConnected: 2, MaxOutgoingConnections: 1,
		DisconnectCooldownPeriod: time.Minute,
	})
	addAddressToPeerManager(t, pm, ordinary)
	require.True(t, pm.RequestOnDemandPeer())
	require.Equal(t, archive, pm.TryDialNext())
	require.NoError(t, pm.Dialed(archive))
	pm.Ready(t.Context(), archive.NodeID, nil)
	pm.ReleaseOnDemandPeer()
	require.True(t, pm.RequestOnDemandPeer())
	id, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "reuse the archive before idle eviction starts")
	require.Empty(t, pm.TryDialNext())

	require.True(t, pm.RotatePeer(archive.NodeID))
	pm.ReleaseOnDemandPeer()
	require.True(t, pm.RequestOnDemandPeer())
	id, err = pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, archive.NodeID, id, "renewal must preserve explicit rotation")
}

func TestPeerManager_OnDemandRenewalDuringRelease(t *testing.T) {
	archive, ordinary := reconnectAddress("a"), reconnectAddress("b")
	for _, state := range []string{"temporary", "stored", "explicit eviction"} {
		t.Run(state, func(t *testing.T) {
			pm := reconnectManager(t, p2p.PeerManagerOptions{
				OnDemandPeers: []p2p.NodeAddress{archive}, MaxConnected: 2, MaxOutgoingConnections: 1,
				DisconnectCooldownPeriod: time.Minute,
			})
			if state == "stored" {
				addAddressToPeerManager(t, pm, archive)
			}
			addAddressToPeerManager(t, pm, ordinary)
			require.True(t, pm.RequestOnDemandPeer())
			require.Equal(t, archive, pm.TryDialNext())
			require.NoError(t, pm.Dialed(archive))
			pm.Ready(t.Context(), archive.NodeID, nil)
			pm.ReleaseOnDemandPeer()
			want := archive
			if state == "explicit eviction" {
				pm.EvictPeer(archive.NodeID)
				want = ordinary
			}
			id, err := pm.TryEvictNext()
			require.NoError(t, err)
			require.Equal(t, archive.NodeID, id)
			require.True(t, pm.RequestOnDemandPeer())
			require.Empty(t, pm.TryDialNext())
			pm.Disconnected(t.Context(), id)
			require.Equal(t, want, pm.TryDialNext())
		})
	}
}

func TestPeerManager_OnDemandOverlap(t *testing.T) {
	ctx := t.Context()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	pm, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{a, b},
	})
	require.NoError(t, err)
	pm.RequestOnDemandPeer()
	addr := pm.TryDialNext()
	require.NoError(t, pm.Accepted(addr.NodeID))
	require.Error(t, pm.Dialed(addr))
	require.Empty(t, pm.TryDialNext(), "wait for status when an inbound connection won")
	pm.Disconnected(ctx, addr.NodeID)
	pm.RequestOnDemandPeer()
	addr = pm.TryDialNext()
	require.NoError(t, pm.Dialed(addr))
	pm.Ready(ctx, addr.NodeID, nil)
	require.NoError(t, pm.SetProtectedPeers([]types.NodeID{addr.NodeID}))
	pm.ReleaseOnDemandPeer()
	id, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id, "keep an active quorum connection")
	require.NoError(t, pm.SetProtectedPeers(nil))
	id, err = pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, addr.NodeID, id, "release the archive after quorum protection ends")
}

func TestPeerManager_OnDemandPendingInboundEviction(t *testing.T) {
	archive, ordinary := reconnectAddress("a"), reconnectAddress("b")
	pm := reconnectManager(t, p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{archive}, MaxConnected: 2, MaxOutgoingConnections: 2,
	})
	addAddressToPeerManager(t, pm, ordinary)
	require.NoError(t, pm.Dialed(pm.TryDialNext()))
	inbound := reconnectAddress("c").NodeID
	require.NoError(t, pm.Accepted(inbound))
	pm.EvictPeer(inbound)
	require.True(t, pm.RequestOnDemandPeer(ordinary.NodeID))
	require.Empty(t, pm.TryDialNext())
	id, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, inbound, id)
	require.True(t, pm.RequestOnDemandPeer(ordinary.NodeID))
	require.Empty(t, pm.TryDialNext())
	pm.Disconnected(t.Context(), id)
	require.Equal(t, archive, pm.TryDialNext())
}

func TestPeerManager_OnDemandPendingOutgoingEviction(t *testing.T) {
	for _, state := range []string{"explicit", "protected failover"} {
		t.Run(state, func(t *testing.T) {
			archives := []p2p.NodeAddress{reconnectAddress("a"), reconnectAddress("b")}
			ordinary := reconnectAddress("c")
			pm := reconnectManager(t, p2p.PeerManagerOptions{
				OnDemandPeers: archives, MaxConnected: 3, MaxOutgoingConnections: 2,
			})
			addAddressToPeerManager(t, pm, ordinary)
			require.NoError(t, pm.Dialed(pm.TryDialNext()))
			var leaving p2p.NodeAddress
			if state == "explicit" {
				leaving = reconnectAddress("d")
				addAddressToPeerManager(t, pm, leaving)
				require.NoError(t, pm.Dialed(pm.TryDialNext()))
				pm.EvictPeer(leaving.NodeID)
			} else {
				require.True(t, pm.RequestOnDemandPeer())
				leaving = pm.TryDialNext()
				require.NoError(t, pm.Dialed(leaving))
				pm.Ready(t.Context(), leaving.NodeID, nil)
				require.NoError(t, pm.SetProtectedPeers([]types.NodeID{leaving.NodeID}))
				pm.RequestOnDemandPeer()
				pm.RequestOnDemandPeer()
				require.NoError(t, pm.SetProtectedPeers(nil))
			}
			require.True(t, pm.RequestOnDemandPeer(ordinary.NodeID))
			require.Empty(t, pm.TryDialNext(), "wait for the outgoing slot")
			id, err := pm.TryEvictNext()
			require.NoError(t, err)
			require.Equal(t, leaving.NodeID, id)
			require.True(t, pm.RequestOnDemandPeer(ordinary.NodeID))
			next, err := pm.TryEvictNext()
			require.NoError(t, err)
			require.Empty(t, next, "one outgoing eviction makes enough room")
			pm.Disconnected(t.Context(), id)
			require.Contains(t, archives, pm.TryDialNext())
		})
	}
}

func TestPeerManager_OnDemandProtectedFailover(t *testing.T) {
	ctx := t.Context()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	pm, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{a, b}, MaxConnected: 2, MaxOutgoingConnections: 2,
	})
	require.NoError(t, err)
	pm.RequestOnDemandPeer()
	first := pm.TryDialNext()
	require.NoError(t, pm.Dialed(first))
	pm.Ready(ctx, first.NodeID, nil)
	require.NoError(t, pm.SetProtectedPeers([]types.NodeID{first.NodeID}))
	pm.RequestOnDemandPeer()
	pm.RequestOnDemandPeer()
	second := pm.TryDialNext()
	require.NotEmpty(t, second)
	require.NotEqual(t, first, second)
	require.NoError(t, pm.Dialed(second))
	pm.Ready(ctx, second.NodeID, nil)
	pm.ReleaseOnDemandPeer()
	id, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, second.NodeID, id)
	pm.Disconnected(ctx, id)
	require.Equal(t, p2p.PeerStatusUp, pm.Status(first.NodeID))
	require.NoError(t, pm.SetProtectedPeers(nil))
	id, err = pm.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, first.NodeID, id)
	pm.Disconnected(ctx, id)
	require.Empty(t, pm.Peers())
}

func TestPeerManager_OnDemandReservedSlots(t *testing.T) {
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	pm, err := p2p.NewPeerManager(t.Context(), selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{a}, PersistentPeers: []types.NodeID{b.NodeID},
		MaxConnected: 2, MaxOutgoingConnections: 1,
	})
	require.NoError(t, err)
	var logs bytes.Buffer
	logger, err := log.NewLogger("info", &logs)
	require.NoError(t, err)
	pm.SetLogger(logger)
	addAddressToPeerManager(t, pm, b)
	require.NoError(t, pm.Dialed(pm.TryDialNext()))
	require.False(t, pm.RequestOnDemandPeer(b.NodeID))
	require.Contains(t, logs.String(), "waiting for an outgoing slot")
	id, err := pm.TryEvictNext()
	require.NoError(t, err)
	require.Empty(t, id)
}

func TestPeerManager_OnDemandRetryAfterShortConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	const retry = 10 * time.Millisecond
	pm, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		OnDemandPeers: []p2p.NodeAddress{a}, MinRetryTime: retry, MaxRetryTime: 2 * retry,
	})
	require.NoError(t, err)
	pm.RequestOnDemandPeer()
	require.Equal(t, a, pm.TryDialNext())
	for _, delay := range []time.Duration{retry, 2 * retry, 2 * retry} {
		require.NoError(t, pm.Dialed(a))
		pm.Ready(ctx, a.NodeID, nil)
		start := time.Now()
		pm.Disconnected(ctx, a.NodeID)
		next, err := pm.DialNext(ctx)
		require.NoError(t, err)
		require.Equal(t, a, next)
		require.GreaterOrEqual(t, time.Since(start), delay)
	}
}

func TestPeerManager_OnDemandRestart(t *testing.T) {
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	db := dbm.NewMemDB()
	opts := p2p.PeerManagerOptions{OnDemandPeers: []p2p.NodeAddress{a}, MaxConnected: 1, MaxPeers: 1}
	pm, err := p2p.NewPeerManager(t.Context(), selfID, db, opts)
	require.NoError(t, err)
	pm.RequestOnDemandPeer()
	require.NoError(t, pm.Dialed(pm.TryDialNext()))
	require.Zero(t, pm.PeerRatio(), "temporary archives consume no address-book capacity")
	addAddressToPeerManager(t, pm, b)
	require.Equal(t, []p2p.NodeAddress{b}, pm.Addresses(b.NodeID))
	require.NoError(t, pm.Close())
	opts.OnDemandPeers = append(opts.OnDemandPeers, b)
	restarted, err := p2p.NewPeerManager(t.Context(), selfID, db, opts)
	require.NoError(t, err)
	require.Equal(t, []types.NodeID{b.NodeID}, restarted.Peers())
	require.Equal(t, []p2p.NodeAddress{b}, restarted.Addresses(b.NodeID))
}

func TestPeerManager_DialNext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Add an address. DialNext should return it.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	address, err := peerManager.DialNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a, address)

	// Since there are no more undialed peers, the next call should block
	// until it times out.
	timeoutCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = peerManager.DialNext(timeoutCtx)
	require.Error(t, err)
	require.Equal(t, context.DeadlineExceeded, err)
}

func TestPeerManager_DialNext_Retry(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test in short mode")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	options := p2p.PeerManagerOptions{
		MinRetryTime: 100 * time.Millisecond,
		MaxRetryTime: 500 * time.Millisecond,
	}
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), options)
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)

	// Do five dial retries (six dials total). The retry time should double for
	// each failure. At the forth retry, MaxRetryTime should kick in.
	ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	for i := 0; i <= 6; i++ {
		start := time.Now()
		dial, err := peerManager.DialNext(ctx)
		require.NoError(t, err)
		require.Equal(t, a, dial)
		elapsed := time.Since(start).Round(time.Millisecond)

		fmt.Println(elapsed, options.MinRetryTime)
		switch i {
		case 0:
			require.LessOrEqual(t, elapsed, options.MinRetryTime)
		case 1:
			require.GreaterOrEqual(t, elapsed, options.MinRetryTime)
		case 2:
			require.GreaterOrEqual(t, elapsed, 2*options.MinRetryTime)
		case 3:
			require.GreaterOrEqual(t, elapsed, 3*options.MinRetryTime)
		case 4, 5, 6:
			require.GreaterOrEqual(t, elapsed, 4*options.MinRetryTime)
		default:
			t.Fatal("unexpected retry")
		}
		require.NoError(t, peerManager.DialFailed(ctx, a))
	}
}

func TestPeerManager_DialNext_WakeOnAdd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Spawn a goroutine to add a peer after a delay.
	go func() {
		time.Sleep(200 * time.Millisecond)
		added, err := peerManager.Add(a)
		require.NoError(t, err)
		require.True(t, added)
	}()

	// This will block until peer is added above.
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	dial, err := peerManager.DialNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a, dial)
}

func TestPeerManager_DialNext_WakeOnDialFailed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected: 1,
	})
	require.NoError(t, err)

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	// Add and dial a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)

	// Add b. We shouldn't be able to dial it, due to MaxConnected.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)

	// Spawn a goroutine to fail a's dial attempt.
	sig := make(chan struct{})
	go func() {
		defer close(sig)
		time.Sleep(200 * time.Millisecond)
		require.NoError(t, peerManager.DialFailed(ctx, a))
	}()

	// This should make b available for dialing (not a, retries are disabled).
	opctx, opcancel := context.WithTimeout(ctx, 3*time.Second)
	defer opcancel()
	dial, err = peerManager.DialNext(opctx)
	require.NoError(t, err)
	require.Equal(t, b, dial)
	<-sig
}

func TestPeerManager_DialNext_WakeOnDialFailedRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	options := p2p.PeerManagerOptions{MinRetryTime: 200 * time.Millisecond}
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), options)
	require.NoError(t, err)

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	// Add a, dial it, and mark it a failure. This will start a retry timer.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.DialFailed(ctx, dial))
	failed := time.Now()

	// The retry timer should unblock DialNext and make a available again after
	// the retry time passes.
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	dial, err = peerManager.DialNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a, dial)
	require.GreaterOrEqual(t, time.Since(failed), options.MinRetryTime)
}

func TestPeerManager_DialNext_WakeOnDisconnected(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	err = peerManager.Accepted(a.NodeID)
	require.NoError(t, err)

	dial := peerManager.TryDialNext()
	require.Zero(t, dial)

	dctx, dcancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer dcancel()
	go func() {
		time.Sleep(200 * time.Millisecond)
		peerManager.Disconnected(dctx, a.NodeID)
	}()

	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	dial, err = peerManager.DialNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a, dial)
}

func TestPeerManager_TryDialNext_MaxConnected(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected: 2,
	})
	require.NoError(t, err)

	// Add a and connect to it.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.Dialed(a))

	// Add b and start dialing it.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, b, dial)

	// At this point, adding c will not allow dialing it.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)
}

func TestPeerManager_TryDialNext_MaxConnectedUpgrade(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}
	d := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("d", 40))}
	e := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("e", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores: map[types.NodeID]p2p.PeerScore{
			a.NodeID: p2p.PeerScore(0),
			b.NodeID: p2p.PeerScore(1),
			c.NodeID: p2p.PeerScore(2),
			d.NodeID: p2p.PeerScore(3),
			e.NodeID: p2p.PeerScore(0),
		},
		PersistentPeers:     []types.NodeID{c.NodeID, d.NodeID},
		MaxConnected:        2,
		MaxConnectedUpgrade: 1,
	})
	require.NoError(t, err)

	// Add a and connect to it.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.NoError(t, err)
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.Dialed(a))

	// Add b and start dialing it.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, b, dial)

	// Even though we are at capacity, we should be allowed to dial c for an
	// upgrade of a, since it's higher-scored.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, c, dial)

	// However, since we're using all upgrade slots now, we can't add and dial
	// d, even though it's also higher-scored.
	added, err = peerManager.Add(d)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)

	// We go through with c's upgrade.
	require.NoError(t, peerManager.Dialed(c))

	// Still can't dial d.
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)

	// Now, if we disconnect a, we should be allowed to dial d because we have a
	// free upgrade slot.
	require.Error(t, peerManager.Dialed(d))
	peerManager.Disconnected(ctx, a.NodeID)
	require.NoError(t, peerManager.Dialed(d))

	// However, if we disconnect b (such that only c and d are connected), we
	// should not be allowed to dial e even though there are upgrade slots,
	// because there are no lower-scored nodes that can be upgraded.
	peerManager.Disconnected(ctx, b.NodeID)
	added, err = peerManager.Add(e)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)
}

func TestPeerManager_TryDialNext_UpgradeReservesPeer(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores:          map[types.NodeID]p2p.PeerScore{b.NodeID: p2p.PeerScore(1), c.NodeID: 1},
		MaxConnected:        1,
		MaxConnectedUpgrade: 2,
	})
	require.NoError(t, err)

	// Add a and connect to it.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.Dialed(a))

	// Add b and start dialing it. This will claim a for upgrading.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, b, dial)

	// Adding c and dialing it will fail, because a is the only connected
	// peer that can be upgraded, and b is already trying to upgrade it.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Empty(t, dial)
}

func TestPeerManager_TryDialNext_DialingConnected(t *testing.T) {
	ctx := context.TODO()
	aID := types.NodeID(strings.Repeat("a", 40))
	a := p2p.NodeAddress{Protocol: "memory", NodeID: aID}
	aTCP := p2p.NodeAddress{Protocol: "tcp", NodeID: aID, Hostname: "localhost"}

	bID := types.NodeID(strings.Repeat("b", 40))
	b := p2p.NodeAddress{Protocol: "memory", NodeID: bID}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected: 2,
	})
	require.NoError(t, err)

	// Add a and dial it.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)

	// Adding a's TCP address will not dispense a, since it's already dialing.
	added, err = peerManager.Add(aTCP)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)

	// Marking a as dialed will still not dispense it.
	require.NoError(t, peerManager.Dialed(a))
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)

	// Adding b and accepting a connection from it will not dispense it either.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(bID))
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)
}

func TestPeerManager_TryDialNext_Multiple(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	aID := types.NodeID(strings.Repeat("a", 40))
	bID := types.NodeID(strings.Repeat("b", 40))
	addresses := []p2p.NodeAddress{
		{Protocol: "memory", NodeID: aID},
		{Protocol: "memory", NodeID: bID},
		{Protocol: "tcp", NodeID: aID, Hostname: "127.0.0.1"},
		{Protocol: "tcp", NodeID: bID, Hostname: "::1"},
	}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	for _, address := range addresses {
		added, err := peerManager.Add(address)
		require.NoError(t, err)
		require.True(t, added)
	}

	// All addresses should be dispensed as long as dialing them has failed.
	dial := []p2p.NodeAddress{}
	for range addresses {
		address := peerManager.TryDialNext()
		require.NotZero(t, address)
		require.NoError(t, peerManager.DialFailed(ctx, address))
		dial = append(dial, address)
	}
	require.ElementsMatch(t, dial, addresses)

	address := peerManager.TryDialNext()
	require.Zero(t, address)
}

func TestPeerManager_DialFailed(t *testing.T) {
	ctx := context.TODO()
	// DialFailed is tested through other tests, we'll just check a few basic
	// things here, e.g. reporting unknown addresses.
	aID := types.NodeID(strings.Repeat("a", 40))
	a := p2p.NodeAddress{Protocol: "memory", NodeID: aID}
	bID := types.NodeID(strings.Repeat("b", 40))
	b := p2p.NodeAddress{Protocol: "memory", NodeID: bID}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Dialing and then calling DialFailed with a different address (same
	// NodeID) should unmark as dialing and allow us to dial the other address
	// again, but not register the failed address.
	dial := peerManager.TryDialNext()
	require.NoError(t, err)
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.DialFailed(ctx, p2p.NodeAddress{
		Protocol: "tcp", NodeID: aID, Hostname: "localhost"}))
	require.Equal(t, []p2p.NodeAddress{a}, peerManager.Addresses(aID))

	dial = peerManager.TryDialNext()
	require.Equal(t, a, dial)

	// Calling DialFailed on same address twice should be fine.
	require.NoError(t, peerManager.DialFailed(ctx, a))
	require.NoError(t, peerManager.DialFailed(ctx, a))

	// DialFailed on an unknown peer shouldn't error or add it.
	require.NoError(t, peerManager.DialFailed(ctx, b))
	require.Equal(t, []types.NodeID{aID}, peerManager.Peers())
}

func TestPeerManager_DialFailed_UnreservePeer(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores: map[types.NodeID]p2p.PeerScore{
			b.NodeID: p2p.PeerScore(1),
			c.NodeID: p2p.PeerScore(2),
		},
		MaxConnected:        1,
		MaxConnectedUpgrade: 2,
	})
	require.NoError(t, err)

	// Add a and connect to it.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.Dialed(a))

	// Add b and start dialing it. This will claim a for upgrading.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, b, dial)

	// Adding c and dialing it will fail, even though it could upgrade a and we
	// have free upgrade slots, because a is the only connected peer that can be
	// upgraded and b is already trying to upgrade it.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Empty(t, dial)

	// Failing b's dial will now make c available for dialing.
	require.NoError(t, peerManager.DialFailed(ctx, b))
	dial = peerManager.TryDialNext()
	require.Equal(t, c, dial)
}

func TestPeerManager_Dialed_Connected(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Marking a as dialed twice should error.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)

	require.NoError(t, peerManager.Dialed(a))
	require.Error(t, peerManager.Dialed(a))

	// Accepting a connection from b and then trying to mark it as dialed should fail.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, b, dial)

	require.NoError(t, peerManager.Accepted(b.NodeID))
	require.Error(t, peerManager.Dialed(b))
}

func TestPeerManager_Dialed_Self(t *testing.T) {
	ctx := context.TODO()
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Dialing self should error.
	_, err = peerManager.Add(p2p.NodeAddress{Protocol: "memory", NodeID: selfID})
	require.Error(t, err)
}

func TestPeerManager_Dialed_MaxConnected(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected: 1,
	})
	require.NoError(t, err)

	// Start to dial a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)

	// Marking b as dialed in the meanwhile (even without TryDialNext)
	// should be fine.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(b))

	// Completing the dial for a should now error.
	require.Error(t, peerManager.Dialed(a))
}

func TestPeerManager_Dialed_MaxConnectedUpgrade(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}
	d := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("d", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected:        2,
		MaxConnectedUpgrade: 1,
		PeerScores:          map[types.NodeID]p2p.PeerScore{c.NodeID: p2p.PeerScore(1), d.NodeID: 1},
	})
	require.NoError(t, err)

	// Dialing a and b is fine.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(a))

	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(b))

	// Starting an upgrade of c should be fine.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, c, dial)
	require.NoError(t, peerManager.Dialed(c))

	// Trying to mark d dialed should fail, since there are no more upgrade
	// slots and a/b haven't been evicted yet.
	added, err = peerManager.Add(d)
	require.NoError(t, err)
	require.True(t, added)
	require.Error(t, peerManager.Dialed(d))
}

func TestPeerManager_Dialed_Unknown(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Marking an unknown node as dialed should error.
	require.Error(t, peerManager.Dialed(a))
}

func TestPeerManager_Dialed_Upgrade(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected:        1,
		MaxConnectedUpgrade: 2,
		PeerScores:          map[types.NodeID]p2p.PeerScore{b.NodeID: p2p.PeerScore(1), c.NodeID: 1},
	})
	require.NoError(t, err)

	// Dialing a is fine.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(a))

	// Upgrading it with b should work, since b has a higher score.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, b, dial)
	require.NoError(t, peerManager.Dialed(b))

	// a hasn't been evicted yet, but c shouldn't be allowed to upgrade anyway
	// since it's about to be evicted.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Empty(t, dial)

	// a should now be evicted.
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
}

func TestPeerManager_Dialed_UpgradeEvenLower(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}
	d := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("d", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected:        2,
		MaxConnectedUpgrade: 1,
		PeerScores: map[types.NodeID]p2p.PeerScore{
			a.NodeID: p2p.PeerScore(3),
			b.NodeID: p2p.PeerScore(2),
			c.NodeID: p2p.PeerScore(10),
			d.NodeID: p2p.PeerScore(1),
		},
	})
	require.NoError(t, err)

	// Connect to a and b.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(a))

	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(b))

	// Start an upgrade with c, which should pick b to upgrade (since it
	// has score 2).
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, c, dial)

	// In the meanwhile, a disconnects and d connects. d is even lower-scored
	// than b (1 vs 2), which is currently being upgraded.
	peerManager.Disconnected(ctx, a.NodeID)
	added, err = peerManager.Add(d)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(d.NodeID))

	// Once c completes the upgrade of b, it should instead evict d,
	// since it has en even lower score.
	require.NoError(t, peerManager.Dialed(c))
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, d.NodeID, evict)
}

func TestPeerManager_Dialed_UpgradeNoEvict(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected:        2,
		MaxConnectedUpgrade: 1,
		PeerScores: map[types.NodeID]p2p.PeerScore{
			a.NodeID: p2p.PeerScore(1),
			b.NodeID: p2p.PeerScore(2),
			c.NodeID: p2p.PeerScore(3),
		},
	})
	require.NoError(t, err)

	// Connect to a and b.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(a))

	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(b))

	// Start an upgrade with c, which should pick a to upgrade.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.NoError(t, err)
	require.Equal(t, c, dial)

	// In the meanwhile, b disconnects.
	peerManager.Disconnected(ctx, b.NodeID)

	// Once c completes the upgrade of b, there is no longer a need to
	// evict anything since we're at capacity.
	// since it has en even lower score.
	require.NoError(t, peerManager.Dialed(c))
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)
}

func TestPeerManager_Accepted(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}
	d := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("d", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Accepting a connection from self should error.
	require.Error(t, peerManager.Accepted(selfID))

	// Accepting a connection from a known peer should work.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))

	// Accepting a connection from an already accepted peer should error.
	require.Error(t, peerManager.Accepted(a.NodeID))

	// Accepting a connection from an unknown peer should work and register it.
	require.NoError(t, peerManager.Accepted(b.NodeID))
	require.ElementsMatch(t, []types.NodeID{a.NodeID, b.NodeID}, peerManager.Peers())

	// Accepting a connection from a peer that's being dialed should work, and
	// should cause the dial to fail.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, c, dial)
	require.NoError(t, peerManager.Accepted(c.NodeID))
	require.Error(t, peerManager.Dialed(c))

	// Accepting a connection from a peer that's been dialed should fail.
	added, err = peerManager.Add(d)
	require.NoError(t, err)
	require.True(t, added)
	dial = peerManager.TryDialNext()
	require.Equal(t, d, dial)
	require.NoError(t, peerManager.Dialed(d))
	require.Error(t, peerManager.Accepted(d.NodeID))
}

func TestPeerManager_Accepted_MaxConnected(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected: 2,
	})
	require.NoError(t, err)

	// Connect to a and b.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(a))

	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(b.NodeID))

	// Accepting c should now fail.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	require.Error(t, peerManager.Accepted(c.NodeID))
}

func TestPeerManager_Accepted_MaxConnectedUpgrade(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}
	d := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("d", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores: map[types.NodeID]p2p.PeerScore{
			c.NodeID: p2p.PeerScore(1),
			d.NodeID: p2p.PeerScore(2),
		},
		MaxConnected:        1,
		MaxConnectedUpgrade: 1,
	})
	require.NoError(t, err)

	// Dial a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Dialed(a))

	// Accepting b should fail, since it's not an upgrade over a.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.Error(t, peerManager.Accepted(b.NodeID))

	// Accepting c should work, since it upgrades a.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(c.NodeID))

	// a still hasn't been evicted, so accepting b should still fail.
	_, err = peerManager.Add(b)
	require.NoError(t, err)
	require.Error(t, peerManager.Accepted(b.NodeID))

	// Also, accepting d should fail, since all upgrade slots are full.
	added, err = peerManager.Add(d)
	require.NoError(t, err)
	require.True(t, added)
	require.Error(t, peerManager.Accepted(d.NodeID))
}

func TestPeerManager_Accepted_Upgrade(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores: map[types.NodeID]p2p.PeerScore{
			b.NodeID: p2p.PeerScore(1),
			c.NodeID: p2p.PeerScore(1),
		},
		MaxConnected:        1,
		MaxConnectedUpgrade: 2,
	})
	require.NoError(t, err)

	// Accept a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))

	// Accepting b should work, since it upgrades a.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(b.NodeID))

	// c cannot get accepted, since a has been upgraded by b.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	require.Error(t, peerManager.Accepted(c.NodeID))

	// This should cause a to get evicted.
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
	peerManager.Disconnected(ctx, a.NodeID)

	// c still cannot get accepted, since it's not scored above b.
	require.Error(t, peerManager.Accepted(c.NodeID))
}

func TestPeerManager_Accepted_UpgradeDialing(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}
	c := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("c", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores: map[types.NodeID]p2p.PeerScore{
			b.NodeID: p2p.PeerScore(1),
			c.NodeID: p2p.PeerScore(1),
		},
		MaxConnected:        1,
		MaxConnectedUpgrade: 2,
	})
	require.NoError(t, err)

	// Accept a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))

	// Start dial upgrade from a to b.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, b, dial)

	// a has already been claimed as an upgrade of a, so accepting
	// c should fail since there's noone else to upgrade.
	added, err = peerManager.Add(c)
	require.NoError(t, err)
	require.True(t, added)
	require.Error(t, peerManager.Accepted(c.NodeID))

	// However, if b connects to us while we're also trying to upgrade to it via
	// dialing, then we accept the incoming connection as an upgrade.
	require.NoError(t, peerManager.Accepted(b.NodeID))

	// This should cause a to get evicted, and the dial upgrade to fail.
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
	require.Error(t, peerManager.Dialed(b))
}

// TestPeerManager_Accepted_Timeout ensures that an incoming peer will be evicted after `MaxIncomingConnectionTime`
func TestPeerManager_Accepted_Timeout(t *testing.T) {
	ctx := context.Background()

	// FIXME: maxIncomingTime might require tuning on low-resource runners (eg. github)
	// Feel free to increase it a bit if it fails - it should not affect the test logic
	const maxIncomingTime = 10 * time.Millisecond
	const processingTime = maxIncomingTime / 10

	address := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxIncomingConnectionTime: maxIncomingTime,
		DisconnectCooldownPeriod:  1 * time.Nanosecond,
	})

	require.NoError(t, err)

	// Accepting a connection from a known peer should work.
	added, err := peerManager.Add(address)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(address.NodeID))

	// Initially, no peers are marked for eviction
	evict, err := peerManager.TryEvictNext()
	assert.NoError(t, err)
	assert.Zero(t, evict, "No peer should be evicted")

	// After 1/2 of time, we disconnect and reconnect
	time.Sleep(maxIncomingTime / 2)
	evict, err = peerManager.TryEvictNext()
	assert.NoError(t, err)
	assert.Zero(t, evict, "No peer should be evicted")

	peerManager.Disconnected(ctx, address.NodeID)
	time.Sleep(processingTime)
	require.NoError(t, peerManager.Accepted(address.NodeID))

	// After another 1/2 of time, we still don't expect peer to be evicted
	time.Sleep(maxIncomingTime / 2)
	evict, err = peerManager.TryEvictNext()
	assert.NoError(t, err)
	assert.Zero(t, evict, "Second peer connection was evicted after timeout starting at first connection")

	// But additional 1/2 of time, plus some processing time, should evict the peer
	time.Sleep(maxIncomingTime/2 + processingTime)
	evict, err = peerManager.TryEvictNext()
	assert.NoError(t, err)
	assert.Equal(t, address.NodeID, evict, "No peer should be evicted")
}

func TestPeerManager_Ready(t *testing.T) {
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	sub := peerManager.Subscribe(ctx, "p2p")

	// Connecting to a should still have it as status down.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	require.Equal(t, p2p.PeerStatusDown, peerManager.Status(a.NodeID))

	// Marking a as ready should transition it to PeerStatusUp and send an update.
	connID := peerManager.Ready(ctx, a.NodeID, nil)
	require.Equal(t, p2p.PeerStatusUp, peerManager.Status(a.NodeID))
	require.Equal(t, p2p.PeerUpdate{
		NodeID: a.NodeID,
		Status: p2p.PeerStatusUp,
		ConnID: connID,
	}, <-sub.Updates())

	// Marking an unconnected peer as ready should do nothing.
	added, err = peerManager.Add(b)
	require.NoError(t, err)
	require.True(t, added)
	require.Equal(t, p2p.PeerStatusDown, peerManager.Status(b.NodeID))
	peerManager.Ready(ctx, b.NodeID, nil)
	require.Equal(t, p2p.PeerStatusDown, peerManager.Status(b.NodeID))
	require.Empty(t, sub.Updates())
}

func TestPeerManager_Ready_Channels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pm, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	sub := pm.Subscribe(ctx, "p2p")

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	added, err := pm.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, pm.Accepted(a.NodeID))

	pm.Ready(ctx, a.NodeID, p2p.ChannelIDSet{42: struct{}{}})
	require.NotEmpty(t, sub.Updates())
	update := <-sub.Updates()
	assert.Equal(t, a.NodeID, update.NodeID)
	require.True(t, update.Channels.Contains(42))
	require.False(t, update.Channels.Contains(48))
}

// See TryEvictNext for most tests, this just tests blocking behavior.
func TestPeerManager_EvictNext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Ready(ctx, a.NodeID, nil)

	// Since there are no peers to evict, EvictNext should block until timeout.
	timeoutCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = peerManager.EvictNext(timeoutCtx)
	require.Error(t, err)
	require.Equal(t, context.DeadlineExceeded, err)

	// Erroring the peer will return it from EvictNext().
	peerManager.Errored(a.NodeID, errors.New("foo"))
	evict, err := peerManager.EvictNext(timeoutCtx)
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)

	// Since there are no more peers to evict, the next call should block.
	timeoutCtx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	_, err = peerManager.EvictNext(timeoutCtx)
	require.Error(t, err)
	require.Equal(t, context.DeadlineExceeded, err)
}

func TestPeerManager_EvictNext_WakeOnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Ready(ctx, a.NodeID, nil)

	// Spawn a goroutine to error a peer after a delay.
	go func() {
		time.Sleep(200 * time.Millisecond)
		peerManager.Errored(a.NodeID, errors.New("foo"))
	}()

	// This will block until peer errors above.
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	evict, err := peerManager.EvictNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
}

func TestPeerManager_EvictNext_WakeOnUpgradeDialed(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected:        1,
		MaxConnectedUpgrade: 1,
		PeerScores:          map[types.NodeID]p2p.PeerScore{b.NodeID: p2p.PeerScore(1)},
	})
	require.NoError(t, err)

	// Connect a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Ready(ctx, a.NodeID, nil)

	// Spawn a goroutine to upgrade to b with a delay.
	go func() {
		time.Sleep(200 * time.Millisecond)
		added, err := peerManager.Add(b)
		require.NoError(t, err)
		require.True(t, added)
		dial := peerManager.TryDialNext()
		require.Equal(t, b, dial)
		require.NoError(t, peerManager.Dialed(b))
	}()

	// This will block until peer is upgraded above.
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	evict, err := peerManager.EvictNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
}

func TestPeerManager_EvictNext_WakeOnUpgradeAccepted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}
	b := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("b", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MaxConnected:        1,
		MaxConnectedUpgrade: 1,
		PeerScores: map[types.NodeID]p2p.PeerScore{
			b.NodeID: p2p.PeerScore(1),
		},
	})
	require.NoError(t, err)

	// Connect a.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Ready(ctx, a.NodeID, nil)

	// Spawn a goroutine to upgrade b with a delay.
	go func() {
		time.Sleep(200 * time.Millisecond)
		require.NoError(t, peerManager.Accepted(b.NodeID))
	}()

	// This will block until peer is upgraded above.
	ctx, cancel = context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	evict, err := peerManager.EvictNext(ctx)
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
}
func TestPeerManager_TryEvictNext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)

	// Nothing is evicted with no peers connected.
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)

	// Connecting to a won't evict anything either.
	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Ready(ctx, a.NodeID, nil)

	// But if a errors it should be evicted.
	peerManager.Errored(a.NodeID, errors.New("foo"))
	evict, err = peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)

	// While a is being evicted (before disconnect), it shouldn't get evicted again.
	evict, err = peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)

	peerManager.Errored(a.NodeID, errors.New("foo"))
	evict, err = peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)
}

func TestPeerManager_Disconnected(t *testing.T) {
	ctx := context.TODO()
	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sub := peerManager.Subscribe(ctx, "p2p")

	// Disconnecting an unknown peer does nothing.
	peerManager.Disconnected(ctx, a.NodeID)
	require.Empty(t, peerManager.Peers())
	require.Empty(t, sub.Updates())

	// Disconnecting an accepted non-ready peer does not send a status update.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Disconnected(ctx, a.NodeID)
	require.Empty(t, sub.Updates())

	// Disconnecting a ready peer sends a status update.
	_, err = peerManager.Add(a)
	require.NoError(t, err)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	connID := peerManager.Ready(ctx, a.NodeID, nil)
	require.Equal(t, p2p.PeerStatusUp, peerManager.Status(a.NodeID))
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{
		NodeID: a.NodeID,
		Status: p2p.PeerStatusUp,
		ConnID: connID,
	}, <-sub.Updates())

	peerManager.Disconnected(ctx, a.NodeID)
	require.Equal(t, p2p.PeerStatusDown, peerManager.Status(a.NodeID))
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{
		NodeID: a.NodeID,
		Status: p2p.PeerStatusDown,
	}, <-sub.Updates())

	// Disconnecting a dialing peer does not unmark it as dialing, to avoid
	// dialing it multiple times in parallel.
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)

	peerManager.Disconnected(ctx, a.NodeID)
	dial = peerManager.TryDialNext()
	require.Zero(t, dial)
}

// TestPeerManager_Broadcast_BenignCtxExpiry verifies that Ready and Disconnected
// do NOT panic when the broadcast aborts because the caller's context expired.
// A canceled context makes broadcast return context.Canceled, which is benign
// (nothing was delivered) and must be treated as a normal skip, not a deadlock.
func TestPeerManager_Broadcast_BenignCtxExpiry(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// A subscriber that never drains its channel.
	sub := peerManager.Subscribe(ctx, "p2p")

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))

	// Fill the subscription buffer exactly to capacity with non-blocking buffered
	// sends. Derive the capacity from the actual channel rather than hard-coding it;
	// Accepted does not broadcast, so capacity-many Ready calls fill the channel.
	for i := 0; i < cap(sub.Updates()); i++ {
		peerManager.Ready(ctx, a.NodeID, nil)
	}

	// With the buffer full, a further broadcast would block on the channel send.
	// Use an already-canceled context so broadcast's select takes the ctx.Done()
	// branch immediately, returning context.Canceled — a benign skip, not a panic.
	bctx, bcancel := context.WithCancel(ctx)
	bcancel()
	require.NotPanics(t, func() { peerManager.Ready(bctx, a.NodeID, nil) })
	require.NotPanics(t, func() { peerManager.Disconnected(bctx, a.NodeID) })
}

// TestErrBroadcastDeadlock_IsMatchable verifies the sentinel is errors.Is-able
// so the deadlock guards key off it rather than a fragile string match.
func TestErrBroadcastDeadlock_IsMatchable(t *testing.T) {
	wrapped := fmt.Errorf("%w: extra context", p2p.ErrBroadcastDeadlock)
	require.ErrorIs(t, wrapped, p2p.ErrBroadcastDeadlock)
	require.NotErrorIs(t, context.DeadlineExceeded, p2p.ErrBroadcastDeadlock)
}

func TestPeerManager_Errored(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// Erroring an unknown peer does nothing.
	peerManager.Errored(a.NodeID, errors.New("foo"))
	require.Empty(t, peerManager.Peers())
	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)

	// Erroring a known peer does nothing, and won't evict it later,
	// even when it connects.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	peerManager.Errored(a.NodeID, errors.New("foo"))
	evict, err = peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)

	require.NoError(t, peerManager.Accepted(a.NodeID))
	peerManager.Ready(ctx, a.NodeID, nil)
	evict, err = peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Zero(t, evict)

	// However, erroring once connected will evict it.
	peerManager.Errored(a.NodeID, errors.New("foo"))
	evict, err = peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)
}

func TestPeerManager_Subscribe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	// This tests all subscription events for full peer lifecycles.
	sub := peerManager.Subscribe(ctx, "p2p")

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.Empty(t, sub.Updates())

	// Inbound connection.
	require.NoError(t, peerManager.Accepted(a.NodeID))
	require.Empty(t, sub.Updates())

	connID := peerManager.Ready(ctx, a.NodeID, nil)
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusUp, ConnID: connID}, <-sub.Updates())

	peerManager.Disconnected(ctx, a.NodeID)
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusDown}, <-sub.Updates())

	// Outbound connection with peer error and eviction.
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.Empty(t, sub.Updates())

	require.NoError(t, peerManager.Dialed(a))
	require.Empty(t, sub.Updates())

	connID = peerManager.Ready(ctx, a.NodeID, nil)
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusUp, ConnID: connID}, <-sub.Updates())

	peerManager.Errored(a.NodeID, errors.New("foo"))
	require.Empty(t, sub.Updates())

	evict, err := peerManager.TryEvictNext()
	require.NoError(t, err)
	require.Equal(t, a.NodeID, evict)

	peerManager.Disconnected(ctx, a.NodeID)
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusDown}, <-sub.Updates())

	// Outbound connection with dial failure.
	dial = peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.Empty(t, sub.Updates())

	require.NoError(t, peerManager.DialFailed(ctx, a))
	require.Empty(t, sub.Updates())
}

func TestPeerManager_Subscribe_Close(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	sub := peerManager.Subscribe(ctx, "p2p")

	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	require.Empty(t, sub.Updates())

	connID := peerManager.Ready(ctx, a.NodeID, nil)
	require.NotEmpty(t, sub.Updates())
	require.Equal(t, p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusUp, ConnID: connID}, <-sub.Updates())

	// Closing the subscription should not send us the disconnected update.
	cancel()
	time.Sleep(50 * time.Millisecond)
	peerManager.Disconnected(ctx, a.NodeID)
	require.Empty(t, sub.Updates())
}

func TestPeerManager_Subscribe_Broadcast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t.Cleanup(leaktest.Check(t))

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)

	s2ctx, s2cancel := context.WithCancel(ctx)
	defer s2cancel()

	s1 := peerManager.Subscribe(ctx, "p2p")
	s2 := peerManager.Subscribe(s2ctx, "p2p")
	s3 := peerManager.Subscribe(ctx, "p2p")

	// Connecting to a peer should send updates on all subscriptions.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	require.NoError(t, peerManager.Accepted(a.NodeID))
	connID := peerManager.Ready(ctx, a.NodeID, nil)

	expectUp := p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusUp, ConnID: connID}
	require.NotEmpty(t, s1)
	require.Equal(t, expectUp, <-s1.Updates())
	require.NotEmpty(t, s2)
	require.Equal(t, expectUp, <-s2.Updates())
	require.NotEmpty(t, s3)
	require.Equal(t, expectUp, <-s3.Updates())

	// We now close s2. Disconnecting the peer should only send updates
	// on s1 and s3.
	s2cancel()
	time.Sleep(250 * time.Millisecond) // give the thread a chance to exit
	peerManager.Disconnected(ctx, a.NodeID)

	expectDown := p2p.PeerUpdate{NodeID: a.NodeID, Status: p2p.PeerStatusDown}
	require.NotEmpty(t, s1)
	require.Equal(t, expectDown, <-s1.Updates())
	require.Empty(t, s2.Updates())
	require.NotEmpty(t, s3)
	require.Equal(t, expectDown, <-s3.Updates())
}

func TestPeerManager_Close(t *testing.T) {
	// leaktest will check that spawned goroutines are closed.
	t.Cleanup(leaktest.CheckTimeout(t, 1*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a := p2p.NodeAddress{Protocol: "memory", NodeID: types.NodeID(strings.Repeat("a", 40))}

	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		MinRetryTime: 10 * time.Second,
	})
	require.NoError(t, err)

	// This subscription isn't closed, but PeerManager.Close()
	// should reap the spawned goroutine.
	_ = peerManager.Subscribe(ctx, "p2p")

	// This dial failure will start a retry timer for 10 seconds, which
	// should be reaped.
	added, err := peerManager.Add(a)
	require.NoError(t, err)
	require.True(t, added)
	dial := peerManager.TryDialNext()
	require.Equal(t, a, dial)
	require.NoError(t, peerManager.DialFailed(ctx, a))
}

func TestPeerManager_Advertise(t *testing.T) {
	aID := types.NodeID(strings.Repeat("a", 40))
	aTCP := p2p.NodeAddress{Protocol: "tcp", NodeID: aID, Hostname: "127.0.0.1", Port: 26657, Path: "/path"}
	aMem := p2p.NodeAddress{Protocol: "memory", NodeID: aID}

	bID := types.NodeID(strings.Repeat("b", 40))
	bTCP := p2p.NodeAddress{Protocol: "tcp", NodeID: bID, Hostname: "b10c::1", Port: 26657, Path: "/path"}
	bMem := p2p.NodeAddress{Protocol: "memory", NodeID: bID}

	cID := types.NodeID(strings.Repeat("c", 40))
	cTCP := p2p.NodeAddress{Protocol: "tcp", NodeID: cID, Hostname: "host.domain", Port: 80}
	cMem := p2p.NodeAddress{Protocol: "memory", NodeID: cID}

	dID := types.NodeID(strings.Repeat("d", 40))

	// Create an initial peer manager and add the peers.
	ctx := context.TODO()
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		PeerScores: map[types.NodeID]p2p.PeerScore{aID: 3, bID: 2, cID: 1},
	})
	require.NoError(t, err)

	addAddressToPeerManager(t, peerManager, aTCP)
	addAddressToPeerManager(t, peerManager, aMem)
	addAddressToPeerManager(t, peerManager, bTCP)
	addAddressToPeerManager(t, peerManager, bMem)
	addAddressToPeerManager(t, peerManager, cTCP)
	addAddressToPeerManager(t, peerManager, cMem)

	require.Len(t, peerManager.Advertise(dID, 100), 6)
	// d should get all addresses.
	require.ElementsMatch(t, []p2p.NodeAddress{
		aTCP, aMem, bTCP, bMem, cTCP, cMem,
	}, peerManager.Advertise(dID, 100))

	// a should not get its own addresses.
	require.ElementsMatch(t, []p2p.NodeAddress{
		bTCP, bMem, cTCP, cMem,
	}, peerManager.Advertise(aID, 100))

	// Asking for 0 addresses should return, well, 0.
	require.Empty(t, peerManager.Advertise(aID, 0))

	// Asking for 2 addresses should get two addresses
	// the content of the list when there are two
	addrs := peerManager.Advertise(dID, 2)
	require.Len(t, addrs, 2)
	for _, addr := range addrs {
		if dID == addr.NodeID {
			t.Fatal("never advertise self")
		}
		if cID == addr.NodeID {
			t.Fatal("should not have returned the lowest ranked peer")
		}
	}
}

func TestPeerManager_Advertise_Self(t *testing.T) {
	ctx := context.TODO()
	dID := types.NodeID(strings.Repeat("d", 40))

	self := p2p.NodeAddress{Protocol: "tcp", NodeID: selfID, Hostname: "2001:db8::1", Port: 26657}

	// Create a peer manager with SelfAddress defined.
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		SelfAddress: self,
	})
	require.NoError(t, err)

	// peer manager should always advertise its SelfAddress.
	require.ElementsMatch(t, []p2p.NodeAddress{
		self,
	}, peerManager.Advertise(dID, 100))
}

func TestPeerManager_Advertise_None(t *testing.T) {
	ctx := context.TODO()
	requestorID := types.NodeID(strings.Repeat("a", 40))
	requestorTCP := p2p.NodeAddress{Protocol: "tcp", NodeID: requestorID, Hostname: "127.0.0.1", Port: 26657, Path: "/path"}

	// Create a peer manager
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)
	peerManager.SetLogger(log.NewTestingLogger(t))

	// self address not defined, so we are not advertising anything
	require.Empty(t, peerManager.Advertise(requestorID, 100))

	// add requestor address, but don't advertise
	addAddressToPeerManager(t, peerManager, requestorTCP)
	require.Empty(t, peerManager.Advertise(requestorID, 100))
}

func TestPeerManager_Advertise_SelfAndOthers(t *testing.T) {
	ctx := context.TODO()

	aID := types.NodeID(strings.Repeat("a", 40))
	aTCP := p2p.NodeAddress{Protocol: "tcp", NodeID: aID, Hostname: "127.0.0.1", Port: 26657, Path: "/path"}
	aMem := p2p.NodeAddress{Protocol: "memory", NodeID: aID}

	requesterID := types.NodeID(strings.Repeat("d", 40))

	self := p2p.NodeAddress{Protocol: "tcp", NodeID: selfID, Hostname: "2001:db8::1", Port: 26657}

	// Create a peer manager with SelfAddress defined.
	peerManager, err := p2p.NewPeerManager(ctx, selfID, dbm.NewMemDB(), p2p.PeerManagerOptions{
		SelfAddress: self,
	})
	require.NoError(t, err)

	addAddressToPeerManager(t, peerManager, aTCP)
	addAddressToPeerManager(t, peerManager, aMem)

	adv2 := peerManager.Advertise(requesterID, 2)
	assert.Len(t, adv2, 2)

	adv3 := peerManager.Advertise(requesterID, 3)
	assert.Len(t, adv3, 3)

	adv100 := peerManager.Advertise(requesterID, 100)
	assert.Len(t, adv100, 3)
}

func addAddressToPeerManager(t *testing.T, pm *p2p.PeerManager, addr p2p.NodeAddress) {
	added, err := pm.Add(addr)
	require.True(t, added)
	require.NoError(t, err)
}
