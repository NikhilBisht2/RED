package command

import (
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"red/internal/pubsub"
	"red/internal/resp"
	"red/internal/server"
)

// ---------- in-process tests (no network) ----------
//
// A session made with server.NewSession has a push queue we can read through
// Outbox, so we can see exactly what a subscriber would be sent.

// popPush returns the next pushed message, failing the test if there is none.
func popPush(t *testing.T, s *server.Session) resp.Value {
	t.Helper()
	select {
	case v := <-s.Outbox():
		return v
	case <-time.After(time.Second):
		t.Fatal("expected a pushed message, got none")
		return resp.Value{}
	}
}

func noPush(t *testing.T, s *server.Session) {
	t.Helper()
	select {
	case v := <-s.Outbox():
		t.Fatalf("unexpected pushed message %v", v)
	default:
	}
}

func TestPublishDeliversToSubscribers(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	sub1, sub2 := server.NewSession(1, "a"), server.NewSession(2, "b")
	pub := server.NewSession(3, "c")

	runAs(r, sub1, "SUBSCRIBE", "news")
	runAs(r, sub2, "SUBSCRIBE", "news", "sport")

	wantInt(t, runAs(r, pub, "PUBLISH", "news", "hello"), 2)
	wantInt(t, runAs(r, pub, "PUBLISH", "sport", "goal"), 1)
	wantInt(t, runAs(r, pub, "PUBLISH", "nobody", "x"), 0)

	want := resp.Array(bulk("message"), bulk("news"), bulk("hello"))
	wantReply(t, popPush(t, sub1), want)
	wantReply(t, popPush(t, sub2), want)
	wantReply(t, popPush(t, sub2), resp.Array(bulk("message"), bulk("sport"), bulk("goal")))
	noPush(t, sub1)
}

func TestPatternSubscription(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	sub := server.NewSession(1, "a")
	runAs(r, sub, "PSUBSCRIBE", "news.*")

	wantInt(t, runAs(r, server.NewSession(2, "p"), "PUBLISH", "news.tech", "x"), 1)
	wantReply(t, popPush(t, sub), resp.Array(bulk("pmessage"), bulk("news.*"), bulk("news.tech"), bulk("x")))

	wantInt(t, runAs(r, server.NewSession(2, "p"), "PUBLISH", "sport", "x"), 0)
	noPush(t, sub)
}

func TestSubscribeIsIdempotent(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := server.NewSession(1, "a")
	runAs(r, s, "SUBSCRIBE", "c", "c")
	runAs(r, s, "SUBSCRIBE", "c")
	if s.SubCount() != 1 {
		t.Fatalf("SubCount = %d, subscribing to the same channel again changes nothing", s.SubCount())
	}
	wantInt(t, run(t, r, "PUBLISH", "c", "m"), 1) // delivered once, not three times
}

func TestUnsubscribe(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := server.NewSession(1, "a")
	runAs(r, s, "SUBSCRIBE", "a", "b", "c")
	runAs(r, s, "PSUBSCRIBE", "x*")

	runAs(r, s, "UNSUBSCRIBE", "a")
	if s.SubCount() != 3 {
		t.Fatalf("SubCount = %d, want 3", s.SubCount())
	}
	wantInt(t, run(t, r, "PUBLISH", "a", "m"), 0)

	runAs(r, s, "UNSUBSCRIBE") // no arguments: all channels, patterns stay
	if s.SubCount() != 1 {
		t.Fatalf("SubCount = %d, want 1 (the pattern)", s.SubCount())
	}
	runAs(r, s, "PUNSUBSCRIBE") // all patterns
	if s.SubCount() != 0 {
		t.Fatalf("SubCount = %d, want 0", s.SubCount())
	}
	// Unsubscribing with nothing subscribed is harmless.
	runAs(r, s, "UNSUBSCRIBE")
	runAs(r, s, "PUNSUBSCRIBE", "never")
}

// In subscribed mode only a few commands are allowed.
func TestSubscribedModeRestrictsCommands(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := server.NewSession(1, "a")
	runAs(r, s, "SUBSCRIBE", "c")

	wantErr(t, runAs(r, s, "GET", "k"), "ERR Can't execute 'get'")
	wantErr(t, runAs(r, s, "SET", "k", "v"), "ERR Can't execute 'set'")
	wantErr(t, runAs(r, s, "PUBLISH", "c", "m"), "ERR Can't execute 'publish'")

	// PING answers with an array so it cannot be mistaken for a message.
	wantReply(t, runAs(r, s, "PING"), resp.Array(bulk("pong"), bulk("")))
	wantReply(t, runAs(r, s, "PING", "hi"), resp.Array(bulk("pong"), bulk("hi")))

	// Leaving subscribed mode restores everything.
	runAs(r, s, "UNSUBSCRIBE")
	wantNull(t, runAs(r, s, "GET", "k"))
	wantReply(t, runAs(r, s, "PING"), resp.SimpleString("PONG"))
}

func TestPubSubIntrospection(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s1, s2 := server.NewSession(1, "a"), server.NewSession(2, "b")
	runAs(r, s1, "SUBSCRIBE", "alpha", "beta")
	runAs(r, s2, "SUBSCRIBE", "alpha")
	runAs(r, s2, "PSUBSCRIBE", "a*", "b*")

	wantBulks(t, run(t, r, "PUBSUB", "CHANNELS"), "alpha", "beta")
	wantBulks(t, run(t, r, "PUBSUB", "CHANNELS", "al*"), "alpha")
	wantReply(t, run(t, r, "PUBSUB", "NUMSUB", "alpha", "beta", "none"),
		resp.Array(bulk("alpha"), resp.Integer(2), bulk("beta"), resp.Integer(1), bulk("none"), resp.Integer(0)))
	wantInt(t, run(t, r, "PUBSUB", "NUMPAT"), 2)
	wantErr(t, run(t, r, "PUBSUB", "BOGUS"), "ERR unknown subcommand")
}

// When a client disconnects the server calls SessionClosed; the broker must
// forget it, or it would keep pushing to a dead session forever.
func TestSessionClosedRemovesSubscriptions(t *testing.T) {
	broker := pubsub.NewBroker()
	r, _, _ := newTestRegistry(t, WithBroker(broker))
	s := server.NewSession(1, "a")
	runAs(r, s, "SUBSCRIBE", "c1", "c2")
	runAs(r, s, "PSUBSCRIBE", "p*")

	r.SessionClosed(s)

	if len(broker.Channels("")) != 0 || broker.NumPat() != 0 {
		t.Fatal("the broker still knows the closed session")
	}
	if s.SubCount() != 0 {
		t.Fatalf("session still lists %d subscriptions", s.SubCount())
	}
	wantInt(t, run(t, r, "PUBLISH", "c1", "m"), 0)
}

func TestSubscribeNeedsASession(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	for _, cmd := range [][]string{{"SUBSCRIBE", "c"}, {"PSUBSCRIBE", "c"}, {"UNSUBSCRIBE"}, {"MULTI"}} {
		bs := make([][]byte, len(cmd))
		for i, c := range cmd {
			bs[i] = []byte(c)
		}
		wantErr(t, r.Execute(bs, nil), "ERR this command needs a client connection")
	}
}

// SUBSCRIBE inside MULTI is queued like any other command.
func TestSubscribeInsideMulti(t *testing.T) {
	r, _, _ := newTestRegistry(t)
	s := server.NewSession(1, "a")
	runAs(r, s, "MULTI")
	wantReply(t, runAs(r, s, "SUBSCRIBE", "c"), resp.SimpleString("QUEUED"))
	if s.SubCount() != 0 {
		t.Fatal("a queued SUBSCRIBE must not take effect before EXEC")
	}
}

// ---------- end-to-end tests over real TCP ----------

// tryRead waits up to d for the next value from the server.
func (c *e2eClient) tryRead(d time.Duration) (resp.Value, bool) {
	c.conn.SetReadDeadline(time.Now().Add(d))
	v, err := c.r.ReadValue()
	if err != nil {
		return resp.Value{}, false
	}
	return v, true
}

// send writes a command without waiting for any reply (SUBSCRIBE answers with
// several values, so the helper that reads exactly one would be wrong).
func (c *e2eClient) send(args ...string) {
	c.t.Helper()
	var b strings.Builder
	b.WriteString("*" + itoa(len(args)) + "\r\n")
	for _, a := range args {
		b.WriteString("$" + itoa(len(a)) + "\r\n" + a + "\r\n")
	}
	if _, err := c.conn.Write([]byte(b.String())); err != nil {
		c.t.Fatal(err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func confirmationOf(kind, name string, n int64) resp.Value {
	return resp.Array(bulk(kind), bulk(name), resp.Integer(n))
}

func TestEndToEndPubSub(t *testing.T) {
	addr := startE2E(t)
	sub, pub := dialE2E(t, addr), dialE2E(t, addr)

	// One SUBSCRIBE with two channels answers with two confirmations.
	sub.send("SUBSCRIBE", "a", "b")
	wantReply(t, sub.read(), confirmationOf("subscribe", "a", 1))
	wantReply(t, sub.read(), confirmationOf("subscribe", "b", 2))

	// A message published by another client arrives on the subscriber.
	wantInt(t, pub.do("PUBLISH", "a", "hello"), 1)
	wantReply(t, sub.read(), resp.Array(bulk("message"), bulk("a"), bulk("hello")))

	// Pattern subscriptions deliver pmessage.
	sub.send("PSUBSCRIBE", "x.*")
	wantReply(t, sub.read(), confirmationOf("psubscribe", "x.*", 3))
	wantInt(t, pub.do("PUBLISH", "x.y", "m"), 1)
	wantReply(t, sub.read(), resp.Array(bulk("pmessage"), bulk("x.*"), bulk("x.y"), bulk("m")))

	// Subscribed mode: only a few commands, PING answers as an array.
	sub.send("GET", "k")
	if v := sub.read(); v.Typ != resp.TypeError || !strings.Contains(string(v.Bytes), "Can't execute 'get'") {
		t.Fatalf("GET while subscribed = %v", v)
	}
	sub.send("PING")
	wantReply(t, sub.read(), resp.Array(bulk("pong"), bulk("")))

	// Leave everything: three confirmations with the shrinking count.
	sub.send("UNSUBSCRIBE")
	wantReply(t, sub.read(), confirmationOf("unsubscribe", "a", 2))
	wantReply(t, sub.read(), confirmationOf("unsubscribe", "b", 1))
	sub.send("PUNSUBSCRIBE")
	wantReply(t, sub.read(), confirmationOf("punsubscribe", "x.*", 0))

	// Back to normal mode, and nothing more is delivered.
	wantInt(t, pub.do("PUBLISH", "a", "late"), 0)
	wantReply(t, sub.do("PING"), resp.SimpleString("PONG"))
	if v, ok := sub.tryRead(100 * time.Millisecond); ok {
		t.Fatalf("unexpected extra message %v", v)
	}
}

// Messages must keep their order, and a message published while the subscriber
// is also being sent replies must not corrupt the stream.
func TestEndToEndPubSubOrdering(t *testing.T) {
	addr := startE2E(t)
	sub, pub := dialE2E(t, addr), dialE2E(t, addr)
	sub.send("SUBSCRIBE", "c")
	wantReply(t, sub.read(), confirmationOf("subscribe", "c", 1))

	const n = 300
	for i := 0; i < n; i++ {
		pub.do("PUBLISH", "c", "m"+strings.Repeat("x", i%7)+"-"+strconv.Itoa(i))
	}
	for i := 0; i < n; i++ {
		v := sub.read()
		want := resp.Array(bulk("message"), bulk("c"), bulk("m"+strings.Repeat("x", i%7)+"-"+strconv.Itoa(i)))
		wantReply(t, v, want)
	}
}

// A closed connection must disappear from the broker (SessionClosed).
func TestEndToEndDisconnectCleansUp(t *testing.T) {
	addr := startE2E(t)
	sub, admin := dialE2E(t, addr), dialE2E(t, addr)
	sub.send("SUBSCRIBE", "gone")
	sub.read()
	wantReply(t, admin.do("PUBSUB", "NUMSUB", "gone"), resp.Array(bulk("gone"), resp.Integer(1)))

	sub.conn.Close()

	deadline := time.Now().Add(2 * time.Second)
	for {
		got := admin.do("PUBSUB", "NUMSUB", "gone")
		if got.Array[1].Num == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the broker still lists a client that disconnected")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A subscriber that never reads must not make the server buffer messages
// forever: once its queue overflows it is disconnected, and PUBLISH reports
// that nobody received the message.
func TestEndToEndSlowSubscriberIsDisconnected(t *testing.T) {
	addr := startE2E(t)
	slow, pub := dialE2E(t, addr), dialE2E(t, addr)
	slow.send("SUBSCRIBE", "big")
	slow.read()

	payload := strings.Repeat("x", 32*1024)
	deadline := time.Now().Add(20 * time.Second)
	disconnected := false
	for i := 0; i < 20000 && time.Now().Before(deadline); i++ {
		if pub.do("PUBLISH", "big", payload).Num == 0 {
			disconnected = true // the queue overflowed and the client was dropped
			break
		}
	}
	if !disconnected {
		t.Fatal("the server never gave up on a subscriber that does not read")
	}

	// The slow client's connection ends (after whatever was already in flight).
	slow.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.Copy(io.Discard, slow.conn); err != nil {
		var ne net.Error
		if asNetErr(err, &ne) && ne.Timeout() {
			t.Fatal("the slow subscriber's connection is still open")
		}
	}
}

func asNetErr(err error, target *net.Error) bool {
	ne, ok := err.(net.Error)
	if ok {
		*target = ne
	}
	return ok
}
