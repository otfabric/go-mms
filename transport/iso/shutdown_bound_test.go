// SPDX-License-Identifier: MIT

package iso_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	mms "github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"
)

// C11 (go-mms MMS-2, policy 1.8): Server.Shutdown returns while a
// connection authorizer of the listener is held: since v1.16.0 the
// listener's Close does not wait for a handshake goroutine whose opening
// had not ended, so Shutdown returns nil before its context ends,
// ListenAndServe returns and the connection is closed, all before the
// authorizer returns. When it returns, its late accept is discarded and no
// goroutine remains (goleak in TestMain).
func TestServerShutdown_ConnectionAuthorizerHeld(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	ln, err := iso.Listen("127.0.0.1:0", iso.WithConnectionAuthorizer(func(context.Context, iso.ConnectionRequest) error {
		once.Do(func() { close(entered) })
		<-release
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	srv := mms.NewServer(mms.ServerOptions{})
	served := make(chan error, 1)
	go func() { served <- srv.ListenAndServe(context.Background(), ln) }()

	dialed := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		tr, err := iso.DialTCP(ctx, ln.Addr().String())
		if err == nil {
			_ = tr.Close()
		}
		dialed <- err
	}()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- srv.Shutdown(ctx) }()
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("Shutdown = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return while the connection authorizer was held")
	}
	if err := <-served; !errors.Is(err, mms.ErrServerClosed) {
		t.Errorf("ListenAndServe = %v, want ErrServerClosed", err)
	}
	if err := <-dialed; err == nil {
		t.Error("the connection opened although its authorizer had not returned")
	}
	if n := ln.Stats().Lingering; n != 1 {
		t.Errorf("Lingering = %d, want the held authorizer's goroutine", n)
	}
	close(release)
}

// alwaysTemp is a net.Listener whose Accept always fails with a temporary
// error, as on resource exhaustion (EMFILE).
type alwaysTemp struct {
	mu      sync.Mutex
	calls   int
	backoff chan struct{} // closed at the second Accept: the loop backs off
}

type temporaryErr struct{}

func (temporaryErr) Error() string   { return "temporary" }
func (temporaryErr) Timeout() bool   { return false }
func (temporaryErr) Temporary() bool { return true }

func (l *alwaysTemp) Accept() (net.Conn, error) {
	l.mu.Lock()
	l.calls++
	if l.calls == 2 {
		close(l.backoff)
	}
	l.mu.Unlock()
	return nil, temporaryErr{}
}

func (l *alwaysTemp) Close() error   { return nil }
func (l *alwaysTemp) Addr() net.Addr { return &net.TCPAddr{} }

// Closing an iso.Listener while its accept loop backs off after a
// temporary error makes Server.ListenAndServe return: Accept then reports
// a closed listener (net.ErrClosed), which ends the accept loop of
// ListenAndServe, instead of the temporary error, which it retried.
func TestListenAndServe_ListenerClosedDuringBackoff(t *testing.T) {
	inner := &alwaysTemp{backoff: make(chan struct{})}
	ln := iso.NewListener(inner)
	srv := mms.NewServer(mms.ServerOptions{})
	lsErr := make(chan error, 1)
	go func() { lsErr <- srv.ListenAndServe(context.Background(), ln) }()
	select {
	case <-inner.backoff:
	case <-time.After(5 * time.Second):
		t.Fatal("the listener's accept loop did not run")
	}
	if err := ln.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	select {
	case err := <-lsErr:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("ListenAndServe = %v, want an error matching net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ListenAndServe did not return after the listener was closed during its backoff")
	}
}
