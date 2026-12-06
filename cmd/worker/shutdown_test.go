package main

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestShutdownBudgetIncludesCleanupAfterDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		release := make(chan struct{})
		defer close(release)
		const budget = 25 * time.Second
		start := time.Now()
		err := runWithShutdownBudget(ctx, budget, func(ctx context.Context, _ context.CancelFunc) error {
			defer func() { <-release }()
			cancel()
			<-ctx.Done()
			time.Sleep(15 * time.Second)
			return nil
		})
		require.ErrorIs(t, err, errShutdownBudget)
		require.Equal(t, budget, time.Since(start))
	})
}

func TestShutdownReturnsAfterCleanDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		want := errors.New("consumer dropped")
		start := time.Now()
		err := runWithShutdownBudget(t.Context(), 25*time.Second, func(ctx context.Context, stop context.CancelFunc) error {
			stop()
			<-ctx.Done()
			time.Sleep(time.Second)
			return want
		})
		require.ErrorIs(t, err, want)
		require.Equal(t, time.Second, time.Since(start))
	})
}
