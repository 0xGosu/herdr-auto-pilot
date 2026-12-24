package chatmesh

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/testutil"
)

const (
	nodeA = "aaaaaaaaaaaaaaaa" // the lower id: it offers
	nodeB = "bbbbbbbbbbbbbbbb"
)

// fakeNet stands in for WebRTC: an offer and its answer make two linked ends.
type fakeNet struct {
	mu     sync.Mutex
	down   bool // no connection can be opened
	silent bool // connections stay open and carry nothing
	offers map[string]*fakeConn
	opened int
	live   []*fakeConn
}

type fakeConn struct {
	net            *fakeNet
	peer           *fakeConn
	recv           chan []byte
	opened, closed chan struct{}
	once           sync.Once
}

func (n *fakeNet) conn() *fakeConn {
	return &fakeConn{net: n, recv: make(chan []byte, 1024), opened: make(chan struct{}), closed: make(chan struct{})}
}

func (n *fakeNet) set(down, silent bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.down, n.silent = down, silent
}

func (n *fakeNet) openedCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.opened
}

func (n *fakeNet) cut() {
	n.mu.Lock()
	live := n.live
	n.live = nil
	n.mu.Unlock()
	for _, c := range live {
		c.Close()
	}
}

func (n *fakeNet) Offer(context.Context, ports.PeerServers) (ports.PeerConn, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.down {
		return nil, "", errors.New("no network")
	}
	c := n.conn()
	sdp := fmt.Sprintf("offer-%d", len(n.offers))
	n.offers[sdp] = c
	return c, sdp, nil
}

func (n *fakeNet) Answer(_ context.Context, _ ports.PeerServers, offer string) (ports.PeerConn, string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	o := n.offers[offer]
	if n.down || o == nil {
		return nil, "", errors.New("no network")
	}
	c := n.conn()
	c.peer, o.peer = o, c
	return c, "answer-to-" + offer, nil
}

func (c *fakeConn) Accept(answer string) error {
	c.net.mu.Lock()
	defer c.net.mu.Unlock()
	if c.peer == nil || !strings.HasPrefix(answer, "answer-to-") {
		return errors.New("bad answer")
	}
	c.net.opened++
	c.net.live = append(c.net.live, c, c.peer)
	close(c.opened)
	close(c.peer.opened)
	return nil
}
func (c *fakeConn) Opened() <-chan struct{} { return c.opened }
func (c *fakeConn) Closed() <-chan struct{} { return c.closed }
func (c *fakeConn) Recv() <-chan []byte     { return c.recv }
func (c *fakeConn) Via() string             { return "direct" }
func (c *fakeConn) Send(b []byte) error {
	c.net.mu.Lock()
	silent := c.net.silent
	c.net.mu.Unlock()
	select {
	case <-c.closed:
		return errors.New("closed")
	default:
	}
	if !silent {
		c.peer.recv <- b
	}
	return nil
}
func (c *fakeConn) Close() {
	c.once.Do(func() {
		close(c.closed)
		c.net.mu.Lock()
		peer := c.peer
		c.net.mu.Unlock()
		if peer != nil {
			go peer.Close()
		}
	})
}

// machine is one node: its own chat log, and a handle on the shared database.
type machine struct {
	t     *testing.T
	id    string
	label string
	path  string // the shared database
	log   *chatlog.Log
	st    *store.Store
	net   *fakeNet
	mesh  *Mesh
	stop  func()

	timing Timing
	peers  ports.ChatPeerStore // what the mesh is given; st unless a test wraps it
	pulls  atomic.Int32

	mu       sync.Mutex
	settings Settings
	arrived  int
}

var fast = Timing{Tick: 10 * time.Millisecond, Attempt: 300 * time.Millisecond, Retry: 30 * time.Millisecond,
	RetryMax: 60 * time.Millisecond, Ack: 150 * time.Millisecond, HoldAfter: 50 * time.Millisecond, Expire: 20 * time.Millisecond}

func newMachines(t *testing.T) (a, b *machine) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hap.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	net := &fakeNet{offers: map[string]*fakeConn{}}
	make := func(id, label string) *machine {
		st, err := store.OpenAs(path, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		m := &machine{t: t, id: id, label: label, path: path, st: st, net: net, log: chatlog.InStateDir(t.TempDir()), timing: fast, peers: st,
			settings: Settings{Enabled: true, Remote: true, Hold: time.Hour}}
		t.Cleanup(func() { _ = m.log.Close() })
		m.seen(true)
		return m
	}
	return make(nodeA, "laptop"), make(nodeB, "server")
}

func (m *machine) seen(chat bool) {
	m.t.Helper()
	now := time.Now()
	if err := m.st.UpsertNode(context.Background(), domain.NodeInfo{Label: m.label, StartedAt: now, LastSeen: now, ChatEnabled: chat}); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) set(change func(*Settings)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(&m.settings)
}

func (m *machine) start() {
	m.t.Helper()
	m.seen(true)
	m.mesh = New(Options{Self: m.id, Log: m.log, Store: m.peers, Transport: m.net, Clock: ports.SystemClock{}, Timing: m.timing,
		Settings: func() Settings { m.mu.Lock(); defer m.mu.Unlock(); return m.settings },
		Arrived:  func() { m.mu.Lock(); defer m.mu.Unlock(); m.arrived++ },
		PushNow:  func() {}, PullSoon: func() { m.pulls.Add(1) }})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.mesh.Run(ctx) }()
	var once sync.Once
	m.stop = func() { once.Do(func() { cancel(); <-done }) }
	m.t.Cleanup(m.stop)
}

func (m *machine) say(body string) {
	m.t.Helper()
	if _, err := m.log.Append(context.Background(), domain.ChatMessage{ID: chatlog.NewID(), Channel: "general",
		Agent: "crow", Machine: m.label, NodeID: m.id, SentAt: time.Now(), Body: body}); err != nil {
		m.t.Fatal(err)
	}
	if m.mesh != nil {
		m.mesh.Poke()
	}
}

func (m *machine) bodies() []string {
	m.t.Helper()
	msgs, err := m.log.Latest(context.Background(), "general", 1000)
	if err != nil {
		m.t.Fatal(err)
	}
	var out []string
	for _, msg := range msgs {
		out = append(out, msg.Body)
	}
	return out
}

// held is what waits in the shared database for this machine.
func (m *machine) held() int {
	m.t.Helper()
	msgs, err := m.st.HeldChat(context.Background(), 1000)
	if err != nil {
		m.t.Fatal(err)
	}
	return len(msgs)
}

func (m *machine) waiting(node string) int {
	m.t.Helper()
	n, err := m.log.Waiting(context.Background())
	if err != nil {
		m.t.Fatal(err)
	}
	return n[node]
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(testutil.Scale(5 * time.Second))
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// settle gives the meshes time to do something they should not.
func settle() { time.Sleep(15 * fast.Tick) }

func is(m *machine, want ...string) func() bool {
	return func() bool { return strings.Join(m.bodies(), "|") == strings.Join(want, "|") }
}

func TestMessagesGoBothWays(t *testing.T) {
	a, b := newMachines(t)
	a.start()
	b.start()
	a.say("from a")
	eventually(t, "b has a's message", is(b, "from a"))
	b.say("from b")
	eventually(t, "a has b's message", is(a, "from a", "from b"))
	eventually(t, "both confirmed", func() bool { return a.waiting(nodeB) == 0 && b.waiting(nodeA) == 0 })

	msgs, _ := b.log.Latest(t.Context(), "general", 1)
	if got, _ := b.log.Latest(t.Context(), "general", 2); got[0].NodeID != nodeA || got[0].Sender() != "crow@laptop" {
		t.Errorf("b stored a's message as %+v", got[0])
	}
	if len(msgs) != 1 || a.net.openedCount() != 1 {
		t.Errorf("one pair should keep one connection, opened %d", a.net.openedCount())
	}
	eventually(t, "status", func() bool {
		s := a.mesh.Status()
		return len(s) == 1 && s[0] == PeerStatus{Machine: "server", State: "connected", Via: "direct"}
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.arrived != 1 {
		t.Errorf("the daemon was told of %d arrivals, want 1", b.arrived)
	}
	for _, m := range []*machine{a, b} {
		if s, err := m.st.ChatSignals(t.Context()); err != nil || len(s) != 0 {
			t.Errorf("a connected pair left its introduction in the database: %v %v", s, err)
		}
	}
}

func TestABacklogArrivesInOrderAndOnce(t *testing.T) {
	a, b := newMachines(t)
	var want []string
	for i := range 3*window + 5 {
		want = append(want, fmt.Sprintf("m%03d", i))
	}
	a.start()
	for _, w := range want[:50] {
		a.say(w)
	}
	b.start()
	for _, w := range want[50:] {
		a.say(w)
	}
	eventually(t, "the backlog", func() bool { return len(b.bodies()) >= len(want) })
	settle()
	if got := b.bodies(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("b has %d messages, in this order: %v", len(got), got)
	}
}

func TestAnAwayMachineGetsItsMessagesFromTheDatabase(t *testing.T) {
	a, b := newMachines(t)
	a.start()
	a.net.set(true, false)
	a.say("while you were out")
	eventually(t, "the message waits in the database", func() bool { return b.held() == 1 })

	b.start() // still no direct connection
	eventually(t, "b read it from the database", is(b, "while you were out"))
	eventually(t, "b took it out", func() bool { return b.held() == 0 })
	if msgs, _ := b.log.Latest(t.Context(), "general", 1); msgs[0].NodeID != nodeA || msgs[0].Machine != "laptop" {
		t.Errorf("stored as %+v", msgs[0])
	}
	if a.waiting(nodeB) != 1 {
		t.Error("only b itself can confirm a message")
	}

	a.net.set(false, false)
	eventually(t, "b confirmed it over the connection", func() bool { return a.waiting(nodeB) == 0 })
	settle()
	if got := b.bodies(); len(got) != 1 {
		t.Errorf("the message was stored twice: %v", got)
	}
	if b.held() != 0 {
		t.Error("a confirmed message is back in the database")
	}
}

func TestHeldMessagesExpire(t *testing.T) {
	a, b := newMachines(t)
	a.net.set(true, false)
	a.start()
	a.say("too old by then")
	eventually(t, "held", func() bool { return b.held() == 1 })
	// The hold window, by the sender's setting, is over.
	a.set(func(s *Settings) { s.Hold = time.Nanosecond })
	time.Sleep(1100 * time.Millisecond) // held_at counts in seconds
	eventually(t, "expired", func() bool { return b.held() == 0 })
	b.start()
	settle()
	if got := b.bodies(); len(got) != 0 {
		t.Errorf("an expired message arrived: %v", got)
	}
}

func TestHoldingOffKeepsBodiesOutOfTheDatabase(t *testing.T) {
	a, b := newMachines(t)
	a.set(func(s *Settings) { s.Hold = 0 })
	a.start()
	a.net.set(true, false)
	a.say("not for the server")
	settle()
	if b.held() != 0 {
		t.Fatal("offline_hold_days = 0 still put a message in the database")
	}
	a.net.set(false, false)
	b.start()
	eventually(t, "it comes over the connection instead", is(b, "not for the server"))
}

func TestASilentConnectionIsReplaced(t *testing.T) {
	a, b := newMachines(t)
	a.start()
	b.start()
	eventually(t, "connected", func() bool { return a.net.openedCount() == 1 })
	a.net.set(false, true)
	b.say("into the void") // from the side that does not offer
	eventually(t, "a new connection", func() bool { return a.net.openedCount() > 1 })
	a.net.set(false, false)
	eventually(t, "delivered", func() bool { return is(a, "into the void")() && b.waiting(nodeA) == 0 })
}

// A machine that connects and never confirms anything (its log is broken, say)
// is tried less and less often: each try writes to the shared database.
func TestAMachineThatNeverConfirmsIsTriedLessOften(t *testing.T) {
	a, b := newMachines(t)
	a.net.set(false, true)
	a.timing.Ack, a.timing.Retry, a.timing.RetryMax = 50*time.Millisecond, 100*time.Millisecond, 10*time.Second
	b.timing = a.timing
	a.start()
	b.start()
	a.say("anyone?")
	time.Sleep(2 * time.Second)
	// 100, 200, 400, 800 ms between tries; without backing off, one every 80.
	if n := a.net.openedCount(); n < 2 || n > 8 {
		t.Errorf("connected %d times in 2s", n)
	}
	a.net.set(false, false)
	eventually(t, "delivered once it works", is(b, "anyone?"))
}

func TestWaitingForAnAnswerPullsLessAndLess(t *testing.T) {
	a, _ := newMachines(t) // b is up, and never answers
	a.timing.Attempt, a.timing.Retry, a.timing.RetryMax = 600*time.Millisecond, time.Hour, time.Hour
	a.start()
	eventually(t, "giving up", func() bool { st := a.mesh.Status(); return len(st) == 1 && st[0].State == "retrying" })
	if n := a.pulls.Load(); n < 1 || n > 8 { // at 0, 1, 3, 7, 15, 31 ticks; every tick would be 60
		t.Errorf("pulled %d times in one try", n)
	}
}

// failFor cannot hold a message for one machine.
type failFor struct {
	ports.ChatPeerStore
	node    string
	expired atomic.Int32
}

func (f *failFor) HoldChat(ctx context.Context, to string, m domain.ChatMessage, at time.Time) error {
	if to == f.node {
		return errors.New("no room")
	}
	return f.ChatPeerStore.HoldChat(ctx, to, m, at)
}

func (f *failFor) ExpireHeldChat(ctx context.Context, cutoff time.Time) (int64, error) {
	f.expired.Add(1)
	return f.ChatPeerStore.ExpireHeldChat(ctx, cutoff)
}

func TestOneMachinesFailureDoesNotStopTheRest(t *testing.T) {
	a, b := newMachines(t)
	const nodeC = "cccccccccccccccc"
	c, err := store.OpenAs(a.path, nodeC)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	if err := c.UpsertNode(t.Context(), domain.NodeInfo{Label: "third", StartedAt: time.Now(), LastSeen: time.Now(), ChatEnabled: true}); err != nil {
		t.Fatal(err)
	}
	st := &failFor{ChatPeerStore: a.st, node: nodeB}
	a.peers = st
	a.net.set(true, false)
	a.start()
	a.say("to both")
	eventually(t, "held for the third machine", func() bool { got, err := c.HeldChat(t.Context(), 10); return err == nil && len(got) == 1 })
	before := st.expired.Load()
	eventually(t, "old messages still cleared out", func() bool { return st.expired.Load() > before })
	if b.held() != 0 {
		t.Error("control: b's message was held after all")
	}
}

// A machine without chat is not read from, and one that is running cannot be
// pruned: what it leaves behind when chat goes off would stay for good.
func TestTurningChatOffTakesBackWhatWaits(t *testing.T) {
	a, b := newMachines(t)
	a.start() // b is up but never answers, so both an offer and a message wait
	a.say("never mind")
	left := func() (held, offers int) {
		got, err := b.st.HeldChat(t.Context(), 10)
		signals, err2 := b.st.ChatSignals(t.Context())
		if err != nil || err2 != nil {
			t.Fatal(err, err2)
		}
		return len(got), len(signals)
	}
	eventually(t, "both waiting", func() bool { held, offers := left(); return held == 1 && offers == 1 })
	a.set(func(s *Settings) { s.Enabled = false }) // its nodes row still says it has chat, so b would see the message
	eventually(t, "both taken back", func() bool { held, offers := left(); return held+offers == 0 })
	settle()
	if held, offers := left(); held+offers != 0 {
		t.Errorf("%d message(s) and %d offer(s) came back", held, offers)
	}
	a.set(func(s *Settings) { s.Enabled = true })
	b.start()
	eventually(t, "delivered once chat is on again", is(b, "never mind"))
}

func TestALostConnectionComesBack(t *testing.T) {
	a, b := newMachines(t)
	a.start()
	b.start()
	eventually(t, "connected", func() bool { return a.net.openedCount() == 1 })
	a.net.cut()
	a.say("after the cut")
	eventually(t, "delivered", is(b, "after the cut"))

	b.stop() // and across a restart of the other daemon
	a.say("while b restarts")
	b.start()
	eventually(t, "delivered after a restart", is(b, "after the cut", "while b restarts"))
}

type stoppedClock struct{ now time.Time }

func (c stoppedClock) Now() time.Time { return c.now }

// A relay that expires its channels after four minutes ends every quiet
// connection at about 4m35s. That must be replaced at once, each time: counted
// as failed tries, the pauses grow to ten minutes. The production timing is
// used on purpose.
func TestAQuietConnectionThatLastedIsReplacedAtOnce(t *testing.T) {
	timing := Timing{}.withDefaults()
	const before = 3 // failed tries in a row, before this connection opened
	for name, tc := range map[string]struct {
		lasted   time.Duration
		inFlight bool
		failures int
		wait     time.Duration
	}{
		"a relay's four minutes": {lasted: 4*time.Minute + 35*time.Second, failures: 0, wait: timing.Retry / 6},
		"gone almost at once":    {lasted: time.Minute, failures: before + 1, wait: timing.Retry << before},
		"never confirmed":        {lasted: 4*time.Minute + 35*time.Second, inFlight: true, failures: before + 1, wait: timing.Retry << before},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			m := New(Options{Self: nodeA, Clock: stoppedClock{now}})
			net := &fakeNet{}
			p := &peer{id: nodeB, machine: "server", failures: before,
				link: &link{conn: net.conn(), flight: map[string]time.Time{}, since: now.Add(-tc.lasted)}}
			if tc.inFlight {
				p.link.flight["m1"] = now
			}
			m.loseWorking(p, "it was closed")
			if p.link != nil || p.failures != tc.failures || p.nextTry.Sub(now) != tc.wait {
				t.Errorf("failures %d, next try in %s; want %d and %s", p.failures, p.nextTry.Sub(now), tc.failures, tc.wait)
			}
		})
	}
}

func TestPausingOrTurningOffDisconnects(t *testing.T) {
	for name, change := range map[string]func(*Settings, bool){
		"sync_paused":  func(s *Settings, off bool) { s.Paused = off },
		"chat.enabled": func(s *Settings, off bool) { s.Enabled = !off },
	} {
		t.Run(name, func(t *testing.T) {
			a, b := newMachines(t)
			a.start()
			b.start()
			eventually(t, "connected", func() bool { return a.net.openedCount() == 1 })
			b.set(func(s *Settings) { change(s, true) })
			eventually(t, "disconnected", func() bool {
				a.net.mu.Lock()
				defer a.net.mu.Unlock()
				select {
				case <-a.net.live[0].closed:
					return true
				default:
					return false
				}
			})
			a.say("hello?")
			settle()
			if got := b.bodies(); len(got) != 0 {
				t.Fatalf("a machine that is off received %v", got)
			}
			b.set(func(s *Settings) { change(s, false) })
			eventually(t, "delivered once back on", is(b, "hello?"))
		})
	}
}

// A machine without chat is not contacted and nothing piles up for it.
func TestAMachineWithoutChatIsLeftAlone(t *testing.T) {
	a, b := newMachines(t)
	b.seen(false)
	a.start()
	a.say("anyone?")
	settle()
	if n := a.waiting(nodeB); n != 0 || b.held() != 0 || len(a.mesh.Status()) != 0 {
		t.Errorf("waiting %d, held %d, status %v", n, b.held(), a.mesh.Status())
	}
}

// "offline" sends the operator to look at the other machine and "retrying" at
// the network, so neither may be said of the wrong one. Only the lower id
// offers: b, which waits to be called, must not call a live machine offline.
func TestStatusTellsAnAbsentMachineFromAnUnreachableOne(t *testing.T) {
	a, b := newMachines(t)
	a.net.set(true, false)
	state := func(m *machine, want ...string) func() bool {
		return func() bool { st := m.mesh.Status(); return len(st) == 1 && slices.Contains(want, st[0].State) }
	}
	b.start()
	eventually(t, "b waiting for a's call", state(b, "connecting"))
	a.start()
	eventually(t, "a failing to reach b", state(a, "retrying"))
	gone := time.Now().Add(-10 * time.Minute)
	if err := b.st.UpsertNode(context.Background(), domain.NodeInfo{Label: b.label, StartedAt: gone, LastSeen: gone, ChatEnabled: true}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "b seen as offline", state(a, "offline"))
	settle()
	if !state(a, "offline")() {
		t.Errorf("a dead machine reads %v", a.mesh.Status())
	}
}

// What was said while chat stayed on this machine must not go out later.
func TestLocalMessagesStayLocal(t *testing.T) {
	a, b := newMachines(t)
	a.set(func(s *Settings) { s.Remote = false })
	a.start()
	a.say("just us")
	settle()
	a.set(func(s *Settings) { s.Remote = true })
	b.start()
	a.say("everyone")
	eventually(t, "the later message", func() bool { return len(b.bodies()) > 0 })
	settle()
	if !is(b, "everyone")() {
		t.Errorf("b has %v", b.bodies())
	}
}

// The other machine's build is not ours to trust: a bad message is dropped, not
// stored and not waited on, and it cannot say who sent it.
func TestABadMessageIsDroppedAndDoesNotBlockTheRest(t *testing.T) {
	a, b := newMachines(t)
	for _, m := range []domain.ChatMessage{
		{ID: "1", Channel: "general", Agent: "crow", Body: "\x1b[2J"},
		{ID: "2", Channel: "general", Agent: "x@y: hi", Body: "forged name"},
		{ID: "3", Channel: "No Such", Agent: "crow", Body: "bad channel"},
		{ID: "4", Channel: "general", Agent: "crow", Machine: "elsewhere", Body: "\x1b[31mred\x1b[0m", SentAt: time.Now().Add(time.Hour)},
	} {
		m.NodeID = nodeA
		if _, err := a.log.Append(t.Context(), m); err != nil {
			t.Fatal(err)
		}
	}
	a.start()
	b.start()
	eventually(t, "the good one", is(b, "red"))
	eventually(t, "all settled", func() bool { return a.waiting(nodeB) == 0 })
	got, _ := b.log.Latest(t.Context(), "general", 1)
	if got[0].Machine != "laptop" || got[0].NodeID != nodeA || got[0].SentAt.After(time.Now()) {
		t.Errorf("stored as %+v", got[0])
	}
}

func TestAnAnswerToAnotherOfferIsIgnored(t *testing.T) {
	a, b := newMachines(t)
	if err := b.st.PutChatSignal(t.Context(), nodeA, `{"session":"old","kind":"answer","sdp":"junk"}`, time.Now()); err != nil {
		t.Fatal(err)
	}
	a.start()
	eventually(t, "a offers", func() bool { s, _ := b.st.ChatSignals(t.Context()); return s[nodeA] != "" })
	b.start()
	a.say("hi")
	eventually(t, "connected all the same", is(b, "hi"))
}
