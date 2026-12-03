package local

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dashpay/tenderdash/internal/eventbus"
	"github.com/dashpay/tenderdash/internal/pubsub"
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
