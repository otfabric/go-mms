// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
)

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

// flushLanes waits until the records and SecurityEvents queued so far
// have been handed to the application: the events first, whose failures
// are logged.
func (s *Server) flushLanes() {
	<-s.events.Flush()
	<-s.metricsLane.Flush()
	<-s.logs.Flush()
}
