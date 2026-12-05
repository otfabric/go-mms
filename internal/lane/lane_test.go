// SPDX-License-Identifier: MIT

package lane

import (
	"context"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// laneRecorder records the messages and attributes it handles; the
// message "goexit" makes Handle call runtime.Goexit, "block" waits for
// release.
type laneRecorder struct {
	mu      sync.Mutex
	got     []string
	attrs   []slog.Attr
	group   string
	release chan struct{}
}

func (h *laneRecorder) Enabled(context.Context, slog.Level) bool { return true }

func (h *laneRecorder) Handle(_ context.Context, r slog.Record) error {
	switch r.Message {
	case "goexit":
		runtime.Goexit()
	case "block":
		<-h.release
	}
	h.mu.Lock()
	h.got = append(h.got, h.group+r.Message)
	h.mu.Unlock()
	return nil
}

func (h *laneRecorder) WithAttrs(as []slog.Attr) slog.Handler {
	return &laneRecorder{got: h.got, attrs: append(h.attrs, as...), group: h.group, release: h.release}
}

func (h *laneRecorder) WithGroup(name string) slog.Handler {
	return &laneRecorder{attrs: h.attrs, group: name + ".", release: h.release}
}

// A full lane drops and counts; a handler that calls runtime.Goexit loses
// its record, counted, and the lane goes on with the next one; a blocked
// handler holds no caller.
func TestLane_FullAndGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		h := &laneRecorder{release: make(chan struct{})}
		log := slog.New(NewHandler(h, &l))
		log.Info("block")
		synctest.Wait()
		for range Length + 1 {
			log.Info("x")
		}
		if n := l.Dropped(); n != 1 {
			t.Errorf("dropped %d, want 1 (the queue was full)", n)
		}
		close(h.release)
		synctest.Wait()
		log.Info("goexit")
		log.Info("after")
		synctest.Wait()
		if n := l.Dropped(); n != 2 {
			t.Errorf("dropped %d, want 2 (full, Goexit)", n)
		}
		h.mu.Lock()
		last := h.got[len(h.got)-1]
		h.mu.Unlock()
		if last != "after" {
			t.Errorf("last record %q, want after", last)
		}
	})
}

// WithAttrs and WithGroup keep the records in the lane.
func TestLane_WithAttrsAndGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		h := &laneRecorder{}
		g := slog.New(NewHandler(h, &l)).With("k", "v").WithGroup("g").Handler()
		if _, ok := g.(Handler); !ok {
			t.Fatalf("handler %T, want Handler", g)
		}
		_ = g.Handle(context.Background(), slog.NewRecord(time.Time{}, slog.LevelInfo, "m", 0))
		synctest.Wait()
		if l.Dropped() != 0 {
			t.Error("a record was dropped")
		}
	})
}

// WithAttrs and WithGroup do not call the application's handler: they
// are applied on the lane, in order, before Handle.
func TestLane_HandlerOpsAppliedOnTheLane(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		h := &opsRecorder{}
		g := slog.New(NewHandler(h, &l)).With("k", "v").WithGroup("g").With().WithGroup("")
		if h.calls.Load() != 0 {
			t.Fatal("WithAttrs or WithGroup called the application's handler")
		}
		g.Info("m")
		synctest.Wait()
		if got := h.log(); got != "attrs:k,group:g,handle:m" {
			t.Errorf("calls %q", got)
		}
	})
}

// A panicking function is dropped and counted; the lane goes on.
func TestLane_PanicCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		ran := false
		l.Put(func() { panic("x") })
		l.Put(func() { ran = true })
		synctest.Wait()
		if l.Dropped() != 1 || !ran {
			t.Errorf("dropped %d, ran %v; want 1, true", l.Dropped(), ran)
		}
	})
}

// opsRecorder records the calls the lane makes on the application's
// handler.
type opsRecorder struct {
	mu    sync.Mutex
	calls atomicCount
	got   []string
}

type atomicCount struct {
	mu sync.Mutex
	n  int
}

func (a *atomicCount) Add() { a.mu.Lock(); a.n++; a.mu.Unlock() }
func (a *atomicCount) Load() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.n
}

func (h *opsRecorder) add(s string) {
	h.calls.Add()
	h.mu.Lock()
	h.got = append(h.got, s)
	h.mu.Unlock()
}

func (h *opsRecorder) log() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := ""
	for i, s := range h.got {
		if i > 0 {
			out += ","
		}
		out += s
	}
	return out
}

func (h *opsRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (h *opsRecorder) Handle(_ context.Context, r slog.Record) error {
	h.add("handle:" + r.Message)
	return nil
}
func (h *opsRecorder) WithAttrs(as []slog.Attr) slog.Handler {
	s := "attrs:"
	for _, a := range as {
		s += a.Key
	}
	h.add(s)
	return h
}
func (h *opsRecorder) WithGroup(name string) slog.Handler {
	h.add("group:" + name)
	return h
}

// Flush returns once what was queued before has run; on a full lane the
// marker is dropped and the channel is closed at once.
func TestLane_Flush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var l Lane
		release := make(chan struct{})
		ran := 0
		l.Put(func() { <-release })
		synctest.Wait() // the lane's goroutine holds the first
		for range Length {
			l.Put(func() { ran++ })
		}
		select {
		case <-l.Flush():
		default:
			t.Fatal("Flush on a full lane did not return at once")
		}
		close(release)
		synctest.Wait()
		l.Put(func() { ran++ })
		<-l.Flush()
		if ran != Length+1 || l.Dropped() != 1 {
			t.Errorf("ran %d, dropped %d; want %d, 1 (the marker)", ran, l.Dropped(), Length+1)
		}
	})
}

// An empty WithAttrs or WithGroup returns the handler unchanged.
func TestLane_EmptyAttrsAndGroup(t *testing.T) {
	var l Lane
	h := NewHandler(&opsRecorder{}, &l)
	if got := h.WithAttrs(nil); len(got.(Handler).ops) != 0 {
		t.Error("WithAttrs(nil) added an op")
	}
	if got := h.WithGroup(""); len(got.(Handler).ops) != 0 {
		t.Error(`WithGroup("") added an op`)
	}
}
