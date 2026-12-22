// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/otfabric/go-mms/internal/acse"
)

// This file bounds the calls of a custom Transport or TransportListener
// that the server makes outside internal/serverconn, and accounts those it
// stopped waiting for.

// receiveGrace is how long after the end of the association timeout, when
// the transport is closed, a Receive that waits for the AARQ may take to
// return before its Serve is counted as abandoned.
const receiveGrace = time.Second

// receiveAssociation is serverconn's ReceiveAssociation for sc. When ctx
// ends the transport is closed, which ends a Receive that does not watch
// ctx; one that returns for neither within receiveGrace holds Serve, which
// is then counted as abandoned and holds a place of MaxAssociations until
// the Receive returns (abandonReceive).
func (s *Server) receiveAssociation(ctx context.Context, sc *ServerConn, logger *slog.Logger) (acse.AuthInfo, error) {
	s.connsMu.Lock()
	sc.receiving = true
	s.connsMu.Unlock()
	stop := context.AfterFunc(ctx, func() {
		time.AfterFunc(receiveGrace, func() {
			if s.abandonReceive(sc) {
				logger.Warn("mms: transport Receive did not return after the association ended", "association_timeout", s.assocTimeout)
			}
		})
	})
	defer stop()
	defer func() {
		s.connsMu.Lock()
		s.endReceiveLocked(sc)
		s.connsMu.Unlock()
	}()
	return sc.conn.ReceiveAssociation(ctx)
}

// abandonReceive counts the Serve of sc, still in the Receive of the AARQ,
// as abandoned, and takes a place of MaxAssociations for it. It reports
// whether it did.
func (s *Server) abandonReceive(sc *ServerConn) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if !sc.receiving || !s.abandonServeLocked(sc) {
		return false
	}
	sc.heldReceive = true
	s.heldReceives++
	return true
}

// endReceiveLocked records that the Receive of the AARQ returned and gives
// back the place abandonReceive took.
func (s *Server) endReceiveLocked(sc *ServerConn) {
	sc.receiving = false
	if sc.heldReceive {
		sc.heldReceive = false
		s.heldReceives--
	}
}

// receivesHeld returns the number of Receive calls that abandonReceive
// gave up and that still run, and whether they take every place of
// MaxAssociations: a further connection is then refused before anything
// is read from it, so that they stay bounded.
func (s *Server) receivesHeld() (n int, all bool) {
	s.connsMu.RLock()
	defer s.connsMu.RUnlock()
	return s.heldReceives, s.heldReceives > 0 && s.heldReceives >= s.maxAssociations
}

// abandonClose is abandonWork for a Transport's Close, counted also in
// heldCloses.
func (s *Server) abandonClose() (returned func()) {
	release := s.abandonWork()
	s.connsMu.Lock()
	s.heldCloses++
	s.connsMu.Unlock()
	return func() {
		release()
		s.connsMu.Lock()
		s.heldCloses--
		s.closesChangedLocked()
		s.connsMu.Unlock()
	}
}

func (s *Server) closesChangedLocked() {
	if s.closesChanged != nil {
		close(s.closesChanged)
		s.closesChanged = nil
	}
}

// waitCloses waits while Transport Close calls that did not return take
// every place of MaxAssociations. Every connection accepted has to be
// closed, a refused one too, so a further one could leave one more
// goroutine in its Close: ListenAndServe accepts none until one returns,
// ctx ends or Shutdown starts. An Accept already waiting when the last
// place was taken still returns one connection.
func (s *Server) waitCloses(ctx context.Context) {
	logged := false
	for {
		s.connsMu.Lock()
		n := s.heldCloses
		if n == 0 || n < s.maxAssociations || s.shutdown {
			s.connsMu.Unlock()
			return
		}
		if s.closesChanged == nil {
			s.closesChanged = make(chan struct{})
		}
		changed := s.closesChanged
		s.connsMu.Unlock()
		if !logged {
			logged = true
			s.logger.Error("mms: Transport Close calls that did not return hold every place of MaxAssociations; accepting no connection until one returns", "closes", n, "max", s.maxAssociations)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// listenerClose is one call of a TransportListener's Close on a goroutine
// of its own; done is closed when it returned.
type listenerClose struct {
	done chan struct{}

	mu                  sync.Mutex
	returned, abandoned bool
}

// closeListener starts ln's Close. A panic of it is recovered and logged.
func (s *Server) closeListener(ln TransportListener) *listenerClose {
	lc := &listenerClose{done: make(chan struct{})}
	go func() {
		defer func() {
			lc.mu.Lock()
			lc.returned = true
			if lc.abandoned {
				s.listenerCloses.Add(-1)
			}
			lc.mu.Unlock()
			close(lc.done)
		}()
		_ = guard(s.logger, "TransportListener.Close", func() { _ = ln.Close() })
	}()
	return lc
}

// abandonListenerClose counts a listener's Close that has not returned
// when the wait for it ended, in Abandoned and, until it returns, in
// AbandonedRunning. It reports false when it has returned meanwhile.
func (s *Server) abandonListenerClose(lc *listenerClose) bool {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.returned || lc.abandoned {
		return false
	}
	lc.abandoned = true
	s.abandoned.Add(1)
	s.listenerCloses.Add(1)
	return true
}

// closeUnserved closes the listener of a ListenAndServe that accepts
// nothing, within ServerOptions.ServeJoinTimeout.
func (s *Server) closeUnserved(ln TransportListener) {
	s.joinServes(&serveSet{}, s.closeListener(ln))
}
