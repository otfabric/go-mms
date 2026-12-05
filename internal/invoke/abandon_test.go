// SPDX-License-Identifier: MIT

package invoke

import (
	"errors"
	"testing"

	"github.com/otfabric/go-mms/internal/codec"
)

// abandonedTracker returns a tracker with requests 1..n pending, sent and
// abandoned.
func abandonedTracker(t *testing.T, n int) *Tracker {
	t.Helper()
	tr := NewTracker(0)
	for id := range codec.InvokeID(n) {
		id++
		if _, _, err := tr.AllocateWithID(id); err != nil {
			t.Fatal(err)
		}
		tr.MarkSent(id)
		if !tr.Abandon(id) {
			t.Fatalf("Abandon(%d) = false for a pending request", id)
		}
	}
	return tr
}

func checkAbandoned(t *testing.T, tr *Tracker, abandoned, late, unanswered uint64, pending int) {
	t.Helper()
	a, l, u, p := tr.AbandonedStats()
	if a != abandoned || l != late || u != unanswered || p != pending {
		t.Errorf("AbandonedStats = %d, %d, %d, %d; want %d, %d, %d, %d", a, l, u, p, abandoned, late, unanswered, pending)
	}
}

// An abandoned request is counted once, answered late when a PDU read
// from the peer completes it, and unanswered when it is removed in any
// other way.
func TestAbandon_Accounting(t *testing.T) {
	errEnd := errors.New("end")

	tr := abandonedTracker(t, 2)
	if !tr.Abandon(1) {
		t.Error("Abandon of a request abandoned already = false")
	}
	if tr.Abandon(99) {
		t.Error("Abandon of an unknown request = true")
	}
	checkAbandoned(t, tr, 2, 0, 0, 2)
	tr.CompleteSent(1, Response{})
	tr.Cancel(2, errEnd)
	checkAbandoned(t, tr, 2, 1, 1, 0)

	for name, end := range map[string]func(*Tracker){
		"CancelAll":  func(tr *Tracker) { tr.CancelAll(errEnd) },
		"CancelSent": func(tr *Tracker) { tr.CancelSent(errEnd) },
		"Close":      func(tr *Tracker) { tr.Close(errEnd) },
	} {
		t.Run(name, func(t *testing.T) {
			tr := abandonedTracker(t, 2)
			if _, _, err := tr.AllocateWithID(3); err != nil { // not abandoned
				t.Fatal(err)
			}
			tr.MarkSent(3)
			end(tr)
			checkAbandoned(t, tr, 2, 0, 2, 0)
		})
	}

	// A request not yet marked sent can be abandoned; a PDU read from the
	// peer cannot complete it.
	tr = NewTracker(0)
	if _, _, err := tr.AllocateWithID(7); err != nil {
		t.Fatal(err)
	}
	if !tr.Abandon(7) {
		t.Error("Abandon of a pending request not yet sent = false")
	}
	if tr.CompleteSent(7, Response{}) {
		t.Error("CompleteSent completed a request not sent")
	}
	checkAbandoned(t, tr, 1, 0, 0, 1)
}
