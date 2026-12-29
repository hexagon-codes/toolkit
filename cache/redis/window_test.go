package redis

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func newFixedWindowTest(t *testing.T) (*FixedWindow, *redis.Client, func(time.Time)) {
	t.Helper()
	mr, client := setupRedis(t)
	t.Cleanup(mr.Close)
	concrete, ok := client.(*redis.Client)
	if !ok {
		t.Fatalf("client type = %T, want *redis.Client", client)
	}
	t.Cleanup(func() { _ = concrete.Close() })

	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	mr.SetTime(start)
	window := &FixedWindow{
		Key:     "quota:key",
		Marker:  "quota:marker",
		Epoch:   "epoch-1",
		Start:   start,
		End:     start.Add(time.Minute),
		Maximum: 2,
	}
	return window, concrete, mr.SetTime
}

func TestFixedWindowRestoreAndRead(t *testing.T) {
	window, client, setTime := newFixedWindowTest(t)
	ctx := context.Background()

	if err := window.Restore(ctx, client, 0, "basis-1", true); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	state, err := window.Read(ctx, client, false)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if !state.Allowed || state.Used != 0 || !state.RetryAt.Equal(window.End) {
		t.Fatalf("initial state = %+v", state)
	}
	for i := uint64(1); i <= window.Maximum; i++ {
		state, err = window.Read(ctx, client, true)
		if err != nil {
			t.Fatalf("consume #%d error = %v", i, err)
		}
		if !state.Allowed || state.Used != i {
			t.Fatalf("consume #%d state = %+v", i, state)
		}
	}
	state, err = window.Read(ctx, client, true)
	if err != nil {
		t.Fatalf("over-limit Read() error = %v", err)
	}
	if state.Allowed || state.Used != window.Maximum {
		t.Fatalf("over-limit state = %+v", state)
	}

	setTime(window.End)
	if _, err := window.Read(ctx, client, false); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("expired Read() error = %v, want ErrWindowContinuity", err)
	}
}

func TestFixedWindowRestoreAndReadConflicts(t *testing.T) {
	window, client, setTime := newFixedWindowTest(t)
	ctx := context.Background()

	if err := window.Restore(ctx, client, 1, "basis-1", true); err != nil {
		t.Fatalf("Restore() error = %v", err)
	}
	if err := window.Restore(ctx, client, 1, "basis-1", true); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("duplicate Restore() error = %v, want ErrWindowConflict", err)
	}

	conflicting := *window
	conflicting.Maximum = window.Maximum + 1
	if _, err := conflicting.Read(ctx, client, false); !errors.Is(err, ErrWindowConflict) {
		t.Fatalf("limit conflict Read() error = %v, want ErrWindowConflict", err)
	}
	conflicting = *window
	conflicting.Epoch = "epoch-2"
	if _, err := conflicting.Read(ctx, client, false); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("epoch conflict Read() error = %v, want ErrWindowContinuity", err)
	}

	beforeStart := *window
	beforeStart.Key = "quota:before"
	beforeStart.Marker = "quota:before:marker"
	setTime(window.Start.Add(-time.Millisecond))
	if err := beforeStart.Restore(ctx, client, 0, "basis-1", true); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("Restore() before start error = %v, want ErrWindowContinuity", err)
	}
	afterEnd := *window
	afterEnd.Key = "quota:after"
	afterEnd.Marker = "quota:after:marker"
	setTime(window.End)
	if err := afterEnd.Restore(ctx, client, 0, "basis-1", true); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("Restore() after end error = %v, want ErrWindowContinuity", err)
	}

	invalid := *window
	invalid.Maximum = 0
	if _, err := invalid.Read(ctx, client, false); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("invalid window Read() error = %v, want ErrWindowContinuity", err)
	}
	if err := window.Restore(ctx, client, window.Maximum+1, "basis-1", true); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("excess used Restore() error = %v, want ErrWindowContinuity", err)
	}
	if err := window.Restore(ctx, client, 0, "", true); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("empty basis Restore() error = %v, want ErrWindowContinuity", err)
	}
	var nilClient redis.Scripter
	if err := window.Restore(ctx, nilClient, 0, "basis-1", true); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("nil client Restore() error = %v, want ErrWindowContinuity", err)
	}
}

func TestFixedWindowMarkerPreventsAutomaticRestore(t *testing.T) {
	window, client, _ := newFixedWindowTest(t)
	ctx := context.Background()

	if err := client.Set(ctx, window.Marker, "existing", time.Minute).Err(); err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	if err := window.Restore(ctx, client, 0, "basis-1", true); !errors.Is(err, ErrWindowContinuity) {
		t.Fatalf("automatic Restore() error = %v, want ErrWindowContinuity", err)
	}
	if err := window.Restore(ctx, client, 0, "basis-1", false); err != nil {
		t.Fatalf("explicit Restore() error = %v", err)
	}
}

func TestFixedWindowRedisErrorIsUnknown(t *testing.T) {
	window, client, _ := newFixedWindowTest(t)
	ctx := context.Background()
	if err := client.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	if _, err := window.Read(ctx, client, true); !errors.Is(err, ErrWindowUnknown) {
		t.Fatalf("Read() error = %v, want ErrWindowUnknown", err)
	}
	if err := window.Restore(ctx, client, 0, "basis-1", true); !errors.Is(err, ErrWindowUnknown) {
		t.Fatalf("Restore() error = %v, want ErrWindowUnknown", err)
	}
}
