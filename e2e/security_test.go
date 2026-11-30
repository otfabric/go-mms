// SPDX-License-Identifier: MIT

package e2e

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	mms "github.com/otfabric/go-mms"
	"github.com/otfabric/go-mms/transport/iso"
)

// TestSecurity_AuthorizerAndEvents drives the decision points and the
// security facts end to end on a loopback TCP listener: the listener's
// connection authorizer, the Authenticator, the Authorizer of every
// request, and SecurityEvents keyed by the association. A refused write
// never reaches the variable.
func TestSecurity_AuthorizerAndEvents(t *testing.T) {
	var (
		mu        sync.Mutex
		events    []mms.SecurityEvent
		decisions []mms.AuthorizationRequest
		writes    atomic.Int32
		conns     []iso.ConnectionRequest
		connCtx   *mms.ServerConn
		invokeIDs []mms.InvokeID
	)
	srv := mms.NewServer(mms.ServerOptions{
		Authenticate: func(_ context.Context, a *mms.AuthContext) (mms.AuthResult, error) {
			if string(a.Password) != "secret" {
				return mms.AuthResult{}, nil
			}
			return mms.AuthResult{Accept: true, Token: "viewer"}, nil
		},
		Authorize: func(ctx context.Context, req mms.AuthorizationRequest) error {
			id, ok := mms.InvokeIDFromContext(ctx)
			mu.Lock()
			defer mu.Unlock()
			decisions = append(decisions, req)
			if ok {
				invokeIDs = append(invokeIDs, id)
			}
			connCtx = req.Conn
			if req.Service == mms.ServiceWrite && req.Conn.AuthToken() == "viewer" {
				return errors.New("viewer may not write")
			}
			return nil
		},
		SecurityEvents: func(e mms.SecurityEvent) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, e)
		},
	})
	if err := srv.RegisterDomain("dev"); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterVariable(mms.Variable{
		Name:     domName("V"),
		TypeSpec: mms.TypeSpec{Type: mms.ValueTypeInteger, Size: 32},
		Read:     func(context.Context) (*mms.Value, error) { return mms.NewInteger(1), nil },
		Write:    func(context.Context, *mms.Value) error { writes.Add(1); return nil },
	}); err != nil {
		t.Fatal(err)
	}

	ln, err := iso.Listen("127.0.0.1:0", iso.WithConnectionAuthorizer(func(_ context.Context, req iso.ConnectionRequest) error {
		mu.Lock()
		defer mu.Unlock()
		conns = append(conns, req)
		if tcp, ok := req.RemoteAddr.(*net.TCPAddr); !ok || !tcp.IP.IsLoopback() {
			return errors.New("not a loopback peer")
		}
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.ListenAndServe(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })

	c := dial(t, ln.Addr().String(), mms.DialOptions{ISO: mms.ISOOptions{Password: []byte("secret")}})
	rctx := timeout(t)
	if _, err := c.Read(rctx, mms.ReadRequest{DomainID: "dev", ItemID: "V"}); err != nil {
		t.Fatalf("allowed read: %v", err)
	}
	_, err = c.Write(rctx, mms.WriteRequest{DomainID: "dev", ItemID: "V", Value: mms.NewInteger(2)})
	if se := serviceError(t, err); se.Class != mms.ErrorClassAccess || se.Code != 3 {
		t.Fatalf("refused write = %v", err)
	}
	if writes.Load() != 0 {
		t.Fatal("the refused write reached the variable")
	}
	if err := c.Close(rctx); err != nil {
		t.Fatal(err)
	}
	eventually(t, "association closed event", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(events) > 0 && events[len(events)-1].Kind == mms.SecurityAssociationClosed
	})

	mu.Lock()
	defer mu.Unlock()
	if len(conns) != 1 {
		t.Fatalf("connection authorizer asked %d times", len(conns))
	}
	if len(decisions) != 2 || decisions[0].Service != mms.ServiceRead || decisions[1].Service != mms.ServiceWrite ||
		!slices.Equal(decisions[1].Variables, []mms.ObjectName{domName("V")}) {
		t.Fatalf("decisions = %+v", decisions)
	}
	if len(invokeIDs) != 2 || invokeIDs[0] != decisions[0].InvokeID || invokeIDs[1] != decisions[1].InvokeID {
		t.Fatalf("invoke IDs %v", invokeIDs)
	}
	id := connCtx.ID()
	if ac := connCtx.AuthContext(); ac.Password != nil || ac.Mechanism != mms.AuthMechanismACSEPassword || ac.RemoteAddr == nil {
		t.Fatalf("AuthContext = %+v", ac)
	}
	var kinds []mms.SecurityEventKind
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if e.AssociationID != id || e.RemoteAddr == "" {
			t.Fatalf("event %s: association %d, remote %q; want %d", e.Kind, e.AssociationID, e.RemoteAddr, id)
		}
	}
	want := []mms.SecurityEventKind{mms.SecurityAuthentication, mms.SecurityAssociationAccepted,
		mms.SecurityDecision, mms.SecurityDecision, mms.SecurityAssociationClosed}
	if !slices.Equal(kinds, want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	if events[2].Err != nil || events[3].Err == nil || events[3].Service != mms.ServiceWrite || !events[3].HasInvokeID {
		t.Fatalf("decision events %+v %+v", events[2], events[3])
	}
}
