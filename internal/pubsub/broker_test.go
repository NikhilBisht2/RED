package pubsub

import (
	"fmt"
	"reflect"
	"sync"
	"testing"

	"red/internal/resp"
)

// fakeSub is a Subscriber that records what it is pushed, so tests can check
// delivery without any network or server.
type fakeSub struct {
	mu   sync.Mutex
	got  []resp.Value
	full bool // when true, Push refuses messages (simulates a slow client)
}

func (f *fakeSub) Push(v resp.Value) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.full {
		return false
	}
	f.got = append(f.got, v)
	return true
}

func (f *fakeSub) messages() []resp.Value {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]resp.Value(nil), f.got...)
}

// msg builds the expected "message" push.
func msg(channel, payload string) resp.Value {
	return resp.Array(resp.Bulk([]byte("message")), resp.Bulk([]byte(channel)), resp.Bulk([]byte(payload)))
}

// pmsg builds the expected "pmessage" push.
func pmsg(pattern, channel, payload string) resp.Value {
	return resp.Array(resp.Bulk([]byte("pmessage")), resp.Bulk([]byte(pattern)),
		resp.Bulk([]byte(channel)), resp.Bulk([]byte(payload)))
}

func TestPublishReachesSubscribers(t *testing.T) {
	b := NewBroker()
	s1, s2, other := &fakeSub{}, &fakeSub{}, &fakeSub{}
	b.Subscribe(s1, "news")
	b.Subscribe(s2, "news")
	b.Subscribe(other, "sport")

	if n := b.Publish("news", []byte("hello")); n != 2 {
		t.Fatalf("Publish delivered to %d, want 2", n)
	}
	for _, s := range []*fakeSub{s1, s2} {
		if got := s.messages(); !reflect.DeepEqual(got, []resp.Value{msg("news", "hello")}) {
			t.Errorf("subscriber got %v", got)
		}
	}
	if len(other.messages()) != 0 {
		t.Error("a subscriber of another channel must receive nothing")
	}
	if n := b.Publish("nobody", []byte("x")); n != 0 {
		t.Errorf("publishing to a channel without subscribers returned %d", n)
	}
}

func TestMessagesArriveInOrder(t *testing.T) {
	b := NewBroker()
	s := &fakeSub{}
	b.Subscribe(s, "c")
	for i := 0; i < 50; i++ {
		b.Publish("c", []byte(fmt.Sprint(i)))
	}
	got := s.messages()
	for i := range got {
		if !reflect.DeepEqual(got[i], msg("c", fmt.Sprint(i))) {
			t.Fatalf("message %d out of order: %v", i, got[i])
		}
	}
}

func TestUnsubscribe(t *testing.T) {
	b := NewBroker()
	s := &fakeSub{}
	b.Subscribe(s, "c")
	b.Unsubscribe(s, "c")
	if n := b.Publish("c", []byte("x")); n != 0 {
		t.Errorf("delivered %d after unsubscribe", n)
	}
	b.Unsubscribe(s, "c")     // harmless the second time
	b.Unsubscribe(s, "never") // and for a channel never joined
	if len(b.Channels("")) != 0 {
		t.Error("an empty channel must be forgotten")
	}
}

func TestSubscribeTwiceDeliversOnce(t *testing.T) {
	b := NewBroker()
	s := &fakeSub{}
	b.Subscribe(s, "c")
	b.Subscribe(s, "c")
	if n := b.Publish("c", []byte("x")); n != 1 {
		t.Fatalf("delivered %d, want 1", n)
	}
}

func TestPatterns(t *testing.T) {
	b := NewBroker()
	p, q, none := &fakeSub{}, &fakeSub{}, &fakeSub{}
	b.PSubscribe(p, "news.*")
	b.PSubscribe(q, "n*")
	b.PSubscribe(q, "news.?") // same client, two matching patterns: two deliveries
	b.PSubscribe(none, "sport.*")

	if n := b.Publish("news.a", []byte("hi")); n != 3 {
		t.Fatalf("delivered %d, want 3 (one per matching pattern)", n)
	}
	if got := p.messages(); !reflect.DeepEqual(got, []resp.Value{pmsg("news.*", "news.a", "hi")}) {
		t.Errorf("p got %v", got)
	}
	if len(q.messages()) != 2 {
		t.Errorf("q got %d messages, want 2", len(q.messages()))
	}
	if len(none.messages()) != 0 {
		t.Error("a non-matching pattern must receive nothing")
	}

	b.PUnsubscribe(p, "news.*")
	if n := b.Publish("news.a", []byte("again")); n != 2 {
		t.Errorf("after PUnsubscribe delivered %d, want 2", n)
	}
	if b.NumPat() != 3 { // n*, news.?, sport.*
		t.Errorf("NumPat = %d", b.NumPat())
	}
}

func TestDirectAndPatternBothDeliver(t *testing.T) {
	b := NewBroker()
	s := &fakeSub{}
	b.Subscribe(s, "c")
	b.PSubscribe(s, "c*")
	if n := b.Publish("c", []byte("x")); n != 2 {
		t.Fatalf("delivered %d, want 2", n)
	}
	got := s.messages()
	if len(got) != 2 {
		t.Fatalf("got %d messages", len(got))
	}
}

func TestSlowSubscriberIsNotCounted(t *testing.T) {
	b := NewBroker()
	ok, slow := &fakeSub{}, &fakeSub{full: true}
	b.Subscribe(ok, "c")
	b.Subscribe(slow, "c")
	if n := b.Publish("c", []byte("x")); n != 1 {
		t.Fatalf("delivered %d, want 1 (the slow one refused)", n)
	}
}

func TestIntrospection(t *testing.T) {
	b := NewBroker()
	s1, s2 := &fakeSub{}, &fakeSub{}
	b.Subscribe(s1, "alpha")
	b.Subscribe(s2, "alpha")
	b.Subscribe(s1, "beta")
	b.Subscribe(s1, "alps")
	b.PSubscribe(s1, "a*") // patterns are not channels

	if got := b.Channels(""); !reflect.DeepEqual(got, []string{"alpha", "alps", "beta"}) {
		t.Errorf("Channels() = %v", got)
	}
	if got := b.Channels("al*"); !reflect.DeepEqual(got, []string{"alpha", "alps"}) {
		t.Errorf("Channels(al*) = %v", got)
	}
	if got := b.Channels("zzz*"); len(got) != 0 {
		t.Errorf("Channels(zzz*) = %v", got)
	}
	if b.NumSub("alpha") != 2 || b.NumSub("beta") != 1 || b.NumSub("none") != 0 {
		t.Errorf("NumSub wrong: %d %d %d", b.NumSub("alpha"), b.NumSub("beta"), b.NumSub("none"))
	}
	if b.NumPat() != 1 {
		t.Errorf("NumPat = %d", b.NumPat())
	}
}

// Run with -race: publishers, subscribers and unsubscribers all at once.
func TestConcurrentUse(t *testing.T) {
	b := NewBroker()
	const workers = 8
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			s := &fakeSub{}
			ch := fmt.Sprintf("c%d", w%3)
			for i := 0; i < 300; i++ {
				b.Subscribe(s, ch)
				b.PSubscribe(s, "c*")
				b.Publish(ch, []byte("m"))
				b.Unsubscribe(s, ch)
				b.PUnsubscribe(s, "c*")
				b.Channels("")
				b.NumSub(ch)
			}
		}(w)
	}
	wg.Wait()
	if len(b.Channels("")) != 0 || b.NumPat() != 0 {
		t.Error("everything was unsubscribed, the broker must be empty")
	}
}
