package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

type fakeClient struct {
	client.Client
	closed bool
}

func (f *fakeClient) Close() { f.closed = true }

func TestWaitForTemporalRetriesDialAndReadiness(t *testing.T) {
	dials := 0
	var made []*fakeClient
	dial := func() (client.Client, error) {
		dials++
		if dials < 3 {
			return nil, errors.New("connection refused")
		}
		c := &fakeClient{}
		made = append(made, c)
		return c, nil
	}
	checks := 0
	ready := func(context.Context, client.Client) error {
		checks++
		if checks < 2 {
			return errors.New("namespace default is not found")
		}
		return nil
	}

	got, err := waitForTemporal(time.Second, time.Millisecond, dial, ready)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if dials != 4 || len(made) != 2 {
		t.Fatalf("dials = %d, clients = %d; want 4 dials and 2 clients", dials, len(made))
	}
	if !made[0].closed {
		t.Error("client that failed the readiness check was not closed")
	}
	if got != made[1] || made[1].closed {
		t.Error("did not return the open client that passed the readiness check")
	}
}

func TestWaitForTemporalGivesUpAtDeadline(t *testing.T) {
	want := errors.New("connection refused")
	dial := func() (client.Client, error) { return nil, want }
	ready := func(context.Context, client.Client) error { return nil }

	start := time.Now()
	_, err := waitForTemporal(50*time.Millisecond, time.Millisecond, dial, ready)
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waited %v, want about 50ms", elapsed)
	}
}

func TestNotReadyYet(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{serviceerror.NewNamespaceNotFound("default"), true},
		{serviceerror.NewUnavailable("starting"), true},
		{context.DeadlineExceeded, true},
		{serviceerror.NewPermissionDenied("no describe", ""), false},
		{serviceerror.NewUnimplemented("no describe"), false},
	} {
		if got := notReadyYet(tc.err); got != tc.want {
			t.Errorf("notReadyYet(%T) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
