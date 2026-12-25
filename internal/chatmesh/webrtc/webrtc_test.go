package webrtc

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/logging"
	"github.com/pion/turn/v5"

	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/testutil"
)

func connect(t *testing.T, tr *Transport, s ports.PeerServers) (a, b ports.PeerConn) {
	t.Helper()
	a, offer, err := tr.Offer(t.Context(), s)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	b, answer, err := tr.Answer(t.Context(), s, offer)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	if err := a.Accept(answer); err != nil {
		t.Fatal(err)
	}
	for _, c := range []ports.PeerConn{a, b} {
		wait(t, "opened", c.Opened())
	}
	return a, b
}

func wait[T any](t *testing.T, what string, c <-chan T) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(testutil.Scale(15 * time.Second)):
		t.Fatalf("timed out: %s", what)
	}
	return v
}

func TestADirectConnection(t *testing.T) {
	a, b := connect(t, New(), ports.PeerServers{})
	big := strings.Repeat("x", 50<<10)
	for _, c := range [][2]ports.PeerConn{{a, b}, {b, a}} {
		if err := c[0].Send([]byte(big)); err != nil {
			t.Fatal(err)
		}
		if got := wait(t, "frame", c[1].Recv()); string(got) != big {
			t.Errorf("a %d byte frame arrived as %d bytes", len(big), len(got))
		}
	}
	if a.Via() != "direct" {
		t.Errorf("via %q", a.Via())
	}
	a.Close()
	wait(t, "the other side notices", b.Closed())
}

// relayServer runs a TURN server on this machine, over UDP and TCP, that
// forgets a channel after channelLifetime (zero: the standard ten minutes).
func relayServer(t *testing.T, channelLifetime time.Duration) ports.PeerServers {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp4", pc.LocalAddr().String())
	if err != nil {
		t.Fatal(err)
	}
	relay := &turn.RelayAddressGeneratorStatic{RelayAddress: net.ParseIP("127.0.0.1"), Address: "127.0.0.1"}
	quiet := &logging.DefaultLoggerFactory{DefaultLogLevel: logging.LogLevelDisabled}
	srv, err := turn.NewServer(turn.ServerConfig{Realm: "hap", LoggerFactory: quiet, ChannelBindTimeout: channelLifetime,
		AuthHandler: func(ra *turn.RequestAttributes) (string, []byte, bool) {
			return ra.Username, turn.GenerateAuthKey(ra.Username, ra.Realm, "secret"), ra.Username == "hap"
		},
		PacketConnConfigs: []turn.PacketConnConfig{{PacketConn: pc, RelayAddressGenerator: relay}},
		ListenerConfigs:   []turn.ListenerConfig{{Listener: l, RelayAddressGenerator: relay}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return ports.PeerServers{TURN: "turn:" + pc.LocalAddr().String(), Username: "hap", Password: "secret"}
}

// relays checks that a frame from a reaches b through the TURN server.
func relays(t *testing.T, a, b ports.PeerConn, frame string) {
	t.Helper()
	if err := a.Send([]byte(frame)); err != nil {
		t.Fatal(err)
	}
	if got := wait(t, "frame "+frame, b.Recv()); string(got) != frame || a.Via() != "relay" {
		t.Errorf("got %q via %q", got, a.Via())
	}
}

func TestARelayedConnection(t *testing.T) {
	a, b := connect(t, NewRelayOnly(), relayServer(t, 0))
	relays(t, a, b, "hi")
}

// A TURN server that expires channels before Pion renews them used to cut every
// connection through it.
func TestARelayedConnectionOutlivesItsChannels(t *testing.T) {
	const lifetime = 5 * time.Second // longer than connecting takes
	for _, transport := range []string{"udp", "tcp"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			s := relayServer(t, lifetime)
			s.TURN += "?transport=" + transport
			a, b := connect(t, NewRelayOnly(), s)
			relays(t, a, b, "before")
			time.Sleep(lifetime)
			relays(t, a, b, "after")
			relays(t, b, a, "and back")
		})
	}
}

func TestStoppingWhileDescribing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// A server that never answers keeps the search for addresses going.
	conn, _, err := New().Offer(ctx, ports.PeerServers{STUN: []string{"stun:192.0.2.1:3478"}})
	if err == nil {
		conn.Close()
		t.Skip("finished describing before it could be stopped")
	}
}

// TestLiveServers proves the operator's own STUN and TURN servers:
//
//	HAP_TEST_TURN_URL=turn:host:3478 HAP_TEST_TURN_USERNAME=… HAP_TEST_TURN_PASSWORD=… \
//		go test ./internal/chatmesh/webrtc -run Live -v
//
// HAP_TEST_TURN_HOLD=6m also keeps each connection open that long, which is
// what shows a server that expires channels early.
func TestLiveServers(t *testing.T) {
	url := os.Getenv("HAP_TEST_TURN_URL")
	if url == "" {
		t.Skip("HAP_TEST_TURN_URL not set")
	}
	for _, transport := range []string{"udp", "tcp"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			a, b := connect(t, NewRelayOnly(), ports.PeerServers{TURN: url + "?transport=" + transport,
				Username: os.Getenv("HAP_TEST_TURN_USERNAME"), Password: os.Getenv("HAP_TEST_TURN_PASSWORD")})
			start := time.Now()
			relays(t, a, b, "hi")
			t.Logf("relayed in %s", time.Since(start).Round(time.Millisecond))
			hold, _ := time.ParseDuration(os.Getenv("HAP_TEST_TURN_HOLD"))
			for time.Since(start) < hold {
				select {
				case <-a.Closed():
				case <-b.Closed():
				case <-time.After(10 * time.Second):
					relays(t, a, b, "still there")
					continue
				}
				t.Fatalf("cut after %s", time.Since(start).Round(time.Second))
			}
		})
	}
}
