// SPDX-License-Identifier: MIT

package iso

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	mms "github.com/otfabric/go-mms"
)

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRetryPolicy_LogsAndChains(t *testing.T) {
	var logs syncBuffer
	var chained []int
	o := applyOptions([]Option{
		WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		WithRetry(mms.RetryPolicy{
			MaxAttempts: 3, InitialBackoff: time.Microsecond,
			OnRetry: func(attempt int, _ error, _ time.Duration) { chained = append(chained, attempt) },
		}),
	})
	p := o.retryPolicy("h:1")
	p.OnRetry(1, errors.New("boom"), time.Millisecond)
	if len(chained) != 1 || !strings.Contains(logs.String(), "retrying") || !strings.Contains(logs.String(), "h:1") {
		t.Errorf("chained=%v logs=%q", chained, logs.String())
	}

	// Without a logger the policy is returned unchanged.
	if applyOptions(nil).retryPolicy("x").OnRetry != nil {
		t.Error("OnRetry added without a logger")
	}
	// A logger without a user OnRetry still logs.
	o = applyOptions([]Option{WithLogger(slog.New(slog.NewTextHandler(&logs, nil)))})
	o.retryPolicy("x").OnRetry(1, errors.New("e"), 0)
}

func TestDialTCP_WithDialerAndRetry(t *testing.T) {
	_, srvAddr := startTestListener(t)
	var calls atomic.Int32
	dialer := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if calls.Add(1) < 3 {
			return nil, errors.New("transient")
		}
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var logs syncBuffer
	tr, err := DialTCP(ctx, srvAddr,
		WithDialer(dialer),
		WithLogger(slog.New(slog.NewTextHandler(&logs, nil))),
		WithRetry(mms.RetryPolicy{MaxAttempts: 5, InitialBackoff: time.Millisecond}))
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	_ = tr.Close()
	if calls.Load() != 3 {
		t.Errorf("dialer calls = %d, want 3", calls.Load())
	}
	if strings.Count(logs.String(), "retrying") != 2 {
		t.Errorf("logs = %q", logs.String())
	}

	// Exhausted attempts return the last error.
	calls.Store(-100)
	_, err = DialTCP(ctx, srvAddr, WithDialer(dialer), WithRetry(mms.RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Microsecond}))
	if err == nil || !strings.Contains(err.Error(), "transient") {
		t.Errorf("DialTCP = %v, want transient", err)
	}
}

func TestDial_RetriesDialFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var calls atomic.Int32
	_, err := Dial(ctx, "127.0.0.1:1",
		WithDialer(func(context.Context, string, string) (net.Conn, error) {
			calls.Add(1)
			return nil, errors.New("refused")
		}),
		WithRetry(mms.RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Microsecond}))
	if err == nil || calls.Load() != 3 {
		t.Errorf("Dial = %v after %d calls", err, calls.Load())
	}
}

// startTestListener runs a Listener that accepts and keeps transports.
func startTestListener(t *testing.T, opts ...Option) (*Listener, string) {
	t.Helper()
	ln, err := Listen("127.0.0.1:0", opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			tr, err := ln.Accept(context.Background())
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = tr.Close() })
		}
	}()
	return ln, ln.Addr().String()
}

func TestListen_BadAddress(t *testing.T) {
	if _, err := Listen("256.0.0.1:bad"); err == nil || !strings.Contains(err.Error(), "iso: listen") {
		t.Errorf("Listen = %v", err)
	}
}

// A peer that stays silent past the handshake timeout is disconnected at
// the deadline and logged at Warn level with its remote address; a healthy
// client still connects afterwards. Deterministic: the listener runs over
// pipes in a synctest bubble, so the 30ms deadline is the bubble's clock
// and the healthy handshake does not race it.
func TestListener_HandshakeTimeoutLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const timeout = 30 * time.Millisecond
		var logs syncBuffer
		pl := newPipeListener(4)
		ln := NewListener(pl, WithHandshakeTimeout(timeout), WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
		defer func() { _ = ln.Close() }()
		go func() {
			for {
				tr, err := ln.Accept(context.Background())
				if err != nil {
					return
				}
				_ = tr.Close()
			}
		}()

		silent := silentPeers(t, pl, 1, peerAt("192.0.2.7"))[0]
		start := time.Now()
		if _, err := silent.Read(make([]byte, 1)); err == nil {
			t.Fatal("silent peer not disconnected")
		}
		if d := time.Since(start); d != timeout {
			t.Errorf("silent peer disconnected after %v, want the handshake timeout %v", d, timeout)
		}
		synctest.Wait() // the record reaches the handler on the listener's goroutine
		if got := logs.String(); !strings.Contains(got, "cotp handshake failed") || !strings.Contains(got, "level=WARN") {
			t.Fatalf("no handshake warning logged: %q", got)
		}
		if got := logs.String(); !strings.Contains(got, "remote_addr=192.0.2.7") {
			t.Errorf("log lacks remote_addr: %q", got)
		}

		// A healthy client still connects after the timeout.
		if err := <-opening(t, pl, peerAt("192.0.2.8")); err != nil {
			t.Fatalf("handshake after the timeout: %v", err)
		}
	})
}

// A Listener of NewListener with a negative handshake timeout fails
// closed: Accept returns an error matching ErrInvalidArgument at once and
// takes no connection from the net.Listener, and Close closes the
// net.Listener and returns nil. In v1.23.0 a negative value meant the
// default, and the listener accepted and handshook connections.
func TestListener_NegativeHandshakeTimeoutAcceptsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pl := newPipeListener(2)
		silentPeers(t, pl, 1, peerAt("192.0.2.7"))
		ln := NewListener(pl, WithHandshakeTimeout(-1))
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		accepted := make(chan error, 1)
		go func() {
			tr, err := ln.Accept(ctx)
			if tr != nil {
				_ = tr.Close()
			}
			accepted <- err
		}()
		synctest.Wait()
		select {
		case err := <-accepted:
			if !errors.Is(err, mms.ErrInvalidArgument) {
				t.Errorf("Accept = %v, want ErrInvalidArgument", err)
			}
		default:
			_ = ln.Close()
			err := <-accepted
			t.Fatalf("Accept of a listener with a negative handshake timeout waits for a connection (returned %v at Close)", err)
		}
		if n := len(pl.conns); n != 1 {
			t.Errorf("%d connections left queued, want 1: the listener took one", n)
		}
		if st := ln.Stats(); st != (ListenerStats{}) {
			t.Errorf("Stats = %+v, want zero", st)
		}
		if err := ln.Close(); err != nil {
			t.Errorf("Close = %v, want nil", err)
		}
		select {
		case <-pl.closed:
		default:
			t.Error("Close left the net.Listener open")
		}
		if _, err := ln.Accept(context.Background()); !errors.Is(err, mms.ErrInvalidArgument) {
			t.Errorf("Accept after Close = %v, want ErrInvalidArgument", err)
		}
	})
}

// ValidateOptions refuses a negative handshake timeout and accepts zero
// (the default) and positive values; Listen, Dial and DialTCP refuse it
// before they bind or dial, and Dial refuses a negative
// AbandonedRequestTimeout of its MMS options before it dials. In v1.23.0
// Dial and DialTCP dialled, and Listen bound.
func TestValidateOptions_NegativeRefusedBeforeAnyConnection(t *testing.T) {
	for _, opts := range [][]Option{nil, {WithHandshakeTimeout(0)}, {WithHandshakeTimeout(time.Second)}} {
		if err := ValidateOptions(opts...); err != nil {
			t.Errorf("ValidateOptions = %v, want nil", err)
		}
	}
	if err := ValidateOptions(WithHandshakeTimeout(-1)); !errors.Is(err, mms.ErrInvalidArgument) || !strings.Contains(err.Error(), "WithHandshakeTimeout") {
		t.Errorf("ValidateOptions(-1) = %v, want ErrInvalidArgument naming WithHandshakeTimeout", err)
	}
	if ln, err := Listen("127.0.0.1:0", WithHandshakeTimeout(-1)); !errors.Is(err, mms.ErrInvalidArgument) {
		if ln != nil {
			_ = ln.Close()
		}
		t.Errorf("Listen = %v, want ErrInvalidArgument", err)
	}

	var dials atomic.Int32
	dialer := WithDialer(func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("dialled")
	})
	var negMMS mms.DialOptions
	negMMS.MMS.AbandonedRequestTimeout = -1
	ctx := context.Background()
	if _, err := DialTCP(ctx, "192.0.2.1:102", dialer, WithHandshakeTimeout(-1)); !errors.Is(err, mms.ErrInvalidArgument) {
		t.Errorf("DialTCP = %v, want ErrInvalidArgument", err)
	}
	if _, err := Dial(ctx, "192.0.2.1:102", dialer, WithHandshakeTimeout(-1)); !errors.Is(err, mms.ErrInvalidArgument) {
		t.Errorf("Dial (handshake timeout) = %v, want ErrInvalidArgument", err)
	}
	if _, err := Dial(ctx, "192.0.2.1:102", dialer, WithClientDialOptions(negMMS)); !errors.Is(err, mms.ErrInvalidArgument) {
		t.Errorf("Dial (AbandonedRequestTimeout) = %v, want ErrInvalidArgument", err)
	}
	if n := dials.Load(); n != 0 {
		t.Errorf("dialled %d times, want 0", n)
	}
}

// tempErr is a net.Error that reports itself as temporary.
type tempErr struct{}

func (tempErr) Error() string   { return "temporary" }
func (tempErr) Timeout() bool   { return false }
func (tempErr) Temporary() bool { return true }

// scriptedListener returns scripted Accept errors, then blocks until closed.
type scriptedListener struct {
	mu     sync.Mutex
	errs   []error
	calls  int
	closed chan struct{}
	once   sync.Once
}

func (l *scriptedListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	l.calls++
	if len(l.errs) > 0 {
		err := l.errs[0]
		l.errs = l.errs[1:]
		l.mu.Unlock()
		return nil, err
	}
	l.mu.Unlock()
	<-l.closed
	return nil, net.ErrClosed
}

func (l *scriptedListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *scriptedListener) Addr() net.Addr { return &net.TCPAddr{} }

func TestListener_TemporaryAcceptErrors(t *testing.T) {
	sl := &scriptedListener{errs: []error{tempErr{}, tempErr{}, errors.New("fatal")}, closed: make(chan struct{})}
	l := NewListener(sl)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := l.Accept(ctx)
	if err == nil || !strings.Contains(err.Error(), "fatal") {
		t.Fatalf("Accept = %v, want fatal", err)
	}
	if sl.calls != 3 {
		t.Errorf("Accept calls = %d, want 3 (two temporary errors retried)", sl.calls)
	}
	// Accept keeps reporting the loop's error.
	if _, err := l.Accept(ctx); err == nil {
		t.Error("second Accept succeeded")
	}
	if err := l.Close(); err != nil {
		t.Errorf("Close = %v", err)
	}
	if err := l.Close(); err != nil {
		t.Error("Close not idempotent")
	}
}

// Close while the accept loop waits out the backoff after a temporary
// error ends the wait: Accept returns an error and the listener is not
// asked for another connection.
func TestListener_CloseDuringTemporaryBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sl := &scriptedListener{errs: []error{tempErr{}}, closed: make(chan struct{})}
		l := NewListener(sl)
		done := make(chan error, 1)
		go func() {
			_, err := l.Accept(context.Background())
			done <- err
		}()
		// Every goroutine is blocked: the accept loop in its backoff, whose
		// timer does not fire before the clock moves.
		synctest.Wait()
		sl.mu.Lock()
		calls := sl.calls
		sl.mu.Unlock()
		if calls != 1 {
			t.Fatalf("Accept calls before Close = %d, want 1 (the loop waits out its backoff)", calls)
		}
		_ = l.Close()
		if err := <-done; err == nil {
			t.Error("Accept succeeded after Close")
		}
		sl.mu.Lock()
		calls = sl.calls
		sl.mu.Unlock()
		if calls != 1 {
			t.Errorf("Accept calls after Close = %d, want 1: Close ends the backoff", calls)
		}
	})
}

func TestIsTemporary(t *testing.T) {
	if !isTemporary(tempErr{}) || isTemporary(errors.New("x")) || isTemporary(nil) {
		t.Error("isTemporary")
	}
}

func TestCtxIOError(t *testing.T) {
	io := errors.New("i/o timeout")
	if ctxIOError(context.Background(), io) != io {
		t.Error("error changed without a done context")
	}
	if ctxIOError(context.Background(), nil) != nil {
		t.Error("nil changed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := ctxIOError(ctx, io)
	if !errors.Is(err, context.Canceled) || !errors.Is(err, io) {
		t.Errorf("ctxIOError = %v", err)
	}
	// An error that already carries the context error is not wrapped again.
	if ctxIOError(ctx, err) != err {
		t.Error("context error wrapped twice")
	}
	if ctxIOError(ctx, nil) != nil {
		t.Error("nil with done context")
	}
	// A passed deadline counts even before the context's timer fires.
	past, cancelPast := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelPast()
	if !errors.Is(ctxDoneErr(past), context.DeadlineExceeded) {
		t.Error("passed deadline not reported")
	}
	future, cancelFuture := context.WithTimeout(context.Background(), time.Hour)
	defer cancelFuture()
	if ctxDoneErr(future) != nil {
		t.Error("future deadline reported")
	}
}
