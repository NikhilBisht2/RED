// Package pubsub is the message broker behind SUBSCRIBE, PSUBSCRIBE and
// PUBLISH.
//
// Publish/subscribe decouples senders from receivers: a publisher sends a
// message to a CHANNEL (just a name) without knowing who, if anyone, is
// listening, and every client subscribed to that channel receives a copy.
// Messages are fire-and-forget: they are not stored, so a client that is not
// subscribed at the moment of PUBLISH never sees the message.
//
// # How delivery works
//
// The broker never writes to a network connection. It only calls
// Subscriber.Push, which queues the message on that client's own outgoing queue
// and returns immediately. A writer goroutine owned by the connection then
// sends it (see server.handleConn). This keeps PUBLISH fast no matter how slow
// a subscriber is.
//
// # Dependencies
//
// The package knows about resp (to build message values) and store.Match (the
// glob matcher used by KEYS, reused for PSUBSCRIBE patterns). It does not know
// about sessions or sockets: subscribers are an interface, which also makes the
// broker easy to test with a fake.
package pubsub

import (
	"sort"
	"sync"

	"red/internal/resp"
	"red/internal/store"
)

// Subscriber is anything that can receive pushed messages. *server.Session
// implements it.
//
// Push MUST NOT BLOCK: the broker calls it while holding its read lock, for
// every subscriber in turn.
type Subscriber interface {
	Push(v resp.Value) bool
}

// Broker keeps track of who is subscribed to what and fans messages out.
//
// It is safe for concurrent use. Subscriptions change rarely compared to
// publishes, so an RWMutex is used: many PUBLISH calls can run at the same
// time under the read lock, and only (UN)SUBSCRIBE needs the exclusive write
// lock.
type Broker struct {
	mu       sync.RWMutex
	channels map[string]map[Subscriber]struct{} // channel name -> its subscribers
	patterns map[string]map[Subscriber]struct{} // glob pattern -> its subscribers
}

// NewBroker returns an empty broker.
func NewBroker() *Broker {
	return &Broker{
		channels: make(map[string]map[Subscriber]struct{}),
		patterns: make(map[string]map[Subscriber]struct{}),
	}
}

// add and remove maintain one of the two indexes. They are shared by the
// channel and the pattern versions, which differ only in which map they use.
// Callers hold b.mu for writing.
func add(index map[string]map[Subscriber]struct{}, key string, s Subscriber) {
	set := index[key]
	if set == nil {
		set = make(map[Subscriber]struct{})
		index[key] = set
	}
	set[s] = struct{}{}
}

func remove(index map[string]map[Subscriber]struct{}, key string, s Subscriber) {
	set := index[key]
	delete(set, s)
	if len(set) == 0 {
		delete(index, key) // forget empty channels, or the map grows forever
	}
}

// Subscribe adds s to channel.
func (b *Broker) Subscribe(s Subscriber, channel string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	add(b.channels, channel, s)
}

// Unsubscribe removes s from channel. Unsubscribing from a channel s was never
// on is harmless.
func (b *Broker) Unsubscribe(s Subscriber, channel string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remove(b.channels, channel, s)
}

// PSubscribe adds s to every channel matching the glob pattern ("news.*").
func (b *Broker) PSubscribe(s Subscriber, pattern string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	add(b.patterns, pattern, s)
}

// PUnsubscribe removes s from a pattern.
func (b *Broker) PUnsubscribe(s Subscriber, pattern string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remove(b.patterns, pattern, s)
}

// Publish sends message to every subscriber of channel and to every subscriber
// of a pattern matching it. It returns how many deliveries were queued.
//
// The two message shapes follow the Redis protocol:
//
//	direct subscribers: ["message",  channel, payload]
//	pattern subscribers: ["pmessage", pattern, channel, payload]
//
// One resp.Value is built per shape and SHARED by all recipients. That is safe
// because values are never modified after creation.
func (b *Broker) Publish(channel string, message []byte) int {
	b.mu.RLock()
	defer b.mu.RUnlock()

	delivered := 0

	if subs := b.channels[channel]; len(subs) > 0 {
		msg := resp.Array(
			resp.Bulk([]byte("message")),
			resp.Bulk([]byte(channel)),
			resp.Bulk(message),
		)
		for s := range subs {
			if s.Push(msg) {
				delivered++
			}
		}
	}

	// A pattern subscriber is counted once PER matching pattern, like Redis:
	// subscribing to both "a*" and "ab*" delivers (and counts) two messages
	// for the channel "abc".
	for pattern, subs := range b.patterns {
		if !store.Match(pattern, channel) {
			continue
		}
		msg := resp.Array(
			resp.Bulk([]byte("pmessage")),
			resp.Bulk([]byte(pattern)),
			resp.Bulk([]byte(channel)),
			resp.Bulk(message),
		)
		for s := range subs {
			if s.Push(msg) {
				delivered++
			}
		}
	}
	return delivered
}

// Channels lists the channels that have at least one direct subscriber and
// match pattern, sorted. An empty pattern means "all of them". Pattern
// subscriptions are not channels and are not listed (as in Redis).
func (b *Broker) Channels(pattern string) []string {
	b.mu.RLock()
	defer b.mu.RUnlock()

	var out []string
	for name := range b.channels {
		if pattern == "" || store.Match(pattern, name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// NumSub returns how many direct subscribers a channel has (pattern
// subscribers are not counted, as in Redis).
func (b *Broker) NumSub(channel string) int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.channels[channel])
}

// NumPat returns how many DISTINCT patterns have at least one subscriber.
func (b *Broker) NumPat() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.patterns)
}
