// SPDX-License-Identifier: MIT

package iso

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// slowHandler takes delay for every record and counts them.
type slowHandler struct {
	delay   time.Duration
	handled atomic.Int32
}

func (h *slowHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *slowHandler) Handle(context.Context, slog.Record) error {
	time.Sleep(h.delay)
	h.handled.Add(1)
	return nil
}
func (h *slowHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *slowHandler) WithGroup(string) slog.Handler      { return h }

// C11: Close hands the records still queued to a slow log handler before
// it returns, within the handshake timeout: nothing is dropped and
// nothing is handed over after Close returned.
func TestListener_CloseDeliversQueuedRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &slowHandler{delay: 10 * time.Millisecond}
		pl := newPipeListener(9)
		l := NewListener(pl, WithHandshakeTimeout(time.Second), WithLogger(slog.New(h)))
		startAcceptLoop(l)
		for range 8 {
			garbagePeer(t, pl)
		}
		// Every handshake has failed and queued its record; the handler
		// sleeps in the first one.
		synctest.Wait()
		if n := h.handled.Load(); n != 0 {
			t.Fatalf("handled %d before Close, want the first still in the handler", n)
		}
		start := time.Now()
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		took := time.Since(start)
		handled := h.handled.Load()
		synctest.Wait()
		if handled != 8 || h.handled.Load() != 8 {
			t.Errorf("handled %d when Close returned after %v, %d later; want all 8 before Close returned", handled, took, h.handled.Load())
		}
		if st := l.Stats(); st.DroppedEvents != 0 || st.AbandonedEvents != 0 {
			t.Errorf("%+v; want nothing dropped or abandoned", st)
		}
	})
}

// C11: a log handler that blocks when Close runs is waited for only
// within the handshake timeout. Close then discards the records queued
// behind it, counted in DroppedEvents, and counts the blocked call in
// AbandonedEvents and AbandonedEventsRunning until it returns; nothing
// queued is handed to the handler after Close returned. Before v1.23.0
// Close did not wait for the queued records, counted nothing, and they
// were handed over whenever the blocked call returned.
func TestListener_CloseBoundsAndAccountsABlockedLogHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const bound = time.Second
		h := &blockingHandler{release: make(chan struct{})}
		pl := newPipeListener(maxPendingPerPeer + 1)
		l := NewListener(pl, WithHandshakeTimeout(bound), WithLogger(slog.New(h)))
		startAcceptLoop(l)
		for range maxPendingPerPeer {
			garbagePeer(t, pl)
		}
		synctest.Wait()
		if h.entered.Load() != 1 {
			t.Fatalf("handler entered %d times, want 1 (blocked)", h.entered.Load())
		}
		start := time.Now()
		if err := l.Close(); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d != bound {
			t.Errorf("Close returned after %v, want the handshake timeout %v", d, bound)
		}
		queued := uint64(maxPendingPerPeer - 1)
		st := l.Stats()
		if st.DroppedEvents != queued || st.AbandonedEvents != 1 || st.AbandonedEventsRunning != 1 {
			t.Errorf("after Close: %+v; want DroppedEvents %d, AbandonedEvents 1, AbandonedEventsRunning 1", st, queued)
		}
		close(h.release)
		synctest.Wait()
		if n := h.entered.Load(); n != 1 {
			t.Errorf("the handler was called %d times, %d of them after Close returned; want none after", n, n-1)
		}
		if st := l.Stats(); st.AbandonedEventsRunning != 0 || st.AbandonedEvents != 1 {
			t.Errorf("after the handler returned: %+v; want AbandonedEventsRunning 0, AbandonedEvents 1", st)
		}
	})
}
