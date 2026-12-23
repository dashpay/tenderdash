package http

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	tmquery "github.com/dashpay/tenderdash/internal/pubsub/query"
)

// The node accepts a query of exactly 512 bytes, so an equivalent live spelling
// of that length owns the upstream subscription and keeps it.
func TestOrphanCleanupKeepsLiveQueryAtLengthLimit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const forgotten = "tm.event = 'NewBlock'"
	live := forgotten + strings.Repeat(" ", 512-len(forgotten))
	require.Len(t, live, 512)
	canonical, err := tmquery.New(live)
	require.NoError(t, err)

	w, upstream, resubscribed, release := forgetDuringResubscribe(ctx, t, forgotten, live)
	release()
	reqs, state := settleResubscribe(ctx, t, w, upstream, resubscribed)
	require.NotContains(t, reqs, "unsubscribe "+forgotten)
	require.True(t, state[canonical.String()], "the live stream was removed; requests: %q", reqs)
}
