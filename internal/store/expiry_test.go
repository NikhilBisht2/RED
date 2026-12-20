package store

import (
	"context"
	"strconv"
	"testing"
	"time"
)

// When EVERY key with a TTL is expired, each sample is 100% expired (> 25%), so
// the batch keeps going until no TTL key is left: one call sweeps everything,
// even though it only looks at 20 keys at a time.
func TestExpiryBatchSweepsWhenAllTTLKeysExpired(t *testing.T) {
	m, clock := newTestStore()
	for i := 0; i < 300; i++ {
		m.Set("short:"+strconv.Itoa(i), val("x"), clock.Now().Add(time.Second))
		m.Set("forever:"+strconv.Itoa(i), val("x"), time.Time{})
	}
	clock.Advance(2 * time.Second)

	m.runExpiryBatch()

	if m.Len() != 300 {
		t.Fatalf("Len = %d, want 300 (only the keys without TTL)", m.Len())
	}
	if d, e := internalSizes(m); d != 300 || e != 0 {
		t.Errorf("sizes data=%d expires=%d, want 300 and 0", d, e)
	}
}

// Sampling is random and the batch deliberately stops once a sample is mostly
// alive (that is the 25% rule), so a few expired keys can survive one tick.
// What must hold: live keys are NEVER removed, expired keys do disappear, and
// repeated ticks (the loop runs 10 times a second) clean up the tail.
func TestExpiryBatchConvergesAndNeverRemovesLiveKeys(t *testing.T) {
	m, clock := newTestStore()
	for i := 0; i < 300; i++ {
		m.Set("short:"+strconv.Itoa(i), val("x"), clock.Now().Add(time.Second))
		m.Set("long:"+strconv.Itoa(i), val("x"), clock.Now().Add(time.Hour))
		m.Set("forever:"+strconv.Itoa(i), val("x"), time.Time{})
	}
	clock.Advance(2 * time.Second) // the 300 "short" keys are now expired

	m.runExpiryBatch()
	if m.Len() >= 900 {
		t.Fatal("one batch should already have removed some expired keys")
	}

	for i := 0; i < 5000 && m.Len() > 600; i++ { // ticks
		m.runExpiryBatch()
	}
	if m.Len() != 600 {
		t.Fatalf("Len = %d, want 600: all expired keys gone, all live keys kept", m.Len())
	}
	// Invariant: expires only holds the 300 "long" keys now.
	if d, e := internalSizes(m); d != 600 || e != 300 {
		t.Errorf("sizes data=%d expires=%d, want 600 and 300", d, e)
	}
	for i := 0; i < 300; i++ { // double check that every live key survived
		for _, k := range []string{"long:" + strconv.Itoa(i), "forever:" + strconv.Itoa(i)} {
			if _, ok := m.Get(k); !ok {
				t.Fatalf("live key %q was removed", k)
			}
		}
	}
}

func TestExpiryBatchLeavesLiveKeysAlone(t *testing.T) {
	m, clock := newTestStore()
	for i := 0; i < 100; i++ {
		m.Set("k"+strconv.Itoa(i), val("x"), clock.Now().Add(time.Hour))
	}
	m.runExpiryBatch() // nothing expired: must return quickly and delete nothing
	if m.Len() != 100 {
		t.Errorf("Len = %d, want 100", m.Len())
	}
}

func TestExpiryBatchWithNoTTLKeys(t *testing.T) {
	m, _ := newTestStore()
	m.Set("a", val("1"), time.Time{})
	m.runExpiryBatch() // no TTL keys at all: must not spin or panic
	if m.Len() != 1 {
		t.Error("key without TTL was removed")
	}
}

func TestExpiryLoopReapsInBackground(t *testing.T) {
	m, clock := newTestStore()
	for i := 0; i < 50; i++ {
		m.Set("k"+strconv.Itoa(i), val("x"), clock.Now().Add(time.Second))
	}
	clock.Advance(2 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go m.RunExpiryLoop(ctx, 5*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	for m.Len() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("loop did not reap the keys in time, Len = %d", m.Len())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestExpiryLoopStopsOnCancel(t *testing.T) {
	m, _ := newTestStore()
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		m.RunExpiryLoop(ctx, 5*time.Millisecond)
		close(done)
	}()

	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunExpiryLoop did not return after cancel")
	}
}

// time.NewTicker panics for interval <= 0; RunExpiryLoop must guard against it.
func TestExpiryLoopBadIntervalDoesNotPanic(t *testing.T) {
	m, _ := newTestStore()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	m.RunExpiryLoop(ctx, 0) // returns when the context times out
}
