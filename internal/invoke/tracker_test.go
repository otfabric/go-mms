// SPDX-License-Identifier: MIT

package invoke

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/otfabric/go-mms/internal/codec"
)

func TestNextIDSequential(t *testing.T) {
	tr := NewTracker(0)

	id1 := tr.NextID()
	id2 := tr.NextID()
	id3 := tr.NextID()

	if id1 == 0 {
		t.Error("invoke ID should never be 0")
	}
	if id2 != id1+1 || id3 != id2+1 {
		t.Errorf("IDs not sequential: %d, %d, %d", id1, id2, id3)
	}

	if tr.PendingCount() != 0 {
		t.Errorf("NextID should not register pending: count=%d", tr.PendingCount())
	}
}

func TestAllocateSequential(t *testing.T) {
	tr := NewTracker(0)

	id1, ch1, err := tr.Allocate()
	if err != nil {
		t.Fatalf("Allocate 1: %v", err)
	}
	id2, ch2, err := tr.Allocate()
	if err != nil {
		t.Fatalf("Allocate 2: %v", err)
	}

	if id1 == 0 {
		t.Error("invoke ID should never be 0")
	}
	if id2 != id1+1 {
		t.Errorf("id2=%d, want %d", id2, id1+1)
	}
	if ch1 == nil || ch2 == nil {
		t.Error("channels should not be nil")
	}
}

func TestAllocateLimit(t *testing.T) {
	tr := NewTracker(2)

	_, _, err := tr.Allocate()
	if err != nil {
		t.Fatalf("Allocate 1: %v", err)
	}
	_, _, err = tr.Allocate()
	if err != nil {
		t.Fatalf("Allocate 2: %v", err)
	}
	_, _, err = tr.Allocate()
	if err == nil {
		t.Error("expected error when limit reached")
	}
}

func TestComplete(t *testing.T) {
	tr := NewTracker(0)
	id, ch, _ := tr.Allocate()

	ok := tr.Complete(id, Response{Data: []byte{0x01}})
	if !ok {
		t.Fatal("Complete should return true for pending ID")
	}

	resp := <-ch
	if resp.InvokeID != id {
		t.Errorf("InvokeID = %d, want %d", resp.InvokeID, id)
	}
	if len(resp.Data) != 1 || resp.Data[0] != 0x01 {
		t.Errorf("Data = %x, want 01", resp.Data)
	}
	if resp.Err != nil {
		t.Errorf("Err = %v, want nil", resp.Err)
	}

	// Completing again should return false.
	ok = tr.Complete(id, Response{})
	if ok {
		t.Error("Complete should return false for already-completed ID")
	}
}

func TestCancel(t *testing.T) {
	tr := NewTracker(0)
	id, ch, _ := tr.Allocate()

	testErr := errors.New("cancelled")
	ok := tr.Cancel(id, testErr)
	if !ok {
		t.Fatal("Cancel should return true")
	}

	resp := <-ch
	if resp.Err != testErr {
		t.Errorf("Err = %v, want %v", resp.Err, testErr)
	}
}

func TestCancelAll(t *testing.T) {
	tr := NewTracker(0)
	_, ch1, _ := tr.Allocate()
	_, ch2, _ := tr.Allocate()
	_, ch3, _ := tr.Allocate()

	testErr := errors.New("connection closed")
	tr.CancelAll(testErr)

	for i, ch := range []<-chan Response{ch1, ch2, ch3} {
		resp := <-ch
		if resp.Err != testErr {
			t.Errorf("ch%d: Err = %v, want %v", i+1, resp.Err, testErr)
		}
	}

	if tr.PendingCount() != 0 {
		t.Errorf("PendingCount = %d, want 0", tr.PendingCount())
	}
}

func TestPendingCount(t *testing.T) {
	tr := NewTracker(0)
	if tr.PendingCount() != 0 {
		t.Fatalf("initial PendingCount = %d", tr.PendingCount())
	}

	id1, _, _ := tr.Allocate()
	_, _, _ = tr.Allocate()
	if tr.PendingCount() != 2 {
		t.Errorf("PendingCount = %d, want 2", tr.PendingCount())
	}

	tr.Complete(id1, Response{})
	if tr.PendingCount() != 1 {
		t.Errorf("PendingCount = %d, want 1", tr.PendingCount())
	}
}

func TestCompleteUnknownID(t *testing.T) {
	tr := NewTracker(0)
	ok := tr.Complete(999, Response{})
	if ok {
		t.Error("Complete should return false for unknown ID")
	}
}

func TestAllocateWithID(t *testing.T) {
	tr := NewTracker(10)
	id := tr.NextID()

	gotID, ch, err := tr.AllocateWithID(id)
	if err != nil {
		t.Fatal(err)
	}
	if gotID != id {
		t.Fatal("id mismatch")
	}
	if ch == nil {
		t.Fatal("nil channel")
	}

	tr.Complete(id, Response{})

	id2 := tr.NextID()
	_, _, err = tr.AllocateWithID(id2)
	if err != nil {
		t.Fatal(err)
	}

	// Duplicate of already-allocated should fail
	_, _, err = tr.AllocateWithID(id2)
	if err == nil {
		t.Fatal("expected error for duplicate")
	}
}

func TestAllocateWithIDLimit(t *testing.T) {
	tr := NewTracker(1)
	id1 := tr.NextID()
	_, _, err := tr.AllocateWithID(id1)
	if err != nil {
		t.Fatal(err)
	}

	id2 := tr.NextID()
	_, _, err = tr.AllocateWithID(id2)
	if err == nil {
		t.Fatal("expected error when limit reached")
	}
}

func TestTrackerConcurrentStress(t *testing.T) {
	tr := NewTracker(10)

	var wg sync.WaitGroup
	const goroutines = 50
	const opsPerGoroutine = 100

	for range goroutines / 2 {
		wg.Go(func() {
			for range opsPerGoroutine {
				id, ch, err := tr.Allocate()
				if err != nil {
					continue
				}
				go tr.Complete(id, Response{})
				<-ch
			}
		})
	}

	for range goroutines / 4 {
		wg.Go(func() {
			for range opsPerGoroutine {
				id, ch, err := tr.Allocate()
				if err != nil {
					continue
				}
				go tr.Cancel(id, fmt.Errorf("test cancel"))
				<-ch
			}
		})
	}

	wg.Go(func() {
		for range 5 {
			time.Sleep(time.Millisecond)
			tr.CancelAll(fmt.Errorf("cancel all"))
		}
	})

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stress test timed out")
	}
}

func TestAllocateWithIDConcurrent(t *testing.T) {
	tr := NewTracker(100)
	var wg sync.WaitGroup

	for i := range 50 {
		wg.Add(1)
		id := codec.InvokeID(i%10) + 1 // avoid 0; some will collide
		go func(id codec.InvokeID) {
			defer wg.Done()
			_, ch, err := tr.AllocateWithID(id)
			if err != nil {
				return
			}
			go tr.Complete(id, Response{})
			<-ch
		}(id)
	}

	wg.Wait()
}

// TestSpec_9506_2_Unsigned32_InvokeIDWrap verifies that the tracker
// wraps after 2^31-1, the largest Unsigned32 ::= INTEGER (0..2147483647)
// of ISO 9506-2, skipping 0 (MMS-PDU-24; it used to wrap at 2^32).
func TestSpec_9506_2_Unsigned32_InvokeIDWrap(t *testing.T) {
	tr := NewTracker(0)
	tr.mu.Lock()
	tr.nextID = 0x7FFFFFFE
	tr.mu.Unlock()

	id1, _, _ := tr.Allocate()
	if id1 != 0x7FFFFFFF {
		t.Fatalf("expected 0x7FFFFFFF, got %d", id1)
	}
	tr.Cancel(id1, nil)

	id2, _, _ := tr.Allocate()
	if id2 != 1 {
		t.Fatalf("expected 1 after wraparound, got %d", id2)
	}
	tr.Cancel(id2, nil)

	tr.mu.Lock()
	tr.nextID = 0x7FFFFFFF
	tr.mu.Unlock()
	if id := tr.NextID(); id != 1 {
		t.Fatalf("NextID after 2^31-1 = %d, want 1", id)
	}
}

func TestSole(t *testing.T) {
	tr := NewTracker(0)
	if _, ok := tr.Sole(); ok {
		t.Fatal("Sole with nothing pending")
	}
	id1, _, _ := tr.Allocate()
	if _, ok := tr.Sole(); ok {
		t.Fatal("Sole counts a request not yet sent")
	}
	tr.MarkSent(id1)
	if id, ok := tr.Sole(); !ok || id != id1 {
		t.Fatalf("Sole = %d, %v", id, ok)
	}
	id2, _, _ := tr.Allocate()
	if id, ok := tr.Sole(); !ok || id != id1 {
		t.Fatalf("Sole with one sent, one unsent = %d, %v", id, ok)
	}
	tr.MarkSent(id2)
	if _, ok := tr.Sole(); ok {
		t.Fatal("Sole with two sent")
	}
	tr.Cancel(id1, nil)
	tr.Cancel(id2, nil)
}

// TestCompleteSent verifies that a response read from the peer completes
// only a request marked sent, while Complete and Cancel remove any entry.
func TestCompleteSent(t *testing.T) {
	tr := NewTracker(0)
	id, ch, _ := tr.Allocate()
	if tr.CompleteSent(id, Response{Kind: 1}) {
		t.Fatal("CompleteSent completed a request not yet sent")
	}
	if tr.PendingCount() != 1 {
		t.Fatalf("pending = %d, want 1", tr.PendingCount())
	}
	if !tr.MarkSent(id) {
		t.Fatal("MarkSent on a pending request = false")
	}
	if !tr.CompleteSent(id, Response{Kind: 2}) {
		t.Fatal("CompleteSent on a sent request = false")
	}
	if r := <-ch; r.Kind != 2 || r.InvokeID != id {
		t.Fatalf("response = %+v", r)
	}
	if tr.MarkSent(id) {
		t.Fatal("MarkSent on a completed request = true")
	}

	id2, ch2, _ := tr.Allocate()
	if !tr.Cancel(id2, errors.New("gone")) {
		t.Fatal("Cancel of a request not yet sent = false")
	}
	if r := <-ch2; r.Err == nil {
		t.Fatal("Cancel delivered no error")
	}
	if tr.MarkSent(id2) {
		t.Fatal("MarkSent after Cancel = true")
	}
}

// TestCancelSent verifies that CancelSent fails only requests marked
// sent, leaves the others pending, and hands freed slots to waiters.
func TestCancelSent(t *testing.T) {
	tr := NewTracker(2)
	sent, sentCh, _ := tr.Allocate()
	_, unsentCh, _ := tr.Allocate()
	tr.MarkSent(sent)

	granted := make(chan error, 1)
	go func() {
		_, err := tr.Reserve(context.Background(), 99)
		granted <- err
	}()
	for tr.WaitingCount() != 1 {
		runtime.Gosched()
	}

	errRej := errors.New("rejected")
	tr.CancelSent(errRej)
	if r := <-sentCh; !errors.Is(r.Err, errRej) || r.InvokeID != sent {
		t.Fatalf("sent request got %+v", r)
	}
	select {
	case r := <-unsentCh:
		t.Fatalf("unsent request got %+v", r)
	default:
	}
	if err := <-granted; err != nil {
		t.Fatalf("waiter: %v", err)
	}
	if tr.PendingCount() != 2 {
		t.Fatalf("pending = %d, want 2 (unsent + granted waiter)", tr.PendingCount())
	}
	tr.CancelSent(errRej) // nothing sent: no-op
	if tr.PendingCount() != 2 {
		t.Fatalf("pending after empty CancelSent = %d", tr.PendingCount())
	}
	tr.Close(errRej)
	if r := <-unsentCh; !errors.Is(r.Err, errRej) {
		t.Fatalf("Close: unsent request got %+v", r)
	}
}

// TestOutOfOrderResponses verifies that the tracker correctly delivers
// responses to the right caller when responses arrive in an order
// different from the requests.
func TestOutOfOrderResponses(t *testing.T) {
	tr := NewTracker(0)

	id1, ch1, _ := tr.Allocate()
	id2, ch2, _ := tr.Allocate()
	id3, ch3, _ := tr.Allocate()

	// Respond in reverse order.
	tr.Complete(id3, Response{Kind: 3})
	tr.Complete(id1, Response{Kind: 1})
	tr.Complete(id2, Response{Kind: 2})

	r3 := <-ch3
	r1 := <-ch1
	r2 := <-ch2

	if r1.Kind != 1 || r2.Kind != 2 || r3.Kind != 3 {
		t.Errorf("out-of-order delivery mismatch: r1.Kind=%d r2.Kind=%d r3.Kind=%d", r1.Kind, r2.Kind, r3.Kind)
	}
}

// TestResponseForUnknownInvokeID verifies that Complete returns false
// for an ID that was never allocated (or already completed).
func TestResponseForUnknownInvokeID(t *testing.T) {
	tr := NewTracker(0)
	delivered := tr.Complete(9999, Response{Kind: 42})
	if delivered {
		t.Error("Complete should return false for an unknown invoke ID")
	}
}

// TestLateResponseAfterCancel verifies that a response arriving after
// the caller timed out and cancelled does not panic or block.
func TestLateResponseAfterCancel(t *testing.T) {
	tr := NewTracker(0)
	id, _, _ := tr.Allocate()
	// Caller times out and cancels.
	tr.Cancel(id, fmt.Errorf("timeout"))
	// Late server response arrives — must not panic or deadlock.
	delivered := tr.Complete(id, Response{Kind: 1})
	if delivered {
		t.Error("Complete after Cancel should return false")
	}
}

// SentPending is true only for a pending request marked sent.
func TestSentPending(t *testing.T) {
	tr := NewTracker(0)
	id, _, err := tr.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if tr.SentPending(id) {
		t.Fatal("SentPending before MarkSent")
	}
	if !tr.MarkSent(id) || !tr.SentPending(id) {
		t.Fatal("SentPending after MarkSent = false")
	}
	tr.CompleteSent(id, Response{})
	if tr.SentPending(id) {
		t.Fatal("SentPending after the response")
	}
	if tr.SentPending(id + 1) {
		t.Fatal("SentPending of an unknown ID")
	}
}
