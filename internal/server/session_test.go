package server

import (
	"reflect"
	"sync/atomic"
	"testing"

	"red/internal/resp"
)

func TestSessionChannelBookkeeping(t *testing.T) {
	s := &Session{}
	if s.SubCount() != 0 {
		t.Fatal("a new session has no subscriptions")
	}

	if !s.AddChannel("b") || !s.AddChannel("a") {
		t.Fatal("adding new channels must report true")
	}
	if s.AddChannel("a") {
		t.Fatal("adding the same channel twice must report false")
	}
	if !s.AddPattern("n*") || s.AddPattern("n*") {
		t.Fatal("pattern add must report true once, then false")
	}
	if s.SubCount() != 3 {
		t.Fatalf("SubCount = %d, want 3 (2 channels + 1 pattern)", s.SubCount())
	}
	// Names come back sorted, so output is deterministic.
	if got := s.Channels(); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("Channels = %v", got)
	}
	if got := s.Patterns(); !reflect.DeepEqual(got, []string{"n*"}) {
		t.Errorf("Patterns = %v", got)
	}

	if !s.RemoveChannel("a") || s.RemoveChannel("a") || s.RemoveChannel("never") {
		t.Fatal("RemoveChannel must report whether the channel was there")
	}
	if !s.RemovePattern("n*") || s.RemovePattern("n*") {
		t.Fatal("RemovePattern must report whether the pattern was there")
	}
	if s.SubCount() != 1 {
		t.Fatalf("SubCount = %d, want 1", s.SubCount())
	}
}

// Removing from a session that never subscribed to anything must not panic
// (the maps are created lazily and deleting from a nil map is legal).
func TestSessionRemoveOnFreshSession(t *testing.T) {
	s := &Session{}
	if s.RemoveChannel("x") || s.RemovePattern("x") {
		t.Fatal("nothing to remove on a fresh session")
	}
	if len(s.Channels()) != 0 || len(s.Patterns()) != 0 {
		t.Fatal("a fresh session lists nothing")
	}
}

func TestQueueReplyAndTake(t *testing.T) {
	s := &Session{}
	if got := s.takeReplies(); got != nil {
		t.Fatalf("no replies queued yet, got %v", got)
	}
	s.QueueReply(resp.Integer(1))
	s.QueueReply(resp.Integer(2))
	got := s.takeReplies()
	if len(got) != 2 || got[0].Num != 1 || got[1].Num != 2 {
		t.Fatalf("got %v, want the two replies in order", got)
	}
	if s.takeReplies() != nil {
		t.Fatal("takeReplies must clear the queue")
	}
}

func TestPushQueuesMessages(t *testing.T) {
	s := NewSession(1, "test")
	for i := int64(0); i < 3; i++ {
		if !s.Push(resp.Integer(i)) {
			t.Fatalf("push %d refused", i)
		}
	}
	for i := int64(0); i < 3; i++ {
		select {
		case v := <-s.Outbox():
			if v.Num != i {
				t.Fatalf("message %d came out as %d: order must be preserved", i, v.Num)
			}
		default:
			t.Fatalf("message %d is missing from the outbox", i)
		}
	}
}

func TestPushWithoutQueueIsRefused(t *testing.T) {
	s := &Session{} // not made with NewSession: no queue
	if s.Push(resp.Integer(1)) {
		t.Fatal("a session without a queue cannot accept pushes")
	}
	if s.closeAfterReply.Load() {
		t.Fatal("refusing a push on a queue-less session must not disconnect it")
	}
}

// A client that cannot keep up is disconnected instead of letting the queue
// (and the server's memory) grow without bound.
func TestPushOverflowDisconnectsSlowClient(t *testing.T) {
	s := NewSession(1, "test")
	var killed atomic.Bool
	s.kill = func() { killed.Store(true) }

	for i := 0; i < pushQueueSize; i++ {
		if !s.Push(resp.Integer(int64(i))) {
			t.Fatalf("push %d refused before the queue was full", i)
		}
	}
	if killed.Load() {
		t.Fatal("the client must not be disconnected while the queue has room")
	}

	if s.Push(resp.Integer(-1)) {
		t.Fatal("a push into a full queue must be refused")
	}
	if !killed.Load() {
		t.Fatal("overflow must close the connection")
	}
	if !s.closeAfterReply.Load() {
		t.Fatal("overflow must also mark the session closing")
	}
}
