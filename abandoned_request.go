// SPDX-License-Identifier: MIT

package mms

import (
	"errors"
	"time"
)

// defaultAbandonedRequestTimeout is [MMSOptions.AbandonedRequestTimeout]
// when it is zero.
const defaultAbandonedRequestTimeout = 30 * time.Second

// abandonedRequestTimeout is MMSOptions.AbandonedRequestTimeout resolved;
// NewClient refused a negative value.
func (c *Client) abandonedRequestTimeout() time.Duration {
	if d := c.opts.MMS.AbandonedRequestTimeout; d > 0 {
		return d
	}
	return defaultAbandonedRequestTimeout
}

// Validate reports the timeouts of o that [NewClient] refuses, with an
// error matching [ErrInvalidArgument]: a negative
// [MMSOptions.AbandonedRequestTimeout]. A timeout of zero means its
// default. Call it to check options where they are built, before a
// connection exists. Since v1.24.0.
func (o DialOptions) Validate() error {
	if d := o.MMS.AbandonedRequestTimeout; d < 0 {
		return invalidArgf("mms: MMSOptions.AbandonedRequestTimeout %s is negative; zero means the default (30s)", d)
	}
	return nil
}

// Validate reports the options of o that the [Server] refuses, with an
// error matching [ErrInvalidArgument]:
//   - a negative [ServerOptions.AssociationTimeout] or
//     [ServerOptions.WriteTimeout] (since v1.24.0);
//   - a negative [ServerOptions.AuthorizeTimeout], or one above
//     [MaxAuthorizeTimeout] (since v1.25.0);
//   - a [ServerOptions.MaxAssociations] above [MaxAssociationsLimit]
//     (since v1.25.0);
//   - a [ServerOptions.MaxAssociationsPerSource] of MaxAssociations or
//     more when MaxAssociations (zero means 100) is above 1 (since
//     v1.25.0).
//
// A timeout or limit of zero means its default. [NewServer] keeps the
// error of the options it was given, and [Server.Serve] and
// [Server.ListenAndServe] then return it at once, before they read or
// accept anything. Call Validate to check options where they are built.
// Since v1.24.0.
func (o ServerOptions) Validate() error {
	var errs []error
	if d := o.AssociationTimeout; d < 0 {
		errs = append(errs, invalidArgf("mms: ServerOptions.AssociationTimeout %s is negative; zero means the default (30s)", d))
	}
	if d := o.WriteTimeout; d < 0 {
		errs = append(errs, invalidArgf("mms: ServerOptions.WriteTimeout %s is negative; zero means the default (10s)", d))
	}
	if d := o.AuthorizeTimeout; d < 0 || d > MaxAuthorizeTimeout {
		errs = append(errs, invalidArgf("mms: ServerOptions.AuthorizeTimeout %s is outside 0..%s; zero means the default (%s)", d, MaxAuthorizeTimeout, DefaultAuthorizeTimeout))
	}
	if n := o.MaxAssociations; n > MaxAssociationsLimit {
		errs = append(errs, invalidArgf("mms: ServerOptions.MaxAssociations %d is above MaxAssociationsLimit (%d)", n, MaxAssociationsLimit))
	}
	if total, share := limitOrDefault(o.MaxAssociations, defaultMaxAssociations), o.MaxAssociationsPerSource; total > 1 && share >= total {
		errs = append(errs, invalidArgf("mms: ServerOptions.MaxAssociationsPerSource %d is not below ServerOptions.MaxAssociations %d: one source would hold every association; use a smaller share, or MaxAssociations 1", share, total))
	}
	return errors.Join(errs...)
}

// AbandonedRequestStats counts the confirmed requests whose caller gave up
// after they were sent ([MMSOptions.AbandonedRequestTimeout]). See
// [Client.AbandonedRequestStats]. Since v1.24.0.
type AbandonedRequestStats struct {
	// Abandoned is the number of confirmed requests sent whose caller's
	// context ended before the response arrived. Each keeps its invoke ID
	// and its max-services-outstanding-calling slot until it is answered
	// or the association ends.
	Abandoned uint64
	// AnsweredLate is the number of them the server answered later. The
	// response freed the slot and was discarded.
	AnsweredLate uint64
	// Unanswered is the number of them still unanswered when the
	// association ended, at AbandonedRequestTimeout or otherwise. A
	// response to them that arrives later is never delivered.
	Unanswered uint64
	// Outstanding is the number of them that hold a slot now.
	Outstanding int
	// TimedOut reports whether the association ended because one of them
	// was unanswered at AbandonedRequestTimeout; [Client.Err] then
	// matches [ErrClosed] and [ErrInvokeTimeout].
	TimedOut bool
}

// AbandonedRequestStats returns the counts of the abandoned requests of
// the association. It can be read at any time. Since v1.24.0.
func (c *Client) AbandonedRequestStats() AbandonedRequestStats {
	var st AbandonedRequestStats
	st.Abandoned, st.AnsweredLate, st.Unanswered, st.Outstanding = c.tracker.AbandonedStats()
	st.TimedOut = c.abandonedTimedOut.Load()
	return st
}
