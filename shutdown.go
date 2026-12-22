// SPDX-License-Identifier: MIT

package mms

import "sync/atomic"

// CloseStats accounts what [Client.Close] and [Client.Abort] did not
// deliver and what they did not wait for. It can be read at any time,
// also while an abandoned callback still runs.
type CloseStats struct {
	// DiscardedObservations is the number of observations that Close or
	// Abort discarded without delivering them: those Abort discards as
	// optional, and those still queued, or queued later, when Close or
	// Abort stopped waiting for the observation queue. They are also
	// counted in [ObservationStats.Dropped].
	DiscardedObservations uint64

	// DiscardedReports is the number of InformationReports not delivered
	// because Close or Abort had started: those queued then, and those
	// received later. They are also counted in [ReportStats.Discarded].
	DiscardedReports uint64

	// Abandoned is the number of goroutines of the client that Close or
	// Abort stopped waiting for while they still ran: an application
	// callback on a delivery goroutine, the reader in a [Transport]'s
	// Receive that had not returned, or a Transport's Close that had not
	// returned; the Transport's Send calls that had not returned at
	// [DialOptions.SendTimeout], also before Close or Abort was called; and
	// the Receive of Close's release that had not returned at its bound
	// (since v1.27.0).
	Abandoned uint64

	// Running is the number of the abandoned goroutines that still run
	// now; it goes down as each one returns.
	Running int
}

// CloseStats returns the accounting of Close and Abort. It is zero until
// one of them is called or a Send is abandoned at
// [DialOptions.SendTimeout].
func (c *Client) CloseStats() CloseStats {
	st := CloseStats{DiscardedReports: c.reports.shutdownDiscarded.Load()}
	st.Abandoned += c.shutdown.calls.Load()
	st.Running += int(c.shutdown.callsRunning.Load())
	if q := c.obs; q != nil {
		st.DiscardedObservations = q.discarded.Load()
		st.Abandoned += q.app.abandoned.Load()
		if q.app.holdsAbandoned() {
			st.Running++
		}
		st.Abandoned += q.closedApp.abandoned.Load()
		if q.closedApp.holdsAbandoned() {
			st.Running++
		}
	}
	st.Abandoned += c.deliveryApp.abandoned.Load()
	if c.deliveryApp.holdsAbandoned() {
		st.Running++
	}
	if c.shutdown.reader.Load() {
		st.Abandoned++
		select {
		case <-c.readerDone:
		default:
			st.Running++
		}
	}
	if c.shutdown.transportClose.Load() {
		st.Abandoned++
		select {
		case <-c.connClosed:
		default:
			st.Running++
		}
	}
	return st
}

// shutdownAccount records the goroutines of the client, other than the
// delivery goroutines (appAccount), that Close or Abort abandoned.
type shutdownAccount struct {
	reader         atomic.Bool   // the reader had not ended
	transportClose atomic.Bool   // the Transport's Close had not returned
	calls          atomic.Uint64 // Send calls abandoned at SendTimeout or ctx, and receiveBounded's
	callsRunning   atomic.Int64  // of those, the ones that have not returned
}

func (a *shutdownAccount) abandonReader()         { a.reader.Store(true) }
func (a *shutdownAccount) abandonTransportClose() { a.transportClose.Store(true) }
