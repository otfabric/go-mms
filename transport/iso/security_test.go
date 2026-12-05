// SPDX-License-Identifier: MIT

package iso_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-cotp"
	mms "github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"
)

// eventsLog records the listener's SecurityEvents.
type eventsLog struct {
	mu     sync.Mutex
	events []iso.SecurityEvent
}

func (l *eventsLog) observe(e iso.SecurityEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *eventsLog) wait(t *testing.T, n int) []iso.SecurityEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		l.mu.Lock()
		got := append([]iso.SecurityEvent(nil), l.events...)
		l.mu.Unlock()
		if len(got) >= n {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d events, want %d", len(got), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// acceptOne runs Accept on ln once and reports the transport it returned.
func acceptOne(ln *iso.Listener) <-chan mms.Transport {
	out := make(chan mms.Transport, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		tr, err := ln.Accept(ctx)
		if err != nil {
			tr = nil
		}
		out <- tr
	}()
	return out
}

// TestConnectionAuthorizer: the authorizer is asked once per connection
// with the selectors and the address; a refusal answers the CR with a
// DR reason 0 and Accept never returns the connection; an accept hands
// it to Accept.
func TestConnectionAuthorizer(t *testing.T) {
	var mu sync.Mutex
	var asked []iso.ConnectionRequest
	refuse := atomic.Bool{}
	refuse.Store(true)
	ev := &eventsLog{}
	ln, err := iso.Listen("127.0.0.1:0", iso.WithSecurityEvents(ev.observe),
		iso.WithConnectionAuthorizer(func(_ context.Context, req iso.ConnectionRequest) error {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, req)
			if refuse.Load() {
				return errors.New("address not allowed")
			}
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := acceptOne(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err = iso.DialTCP(ctx, ln.Addr().String())
	if rej, ok := errors.AsType[*cotp.RejectionError](err); !ok || rej.Reason != cotp.ReasonNotSpecified {
		t.Fatalf("refused dial = %v", err)
	}
	if e := ev.wait(t, 1)[0]; e.Kind != iso.ConnectionRefused || e.RemoteAddr == nil || e.Err == nil {
		t.Fatalf("event = %+v", e)
	}
	refuse.Store(false)
	tr, err := iso.DialTCP(ctx, ln.Addr().String(), iso.WithCallingTSelector([]byte{0, 9}))
	if err != nil {
		t.Fatalf("accepted dial: %v", err)
	}
	defer func() { _ = tr.Close() }()
	if got := <-accepted; got == nil {
		t.Fatal("Accept did not return the accepted connection")
	} else {
		_ = got.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 2 || asked[1].RemoteAddr == nil || !bytes.Equal(asked[1].CallingTSelector, []byte{0, 9}) ||
		!bytes.Equal(asked[1].CalledTSelector, []byte{0, 1}) || asked[1].TLS != nil {
		t.Fatalf("asked %+v", asked)
	}
}

// TestConnectionAuthorizer_LibraryChecksFirst: with an authorizer the
// configured called selector is still enforced, before it is asked.
func TestConnectionAuthorizer_LibraryChecksFirst(t *testing.T) {
	var calls atomic.Int32
	ln, err := iso.Listen("127.0.0.1:0", iso.WithCalledTSelector([]byte{0, 2}),
		iso.WithConnectionAuthorizer(func(context.Context, iso.ConnectionRequest) error { calls.Add(1); return nil }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_ = acceptOne(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = iso.DialTCP(ctx, ln.Addr().String(), iso.WithCalledTSelector([]byte{0, 3}))
	if rej, ok := errors.AsType[*cotp.RejectionError](err); !ok || rej.Reason != cotp.ReasonAddressUnknown {
		t.Fatalf("dial with the wrong selector = %v", err)
	}
	if calls.Load() != 0 {
		t.Fatal("the authorizer was asked about a connection the selector check refused")
	}
}

// TestConnectionAuthorizer_FailureNeverGrants: a panic, a
// runtime.Goexit and an accept after the listener was closed refuse; the
// listener goes on and gives the handshake place back. The refusal of an
// accept after Close comes after Close ended the listener's events: it
// is dropped, counted (since v1.22.0; before, it was delivered after
// Close returned).
func TestConnectionAuthorizer_FailureNeverGrants(t *testing.T) {
	for _, name := range []string{"panic", "goexit", "late"} {
		t.Run(name, func(t *testing.T) {
			ev := &eventsLog{}
			var n atomic.Int32
			var ln *iso.Listener
			var lnReady = make(chan struct{})
			ln, err := iso.Listen("127.0.0.1:0", iso.WithSecurityEvents(ev.observe),
				iso.WithLogger(slog.New(slog.DiscardHandler)),
				iso.WithConnectionAuthorizer(func(context.Context, iso.ConnectionRequest) error {
					if n.Add(1) > 1 {
						return nil
					}
					switch name {
					case "panic":
						panic("policy store unavailable")
					case "goexit":
						runtime.Goexit()
					default:
						<-lnReady
						go func() { _ = ln.Close() }()
						time.Sleep(50 * time.Millisecond)
					}
					return nil
				}))
			if err != nil {
				t.Fatal(err)
			}
			close(lnReady)
			defer func() { _ = ln.Close() }()
			accepted := acceptOne(ln)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if tr, err := iso.DialTCP(ctx, ln.Addr().String()); err == nil {
				_ = tr.Close()
				t.Fatal("dial succeeded")
			}
			if name == "late" {
				deadline := time.Now().Add(5 * time.Second)
				for ln.Stats().DroppedEvents == 0 {
					if time.Now().After(deadline) {
						t.Fatalf("%+v: the refusal after Close was neither delivered nor counted", ln.Stats())
					}
					time.Sleep(5 * time.Millisecond)
				}
				ev.mu.Lock()
				n := len(ev.events)
				ev.mu.Unlock()
				if n != 0 {
					t.Errorf("%d events delivered after Close, want none", n)
				}
				return
			}
			e := ev.wait(t, 1)[0]
			switch name {
			case "goexit":
				if e.Kind != iso.CallbackExited {
					t.Fatalf("event = %+v", e)
				}
			default:
				if e.Kind != iso.ConnectionRefused {
					t.Fatalf("event = %+v", e)
				}
			}
			// The listener goes on.
			tr, err := iso.DialTCP(ctx, ln.Addr().String())
			if err != nil {
				t.Fatalf("next dial: %v", err)
			}
			_ = tr.Close()
			if got := <-accepted; got != nil {
				_ = got.Close()
			}
		})
	}
}

// TestListener_TLSCallbackGoexit: a tls.Config callback that calls
// runtime.Goexit leaves no connection open: the peer sees the close, the
// event is reported and the next connection is served.
func TestListener_TLSCallbackGoexit(t *testing.T) {
	serverCert, pool := selfSignedCert(t, "localhost")
	var calls atomic.Int32
	ev := &eventsLog{}
	serverTLS := &tls.Config{GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		if calls.Add(1) == 1 {
			runtime.Goexit()
		}
		return &serverCert, nil
	}}
	ln, err := iso.Listen("127.0.0.1:0", iso.WithTLSConfig(serverTLS), iso.WithHandshakeTimeout(time.Hour),
		iso.WithSecurityEvents(func(e iso.SecurityEvent) { ev.observe(e); panic("observer panicked") }),
		iso.WithLogger(slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := acceptOne(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientTLS := &tls.Config{RootCAs: pool, ServerName: "localhost"}
	if tr, err := iso.DialTCP(ctx, ln.Addr().String(), iso.WithTLSConfig(clientTLS)); err == nil {
		_ = tr.Close()
		t.Fatal("dial succeeded through a callback that called Goexit")
	}
	if e := ev.wait(t, 1)[0]; e.Kind != iso.CallbackExited || e.Kind.String() != "callback-exited" {
		t.Fatalf("event = %+v", e)
	}
	tr, err := iso.DialTCP(ctx, ln.Addr().String(), iso.WithTLSConfig(clientTLS))
	if err != nil {
		t.Fatalf("next dial: %v", err)
	}
	defer func() { _ = tr.Close() }()
	if got := <-accepted; got == nil {
		t.Fatal("Accept did not return the next connection")
	} else {
		_ = got.Close()
	}
}

// TestConnectionAuthorizer_TLS: the request carries the TLS state, with
// the verified chains when the listener verified the client.
func TestConnectionAuthorizer_TLS(t *testing.T) {
	serverCert, pool := selfSignedCert(t, "localhost")
	clientCert, clientPool := selfSignedCert(t, "client")
	got := make(chan iso.ConnectionRequest, 1)
	ln, err := iso.Listen("127.0.0.1:0",
		iso.WithTLSConfig(&tls.Config{Certificates: []tls.Certificate{serverCert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: clientPool, MinVersion: tls.VersionTLS12}),
		iso.WithConnectionAuthorizer(func(_ context.Context, req iso.ConnectionRequest) error {
			got <- req
			return nil
		}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	accepted := acceptOne(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tr, err := iso.DialTCP(ctx, ln.Addr().String(), iso.WithTLSConfig(&tls.Config{RootCAs: pool, ServerName: "localhost", Certificates: []tls.Certificate{clientCert}, MinVersion: tls.VersionTLS12}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tr.Close() }()
	if a := <-accepted; a != nil {
		_ = a.Close()
	}
	req := <-got
	if req.TLS == nil || len(req.TLS.VerifiedChains) == 0 || req.TLS.PeerCertificates[0].Subject.CommonName != "client" {
		t.Fatalf("TLS = %+v", req.TLS)
	}
}

// TestConnectionAuthorizer_NotForDial: a decision point that cannot be
// used fails the dial instead of going unused.
func TestConnectionAuthorizer_NotForDial(t *testing.T) {
	opt := iso.WithConnectionAuthorizer(func(context.Context, iso.ConnectionRequest) error { return nil })
	if _, err := iso.DialTCP(context.Background(), "127.0.0.1:1", opt); !errors.Is(err, mms.ErrInvalidArgument) {
		t.Fatalf("DialTCP = %v", err)
	}
	if _, err := iso.Dial(context.Background(), "127.0.0.1:1", opt); !errors.Is(err, mms.ErrInvalidArgument) {
		t.Fatalf("Dial = %v", err)
	}
	for k := iso.HandshakeFailed; k <= iso.CallbackExited+1; k++ {
		if k.String() == "" {
			t.Fatal("empty kind name")
		}
	}
}

// TestListener_HandshakeFailedEvent: a COTP handshake that fails is
// reported.
func TestListener_HandshakeFailedEvent(t *testing.T) {
	ev := &eventsLog{}
	ln, err := iso.Listen("127.0.0.1:0", iso.WithSecurityEvents(ev.observe), iso.WithCalledTSelector([]byte{0, 2}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_ = acceptOne(ln)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := iso.DialTCP(ctx, ln.Addr().String()); err == nil {
		t.Fatal("dial succeeded")
	}
	if e := ev.wait(t, 1)[0]; e.Kind != iso.HandshakeFailed || e.Err == nil {
		t.Fatalf("event = %+v", e)
	}
}

// slowWriteConn is the server end of a pipe whose writes ignore the
// deadline and take longer than the handshake timeout.
type slowWriteConn struct {
	net.Conn
	delay time.Duration
}

func (c slowWriteConn) Write(b []byte) (int, error) {
	time.Sleep(c.delay)
	return len(b), nil
}

func (c slowWriteConn) SetDeadline(time.Time) error { return nil }

// oneConnListener hands out one connection, then blocks until closed.
type oneConnListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *oneConnListener) Close() error { l.once.Do(func() { close(l.closed) }); return nil }

func (l *oneConnListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// TestListener_DeadlineAfterHandshake: a handshake that completes after
// its deadline is closed and reported, not handed to Accept.
func TestListener_DeadlineAfterHandshake(t *testing.T) {
	server, client := net.Pipe()
	defer func() { _ = client.Close() }()
	raw := &oneConnListener{conns: make(chan net.Conn, 1), closed: make(chan struct{})}
	raw.conns <- slowWriteConn{Conn: server, delay: 150 * time.Millisecond}
	var log eventsLog
	ln := iso.NewListener(raw, iso.WithHandshakeTimeout(30*time.Millisecond), iso.WithSecurityEvents(log.observe))
	defer func() { _ = ln.Close() }()
	accepted := acceptOne(ln)

	// TPKT + COTP CR, class 0, source reference 1.
	if _, err := client.Write([]byte{0x03, 0x00, 0x00, 0x0b, 0x06, 0xe0, 0x00, 0x00, 0x00, 0x01, 0x00}); err != nil {
		t.Fatal(err)
	}
	events := log.wait(t, 1)
	if events[0].Kind != iso.HandshakeFailed || !errors.Is(events[0].Err, context.DeadlineExceeded) {
		t.Fatalf("event = %+v", events[0])
	}
	select {
	case tr := <-accepted:
		t.Fatalf("Accept returned %v", tr)
	case <-time.After(50 * time.Millisecond):
	}
}
