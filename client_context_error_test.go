// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// closedReceiveTransport is a Transport whose Receive reports only that the
// transport was closed, or, with stuck, does not return.
type closedReceiveTransport struct {
	once   sync.Once
	closed chan struct{}
	stuck  chan struct{}
}

func (*closedReceiveTransport) Send(context.Context, []byte) error { return nil }

func (tr *closedReceiveTransport) Receive(context.Context) ([]byte, error) {
	<-tr.closed
	if tr.stuck != nil {
		<-tr.stuck
	}
	return nil, net.ErrClosed
}

func (tr *closedReceiveTransport) Close() error {
	tr.once.Do(func() { close(tr.closed) })
	return nil
}

// A context that ends while the client waits for the association response
// is what NewClient reports, whatever the closed Transport returned.
func TestNewClient_ContextErrorKept(t *testing.T) {
	cause := errors.New("operator gave up")
	for _, c := range []struct {
		name  string
		stuck bool
		ctx   func() (context.Context, context.CancelFunc)
		want  []error
	}{
		{"canceled", false, func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(time.Second, cancel)
			return ctx, cancel
		}, []error{context.Canceled, net.ErrClosed}},
		{"deadline", false, func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), time.Second)
		}, []error{context.DeadlineExceeded, net.ErrClosed}},
		{"cause", false, func() (context.Context, context.CancelFunc) {
			return context.WithTimeoutCause(context.Background(), time.Second, cause)
		}, []error{context.DeadlineExceeded, cause, net.ErrClosed}},
		{"cause, Receive does not return", true, func() (context.Context, context.CancelFunc) {
			return context.WithTimeoutCause(context.Background(), time.Second, cause)
		}, []error{context.DeadlineExceeded, cause}},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := &closedReceiveTransport{closed: make(chan struct{})}
				if c.stuck {
					tr.stuck = make(chan struct{})
					defer close(tr.stuck)
				}
				ctx, cancel := c.ctx()
				defer cancel()
				_, err := NewClient(ctx, tr, DialOptions{})
				for _, w := range c.want {
					if !errors.Is(err, w) {
						t.Errorf("NewClient = %v, want a match of %v", err, w)
					}
				}
			})
		})
	}
}
