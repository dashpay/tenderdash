package local

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/pubsub"
	"github.com/dashpay/tenderdash/internal/pubsub/query"
	"github.com/dashpay/tenderdash/libs/log"
	"github.com/dashpay/tenderdash/types"
)

// A subscription whose context ends while its removal waits for the event bus
// must not come back once the removal has run.
func TestSubscriptionEndedByContextStaysRemoved(t *testing.T) {
	const subscriber, query = "peer:1", "tm.event = 'NewBlock'"
	bus := eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, bus.Start(context.Background()))
	t.Cleanup(func() { bus.Stop(); bus.Wait() })
	c := &Local{EventBus: bus, Logger: log.NewNopLogger()}

	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := c.Subscribe(subCtx, subscriber, query)
	require.NoError(t, err)

	// An observer still handling an event holds the bus, as indexing does.
	observing := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, bus.Observe(context.Background(), func(pubsub.Message) error {
		close(observing)
		<-release
		return nil
	}))
	require.NoError(t, bus.PublishEventNewBlock(types.EventDataNewBlock{}))
	<-observing

	removed := make(chan error, 1)
	go func() { removed <- c.Unsubscribe(context.Background(), subscriber, query) }()
	time.Sleep(100 * time.Millisecond) // let the removal queue for the bus first
	cancel()
	time.Sleep(100 * time.Millisecond) // let the ended subscription react
	close(release)
	require.NoError(t, <-removed)

	require.Never(t, func() bool { return bus.NumClientSubscriptions(subscriber) != 0 },
		500*time.Millisecond, 10*time.Millisecond, "the removed subscription came back")
	_, err = c.Subscribe(context.Background(), subscriber, query)
	require.NoError(t, err)
}

// A resubscription whose context ends while it waits for the event bus must
// not stay on the bus: a removal that ran in the meantime would be undone.
func TestResubscribeEndedWhileWaitingLeavesNoSubscription(t *testing.T) {
	const subscriber = "peer:1"
	bus := eventbus.NewDefault(log.NewNopLogger())
	require.NoError(t, bus.Start(context.Background()))
	t.Cleanup(func() { bus.Stop(); bus.Wait() })
	c := &Local{EventBus: bus, Logger: log.NewNopLogger()}
	q, err := query.New("tm.event = 'NewBlock'")
	require.NoError(t, err)

	// An observer still handling an event holds the bus, as indexing does.
	observing := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, bus.Observe(context.Background(), func(pubsub.Message) error {
		close(observing)
		<-release
		return nil
	}))
	require.NoError(t, bus.PublishEventNewBlock(types.EventDataNewBlock{}))
	<-observing

	subCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan eventbus.Subscription, 1)
	go func() {
		result <- c.resubscribe(subCtx, pubsub.SubscribeArgs{ClientID: subscriber, Query: q, Limit: 1})
	}()
	time.Sleep(100 * time.Millisecond) // let the resubscription queue for the bus
	cancel()
	close(release)

	require.Nil(t, <-result)
	require.Zero(t, bus.NumClientSubscriptions(subscriber))
}
