package p2p_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/config"
	"github.com/dashpay/tenderdash/internal/evidence"
	tmsync "github.com/dashpay/tenderdash/internal/libs/sync"
	"github.com/dashpay/tenderdash/internal/p2p"
	"github.com/dashpay/tenderdash/internal/p2p/conn"
	"github.com/dashpay/tenderdash/internal/p2p/pex"
	dbm "github.com/dashpay/tenderdash/libs/db"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// TestStockChannelsHaveRecvQueueBytes opens every channel a node registers and
// checks that the router gives each one an inbound byte cap.
func TestStockChannelsHaveRecvQueueBytes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	stock := p2p.ChannelDescriptors(config.TestConfig())
	descs := make([]*p2p.ChannelDescriptor, 0, len(stock)+2)
	descs = append(descs, evidence.GetChannelDescriptor(), pex.ChannelDescriptor())
	for _, desc := range stock {
		descs = append(descs, desc)
	}
	require.Len(t, descs, 13)

	peerManager, err := p2p.NewPeerManager(ctx, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", dbm.NewMemDB(), p2p.PeerManagerOptions{})
	require.NoError(t, err)
	transport := p2p.NewMConnTransport(log.NewNopLogger(), conn.DefaultMConnConfig(), nil, p2p.MConnTransportOptions{})
	router, err := p2p.NewRouter(log.NewNopLogger(), p2p.NopMetrics(), nil, peerManager,
		func() *types.NodeInfo { return &types.NodeInfo{Channels: tmsync.NewConcurrentSlice[uint16]()} },
		transport, &p2p.Endpoint{Protocol: p2p.MConnProtocol, IP: net.IPv4(127, 0, 0, 1)},
		p2p.RouterOptions{QueueType: "simple-priority"})
	require.NoError(t, err)
	require.NoError(t, router.Start(ctx))
	t.Cleanup(func() { router.Stop(); router.Wait() })

	for _, desc := range descs {
		_, err := router.OpenChannel(ctx, desc)
		require.NoError(t, err, desc.Name)
		require.Positive(t, router.RecvQueueBytesLimit(desc.ID), "channel %s has no inbound byte cap", desc.Name)
	}
}
