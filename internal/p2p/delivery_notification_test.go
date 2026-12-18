package p2p

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/types"
)

func TestCompletePeerDeliveriesReleasesPendingWaiters(t *testing.T) {
	peerID := types.NodeID("0102030405060708090a0b0c0d0e0f1011121314")
	router := &Router{}
	envelopes := []*Envelope{{}, {}}
	done := make([]<-chan struct{}, len(envelopes))
	for i, envelope := range envelopes {
		done[i] = envelope.EnableDeliveryNotification()
		router.trackDelivery(peerID, envelope)
	}

	router.completePeerDeliveries(peerID)
	for _, delivered := range done {
		select {
		case <-delivered:
		case <-time.After(time.Second):
			t.Fatal("peer shutdown did not release a pending delivery")
		}
	}
	require.Empty(t, router.deliveries)
}

func TestDeliveryProgressIsCoalesced(t *testing.T) {
	envelope := &Envelope{}
	envelope.EnableDeliveryNotification()
	envelope.NotifyDeliveryProgress()
	envelope.NotifyDeliveryProgress()

	select {
	case <-envelope.DeliveryProgress():
	default:
		t.Fatal("delivery progress was not reported")
	}
	select {
	case <-envelope.DeliveryProgress():
		t.Fatal("duplicate progress notification was not coalesced")
	default:
	}
}
