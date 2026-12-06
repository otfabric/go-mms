// SPDX-License-Identifier: MIT

package serverconn

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"
)

// closeReleasedPeer is a transport whose Receive ignores its context and
// returns a PDU only when the transport is closed.
type closeReleasedPeer struct{ closed chan struct{} }

func (p *closeReleasedPeer) Send(context.Context, []byte) error { return nil }
func (p *closeReleasedPeer) Receive(context.Context) ([]byte, error) {
	<-p.closed
	return []byte{0x01}, nil
}
func (p *closeReleasedPeer) Close() error {
	select {
	case <-p.closed:
	default:
		close(p.closed)
	}
	return nil
}

func idleConn(t Transport, idle time.Duration) *Conn {
	return New(t, slog.New(slog.DiscardHandler), nil, MMSOptions{IdleTimeout: idle})
}

// With IdleTimeout, a peer that sends nothing for that long is aborted
// (an ABRT is attempted within idleAbortTimeout, then the transport is
// closed) and the receive fails with ErrIdle; a PDU in time is returned;
// a context that ends otherwise is not an idle timeout.
func TestReceive_IdleTimeout(t *testing.T) {
	t.Run("idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newStallingPeer()
			start := time.Now()
			_, err := idleConn(p, time.Second).receive(context.Background())
			if !errors.Is(err, ErrIdle) || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("receive = %v, want ErrIdle", err)
			}
			// The ABRT's Send honours its deadline, which is sendLead
			// before the abort's bound.
			if d := time.Since(start); d != time.Second+idleAbortTimeout-sendLead {
				t.Errorf("receive returned after %v, want IdleTimeout and the abort's bound less sendLead", d)
			}
			select {
			case <-p.sends:
			default:
				t.Error("no ABRT attempted")
			}
			select {
			case <-p.closed:
			default:
				t.Error("transport not closed")
			}
		})
	})
	t.Run("in time", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newStallingPeer([]byte{0x02})
			data, err := idleConn(p, time.Second).receive(context.Background())
			if err != nil || len(data) != 1 {
				t.Errorf("receive = %x, %v", data, err)
			}
		})
	})
	t.Run("context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := newStallingPeer()
			ctx, cancel := context.WithCancel(context.Background())
			time.AfterFunc(100*time.Millisecond, cancel)
			_, err := idleConn(p, time.Second).receive(ctx)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrIdle) {
				t.Errorf("receive = %v, want the context's error only", err)
			}
		})
	})
	t.Run("PDU at the abort", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			p := &closeReleasedPeer{closed: make(chan struct{})}
			_, err := idleConn(p, time.Second).receive(context.Background())
			if !errors.Is(err, ErrIdle) {
				t.Errorf("receive = %v, want ErrIdle", err)
			}
		})
	})
}
