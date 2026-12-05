// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// touchTransport records whether anything was sent or received on it.
// Receive blocks until Close.
type touchTransport struct {
	sends, receives atomic.Int32
	closed          chan struct{}
	once            sync.Once
}

func newTouchTransport() *touchTransport {
	return &touchTransport{closed: make(chan struct{})}
}

func (t *touchTransport) Send(context.Context, []byte) error {
	t.sends.Add(1)
	return nil
}

func (t *touchTransport) Receive(ctx context.Context) ([]byte, error) {
	t.receives.Add(1)
	select {
	case <-t.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (t *touchTransport) Close() error {
	t.once.Do(func() { close(t.closed) })
	return nil
}

func (t *touchTransport) isClosed() bool {
	select {
	case <-t.closed:
		return true
	default:
		return false
	}
}

// touchListener records Accept calls; Accept blocks until Close.
type touchListener struct {
	accepts atomic.Int32
	closed  chan struct{}
	once    sync.Once
}

func newTouchListener() *touchListener { return &touchListener{closed: make(chan struct{})} }

func (l *touchListener) Accept(ctx context.Context) (Transport, error) {
	l.accepts.Add(1)
	select {
	case <-l.closed:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *touchListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *touchListener) Addr() net.Addr { return &net.TCPAddr{} }

// The timeouts of the rule "negative = error at the earliest call that
// can return one; zero = the default", server side.
var negativeServerTimeouts = []struct {
	name string
	opts ServerOptions
}{
	{"AssociationTimeout", ServerOptions{AssociationTimeout: -time.Second}},
	{"WriteTimeout", ServerOptions{WriteTimeout: -time.Second}},
	{"both", ServerOptions{AssociationTimeout: -1, WriteTimeout: -1}},
}

// ServerOptions.Validate refuses a negative AssociationTimeout or
// WriteTimeout, naming each, and accepts zero (the defaults) and positive
// values.
func TestServerOptions_Validate(t *testing.T) {
	for _, tc := range negativeServerTimeouts {
		err := tc.opts.Validate()
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: Validate = %v, want ErrInvalidArgument", tc.name, err)
		}
	}
	err := ServerOptions{AssociationTimeout: -1, WriteTimeout: -1}.Validate()
	for _, field := range []string{"AssociationTimeout", "WriteTimeout"} {
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("Validate = %v, want it to name %s", err, field)
		}
	}
	for _, ok := range []ServerOptions{{}, {AssociationTimeout: time.Second, WriteTimeout: time.Second}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", ok, err)
		}
	}
}

// A Server built with a negative timeout fails closed: Serve returns an
// error matching ErrInvalidArgument at once, without reading from or
// writing to the transport, and leaves it open to its caller. In v1.23.0
// a negative value meant the default, and Serve waited for the peer's
// CONNECT.
func TestServer_NegativeTimeoutServesNothing(t *testing.T) {
	for _, tc := range negativeServerTimeouts {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(tc.opts)
				tr := newTouchTransport()
				defer func() { _ = tr.Close() }()
				served := make(chan error, 1)
				go func() { served <- srv.Serve(context.Background(), tr) }()
				synctest.Wait()
				select {
				case err := <-served:
					if !errors.Is(err, ErrInvalidArgument) {
						t.Errorf("Serve = %v, want ErrInvalidArgument", err)
					}
				default:
					_ = tr.Close()
					err := <-served
					t.Fatalf("Serve of a server with a negative timeout waits for its peer (returned %v when it closed)", err)
				}
				if n, m := tr.receives.Load(), tr.sends.Load(); n != 0 || m != 0 {
					t.Errorf("Serve received %d and sent %d times, want neither", n, m)
				}
				if tr.isClosed() {
					t.Error("Serve closed the transport its caller owns")
				}
				if got := srv.Connections(); len(got) != 0 {
					t.Errorf("Connections = %d, want 0", len(got))
				}
				if err := srv.Shutdown(context.Background()); err != nil {
					t.Errorf("Shutdown = %v", err)
				}
			})
		})
	}
}

// A Server built with a negative timeout accepts nothing: ListenAndServe
// closes the listener and returns an error matching ErrInvalidArgument
// at once, without calling Accept. In v1.23.0 it accepted connections.
func TestServer_NegativeTimeoutAcceptsNothing(t *testing.T) {
	for _, tc := range negativeServerTimeouts {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(tc.opts)
				ln := newTouchListener()
				served := make(chan error, 1)
				go func() { served <- srv.ListenAndServe(context.Background(), ln) }()
				synctest.Wait()
				select {
				case err := <-served:
					if !errors.Is(err, ErrInvalidArgument) {
						t.Errorf("ListenAndServe = %v, want ErrInvalidArgument", err)
					}
				default:
					_ = ln.Close()
					err := <-served
					t.Fatalf("ListenAndServe of a server with a negative timeout is accepting (returned %v when its listener closed)", err)
				}
				if n := ln.accepts.Load(); n != 0 {
					t.Errorf("Accept called %d times, want 0", n)
				}
				select {
				case <-ln.closed:
				default:
					t.Error("ListenAndServe left the listener open")
				}
				if err := srv.Shutdown(context.Background()); err != nil {
					t.Errorf("Shutdown = %v", err)
				}
			})
		})
	}
}

// DialOptions.Validate refuses a negative AbandonedRequestTimeout and
// accepts zero (the default) and positive values.
func TestDialOptions_Validate(t *testing.T) {
	var o DialOptions
	if err := o.Validate(); err != nil {
		t.Errorf("Validate(zero) = %v, want nil", err)
	}
	o.MMS.AbandonedRequestTimeout = time.Second
	if err := o.Validate(); err != nil {
		t.Errorf("Validate(1s) = %v, want nil", err)
	}
	o.MMS.AbandonedRequestTimeout = -1
	if err := o.Validate(); !errors.Is(err, ErrInvalidArgument) || !strings.Contains(err.Error(), "AbandonedRequestTimeout") {
		t.Errorf("Validate(-1) = %v, want ErrInvalidArgument naming AbandonedRequestTimeout", err)
	}
}

// NewClient refuses a negative AbandonedRequestTimeout before it sends
// anything, and closes the transport as when the association fails. In
// v1.23.0 a negative value kept an abandoned request outstanding without
// a bound, and NewClient associated.
func TestNewClient_NegativeAbandonedRequestTimeoutRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		opts := defaultDialOptions()
		opts.MMS.AbandonedRequestTimeout = -time.Second
		tr := newTouchTransport()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		c, err := NewClient(ctx, tr, opts)
		if !errors.Is(err, ErrInvalidArgument) {
			if c != nil {
				_ = c.Abort(context.Background())
			}
			t.Fatalf("NewClient = %v, want ErrInvalidArgument", err)
		}
		if c != nil {
			t.Error("NewClient returned a client with its error")
		}
		if n := tr.sends.Load(); n != 0 {
			t.Errorf("NewClient sent %d PDUs, want none", n)
		}
		if !tr.isClosed() {
			t.Error("NewClient left the transport open")
		}
	})
}
