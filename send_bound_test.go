// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// heldSendTransport is a Transport whose Send, once armed, ignores both
// its context and Close: it returns only when the test releases it.
type heldSendTransport struct {
	Transport
	armed   chan struct{} // closed to arm
	entered chan struct{} // closed when an armed Send started
	release chan struct{} // closed to let the armed Sends return
	exit    atomic.Bool   // a released Send calls runtime.Goexit
}

func newHeldSendTransport(inner Transport) *heldSendTransport {
	return &heldSendTransport{Transport: inner, armed: make(chan struct{}), entered: make(chan struct{}), release: make(chan struct{})}
}

func (h *heldSendTransport) arm() { close(h.armed) }

func (h *heldSendTransport) Send(ctx context.Context, b []byte) error {
	select {
	case <-h.armed:
	default:
		return h.Transport.Send(ctx, b)
	}
	select {
	case <-h.entered:
	default:
		close(h.entered)
	}
	<-h.release
	if h.exit.Load() {
		runtime.Goexit()
	}
	return errors.New("released")
}

// heldSendClient connects a client through a heldSendTransport.
func heldSendClient(t *testing.T, opts DialOptions) (*Client, *heldSendTransport, chan error) {
	t.Helper()
	srv := identifyServer(t)
	clientConn, serverConn := loopbackPair()
	served := make(chan error, 1)
	go func() { served <- srv.Serve(context.Background(), serverConn) }()
	tr := newHeldSendTransport(clientConn)
	c, err := NewClient(context.Background(), tr, opts)
	if err != nil {
		t.Fatal(err)
	}
	return c, tr, served
}

// A request whose Transport Send ignores its context and Close fails at
// SendTimeout with an error saying its outcome is unknown; the
// association ends, the Send is counted as abandoned until it returns,
// and Close returns at once.
func TestSend_HeldSendFailsAtSendTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bound = 300 * time.Millisecond
		c, tr, served := heldSendClient(t, DialOptions{SendTimeout: bound})
		tr.arm()
		start := time.Now()
		_, err := c.Identify(context.Background())
		if d := time.Since(start); d != bound {
			t.Errorf("Identify returned after %v, want SendTimeout %v", d, bound)
		}
		for _, want := range []error{ErrOutcomeUnknown, ErrClosed, context.DeadlineExceeded} {
			if !errors.Is(err, want) {
				t.Errorf("Identify = %v, want it to match %v", err, want)
			}
		}
		<-c.Done()
		if !errors.Is(c.Err(), ErrOutcomeUnknown) {
			t.Errorf("Err() = %v, want ErrOutcomeUnknown", c.Err())
		}
		// Nothing more is written on the ended association.
		if _, err := c.Identify(context.Background()); !errors.Is(err, ErrClosed) {
			t.Errorf("Identify after = %v, want ErrClosed", err)
		}
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 1 {
			t.Errorf("CloseStats = %+v, want the Send abandoned and running", st)
		}
		start = time.Now()
		_ = c.Close(context.Background())
		if d := time.Since(start); d != 0 {
			t.Errorf("Close took %v on the ended association", d)
		}
		close(tr.release)
		synctest.Wait()
		if st := c.CloseStats(); st.Abandoned != 1 || st.Running != 0 {
			t.Errorf("CloseStats = %+v, want the Send abandoned, none running", st)
		}
		_ = waitServe(t, served)
	})
}

// Close and Abort whose PDU's Send ignores its context and Close return
// within SendTimeout, also with a context without a deadline.
func TestSend_HeldSendBoundsCloseAndAbort(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*Client, context.Context) error
	}{
		{"Close", (*Client).Close},
		{"Abort", (*Client).Abort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const bound = 200 * time.Millisecond
				c, tr, served := heldSendClient(t, DialOptions{SendTimeout: bound, ConcludeTimeout: time.Hour, DrainTimeout: time.Hour})
				tr.arm()
				start := time.Now()
				done := make(chan error, 1)
				go func() { done <- tc.end(c, context.Background()) }()
				<-tr.entered
				err := <-done
				if d := time.Since(start); d != bound {
					t.Errorf("%s took %v, want SendTimeout %v", tc.name, d, bound)
				}
				if tc.name == "Close" && !errors.Is(err, ErrOutcomeUnknown) {
					t.Errorf("Close = %v, want ErrOutcomeUnknown", err)
				}
				if st := c.CloseStats(); st.Abandoned < 1 || st.Running < 1 {
					t.Errorf("CloseStats = %+v, want the Send abandoned and running", st)
				}
				close(tr.release)
				synctest.Wait()
				if st := c.CloseStats(); st.Running != 0 {
					t.Errorf("CloseStats = %+v, want none running", st)
				}
				_ = waitServe(t, served)
			})
		})
	}
}

// A Send that returns as its bound ends is not abandoned: its own result
// stands.
func TestSend_ReturnAtTheBoundNotAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, tr, served := heldSendClient(t, DialOptions{SendTimeout: 100 * time.Millisecond})
		tr.arm()
		testHookSendBound = func() {
			close(tr.release)
			synctest.Wait() // the Send has returned
		}
		defer func() { testHookSendBound = nil }()
		_, err := c.Identify(context.Background())
		if errors.Is(err, ErrOutcomeUnknown) || !errors.Is(err, ErrClosed) {
			t.Errorf("Identify = %v, want the Send's own error, not ErrOutcomeUnknown", err)
		}
		if st := c.CloseStats(); st.Abandoned != 0 || st.Running != 0 {
			t.Errorf("CloseStats = %+v, want nothing abandoned", st)
		}
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
	})
}

// A Send that calls runtime.Goexit as its bound ends is not abandoned:
// the request fails as for a Send that exits before its bound.
func TestSend_ExitAtTheBoundNotAbandoned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, tr, served := heldSendClient(t, DialOptions{SendTimeout: 100 * time.Millisecond})
		tr.exit.Store(true)
		tr.arm()
		testHookSendBound = func() {
			close(tr.release)
			synctest.Wait() // the Send has exited
		}
		defer func() { testHookSendBound = nil }()
		_, err := c.Identify(context.Background())
		if !errors.Is(err, ErrClosed) || errors.Is(err, ErrOutcomeUnknown) {
			t.Errorf("Identify = %v, want ErrClosed for the exited Send, not ErrOutcomeUnknown", err)
		}
		if st := c.CloseStats(); st.Abandoned != 0 || st.Running != 0 {
			t.Errorf("CloseStats = %+v, want nothing abandoned", st)
		}
		tr.exit.Store(false)
		_ = c.Close(context.Background())
		_ = waitServe(t, served)
	})
}

// A Transport whose Send of the association request ignores its context
// and Close makes Dial fail at SendTimeout, or when its context ends,
// with an error saying the outcome is unknown; it does not panic.
func TestSend_HeldAssociationRequestFailsDial(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts DialOptions
		ctx  time.Duration
	}{
		{"SendTimeout", DialOptions{SendTimeout: 300 * time.Millisecond}, 0},
		{"context deadline", DialOptions{}, 300 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				clientConn, serverConn := loopbackPair()
				defer func() { _ = serverConn.Close() }()
				tr := newHeldSendTransport(clientConn)
				tr.arm()
				ctx := context.Background()
				if tc.ctx > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.ctx)
					defer cancel()
				}
				start := time.Now()
				c, err := NewClient(ctx, tr, tc.opts)
				if d := time.Since(start); d != 300*time.Millisecond {
					t.Errorf("NewClient returned after %v, want 300ms", d)
				}
				if c != nil {
					t.Errorf("NewClient returned a client")
				}
				for _, want := range []error{ErrAssociationFailed, ErrOutcomeUnknown, context.DeadlineExceeded} {
					if !errors.Is(err, want) {
						t.Errorf("NewClient = %v, want it to match %v", err, want)
					}
				}
				close(tr.release)
				synctest.Wait()
			})
		})
	}
}
