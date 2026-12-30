package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// acquireAsync starts an acquire and reports when it returns.
func acquireAsync(s *runSlots, ctx context.Context, fixRun bool) (got chan func(), failed chan error, waited chan struct{}) {
	got, failed, waited = make(chan func(), 1), make(chan error, 1), make(chan struct{}, 1)
	go func() {
		release, err := s.acquire(ctx, fixRun, func() { waited <- struct{}{} })
		if err != nil {
			failed <- err
			return
		}
		got <- release
	}()
	return got, failed, waited
}

func mustNotReturn(t *testing.T, got chan func(), msg string) {
	t.Helper()
	select {
	case <-got:
		t.Fatal(msg)
	case <-time.After(100 * time.Millisecond):
	}
}

func mustReturn(t *testing.T, got chan func(), msg string) func() {
	t.Helper()
	select {
	case release := <-got:
		return release
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
		return nil
	}
}

func TestRunSlots_OneFixAtATime_ReadOnlyRunsAreNotBlockedByIt(t *testing.T) {
	s := newRunSlots(3, 1)
	ctx := context.Background()

	releaseFix, err := s.acquire(ctx, true, func() { t.Fatal("the first fix must not wait") })
	require.NoError(t, err)

	secondFix, _, waited := acquireAsync(s, ctx, true)
	mustNotReturn(t, secondFix, "a second fix must wait for the first")
	<-waited

	releaseExplore, err := s.acquire(ctx, false, func() { t.Fatal("a read-only run must not wait behind a fix") })
	require.NoError(t, err)

	releaseFix()
	release2 := mustReturn(t, secondFix, "the waiting fix starts when the first ends")
	release2()
	releaseExplore()
}

func TestRunSlots_SharedCapCoversEveryRun(t *testing.T) {
	s := newRunSlots(2, 1)
	ctx := context.Background()
	r1, err := s.acquire(ctx, false, nil)
	require.NoError(t, err)
	r2, err := s.acquire(ctx, true, nil)
	require.NoError(t, err)

	third, _, _ := acquireAsync(s, ctx, false)
	mustNotReturn(t, third, "a third run waits while two run")
	r1()
	mustReturn(t, third, "it starts when one ends")()
	r2()
}

// A fix waiting for its own slot holds no shared slot, and a cancelled wait
// gives back what it took.
func TestRunSlots_CancelledWaitReturnsItsSlots(t *testing.T) {
	s := newRunSlots(2, 1)
	releaseFix, err := s.acquire(context.Background(), true, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	waiting, failed, _ := acquireAsync(s, ctx, true)
	mustNotReturn(t, waiting, "second fix waits")
	cancel()
	select {
	case err := <-failed:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("a cancelled wait must return")
	}

	r, err := s.acquire(context.Background(), false, func() { t.Fatal("the shared slot the cancelled fix never ran in must be free") })
	require.NoError(t, err)
	r()
	releaseFix()

	r, err = s.acquire(context.Background(), true, func() { t.Fatal("the fix slot is free again") })
	require.NoError(t, err)
	r()
}

func TestRunSlots_NoLimitAndNil(t *testing.T) {
	for _, s := range []*runSlots{nil, newRunSlots(0, 0)} {
		for i := 0; i < 10; i++ {
			_, err := s.acquire(context.Background(), true, func() { t.Fatal("no limit never waits") })
			require.NoError(t, err)
		}
	}
}

func TestIsFixRun(t *testing.T) {
	cases := []struct {
		name string
		req  AgenticAnalyzeRequest
		want bool
	}{
		{"follow-up", AgenticAnalyzeRequest{Followup: true}, true},
		{"fix mode", AgenticAnalyzeRequest{Mode: "fix"}, true},
		{"explore mode", AgenticAnalyzeRequest{Mode: "explore"}, false},
		{"explore even with raise_pr", AgenticAnalyzeRequest{Mode: "explore", RaisePR: true}, false},
		{"unset mode falls back to raise_pr", AgenticAnalyzeRequest{RaisePR: true}, true},
		{"unset mode, no raise_pr", AgenticAnalyzeRequest{}, false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, isFixRun(c.req), c.name)
	}
}

func TestRunSlots_AlreadyCancelledRunDoesNotStart(t *testing.T) {
	s := newRunSlots(3, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := s.acquire(ctx, true, nil)
	require.ErrorIs(t, err, context.Canceled)

	r, err := s.acquire(context.Background(), true, func() { t.Fatal("the cancelled run took no slot") })
	require.NoError(t, err)
	r()
}
