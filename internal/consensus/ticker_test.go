package consensus

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	cstypes "github.com/dashpay/tenderdash/internal/consensus/types"
	"github.com/dashpay/tenderdash/libs/log"
)

func TestScheduleTimeoutDoesNotBlockAfterShutdown(t *testing.T) {
	ticker := NewTimeoutTicker(log.NewNopLogger()).(*timeoutTicker)
	require.NoError(t, ticker.Start(context.Background()))
	ticker.Stop()
	ticker.Wait()
	for range cap(ticker.tickChan) {
		ticker.tickChan <- timeoutInfo{}
	}
	done := make(chan struct{})
	go func() { ticker.ScheduleTimeout(timeoutInfo{}); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timeout scheduling blocked after ticker shutdown")
	}
}

func TestTickerTakesALaterWaitOfTheNewRoundStepOnly(t *testing.T) {
	for _, tc := range []struct {
		step  cstypes.RoundStepType
		first time.Duration
		again bool
	}{
		{cstypes.RoundStepNewRound, time.Millisecond, true},
		{cstypes.RoundStepNewRound, time.Hour, true},
		{cstypes.RoundStepPropose, time.Millisecond, false},
	} {
		t.Run(fmt.Sprintf("%v after %v", tc.step, tc.first), func(t *testing.T) {
			ticker := NewTimeoutTicker(log.NewNopLogger())
			require.NoError(t, ticker.Start(context.Background()))
			defer ticker.Stop()
			ticker.ScheduleTimeout(timeoutInfo{tc.first, 2, 0, tc.step})
			if tc.first < time.Second {
				<-ticker.Chan()
			}
			ticker.ScheduleTimeout(timeoutInfo{2 * time.Millisecond, 2, 0, tc.step})
			select {
			case ti := <-ticker.Chan():
				require.True(t, tc.again, "%v", ti)
			case <-time.After(300 * time.Millisecond):
				require.False(t, tc.again)
			}
		})
	}
}
