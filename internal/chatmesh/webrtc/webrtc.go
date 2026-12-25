// Package webrtc connects two machines directly, for `hap chat`: WebRTC data
// channels (Pion), encrypted end to end. It is the ONLY file that may import
// Pion (see internal/privacy).
//
// What leaves the machine: a STUN request to the configured servers, which
// learn this machine's public address, and the connection to the other machine.
// When no direct path exists and a TURN server is configured, that server
// relays the encrypted traffic without being able to read it. The two
// descriptions, with each side's addresses and certificate fingerprint, travel
// through the operator's shared database, so only a machine that can write
// there can connect.
package webrtc

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/logging"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"
	"github.com/pion/webrtc/v4"

	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

const (
	// maxFrame bounds one received frame; the sender never comes near it.
	maxFrame = 64 << 10
	// gatherTimeout bounds the search for this machine's own addresses. What was
	// found by then is offered.
	gatherTimeout = 15 * time.Second
	// lostAfter is how long an established connection may be silent (Pion says
	// "disconnected" after ten seconds) before it is given up.
	lostAfter = 30 * time.Second
)

// Transport is the ports.PeerTransport over WebRTC.
type Transport struct{ relayOnly bool }

var _ ports.PeerTransport = (*Transport)(nil)

// New returns the transport.
func New() *Transport { return &Transport{} }

// NewRelayOnly returns a transport that never connects directly, to prove that
// a TURN server works.
func NewRelayOnly() *Transport { return &Transport{relayOnly: true} }

type conn struct {
	pc     *webrtc.PeerConnection
	recv   chan []byte
	opened chan struct{}
	closed chan struct{}
	once   sync.Once

	mu   sync.Mutex
	dc   *webrtc.DataChannel
	lost *time.Timer
}

// noChannels is the system's network, except that no TURN channel is ever set
// up through it. A channel only saves the relay some bytes per packet, and Pion
// uses Send indications until it has one. But some servers
// (free.expressturn.com) forget a channel after 240 seconds, while Pion renews
// one only after five minutes and has no setting for that: everything sent in
// between was lost, which cut every relayed connection after about 4m35s.
// What Send indications need, a permission, Pion renews every two minutes.
//
// This covers turn: over UDP and TCP. Inside turns: the requests are encrypted
// before they get here, and pass.
type noChannels struct{ transport.Net }

func (n noChannels) ListenPacket(network, address string) (net.PacketConn, error) {
	c, err := n.Net.ListenPacket(network, address)
	if err != nil {
		return nil, err
	}
	return packetSocket{c}, nil
}

func (n noChannels) DialTCP(network string, local, remote *net.TCPAddr) (transport.TCPConn, error) {
	c, err := n.Net.DialTCP(network, local, remote)
	if err != nil {
		return nil, err
	}
	return streamSocket{c}, nil
}

type packetSocket struct{ net.PacketConn }

func (s packetSocket) WriteTo(p []byte, to net.Addr) (int, error) {
	if isChannelBind(p) {
		return 0, errNoChannels
	}
	return s.PacketConn.WriteTo(p, to)
}

type streamSocket struct{ transport.TCPConn }

func (s streamSocket) Write(p []byte) (int, error) { // Pion writes one whole message at a time
	if isChannelBind(p) {
		return 0, errNoChannels
	}
	return s.TCPConn.Write(p)
}

// errNoChannels fails the request without an answer from the server, which Pion
// takes as "not yet". An error answer could make it close the whole allocation.
var errNoChannels = errors.New("TURN channels are not used")

// isChannelBind reports whether p is a TURN ChannelBind request (RFC 8656): its
// type, then after the length the cookie every STUN message carries.
func isChannelBind(p []byte) bool {
	return len(p) >= 20 && binary.BigEndian.Uint16(p) == 0x0009 && binary.BigEndian.Uint32(p[4:]) == 0x2112A442
}

func (t *Transport) open(s ports.PeerServers) (*conn, error) {
	sockets, err := stdnet.NewNet() // each time: it remembers the interfaces it found
	if err != nil {
		return nil, err
	}
	var se webrtc.SettingEngine
	se.SetNet(noChannels{sockets})
	// The answer comes back through a database that is polled, so a side may
	// wait a minute or more for the other to start: far longer than Pion's
	// defaults allow.
	se.SetICETimeouts(10*time.Second, 3*time.Minute, 5*time.Second)
	se.SetICEMaxBindingRequests(1000)
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	se.LoggerFactory = &logging.DefaultLoggerFactory{DefaultLogLevel: logging.LogLevelDisabled}
	var cfg webrtc.Configuration
	if len(s.STUN) > 0 {
		cfg.ICEServers = append(cfg.ICEServers, webrtc.ICEServer{URLs: s.STUN})
	}
	if s.TURN != "" {
		cfg.ICEServers = append(cfg.ICEServers, webrtc.ICEServer{URLs: []string{s.TURN}, Username: s.Username, Credential: s.Password})
	}
	if t.relayOnly {
		cfg.ICETransportPolicy = webrtc.ICETransportPolicyRelay
	}
	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).NewPeerConnection(cfg)
	if err != nil {
		return nil, err
	}
	c := &conn{pc: pc, recv: make(chan []byte, 64), opened: make(chan struct{}), closed: make(chan struct{})}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		c.mu.Lock()
		if c.lost != nil {
			c.lost.Stop()
			c.lost = nil
		}
		if state == webrtc.PeerConnectionStateDisconnected {
			c.lost = time.AfterFunc(lostAfter, c.Close)
		}
		c.mu.Unlock()
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			c.Close()
		}
	})
	return c, nil
}

func (c *conn) use(dc *webrtc.DataChannel) {
	c.mu.Lock()
	c.dc = dc
	c.mu.Unlock()
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		if len(m.Data) > maxFrame {
			c.Close()
			return
		}
		select {
		case c.recv <- m.Data:
		case <-c.closed:
		}
	})
	dc.OnClose(c.Close)
	dc.OnOpen(func() { close(c.opened) })
}

// Offer opens a connection and describes it for the other side.
func (t *Transport) Offer(ctx context.Context, s ports.PeerServers) (ports.PeerConn, string, error) {
	return t.describe(ctx, s, func(c *conn) (webrtc.SessionDescription, error) {
		dc, err := c.pc.CreateDataChannel("hap-chat", nil)
		if err != nil {
			return webrtc.SessionDescription{}, err
		}
		c.use(dc)
		return c.pc.CreateOffer(nil)
	})
}

// Answer opens the other end of an offered connection.
func (t *Transport) Answer(ctx context.Context, s ports.PeerServers, offer string) (ports.PeerConn, string, error) {
	return t.describe(ctx, s, func(c *conn) (webrtc.SessionDescription, error) {
		var first sync.Once
		c.pc.OnDataChannel(func(dc *webrtc.DataChannel) { first.Do(func() { c.use(dc) }) })
		if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
			return webrtc.SessionDescription{}, err
		}
		return c.pc.CreateAnswer(nil)
	})
}

// describe makes the local description and waits until it names every address
// this machine can be reached at: the two sides exchange one message each.
func (t *Transport) describe(ctx context.Context, s ports.PeerServers,
	make func(*conn) (webrtc.SessionDescription, error)) (ports.PeerConn, string, error) {
	c, err := t.open(s)
	if err != nil {
		return nil, "", err
	}
	desc, err := make(c)
	if err != nil {
		c.Close()
		return nil, "", err
	}
	gathered := webrtc.GatheringCompletePromise(c.pc)
	if err := c.pc.SetLocalDescription(desc); err != nil {
		c.Close()
		return nil, "", err
	}
	select {
	case <-gathered:
	case <-time.After(gatherTimeout):
	case <-ctx.Done():
		c.Close()
		return nil, "", ctx.Err()
	}
	local := c.pc.LocalDescription()
	if local == nil {
		c.Close()
		return nil, "", errors.New("the connection was closed before it was described")
	}
	return c, local.SDP, nil
}

func (c *conn) Accept(answer string) error {
	if err := c.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		return fmt.Errorf("the other machine's answer does not fit: %w", err)
	}
	return nil
}

func (c *conn) Opened() <-chan struct{} { return c.opened }
func (c *conn) Closed() <-chan struct{} { return c.closed }
func (c *conn) Recv() <-chan []byte     { return c.recv }

func (c *conn) Send(frame []byte) error {
	c.mu.Lock()
	dc := c.dc
	c.mu.Unlock()
	if dc == nil {
		return errors.New("the connection is not open")
	}
	return dc.Send(frame)
}

// Close never waits: Pion calls it from its own callbacks, which its Close
// waits for.
func (c *conn) Close() {
	c.once.Do(func() {
		close(c.closed)
		c.mu.Lock()
		if c.lost != nil {
			c.lost.Stop()
		}
		c.mu.Unlock()
		go func() { _ = c.pc.Close() }()
	})
}

func (c *conn) Via() string {
	sctp := c.pc.SCTP()
	if sctp == nil {
		return ""
	}
	pair, err := sctp.Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return ""
	}
	if pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay {
		return "relay"
	}
	return "direct"
}
