// SPDX-License-Identifier: MIT

package iso_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	mms "github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"
)

// C11 (go-mms MMS-2, policy 1.8): Server.Shutdown returns at its context
// while a connection authorizer of the listener is held, although the
// listener's Close waits for its handshake goroutine. When the authorizer
// returns, its late accept is refused, ListenAndServe returns and no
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

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- srv.Shutdown(ctx) }()
	select {
	case err := <-returned:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Shutdown = %v, want DeadlineExceeded", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return after its context ended while the connection authorizer was held")
	}

	close(release)
	if err := <-served; !errors.Is(err, mms.ErrServerClosed) {
		t.Errorf("ListenAndServe = %v, want ErrServerClosed", err)
	}
	if err := <-dialed; err == nil {
		t.Error("the late accept of the authorizer was not refused")
	}
}
