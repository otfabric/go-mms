// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"fmt"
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
// the Receive returns (abandonReceive). A connection whose source has
// maxReceiving others waiting is refused.
func (s *Server) receiveAssociation(ctx context.Context, sc *ServerConn, logger *slog.Logger) (acse.AuthInfo, error) {
	s.connsMu.Lock()
	// A connection without an address belongs to no source.
	if !sc.source.unnamed && s.receiving[sc.source] >= s.maxReceiving {
		s.connsMu.Unlock()
		logger.Warn("mms: limit reached", "limit", "connections of one source without an association", "max", s.maxReceiving)
		return acse.AuthInfo{}, classify(fmt.Errorf("mms: association refused: %d connections of its source wait for their association request", s.maxReceiving), ErrLimitReached)
	}
	sc.receiving = true
	s.receiving[sc.source]++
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
	s.callLocked(sc, 1, heldTransfer)
	return true
}

// endReceiveLocked records that the Receive of the AARQ returned and gives
// back the place abandonReceive took.
func (s *Server) endReceiveLocked(sc *ServerConn) {
	if sc.receiving {
		if s.receiving[sc.source]--; s.receiving[sc.source] == 0 {
			delete(s.receiving, sc.source)
		}
	}
	sc.receiving = false
	if sc.heldReceive {
		sc.heldReceive = false
		s.callLocked(sc, -1, heldTransfer)
	}
}

// placesHeld returns the option, and its value, whose places connections
// with an abandoned call that still runs take alone: MaxAssociations, by
// calls of any kind but the transports' Closes (stuck), or
// MaxAssociationsPerSource for the source src, by Receives and Sends
// (stuckBy; the refusal of a source with slow decisions is still sent, as
// its transports work); "" for none. A further
// connection, or one of that source, is then refused before anything is
// read from it or sent to it, so that neither its Receive nor the Send of
// its refusal is one more. The Closes are bounded by waitRoom, and a
// refusal is still sent while they hold the places.
func (s *Server) placesHeld(src sourceKey) (limit string, value int) {
	s.connsMu.RLock()
	defer s.connsMu.RUnlock()
	if s.stuck > 0 && s.stuck >= s.maxAssociations {
		return "MaxAssociations", s.maxAssociations
	}
	if s.stuckBy[src] >= s.maxPerSource {
		return "MaxAssociationsPerSource", s.maxPerSource
	}
	return "", 0
}

// connPlace is the place that a connection ListenAndServe accepted holds
// among Server.open, from Accept until its Serve goroutine has ended and
// its transport's Close has returned.
type connPlace struct{ refs int } // guarded by Server.connsMu

// maxOpenHeadroom and minOpenHeadroom bound how many connections beyond
// MaxAssociations ListenAndServe keeps open: those that associate, are
// refused or close.
const (
	minOpenHeadroom = 16
	maxOpenHeadroom = 128
)

// openHeadroom is that number for the resolved MaxAssociations n: n,
// within minOpenHeadroom and maxOpenHeadroom.
func openHeadroom(n int) int { return min(maxOpenHeadroom, max(minOpenHeadroom, n)) }

// receivingPerSource is how many connections of one source may wait for
// their association request at once: 8 more than its share of the
// associations, and at most half of openHeadroom, so that one peer that
// connects and sends nothing does not keep the others out.
func receivingPerSource(maxAssociations, maxPerSource int) int {
	return min(maxPerSource+8, openHeadroom(maxAssociations)/2)
}

// openConn takes a place for a connection just accepted.
func (s *Server) openConn() *connPlace {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	s.open++
	return &connPlace{refs: 1}
}

// leaveLocked gives back one hold of p, and the place with the last.
func (s *Server) leaveLocked(p *connPlace) {
	if p.refs--; p.refs == 0 {
		s.open--
		s.closesChangedLocked()
	}
}

func (s *Server) leave(p *connPlace) {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	s.leaveLocked(p)
}

// abandonClose returns what serverconn calls when it stops waiting for the
// Close of sc's transport, whose place is p (nil outside ListenAndServe):
// abandonWork, counted also in heldCloses, that keeps p until the Close
// returns.
func (s *Server) abandonClose(sc *ServerConn, p *connPlace) func() (returned func()) {
	return func() (returned func()) {
		s.connsMu.Lock()
		s.heldCloses++
		if p != nil {
			p.refs++
		}
		s.connsMu.Unlock()
		release := s.abandonWork(sc, heldClose)
		return func() {
			release()
			s.connsMu.Lock()
			s.heldCloses--
			if p != nil {
				s.leaveLocked(p)
			}
			s.closesChangedLocked()
			s.connsMu.Unlock()
		}
	}
}

func (s *Server) closesChangedLocked() {
	if s.closesChanged != nil {
		close(s.closesChanged)
		s.closesChanged = nil
	}
}

// waitRoom waits while Transport Close calls that did not return take
// every place of MaxAssociations, or the connections ListenAndServe
// accepted and that are still open (their Serve runs or their Close has not
// returned) are openHeadroom more than MaxAssociations. Every connection
// accepted has to be read and closed, a refused one too, so a further one
// could leave one more goroutine in its Receive or Close: ListenAndServe
// accepts none until one returns, ctx ends or Shutdown starts. An Accept
// already waiting when the last place was taken still returns one
// connection.
func (s *Server) waitRoom(ctx context.Context) {
	logged := false
	for {
		s.connsMu.Lock()
		held, open := s.heldCloses, s.open
		full := held > 0 && held >= s.maxAssociations || open >= s.maxOpen
		if !full || s.shutdown {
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
			s.logger.Error("mms: accepting no connection until one ends", "open", open, "max_open", s.maxOpen,
				"held_closes", held, "max_associations", s.maxAssociations)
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
