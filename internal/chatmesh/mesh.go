// Package chatmesh carries `hap chat` messages between the machines that share
// a database. Every pair of running daemons keeps one direct connection; the
// database introduces them (one row each way) and holds a message only when
// its recipient cannot be reached.
//
// Delivery is at least once and stored once: a message stays in the outbox
// (internal/chatlog) until the other machine confirms it is on disk, is sent
// again on every new connection, and a second copy is dropped by its id.
//
// All state belongs to the goroutine running Run. Everything slow happens on
// others, which hand their result back through do.
package chatmesh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

// Settings are read again on every step, so a config change needs no restart.
type Settings struct {
	Enabled bool
	// Remote is false while other machines cannot be reached at all: a local
	// database, or no transport.
	Remote bool
	// Paused is database.sync_paused: this machine is off the wire.
	Paused bool
	// Hold is how long an undelivered message may wait in the shared database;
	// zero never puts one there.
	Hold    time.Duration
	Servers ports.PeerServers
}

// Timing is how patient the mesh is. Zero fields take the defaults.
type Timing struct {
	Tick time.Duration // between two looks at the database
	// Attempt bounds one try to connect: an answer waits for the other
	// machine's next look at the shared database.
	Attempt time.Duration
	// Retry is the pause after a failed try; it doubles up to RetryMax.
	Retry, RetryMax time.Duration
	// Ack is how long a sent message may go unconfirmed before the connection
	// counts as dead.
	Ack time.Duration
	// HoldAfter is how long a message waits for a connection before it is put
	// in the shared database.
	HoldAfter time.Duration
	// Expire is how often this machine clears out what it held for too long.
	Expire time.Duration
}

func (t Timing) withDefaults() Timing {
	def := func(d *time.Duration, v time.Duration) {
		if *d == 0 {
			*d = v
		}
	}
	def(&t.Tick, 3*time.Second)
	def(&t.Attempt, 2*time.Minute)
	def(&t.Retry, 30*time.Second)
	def(&t.RetryMax, 10*time.Minute)
	def(&t.Ack, 30*time.Second)
	def(&t.HoldAfter, time.Minute)
	def(&t.Expire, time.Hour)
	return t
}

// window is how many unconfirmed messages one connection carries at a time.
const window = 32

// batch bounds one step's work on held messages.
const batch = 100

// Options wire a Mesh. Every field but Timing is required.
type Options struct {
	Self      string // this node's id
	Log       ports.ChatOutbox
	Store     ports.ChatPeerStore
	Transport ports.PeerTransport
	Settings  func() Settings
	Clock     ports.Clock
	Arrived   func() // new messages are in the log
	PushNow   func() // send this node's database changes at once
	PullSoon  func() // look for other nodes' database changes soon
	Timing    Timing
}

// PeerStatus is one other machine, for `hap status`.
type PeerStatus struct {
	Machine string
	// State is "connected", "connecting", "retrying" or "offline".
	State   string
	Via     string // "direct" or "relay" while connected
	Waiting int    // messages it has not confirmed
	Error   string // why the last try failed
}

// Mesh is this machine's half of every connection.
type Mesh struct {
	opt   Options
	poke  chan struct{}
	calls chan func()

	peers   map[string]*peer
	started bool // this process has cleared its predecessor's signals
	// withdrawn: chat is off and nothing of this machine's is left in the
	// shared database.
	withdrawn bool
	expired   time.Time

	mu     sync.Mutex
	status []PeerStatus
}

type peer struct {
	id, machine string
	startedAt   time.Time
	live        bool // its daemon is running
	try         *try
	link        *link
	answered    string // the last offer handled, by session
	failures    int
	nextTry     time.Time
	err         string
}

// try is one attempt to connect, from the first step to an open connection.
type try struct {
	session  string
	offering bool
	accepted bool
	since    time.Time
	// Looking for the answer costs a round trip to the server each time, so the
	// looks get rarer. The regular pull goes on by itself.
	nextPull time.Time
	pullGap  time.Duration
	conn     ports.PeerConn // nil until described
	cancel   context.CancelFunc
}

type link struct {
	conn     ports.PeerConn
	flight   map[string]time.Time // sent and unconfirmed, by message id
	since    time.Time
	acked    bool // it confirmed something
	received bool // something it sent was stored
}

// settled is how many times Ack a connection without traffic has to last before
// it counts as having worked: two minutes. It has to stay well under four. Some
// TURN servers (free.expressturn.com) expire a channel after 240 seconds, while
// Pion renews one only every five minutes and has no setting for it, so a
// connection through such a server ends at about 4m35s, every time. Counted as failures, those ends would push
// the next try out to RetryMax.
const settled = 4

// signal is what one machine writes for another in the shared database.
type signal struct {
	Session string `json:"session"` // chosen by the offering side, echoed by the other
	Kind    string `json:"kind"`    // "offer" or "answer"
	SDP     string `json:"sdp"`
}

// frame is one message on a connection.
type frame struct {
	Type    string `json:"t"` // "msg" or "ack"
	ID      string `json:"id"`
	Channel string `json:"channel,omitempty"`
	Agent   string `json:"agent,omitempty"`
	SentAt  int64  `json:"sent_at,omitempty"`
	Body    string `json:"body,omitempty"`
}

func (f frame) encode() []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(f) // strings and an integer always encode
	return b.Bytes()
}

// New returns a mesh; Run starts it.
func New(opt Options) *Mesh {
	opt.Timing = opt.Timing.withDefaults()
	return &Mesh{opt: opt, poke: make(chan struct{}, 1), calls: make(chan func()), peers: map[string]*peer{}}
}

// Poke asks for a step now: a message was posted, or the database changed.
func (m *Mesh) Poke() {
	select {
	case m.poke <- struct{}{}:
	default:
	}
}

// Status is the machines known to have chat on, as of the last step.
func (m *Mesh) Status() []PeerStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.status)
}

// Run drives the mesh until ctx ends, then closes every connection.
func (m *Mesh) Run(ctx context.Context) {
	defer m.disconnect()
	tick := time.NewTicker(m.opt.Timing.Tick)
	defer tick.Stop()
	m.step(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			m.step(ctx)
		case <-m.poke:
			m.step(ctx)
		case call := <-m.calls:
			call()
		}
	}
}

// do runs fn on the mesh's goroutine; false means the mesh has ended.
func (m *Mesh) do(ctx context.Context, fn func()) bool {
	select {
	case m.calls <- fn:
		return true
	case <-ctx.Done():
		return false
	}
}

func (m *Mesh) step(ctx context.Context) {
	if err := m.work(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("chat: exchanging messages with other machines failed; will retry", "error", err)
	}
}

func (m *Mesh) work(ctx context.Context) error {
	s, now := m.opt.Settings(), m.opt.Clock.Now()
	defer m.publish(ctx)
	if !s.Enabled || !s.Remote {
		m.disconnect()
		m.peers = map[string]*peer{}
		if !s.Enabled {
			return m.withdraw(ctx, s, now)
		}
		// Still moves past what is posted now, so that switching to a shared
		// database later does not send out what was said while chat was local.
		return m.opt.Log.Address(ctx, m.opt.Self, nil, now)
	}
	m.withdrawn = false
	live, err := m.meet(ctx, now)
	if err != nil {
		return err
	}
	if s.Paused {
		m.disconnect()
		return nil
	}
	if !m.started {
		// A signal from the process before this one names a connection that died
		// with it.
		if err := m.opt.Store.ClearChatSignals(ctx, ""); err != nil {
			return err
		}
		m.started = true
	}
	// From here on one failure must not keep the rest from their turn: what is
	// wrong with one machine's messages is no reason to stop serving another.
	errs := []error{m.takeHeld(ctx), m.readSignals(ctx, s, now)}
	for id, p := range m.peers {
		m.connect(ctx, s, p, live[id], now)
		errs = append(errs, m.flush(ctx, p, now))
		if s.Hold > 0 {
			errs = append(errs, m.hold(ctx, p, now))
		}
	}
	if now.Sub(m.expired) >= m.opt.Timing.Expire {
		_, err := m.opt.Store.ExpireHeldChat(ctx, now.Add(-s.Hold))
		if err == nil {
			m.expired = now
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// withdraw takes back everything this machine left in the shared database once
// chat is off: messages nobody will fetch any more, since a machine without chat
// is not read from, and the addresses in an unanswered offer. Nothing would
// ever expire them otherwise.
func (m *Mesh) withdraw(ctx context.Context, s Settings, now time.Time) error {
	if m.withdrawn || !s.Remote {
		return nil
	}
	_, err := m.opt.Store.ExpireHeldChat(ctx, now.Add(24*time.Hour)) // all of it
	if err = errors.Join(err, m.opt.Store.ClearChatSignals(ctx, "")); err == nil {
		m.withdrawn = true
	}
	return err
}

// meet refreshes who is out there and queues new messages for all of them. It
// returns which are running now.
func (m *Mesh) meet(ctx context.Context, now time.Time) (map[string]bool, error) {
	nodes, err := m.opt.Store.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	live, known := map[string]bool{}, map[string]bool{}
	var ids []string
	for _, n := range nodes {
		// A machine unheard of for as long as messages are kept is gone.
		if n.ID == m.opt.Self || !n.ChatEnabled || domain.NodeOfflineLongerThan(n.LastSeen, now, chatlog.Retention) {
			continue
		}
		p := m.peers[n.ID]
		if p == nil {
			p = &peer{id: n.ID}
			m.peers[n.ID] = p
		}
		p.machine = domain.ChatMachine(n.Label, "", n.ID)
		known[n.ID], live[n.ID] = true, !domain.NodeStale(n, now)
		p.live = live[n.ID]
		if !live[n.ID] || !n.StartedAt.Equal(p.startedAt) {
			// A daemon that just came up is worth trying at once.
			p.failures, p.nextTry, p.startedAt = 0, time.Time{}, n.StartedAt
		}
		ids = append(ids, n.ID)
	}
	for id, p := range m.peers {
		if !known[id] {
			m.drop(p)
			delete(m.peers, id)
		}
	}
	return live, m.opt.Log.Address(ctx, m.opt.Self, ids, now)
}

// readSignals acts on what the other machines wrote: an offer is answered, an
// answer completes the offer it names. The machine with the lower id offers, so
// two never offer to each other at once.
func (m *Mesh) readSignals(ctx context.Context, s Settings, now time.Time) error {
	signals, err := m.opt.Store.ChatSignals(ctx)
	if err != nil {
		return err
	}
	for from, payload := range signals {
		p := m.peers[from]
		var sig signal
		if p == nil || json.Unmarshal([]byte(payload), &sig) != nil || sig.Session == "" {
			continue
		}
		switch {
		case sig.Kind == "offer" && from < m.opt.Self && sig.Session != p.answered:
			// A new offer while connected means the other side lost the
			// connection. The old one is replaced when the new one opens.
			m.abandon(p)
			p.answered = sig.Session
			m.begin(ctx, p, sig.Session, false, now, func(ctx context.Context) (ports.PeerConn, string, error) {
				return m.opt.Transport.Answer(ctx, s.Servers, sig.SDP)
			})
		case sig.Kind == "answer" && p.try != nil && p.try.offering && !p.try.accepted &&
			p.try.conn != nil && p.try.session == sig.Session:
			p.try.accepted = true
			if err := p.try.conn.Accept(sig.SDP); err != nil {
				m.fail(ctx, p, err.Error())
			}
		}
	}
	return nil
}

// connect keeps the connection to p alive or tries to open it.
func (m *Mesh) connect(ctx context.Context, s Settings, p *peer, live bool, now time.Time) {
	if p.link != nil {
		for _, at := range p.link.flight {
			if now.Sub(at) > m.opt.Timing.Ack {
				m.lose(p, p.link.acked, "the other machine stopped confirming")
				break
			}
		}
	}
	if t := p.try; t != nil {
		if now.Sub(t.since) > m.opt.Timing.Attempt {
			m.fail(ctx, p, "no connection within "+m.opt.Timing.Attempt.String())
		} else if t.offering && t.conn != nil && !t.accepted && !now.Before(t.nextPull) {
			t.pullGap = max(2*t.pullGap, m.opt.Timing.Tick)
			t.nextPull = now.Add(t.pullGap)
			m.opt.PullSoon()
		}
		return
	}
	if p.link != nil || !live || m.opt.Self > p.id || now.Before(p.nextTry) {
		return
	}
	m.begin(ctx, p, chatlog.NewID(), true, now, func(ctx context.Context) (ports.PeerConn, string, error) {
		return m.opt.Transport.Offer(ctx, s.Servers)
	})
}

// begin starts a try: describe this side off the loop, then publish it.
func (m *Mesh) begin(ctx context.Context, p *peer, session string, offering bool, now time.Time,
	describe func(context.Context) (ports.PeerConn, string, error)) {
	tctx, cancel := context.WithCancel(ctx)
	t := &try{session: session, offering: offering, since: now, cancel: cancel}
	p.try = t
	kind := "answer"
	if offering {
		kind = "offer"
	}
	go func() {
		conn, sdp, err := describe(tctx)
		ok := m.do(ctx, func() {
			switch {
			case p.try != t: // given up meanwhile
				if conn != nil {
					conn.Close()
				}
				return
			case err != nil:
				m.fail(ctx, p, err.Error())
				return
			}
			t.conn = conn
			payload, _ := json.Marshal(signal{Session: session, Kind: kind, SDP: sdp})
			if err := m.opt.Store.PutChatSignal(ctx, p.id, string(payload), m.opt.Clock.Now()); err != nil {
				m.fail(ctx, p, err.Error())
				return
			}
			m.opt.PushNow()
			go m.serve(ctx, p, t, conn)
		})
		if !ok && conn != nil {
			conn.Close()
		}
	}()
}

// serve reports one connection's life to the loop: opened, each frame, closed.
func (m *Mesh) serve(ctx context.Context, p *peer, t *try, conn ports.PeerConn) {
	defer conn.Close()
	ended := func() {
		m.do(ctx, func() {
			switch {
			case p.link != nil && p.link.conn == conn:
				m.loseWorking(p, "it was closed")
			case p.try == t:
				m.fail(ctx, p, "the connection could not be opened")
			}
		})
	}
	select {
	case <-ctx.Done():
		return
	case <-conn.Closed():
		ended()
		return
	case <-conn.Opened():
	}
	m.do(ctx, func() {
		if p.try != t {
			conn.Close()
			return
		}
		m.unlink(p)
		// failures stands until the connection proves itself (lose).
		p.try, p.link, p.err = nil, &link{conn: conn, flight: map[string]time.Time{}, since: m.opt.Clock.Now()}, ""
		m.clearSignal(ctx, p)
		slog.Info("chat: connected", "machine", p.machine, "via", conn.Via())
		m.Poke()
	})
	for {
		select {
		case <-ctx.Done():
			return
		case raw := <-conn.Recv():
			m.do(ctx, func() { m.receive(ctx, p, conn, raw) })
		case <-conn.Closed():
			ended()
			return
		}
	}
}

func (m *Mesh) receive(ctx context.Context, p *peer, conn ports.PeerConn, raw []byte) {
	if p.link == nil || p.link.conn != conn {
		return
	}
	var f frame
	if err := json.Unmarshal(raw, &f); err != nil {
		m.lose(p, false, "it sent unreadable data: "+err.Error())
		return
	}
	switch f.Type { // an unknown type is a newer build's; ignored
	case "ack":
		delete(p.link.flight, f.ID)
		p.link.acked, p.failures = true, 0
		if len(p.link.flight) == 0 {
			m.Poke() // room for the next window
		}
		held, err := m.opt.Log.Delivered(ctx, p.id, f.ID)
		if err == nil && held {
			err = m.opt.Store.DropHeldChat(ctx, p.id, f.ID)
		}
		if err != nil {
			slog.Warn("chat: could not record a delivery; the message will be sent again", "machine", p.machine, "error", err)
		}
	case "msg":
		if m.store(ctx, domain.ChatMessage{ID: f.ID, Channel: f.Channel, Agent: f.Agent,
			SentAt: time.UnixMilli(f.SentAt), Body: f.Body}, p.id, p.machine) != nil {
			return // not confirmed, so it comes again
		}
		p.link.received = true
		if err := conn.Send(frame{Type: "ack", ID: f.ID}.encode()); err != nil {
			m.loseWorking(p, err.Error())
		}
	}
}

// store checks and saves a message from node. An error means it should be
// offered again; one that can never be accepted is logged and reported as done,
// or it would block everything behind it.
func (m *Mesh) store(ctx context.Context, msg domain.ChatMessage, node, machine string) error {
	clean, err := domain.ChatFromPeer(msg, node, machine, m.opt.Clock.Now())
	if err != nil {
		slog.Warn("chat: refused a message from another machine", "machine", machine, "error", err)
		return nil
	}
	seq, err := m.opt.Log.Append(ctx, clean)
	if err != nil {
		slog.Warn("chat: could not store a message from another machine", "machine", machine, "error", err)
		return err
	}
	if seq > 0 {
		m.opt.Arrived()
	}
	return nil
}

// takeHeld stores the messages that waited for this machine in the shared
// database, then removes them there. The store hands over only those from a
// machine of the fleet that has chat on.
func (m *Mesh) takeHeld(ctx context.Context) error {
	msgs, err := m.opt.Store.HeldChat(ctx, batch)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		machine := msg.Machine
		if p := m.peers[msg.NodeID]; p != nil {
			machine = p.machine
		}
		if err := m.store(ctx, msg, msg.NodeID, machine); err != nil {
			return err
		}
		if err := m.opt.Store.TakeHeldChat(ctx, msg.ID); err != nil {
			return err
		}
	}
	return nil
}

// flush sends what p has not confirmed, oldest first, a window at a time.
func (m *Mesh) flush(ctx context.Context, p *peer, now time.Time) error {
	if p.link == nil {
		return nil
	}
	msgs, err := m.opt.Log.Undelivered(ctx, p.id, window)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		if _, sent := p.link.flight[msg.ID]; sent {
			continue
		}
		f := frame{Type: "msg", ID: msg.ID, Channel: msg.Channel, Agent: msg.Agent, SentAt: msg.SentAt.UnixMilli(), Body: msg.Body}
		if err := p.link.conn.Send(f.encode()); err != nil {
			m.loseWorking(p, err.Error())
			return nil
		}
		p.link.flight[msg.ID] = now
	}
	return nil
}

// hold leaves messages p has not confirmed in time in the shared database.
func (m *Mesh) hold(ctx context.Context, p *peer, now time.Time) error {
	msgs, err := m.opt.Log.Overdue(ctx, p.id, now.Add(-m.opt.Timing.HoldAfter), batch)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		if err := m.opt.Store.HoldChat(ctx, p.id, msg, now); err != nil {
			return err
		}
		if err := m.opt.Log.MarkHeld(ctx, p.id, msg.Seq); err != nil {
			return err
		}
	}
	return nil
}

// fail ends the current try and schedules the next.
func (m *Mesh) fail(ctx context.Context, p *peer, why string) {
	m.abandon(p)
	m.clearSignal(ctx, p)
	slog.Info("chat: could not connect to another machine", "machine", p.machine, "reason", why, "next_try_in", m.backOff(p, why))
}

// backOff schedules the next try, later after each failure in a row.
func (m *Mesh) backOff(p *peer, why string) time.Duration {
	wait := min(m.opt.Timing.Retry<<min(p.failures, 10), m.opt.Timing.RetryMax)
	p.failures++
	p.nextTry, p.err = m.opt.Clock.Now().Add(wait), why
	return wait
}

// lose closes a connection that failed. One that worked is replaced at once.
// One that opened and then never did its job counts as a failed try, or a
// machine that cannot store messages would be connected to forever, a few
// writes to the shared database each time.
func (m *Mesh) lose(p *peer, worked bool, why string) {
	if p.link == nil {
		return
	}
	m.unlink(p)
	if worked {
		p.failures = 0
	} else {
		m.backOff(p, why)
	}
	slog.Info("chat: disconnected", "machine", p.machine, "reason", why, "next_try_in", p.nextTry.Sub(m.opt.Clock.Now()).Round(time.Second))
}

// loseWorking is lose for a fault that says nothing about the other machine:
// the connection worked if it carried anything, or was simply quiet for long.
func (m *Mesh) loseWorking(p *peer, why string) {
	if l := p.link; l != nil {
		quiet := len(l.flight) == 0 && m.opt.Clock.Now().Sub(l.since) > settled*m.opt.Timing.Ack
		m.lose(p, l.acked || l.received || quiet, why)
	}
}

func (m *Mesh) clearSignal(ctx context.Context, p *peer) {
	if err := m.opt.Store.ClearChatSignals(ctx, p.id); err != nil {
		slog.Warn("chat: could not clear a connection request", "machine", p.machine, "error", err)
	}
}

// abandon gives up the current try, if any.
func (m *Mesh) abandon(p *peer) {
	if t := p.try; t != nil {
		p.try = nil
		t.cancel()
		if t.conn != nil {
			t.conn.Close()
		}
	}
}

// unlink closes the open connection, if any. See lose for one that failed.
func (m *Mesh) unlink(p *peer) {
	if l := p.link; l != nil {
		p.link = nil
		p.nextTry = m.opt.Clock.Now().Add(m.opt.Timing.Retry / 6)
		l.conn.Close()
	}
}

func (m *Mesh) drop(p *peer) {
	m.abandon(p)
	m.unlink(p)
}

func (m *Mesh) disconnect() {
	m.started = false // whatever is still in the database names what ends here
	for _, p := range m.peers {
		m.drop(p)
	}
}

func (m *Mesh) publish(ctx context.Context) {
	if len(m.peers) == 0 {
		m.mu.Lock()
		m.status = nil
		m.mu.Unlock()
		return
	}
	waiting, err := m.opt.Log.Waiting(ctx)
	if err != nil {
		return
	}
	out := make([]PeerStatus, 0, len(m.peers))
	now := m.opt.Clock.Now()
	for id, p := range m.peers {
		st := PeerStatus{Machine: p.machine, State: "offline", Waiting: waiting[id], Error: p.err}
		switch {
		case p.link != nil:
			st.State, st.Via = "connected", p.link.conn.Via()
		case p.try != nil:
			st.State = "connecting"
		case now.Before(p.nextTry):
			st.State = "retrying"
		case p.live:
			// The machine with the lower id offers; this one waits for it.
			st.State = "connecting"
		}
		out = append(out, st)
	}
	slices.SortFunc(out, func(a, b PeerStatus) int { return bytes.Compare([]byte(a.Machine), []byte(b.Machine)) })
	m.mu.Lock()
	m.status = out
	m.mu.Unlock()
}

// String helps a failing test say what the mesh thinks.
func (s PeerStatus) String() string {
	return fmt.Sprintf("%s %s %s waiting=%d %s", s.Machine, s.State, s.Via, s.Waiting, s.Error)
}
