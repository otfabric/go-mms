// SPDX-License-Identifier: MIT

package serverconn

import (
	"context"
	"encoding/asn1"
	"errors"
	"slices"
	"testing"

	"github.com/otfabric/go-mms/internal/acse"
	"github.com/otfabric/go-mms/internal/asn1util"
	"github.com/otfabric/go-mms/internal/codec"
	"github.com/otfabric/go-mms/internal/isostack"
	"github.com/otfabric/go-mms/internal/pdu"
)

// rejectRecord is one call of MMSOptions.Rejected.
type rejectRecord struct {
	invokeID    codec.InvokeID
	hasInvokeID bool
	rejectType  int
	reason      int
}

// TestMMSOptions_RespondedAndRejected: Responded is called once per
// decoded confirmed request after its answer was written, with the
// handler's outcome; Rejected is called for every Reject PDU the
// connection writes, with or without the invoke ID.
func TestMMSOptions_RespondedAndRejected(t *testing.T) {
	identify := []byte{0x82, 0x00} // identify [2] IMPLICIT NULL
	refuse := &RejectError{Type: RejectConfirmedRequest, Reason: ReasonInvalidArgument}
	handler := func(_ context.Context, id codec.InvokeID, _ int, _ []byte) (int, bool, []byte, error) {
		if id == 2 {
			return 0, false, nil, refuse
		}
		return 2, false, nil, nil
	}
	tr := &scriptTransport{in: [][]byte{
		dataFrame(mustConfirmedReq(t, 1, 2, nil)),
		dataFrame(mustConfirmedReq(t, 2, 2, nil)),
		// invokeID 2^31: outside Unsigned32, answered without it.
		dataFrame(asn1util.WrapConstructed(0, append([]byte{0x02, 0x05, 0x00, 0x80, 0x00, 0x00, 0x00}, identify...))),
		// invokeID 3 without a service.
		dataFrame(asn1util.WrapConstructed(0, []byte{0x02, 0x01, 0x03})),
		dataFrame(codec.MarshalConcludeRequest()),
	}}
	type response struct {
		invokeID codec.InvokeID
		err      error
	}
	var (
		responded []response
		rejected  []rejectRecord
	)
	opts := defaultOpts()
	opts.Responded = func(id codec.InvokeID, err error) {
		responded = append(responded, response{id, err})
	}
	opts.Rejected = func(id codec.InvokeID, has bool, typ, reason int) {
		rejected = append(rejected, rejectRecord{id, has, typ, reason})
	}
	c := New(tr, discardLogger(), handler, opts)
	if err := c.Serve(context.Background()); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if len(responded) != 2 || responded[0].invokeID != 1 || responded[1].invokeID != 2 ||
		responded[0].err != nil || responded[1].err != nil {
		t.Fatalf("responded = %+v", responded)
	}
	want := []rejectRecord{
		{2, true, RejectConfirmedRequest, ReasonInvalidArgument},
		{0, false, RejectConfirmedRequest, ReasonInvalidInvokeID},
		{3, true, RejectConfirmedRequest, ReasonInvalidArgument},
	}
	if !slices.Equal(rejected, want) {
		t.Fatalf("rejected = %+v, want %+v", rejected, want)
	}
	sent := tr.sentFrames()
	if len(sent) != 5 {
		t.Fatalf("sent %d frames, want 5", len(sent))
	}
	for i, k := range []pdu.PduKind{pdu.PduConfirmedResponse, pdu.PduReject, pdu.PduReject, pdu.PduReject} {
		if kind, _ := decodeSentMMS(t, sent[i]); kind != k {
			t.Fatalf("frame %d = %s, want %s", i, kind, k)
		}
	}
}

// TestMMSOptions_RespondedWriteError: Responded carries the error of the
// write that failed.
func TestMMSOptions_RespondedWriteError(t *testing.T) {
	writeErr := errors.New("write failed")
	tr := &scriptTransport{in: [][]byte{dataFrame(mustConfirmedReq(t, 1, 2, nil))}, sendErr: writeErr}
	var got error
	opts := defaultOpts()
	opts.Responded = func(_ codec.InvokeID, err error) { got = err }
	handler := func(context.Context, codec.InvokeID, int, []byte) (int, bool, []byte, error) {
		return 2, false, nil, nil
	}
	c := New(tr, discardLogger(), handler, opts)
	_ = c.Serve(context.Background())
	if !errors.Is(got, writeErr) {
		t.Fatalf("Responded err = %v, want %v", got, writeErr)
	}
}

// TestConn_CalledApplication: the called AP-title and AE-qualifier of
// the AARQ are reported after ReceiveAssociation, nil before.
func TestConn_CalledApplication(t *testing.T) {
	client, server := loopbackPair()
	c := New(server, discardLogger(), nil, defaultOpts())
	if title, qual := c.CalledApplication(); title != nil || qual != nil {
		t.Fatalf("before ReceiveAssociation: %v %v", title, qual)
	}
	mmsPayload, _ := pdu.MarshalInitiateRequest(pdu.DefaultInitiateRequest(65000, 5, 5, 10))
	ap := asn1.ObjectIdentifier{1, 1, 999, 1}
	assocReq, err := isostack.EncodeAssociateRequest(isostack.Params{
		ACSE: acse.AARQParams{CalledAPTitle: ap, CalledAEQualifier: 12},
	}, mmsPayload)
	if err != nil {
		t.Fatal(err)
	}
	client.send <- assocReq
	if _, err := c.ReceiveAssociation(context.Background()); err != nil {
		t.Fatalf("ReceiveAssociation: %v", err)
	}
	title, qual := c.CalledApplication()
	if !title.Equal(ap) || qual == nil || *qual != 12 {
		t.Fatalf("CalledApplication = %v %v", title, qual)
	}
}
