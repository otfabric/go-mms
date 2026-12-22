// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-cotp"
)

// Admission of connections in their opening (policy 1.8, C5 and C11):
// peers are grouped by IPv4 address or IPv6 /64, and a connection holds
// its handshake place for at most the handshake deadline, whatever runs
// on its goroutine. The tests run in a synctest bubble over pipes.

const openingTimeout = time.Second

// opening starts a COTP connect over a new pipe from remote (nil: a pipe
// address) and returns its result.
func opening(t *testing.T, pl *pipeListener, remote net.Addr) <-chan error {
	t.Helper()
	c, s := net.Pipe()
	t.Cleanup(func() { _ = c.Close() })
	if remote != nil {
		pl.conns <- addrConn{Conn: s, remote: remote}
	} else {
		pl.conns <- s
	}
	result := make(chan error, 1)
	go func() {
		conn, err := cotp.Connect(context.Background(), c, cotp.ClientConfig{})
		if err == nil {
			_ = conn.Close()
		}
		result <- err
	}()
	return result
}

// holdingAuthorizer is a connection authorizer that, while hold is set,
// waits for a token on release and ignores its context.
type holdingAuthorizer struct {
	hold    atomic.Bool
	release chan struct{}
}

func newHoldingAuthorizer() *holdingAuthorizer {
	a := &holdingAuthorizer{release: make(chan struct{})}
	a.hold.Store(true)
	return a
}

func (a *holdingAuthorizer) authorize(context.Context, ConnectionRequest) error {
	if a.hold.Load() {
		<-a.release
	}
	return nil
}

// IPv6 peers share the handshake places of their /64: with 8 connections
// from 8 addresses of one /64 handshaking, a ninth address of that /64 is
// refused at once and counted, while another /64 and IPv4 addresses are
// served. v1.15.0 counted each IPv6 address on its own.
func TestListener_IPv6PeersShareTheir64(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pl := newPipeListener(maxPendingPerPeer + 4)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour))
		defer func() { _ = l.Close() }()
		startAcceptLoop(l)
		var same []net.Conn
		for i := range maxPendingPerPeer + 1 {
			same = append(same, silentPeers(t, pl, 1, peerAt(fmt.Sprintf("2001:db8:0:1:%x::%x", i, i+1)))...)
		}
		other := silentPeers(t, pl, 1, peerAt("2001:db8:0:2::1"))
		v4 := silentPeers(t, pl, 2, nil)
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != maxPendingPerPeer+3 || st.RefusedPeer != 1 {
			t.Fatalf("%+v; want %d handshaking, 1 refused for its /64", st, maxPendingPerPeer+3)
		}
		if !closedByListener(same[maxPendingPerPeer]) {
			t.Error("the ninth address of one /64 was not refused")
		}
		for _, c := range append(other, v4...) {
			if closedByListener(c) {
				t.Error("a connection from another peer was refused")
			}
		}
	})
}

// peerPrefix keeps an IPv4 address (mapped or not) whole and an IPv6
// address by its /64, link-local ones included.
func TestPeerPrefix(t *testing.T) {
	for _, tc := range []struct {
		addr net.Addr
		want string
	}{
		{peerAt("192.0.2.1"), "192.0.2.1/32"},
		{peerAt("::ffff:192.0.2.1"), "192.0.2.1/32"},
		{peerAt("2001:db8:0:1:aaaa:bbbb:cccc:dddd"), "2001:db8:0:1::/64"},
		{peerAt("fe80::1"), "fe80::/64"},
		{&net.TCPAddr{IP: net.IP{1, 2, 3}}, ""},
		{&net.UDPAddr{IP: net.ParseIP("192.0.2.1")}, ""},
	} {
		got := ""
		if p, ok := peerPrefix(tc.addr); ok {
			got = p.String()
		}
		if got != tc.want {
			t.Errorf("peerPrefix(%v) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

// C5, C11: with every handshake place held by connections whose
// connection authorizer blocks and ignores its context, the deadline gives
// every place back: the connections are closed and counted, their
// goroutines linger until the authorizer returns, and a new connection
// opens and reaches Accept meanwhile. When the authorizer returns its
// late accept is discarded. v1.15.0 kept the places until the
// authorizer returned and refused every new connection.
func TestListener_BlockedAuthorizerGivesBackItsPlaceAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHoldingAuthorizer()
		pl := newPipeListener(maxPendingHandshakes + 1)
		l := NewListener(pl, WithHandshakeTimeout(openingTimeout), WithConnectionAuthorizer(a.authorize))
		startAcceptLoop(l)
		var held []<-chan error
		for range maxPendingHandshakes {
			held = append(held, opening(t, pl, nil))
		}
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != maxPendingHandshakes {
			t.Fatalf("%+v; want every place held by the authorizer", st)
		}

		time.Sleep(openingTimeout)
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != 0 || timedOutOf(l) != maxPendingHandshakes || lingeringOf(l) != maxPendingHandshakes {
			t.Fatalf("after the deadline: %+v, timed out %d, lingering %d; want no place held, %d timed out and lingering",
				st, timedOutOf(l), lingeringOf(l), maxPendingHandshakes)
		}
		for i, r := range held {
			select {
			case err := <-r:
				if err == nil {
					t.Errorf("connection %d opened although its authorizer had not returned", i)
				}
			default:
				t.Errorf("connection %d was not closed at the deadline", i)
			}
		}

		a.hold.Store(false)
		next := opening(t, pl, nil)
		ctx, cancel := context.WithTimeout(context.Background(), openingTimeout/2)
		defer cancel()
		tr, err := l.Accept(ctx)
		if err != nil {
			t.Fatalf("a connection after the deadline: %v", err)
		}
		_ = tr.Close()
		if err := <-next; err != nil {
			t.Errorf("the client of that connection: %v", err)
		}

		close(a.release)
		synctest.Wait()
		if n := lingeringOf(l); n != 0 {
			t.Errorf("%d goroutines linger after the authorizer returned", n)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// C5: a lingering connection keeps its peer's share until its goroutine
// returns, so one /64 holds at most 8 handshaking and lingering
// connections; another peer is served.
func TestListener_LingeringKeepsThePeerShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHoldingAuthorizer()
		pl := newPipeListener(maxPendingPerPeer + 2)
		l := NewListener(pl, WithHandshakeTimeout(openingTimeout), WithConnectionAuthorizer(a.authorize))
		defer func() { _ = l.Close() }()
		startAcceptLoop(l)
		for i := range maxPendingPerPeer {
			opening(t, pl, peerAt(fmt.Sprintf("2001:db8::%x", i+1)))
		}
		synctest.Wait()
		time.Sleep(openingTimeout)
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != 0 || lingeringOf(l) != maxPendingPerPeer {
			t.Fatalf("%+v, lingering %d; want the peer's connections lingering", st, lingeringOf(l))
		}
		again := silentPeers(t, pl, 1, peerAt("2001:db8::99"))
		other := silentPeers(t, pl, 1, peerAt("2001:db8:1::1"))
		synctest.Wait()
		if !closedByListener(again[0]) || closedByListener(other[0]) || l.Stats().RefusedPeer != 1 {
			t.Errorf("%+v; want the peer refused and the other peer handshaking", l.Stats())
		}
		close(a.release)
		synctest.Wait()
		if lingeringOf(l) != 0 {
			t.Errorf("lingering %d after the authorizer returned", lingeringOf(l))
		}
	})
}

// C5, C6: a lingering goroutine keeps no handshake place, and at most
// maxOpen connections handshake or linger together, however many deadlines
// pass and however many peers connect: beyond it a connection is closed
// when it is accepted, counted, and one is served again as soon as a
// callback returns. Before v1.27.0 only a peer's share bounded the
// lingering goroutines: 20 deadlines of 64 peers left 1280.
func TestListener_LingeringIsBoundedOverall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var asked atomic.Int32
		auth := func(context.Context, ConnectionRequest) error {
			if asked.Add(1) <= maxOpen {
				<-release
			}
			return nil
		}
		pl := newPipeListener(maxPendingHandshakes + 1)
		l := NewListener(pl, WithHandshakeTimeout(openingTimeout), WithConnectionAuthorizer(auth))
		startAcceptLoop(l)
		round := func(r, n int) {
			t.Helper()
			for i := range n {
				opening(t, pl, peerAt(fmt.Sprintf("2001:db8:%x:%x::1", r, i)))
			}
			synctest.Wait()
			time.Sleep(openingTimeout)
			synctest.Wait()
		}
		round(0, maxPendingHandshakes)
		round(1, maxPendingHandshakes-1)
		if st := l.Stats(); st.Handshaking != 0 || st.Lingering != maxOpen-1 || st.TimedOut != maxOpen-1 || st.RefusedLingering != 0 {
			t.Fatalf("%+v; want no place held, %d lingering, none refused", st, maxOpen-1)
		}
		// The last place, then 18 more rounds of new peers.
		round(2, 1)
		for r := range 18 {
			round(3+r, maxPendingHandshakes)
		}
		if st := l.Stats(); st.Lingering != maxOpen || int(asked.Load()) != maxOpen || st.RefusedLingering != 18*maxPendingHandshakes || st.RefusedCapacity != 0 {
			t.Fatalf("%+v, %d authorizer calls; want %d lingering and every other connection refused, counted", st, asked.Load(), maxOpen)
		}

		// One callback returns: one more connection opens.
		release <- struct{}{}
		synctest.Wait()
		served := opening(t, pl, peerAt("2001:db8:ffff::1"))
		synctest.Wait()
		if err := <-served; err != nil {
			t.Errorf("new connection after a callback returned: %v, %+v; want it served", err, l.Stats())
		}

		closed := make(chan error, 1)
		go func() { closed <- l.Close() }()
		synctest.Wait()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("Close waits for lingering openings")
		}
		close(release)
		synctest.Wait()
		if n := l.Stats().Lingering; n != 0 {
			t.Errorf("lingering %d after every authorizer returned", n)
		}
	})
}

// C11: Close does not wait for a connection authorizer that blocks and
// ignores its context: it closes the connection, returns with no time
// passed on the bubble's clock, and counts the goroutine as lingering
// until the authorizer returns. v1.15.0 waited for the authorizer.
func TestListener_CloseDoesNotWaitForABlockedAuthorizer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newHoldingAuthorizer()
		pl := newPipeListener(1)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour), WithConnectionAuthorizer(a.authorize))
		startAcceptLoop(l)
		result := opening(t, pl, peerAt("2001:db8::1"))
		synctest.Wait()

		closed := make(chan error, 1)
		go func() { closed <- l.Close() }()
		select {
		case err := <-closed:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Hour):
			t.Fatal("Close waited for the connection authorizer")
		}
		if err := <-result; err == nil {
			t.Error("the connection opened")
		}
		if st := l.Stats(); st.Handshaking != 0 || lingeringOf(l) != 1 || timedOutOf(l) != 0 {
			t.Errorf("%+v, lingering %d, timed out %d; want 0, 1, 0", st, lingeringOf(l), timedOutOf(l))
		}
		close(a.release)
		synctest.Wait()
		if lingeringOf(l) != 0 {
			t.Error("the goroutine still lingers after the authorizer returned")
		}
	})
}

// C5, C11: a tls.Config callback that blocks and ignores the handshake's
// context gives its handshake place back at the deadline like a
// connection authorizer; a new TLS connection completes its opening
// meanwhile.
func TestListener_BlockedTLSCallbackGivesBackItsPlaceAtTheDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cert := testCertificate(t)
		release := make(chan struct{})
		cfg := &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				if hello.ServerName == "hold" {
					<-release
				}
				return nil, nil
			},
		}
		pl := newPipeListener(maxPendingHandshakes + 1)
		l := NewListener(pl, WithHandshakeTimeout(openingTimeout), WithTLSConfig(cfg))
		startAcceptLoop(l)
		tlsOpening := func(name string) <-chan error {
			c, s := net.Pipe()
			t.Cleanup(func() { _ = c.Close() })
			pl.conns <- s
			result := make(chan error, 1)
			go func() {
				tc := tls.Client(c, &tls.Config{ServerName: name, InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}) //nolint:gosec // a test certificate
				if err := tc.HandshakeContext(context.Background()); err != nil {
					result <- err
					return
				}
				conn, err := cotp.Connect(context.Background(), tc, cotp.ClientConfig{})
				if err == nil {
					_ = conn.Close()
				}
				result <- err
			}()
			return result
		}
		var held []<-chan error
		for range maxPendingHandshakes {
			held = append(held, tlsOpening("hold"))
		}
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != maxPendingHandshakes {
			t.Fatalf("%+v; want every place held by the TLS callback", st)
		}
		time.Sleep(openingTimeout)
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != 0 || lingeringOf(l) != maxPendingHandshakes {
			t.Fatalf("after the deadline: %+v, lingering %d; want no place held", st, lingeringOf(l))
		}
		for _, r := range held {
			if err := <-r; err == nil {
				t.Error("a held connection opened")
			}
		}

		next := tlsOpening("serve")
		ctx, cancel := context.WithTimeout(context.Background(), openingTimeout/2)
		defer cancel()
		tr, err := l.Accept(ctx)
		if err != nil {
			t.Fatalf("a TLS connection after the deadline: %v", err)
		}
		_ = tr.Close()
		if err := <-next; err != nil {
			t.Errorf("the client of that connection: %v", err)
		}
		close(release)
		synctest.Wait()
		if lingeringOf(l) != 0 {
			t.Errorf("lingering %d after the callback returned", lingeringOf(l))
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// testCertificate is a self-signed ECDSA certificate for the TLS test.
func testCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "serve"},
		DNSNames:     []string{"serve", "hold"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// C5: a WithSecurityEvents function that blocks while it is told of a
// refused connection holds no handshake place: the report is queued, the
// opening ends at once, and further failures queue behind it. Before
// v1.20.0 the report was part of the opening and held the place until
// the deadline (with no deadline, for good).
func TestListener_BlockedSecurityEventsHoldsNoPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		pl := newPipeListener(maxPendingHandshakes + 1)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour),
			WithConnectionAuthorizer(func(context.Context, ConnectionRequest) error { return errors.New("refused") }),
			WithSecurityEvents(func(SecurityEvent) { <-release }))
		startAcceptLoop(l)
		for range maxPendingHandshakes + 1 {
			result := opening(t, pl, nil)
			synctest.Wait()
			if err := <-result; err == nil {
				t.Fatal("the refused connection opened")
			}
		}
		if st := l.Stats(); st.Handshaking != 0 || st.RefusedCapacity != 0 || lingeringOf(l) != 0 {
			t.Errorf("%+v; want no place held while the reports are blocked", st)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		close(release)
		synctest.Wait()
	})
}

// C5: a log handler (WithLogger) that blocks on the record of a failed
// handshake holds no handshake place: a peer that fails handshakes
// cannot keep other peers out. Before v1.20.0 the record was written on
// the handshake goroutine, inside the opening.
func TestListener_BlockedLogHandlerHoldsNoPlace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &blockingHandler{release: make(chan struct{})}
		pl := newPipeListener(maxPendingHandshakes + 1)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour), WithLogger(slog.New(h)))
		startAcceptLoop(l)
		for range maxPendingHandshakes {
			garbagePeer(t, pl)
		}
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != 0 || h.entered.Load() != 1 {
			t.Fatalf("%+v, handler entered %d; want no place held while the handler blocks", st, h.entered.Load())
		}
		served := opening(t, pl, nil)
		synctest.Wait()
		if err := <-served; err != nil {
			t.Errorf("new connection: %v; want it served", err)
		}
		close(h.release)
		synctest.Wait()
		if d := l.Stats().DroppedEvents; d != 0 {
			t.Errorf("DroppedEvents = %d, want 0", d)
		}
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

// blockingHandler blocks every record until release is closed.
type blockingHandler struct {
	entered atomic.Int32
	release chan struct{}
}

func (h *blockingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *blockingHandler) Handle(context.Context, slog.Record) error {
	h.entered.Add(1)
	<-h.release
	return nil
}
func (h *blockingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *blockingHandler) WithGroup(string) slog.Handler      { return h }

// garbagePeer connects a peer that sends bytes that are no TPKT.
func garbagePeer(t *testing.T, pl *pipeListener) {
	t.Helper()
	c, s := net.Pipe()
	t.Cleanup(func() { _ = c.Close() })
	pl.conns <- s
	go func() { _, _ = c.Write([]byte{0xff, 0xff, 0xff, 0xff}) }()
}

// timedOutOf and lingeringOf read the counters of the handshake deadline.
func timedOutOf(l *Listener) uint64 { return l.Stats().TimedOut }

func lingeringOf(l *Listener) int { return l.Stats().Lingering }

// C5: a handshaken connection waiting for Accept gives its peer's share
// back with its handshake place, so a peer with 8 such connections still
// handshakes.
func TestListener_AdmittedGivesBackThePeerShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pl := newPipeListener(maxPendingPerPeer + 1)
		l := NewListener(pl)
		defer func() { _ = l.Close() }()
		startAcceptLoop(l)
		var results []<-chan error
		for range maxPendingPerPeer + 1 {
			results = append(results, opening(t, pl, peerAt("192.0.2.1")))
			synctest.Wait()
		}
		for i, r := range results {
			if err := <-r; err != nil {
				t.Errorf("connection %d: %v", i, err)
			}
		}
		if st := l.Stats(); st.Admitted != maxPendingPerPeer+1 || st.RefusedPeer != 0 {
			t.Errorf("%+v; want %d admitted, none refused for its peer", st, maxPendingPerPeer+1)
		}
	})
}
