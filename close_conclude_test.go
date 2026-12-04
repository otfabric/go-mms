// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// dropSendTransport drops, once armed, every PDU the client sends: a
// server that does not answer the Conclude-Request.
type dropSendTransport struct {
	Transport
	drop atomic.Bool
}

func (d *dropSendTransport) Send(ctx context.Context, b []byte) error {
	if d.drop.Load() {
		return nil
	}
	return d.Transport.Send(ctx, b)
}

// Close waits for the Conclude-Response within its context and at most
// DialOptions.ConcludeTimeout: a server that keeps the connection open
// and never answers the Conclude does not hold
// Close(context.Background()). Fails at v1.18.0, where only the context
// bounded the wait.
func TestClose_UnansweredConcludeBoundedWithoutDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{})
		clientConn, serverConn := loopbackPair()
		served := make(chan error, 1)
		go func() { served <- srv.Serve(context.Background(), serverConn) }()
		d := &dropSendTransport{Transport: clientConn}
		c, err := NewClient(context.Background(), d, DialOptions{})
		if err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		d.drop.Store(true)
		ok, done := returnsWithin(reviewBound, func() { _ = c.Close(context.Background()) })
		if !ok {
			t.Errorf("Close(context.Background()) has not returned %v after a server left its Conclude-Request unanswered", reviewBound)
		}
		_ = clientConn.Close() // ends the wait: the reader sees the transport closed
		<-done
		_ = serverConn.Close()
		_ = waitServe(t, served)
	})
}

// The Conclude's bound is ConcludeTimeout (5s by default); Close then
// returns an error matching context.DeadlineExceeded, and the
// association has ended.
func TestClose_ConcludeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  time.Duration
		want time.Duration
	}{
		{"default", 0, defaultConcludeTimeout},
		{"set", 200 * time.Millisecond, 200 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := NewServer(ServerOptions{})
				clientConn, serverConn := loopbackPair()
				served := make(chan error, 1)
				go func() { served <- srv.Serve(context.Background(), serverConn) }()
				d := &dropSendTransport{Transport: clientConn}
				c, err := NewClient(context.Background(), d, DialOptions{ConcludeTimeout: tc.set})
				if err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				d.drop.Store(true)
				start := time.Now()
				err = c.Close(context.Background())
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("Close = %v, want DeadlineExceeded", err)
				}
				if el := time.Since(start); el != tc.want {
					t.Errorf("Close took %v, want %v", el, tc.want)
				}
				<-c.Done()
				_ = serverConn.Close()
				_ = waitServe(t, served)
			})
		})
	}
}
