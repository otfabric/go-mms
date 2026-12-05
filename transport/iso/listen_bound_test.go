// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/otfabric/go-cotp"
)

// pipeListener hands out the connections queued on conns.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener(n int) *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, n), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// addrConn is a pipe end with a TCP remote address.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }

func peerAt(ip string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 40000} }

// startAcceptLoop starts the accept loop of l without taking a
// connection.
func startAcceptLoop(l *Listener) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = l.Accept(ctx)
}

// silentPeers queues n connections whose peers send nothing, with remote
// address remote (nil: a pipe address), and returns the peers' ends.
func silentPeers(t *testing.T, pl *pipeListener, n int, remote net.Addr) []net.Conn {
	t.Helper()
	var peers []net.Conn
	for range n {
		c, s := net.Pipe()
		peers = append(peers, c)
		if remote != nil {
			pl.conns <- addrConn{Conn: s, remote: remote}
		} else {
			pl.conns <- s
		}
	}
	t.Cleanup(func() {
		for _, c := range peers {
			_ = c.Close()
		}
	})
	return peers
}

// closedByListener reports whether the listener closed the connection
// of peer c.
func closedByListener(c net.Conn) bool {
	_ = c.SetReadDeadline(time.Now())
	_, err := c.Read(make([]byte, 1))
	_ = c.SetReadDeadline(time.Time{})
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe)
}

// C5 (policy 1.8, MMS-3): with every handshake place held by silent
// peers, a further connection is closed at once and counted, and the
// accept loop goes on: when a place is free again, the next connection
// handshakes. Close returns after every handshake goroutine stopped
// (L15). Before v1.15.0 the loop waited for a place instead, and the
// connection stayed queued.
func TestListener_HandshakeCapacityRefusesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const n = maxPendingHandshakes + 2
		pl := newPipeListener(n + 1)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour))
		startAcceptLoop(l)
		// The two connections beyond capacity come from a TCP peer: their
		// refusal gives that peer's places back as well.
		peers := silentPeers(t, pl, maxPendingHandshakes, nil)
		peers = append(peers, silentPeers(t, pl, n-maxPendingHandshakes, peerAt("192.0.2.9"))...)
		synctest.Wait()
		st := l.Stats()
		if st.Handshaking != maxPendingHandshakes || st.RefusedCapacity != 2 || len(pl.conns) != 0 {
			t.Fatalf("%+v, %d queued; want %d handshaking, 2 refused, none queued", st, len(pl.conns), maxPendingHandshakes)
		}
		l.peerMu.Lock()
		held := len(l.peers)
		l.peerMu.Unlock()
		if held != 0 {
			t.Fatalf("refused connections still hold the places of %d peers", held)
		}
		for i, c := range peers {
			if got, want := closedByListener(c), i >= maxPendingHandshakes; got != want {
				t.Errorf("peer %d closed by the listener: %v, want %v", i, got, want)
			}
		}

		_ = peers[0].Close() // one handshake fails and frees its place
		synctest.Wait()
		next := silentPeers(t, pl, 1, nil)
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != maxPendingHandshakes || st.RefusedCapacity != 2 {
			t.Fatalf("after one handshake ended: %+v; want %d handshaking, 2 refused", st, maxPendingHandshakes)
		}
		if closedByListener(next[0]) {
			t.Error("the connection after a freed place was refused")
		}

		if err := l.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if st := l.Stats(); st.Handshaking != 0 {
			t.Fatalf("Close returned with %d handshakes still running", st.Handshaking)
		}
	})
}

// C5: one peer IP address holds at most maxPendingPerPeer handshake
// places; its next connection is closed at once and counted, while
// another peer still handshakes.
func TestListener_HandshakePerPeerLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pl := newPipeListener(maxPendingPerPeer + 2)
		l := NewListener(pl, WithHandshakeTimeout(time.Hour))
		defer func() { _ = l.Close() }()
		startAcceptLoop(l)
		hostile := silentPeers(t, pl, maxPendingPerPeer+1, peerAt("192.0.2.1"))
		other := silentPeers(t, pl, 1, peerAt("::ffff:192.0.2.2"))
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != maxPendingPerPeer+1 || st.RefusedPeer != 1 || st.RefusedCapacity != 0 {
			t.Fatalf("%+v; want %d handshaking, 1 refused for its peer", st, maxPendingPerPeer+1)
		}
		if !closedByListener(hostile[maxPendingPerPeer]) || closedByListener(other[0]) {
			t.Error("the wrong connection was refused")
		}
		_ = hostile[0].Close() // the peer's place is given back
		synctest.Wait()
		again := silentPeers(t, pl, 1, peerAt("192.0.2.1"))
		synctest.Wait()
		if closedByListener(again[0]) || l.Stats().RefusedPeer != 1 {
			t.Errorf("the peer's connection after a freed place was refused: %+v", l.Stats())
		}
	})
}

// C5: handshaken connections waiting for Accept hold no handshake place:
// with maxAdmitted of them waiting, the next handshaken one is closed and
// counted, and new connections still handshake.
func TestListener_AdmittedCountedApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pl := newPipeListener(maxAdmitted + 2)
		l := NewListener(pl)
		defer func() { _ = l.Close() }()
		startAcceptLoop(l)
		ctx := context.Background()
		handshake := func(k int) {
			results := make(chan error, k)
			for range k {
				c, s := net.Pipe()
				t.Cleanup(func() { _ = c.Close() })
				pl.conns <- s
				go func() {
					_, err := cotp.Connect(ctx, c, cotp.ClientConfig{})
					results <- err
				}()
			}
			for range k {
				if err := <-results; err != nil {
					t.Fatalf("handshake: %v", err)
				}
			}
			synctest.Wait()
		}
		handshake(maxAdmitted) // as many as there are handshake places
		handshake(1)
		if st := l.Stats(); st.Admitted != maxAdmitted || st.RefusedAdmitted != 1 || st.Handshaking != 0 {
			t.Fatalf("%+v; want %d admitted, 1 refused, none handshaking", st, maxAdmitted)
		}
		next := silentPeers(t, pl, 1, nil)
		synctest.Wait()
		if st := l.Stats(); st.Handshaking != 1 || closedByListener(next[0]) {
			t.Errorf("a new connection did not handshake beside the admitted ones: %+v", st)
		}
		tr, err := l.Accept(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_ = tr.Close()
		synctest.Wait()
		if st := l.Stats(); st.Admitted != maxAdmitted-1 {
			t.Errorf("Admitted %d after an Accept, want %d", st.Admitted, maxAdmitted-1)
		}
	})
}
