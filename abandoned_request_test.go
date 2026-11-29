// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestAbandonedRequestTimeoutEndsAssociation: with
// MMSOptions.AbandonedRequestTimeout, a request whose caller gave up and
// that the server never answers ends the association, so that the
// request waiting for its slot fails instead of waiting for good.
func TestAbandonedRequestTimeoutEndsAssociation(t *testing.T) {
	opts := defaultDialOptions()
	opts.MMS.AbandonedRequestTimeout = 50 * time.Millisecond
	c, srv, _ := limitClient(t, 1, opts)
	ctx := context.Background()

	actx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	abandoned := make(chan error, 1)
	go func() { _, err := c.Identify(actx); abandoned <- err }()
	srv.handleDataRequest(ctx) // read, never answered
	if err := <-abandoned; !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("abandoned Identify = %v, want ErrInvokeTimeout", err)
	}

	next := make(chan error, 1)
	go func() { _, err := c.Identify(ctx); next <- err }()
	waitWaiting(t, c, 1)

	select {
	case err := <-next:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("waiting Identify = %v, want ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting Identify still waits after AbandonedRequestTimeout")
	}
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("association not ended")
	}
	if err := c.Err(); !errors.Is(err, ErrClosed) || !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("Err() = %v, want ErrClosed and ErrInvokeTimeout", err)
	}
}

// TestAbandonedRequestTimeoutAnsweredInTime: a late response that
// arrives before AbandonedRequestTimeout frees the slot and the
// association stays up.
func TestAbandonedRequestTimeoutAnsweredInTime(t *testing.T) {
	opts := defaultDialOptions()
	opts.MMS.AbandonedRequestTimeout = 300 * time.Millisecond
	c, srv, _ := limitClient(t, 1, opts)
	ctx := context.Background()

	actx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	abandoned := make(chan error, 1)
	go func() { _, err := c.Identify(actx); abandoned <- err }()
	lateID, _, _ := srv.handleDataRequest(ctx)
	if err := <-abandoned; !errors.Is(err, ErrInvokeTimeout) {
		t.Fatalf("abandoned Identify = %v, want ErrInvokeTimeout", err)
	}
	srv.sendIdentifyResponse(ctx, lateID)

	next := make(chan error, 1)
	go func() { _, err := c.Identify(ctx); next <- err }()
	id, _, _ := srv.handleDataRequest(ctx)
	srv.sendIdentifyResponse(ctx, id)
	if err := <-next; err != nil {
		t.Fatalf("next Identify: %v", err)
	}

	time.Sleep(400 * time.Millisecond) // past the timeout of the answered request
	if err := c.Err(); err != nil {
		t.Fatalf("association ended after an answered request: %v", err)
	}
}
