// SPDX-License-Identifier: MIT

package mms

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
func TestLogLane_FullAndGoexit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lane logLane
		h := &laneRecorder{release: make(chan struct{})}
		log := slog.New(laneHandler{h: h, lane: &lane})
		log.Info("block")
		synctest.Wait()
		for range logLaneLength + 1 {
			log.Info("x")
		}
		if n := lane.dropped.Load(); n != 1 {
			t.Errorf("dropped %d, want 1 (the queue was full)", n)
		}
		close(h.release)
		synctest.Wait()
		log.Info("goexit")
		log.Info("after")
		synctest.Wait()
		if n := lane.dropped.Load(); n != 2 {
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
func TestLogLane_WithAttrsAndGroup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lane logLane
		h := &laneRecorder{}
		g := slog.New(laneHandler{h: h, lane: &lane}).With("k", "v").WithGroup("g").Handler()
		if _, ok := g.(laneHandler); !ok {
			t.Fatalf("handler %T, want laneHandler", g)
		}
		_ = g.Handle(context.Background(), slog.NewRecord(time.Time{}, slog.LevelInfo, "m", 0))
		synctest.Wait()
		if lane.dropped.Load() != 0 {
			t.Error("a record was dropped")
		}
	})
}

// shutdownPanicHandler panics on the record of Shutdown.
type shutdownPanicHandler struct{}

func (shutdownPanicHandler) Enabled(context.Context, slog.Level) bool { return true }
func (shutdownPanicHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "mms: server shut down" {
		panic("handler")
	}
	return nil
}
func (h shutdownPanicHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h shutdownPanicHandler) WithGroup(string) slog.Handler      { return h }

// A record of Shutdown whose handler panics is dropped and counted in
// Server.DroppedLogRecords; Shutdown is not affected.
func TestServer_DroppedLogRecords_PanickingHandler(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := NewServer(ServerOptions{Logger: slog.New(shutdownPanicHandler{})})
		if err := srv.Shutdown(context.Background()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := srv.DroppedLogRecords(); n != 1 {
			t.Errorf("DroppedLogRecords = %d, want 1", n)
		}
	})
}
