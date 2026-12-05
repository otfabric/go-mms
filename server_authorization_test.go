// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/otfabric/go-mms/internal/asn1util"
	"github.com/otfabric/go-mms/internal/isostack"
	"github.com/otfabric/go-mms/internal/pdu"
)

// effects counts every effect a request can reach: a variable callback,
// a provider method, a handler.
type effects struct {
	mu    sync.Mutex
	calls []string
}

func (e *effects) add(what string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, what)
}

func (e *effects) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

// spyFiles is a FileProvider that records every call.
type spyFiles struct {
	*memFileProvider
	fx *effects
}

func (p spyFiles) List(ctx context.Context, req FileListRequest) (*FileListResult, error) {
	p.fx.add("Files.List")
	return p.memFileProvider.List(ctx, req)
}

func (p spyFiles) Open(ctx context.Context, path string) (FileHandle, FileAttributes, error) {
	p.fx.add("Files.Open")
	return p.memFileProvider.Open(ctx, path)
}

func (p spyFiles) Read(ctx context.Context, h FileHandle, n int) ([]byte, bool, error) {
	p.fx.add("Files.Read")
	return p.memFileProvider.Read(ctx, h, n)
}

func (p spyFiles) Close(ctx context.Context, h FileHandle) error {
	p.fx.add("Files.Close")
	return p.memFileProvider.Close(ctx, h)
}

func (p spyFiles) Delete(ctx context.Context, path string) error {
	p.fx.add("Files.Delete")
	return p.memFileProvider.Delete(ctx, path)
}

func (p spyFiles) Rename(ctx context.Context, from, to string) error {
	p.fx.add("Files.Rename")
	return p.memFileProvider.Rename(ctx, from, to)
}

func (p spyFiles) ObtainFile(ctx context.Context, from, to string) error {
	p.fx.add("Files.ObtainFile")
	return p.memFileProvider.ObtainFile(ctx, from, to)
}

// spyJournals is a JournalProvider and JournalInitializer that records
// every call.
type spyJournals struct {
	*memJournalProvider
	fx *effects
}

func (p spyJournals) ListJournals(ctx context.Context, domain string) ([]string, error) {
	p.fx.add("Journals.ListJournals")
	return p.memJournalProvider.ListJournals(ctx, domain)
}

func (p spyJournals) ReadTimeRange(ctx context.Context, domain, journal string, start, stop time.Time, n int) (*JournalResult, error) {
	p.fx.add("Journals.ReadTimeRange")
	return p.memJournalProvider.ReadTimeRange(ctx, domain, journal, start, stop, n)
}

func (p spyJournals) ReadStartAfter(ctx context.Context, domain, journal string, id []byte, after time.Time, n int) (*JournalResult, error) {
	p.fx.add("Journals.ReadStartAfter")
	return p.memJournalProvider.ReadStartAfter(ctx, domain, journal, id, after, n)
}

func (p spyJournals) InitializeJournal(context.Context, string, string, *JournalLimit) (uint32, error) {
	p.fx.add("Journals.InitializeJournal")
	return 0, nil
}

// securityLog records SecurityEvents.
type securityLog struct {
	mu     sync.Mutex
	events []SecurityEvent
}

func (l *securityLog) observe(e SecurityEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, e)
}

func (l *securityLog) kinds() []SecurityEventKind {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []SecurityEventKind
	for _, e := range l.events {
		out = append(out, e.Kind)
	}
	return out
}

func (l *securityLog) of(kind SecurityEventKind) []SecurityEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []SecurityEvent
	for _, e := range l.events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// spyServer returns a server whose every effect is recorded in fx: a
// domain LD with a variable V, a named variable list LD/DS of it, a file
// provider with file "f", a journal provider with journal LD/J, and the
// Identify and Status handlers.
func spyServer(t *testing.T, opts ServerOptions, fx *effects) *Server {
	t.Helper()
	files := newMemFileProvider()
	files.addFile("f", []byte("data"))
	journals := newMemJournalProvider()
	journals.addJournal("LD", "J")
	opts.FileProvider = spyFiles{memFileProvider: files, fx: fx}
	opts.JournalProvider = spyJournals{memJournalProvider: journals, fx: fx}
	srv := NewServer(opts)
	if err := srv.RegisterDomain("LD"); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterVariable(Variable{
		Name:     ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "V"},
		TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
		Read: func(context.Context) (*Value, error) {
			fx.add("V.Read")
			return NewInteger(1), nil
		},
		Write: func(context.Context, *Value) error {
			fx.add("V.Write")
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.RegisterNamedVariableList(NamedVariableList{
		Name:      ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "DS"},
		Deletable: true,
		Variables: []VariableSpec{{Name: ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "V"}}},
	}); err != nil {
		t.Fatal(err)
	}
	srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) {
		fx.add("Identify")
		return &ServerIdentity{Vendor: "v", Model: "m", Revision: "r"}, nil
	})
	srv.HandleStatus(func(context.Context, StatusRequest) (*ServerStatus, error) {
		fx.add("Status")
		return &ServerStatus{}, nil
	})
	return srv
}

// accessDenied reports whether err is the default refusal of the
// Authorizer: ServiceError access object-access-denied.
func accessDenied(err error) bool {
	se, ok := errors.AsType[*ServiceError](err)
	return ok && se.Class == ErrorClassAccess && se.Code == 3
}

var ld = func(item string) ObjectName {
	return ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: ItemID(item)}
}

// TestAuthorizer_RefuseAllSweep: an Authorizer that refuses everything
// is asked once for every confirmed service the server serves, before any
// effect, also for those the server carries out itself; each request is
// answered with ServiceError access object-access-denied and nothing of
// it is carried out (SEC-R02 "before the effect, on every path").
func TestAuthorizer_RefuseAllSweep(t *testing.T) {
	fx := &effects{}
	var mu sync.Mutex
	var asked []AuthorizationRequest
	srv := spyServer(t, ServerOptions{Authorize: func(_ context.Context, req AuthorizationRequest) error {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, req)
		return errors.New("refused by policy")
	}}, fx)
	c, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	calls := []struct {
		svc  Service
		call func() error
	}{
		{ServiceIdentify, func() error { _, err := c.Identify(ctx); return err }},
		{ServiceStatus, func() error { _, err := c.Status(ctx); return err }},
		{ServiceGetNameList, func() error {
			_, err := c.GetNameList(ctx, NameListRequest{ObjectClass: ObjectClassDomain, Scope: ObjectScopeVMD})
			return err
		}},
		{ServiceGetNameList, func() error {
			_, err := c.GetNameList(ctx, NameListRequest{ObjectClass: ObjectClassJournal, Scope: ObjectScopeDomain, DomainID: "LD"})
			return err
		}},
		{ServiceGetVariableAccessAttributes, func() error { _, err := c.GetVariableAccessAttributes(ctx, ld("V")); return err }},
		{ServiceRead, func() error { _, err := c.Read(ctx, ReadRequest{DomainID: "LD", ItemID: "V"}); return err }},
		{ServiceRead, func() error { _, err := c.ReadNamedVariableList(ctx, ld("DS")); return err }},
		{ServiceWrite, func() error {
			_, err := c.Write(ctx, WriteRequest{DomainID: "LD", ItemID: "V", Value: NewInteger(2)})
			return err
		}},
		{ServiceWrite, func() error { _, err := c.WriteNamedVariableList(ctx, ld("DS"), []*Value{NewInteger(2)}); return err }},
		{ServiceDefineNamedVariableList, func() error {
			return c.DefineNamedVariableList(ctx, DefineNamedVariableListRequest{ListName: ld("NEW"), Variables: []VariableSpec{{Name: ld("V")}}})
		}},
		{ServiceGetNamedVariableListAttributes, func() error { _, err := c.GetNamedVariableListAttributes(ctx, ld("DS")); return err }},
		{ServiceDeleteNamedVariableList, func() error { _, err := c.DeleteNamedVariableList(ctx, []ObjectName{ld("DS")}); return err }},
		{ServiceDeleteNamedVariableList, func() error { _, err := c.DeleteAllDomainNVLs(ctx, "LD"); return err }},
		{ServiceDeleteNamedVariableList, func() error { _, err := c.DeleteAllVMDNVLs(ctx); return err }},
		{ServiceFileOpen, func() error { _, err := c.FileOpen(ctx, "f"); return err }},
		{ServiceFileRead, func() error { _, err := c.FileRead(ctx, 1); return err }},
		{ServiceFileClose, func() error { return c.FileClose(ctx, 1) }},
		{ServiceFileRename, func() error { return c.FileRename(ctx, "f", "g") }},
		{ServiceFileDelete, func() error { return c.FileDelete(ctx, "f") }},
		{ServiceFileDirectory, func() error { _, err := c.FileDirectory(ctx, FileDirectoryRequest{}); return err }},
		{ServiceObtainFile, func() error { return c.ObtainFile(ctx, "f", "g") }},
		{ServiceReadJournal, func() error {
			_, err := c.ReadJournalTimeRange(ctx, "LD", "J", time.Unix(0, 0), time.Now())
			return err
		}},
	}
	for i, k := range calls {
		if err := k.call(); !accessDenied(err) {
			t.Errorf("call %d (%s): err = %v, want ServiceError access object-access-denied", i, k.svc, err)
		}
	}
	// InitializeJournal and GetDomainAttributes have no client method.
	for _, tag := range []int{asn1util.TagNumInitializeJournal, asn1util.TagNumGetDomainAttributes} {
		body := hx(t, "a00ba1091a024c441a034a4e4c")
		constructed := true
		if tag == asn1util.TagNumGetDomainAttributes {
			body, constructed = []byte("LD"), false
		}
		got := serverExchange(t, srv, 10, confReq(t, 9, tag, constructed, body))
		// Confirmed-ErrorPDU [2] { invokeID [0] 9, serviceError [2] {
		// errorClass [0] { access [7] object-access-denied (3) } } }.
		expectPDUs(t, got, "a20a800109a205a003870103")
		calls = append(calls, struct {
			svc  Service
			call func() error
		}{serviceFromTag(tag), nil})
	}
	if got := fx.list(); len(got) != 0 {
		t.Fatalf("effects reached: %v", got)
	}
	if _, ok := srv.registry.LookupNVL(1, "LD", "DS"); !ok {
		t.Fatal("LD/DS was deleted")
	}
	if _, ok := srv.registry.LookupNVL(1, "LD", "NEW"); ok {
		t.Fatal("LD/NEW was defined")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != len(calls) {
		t.Fatalf("authorizer asked %d times, want %d", len(asked), len(calls))
	}
	for i, k := range calls {
		if asked[i].Service != k.svc {
			t.Errorf("decision %d: Service = %s, want %s", i, asked[i].Service, k.svc)
		}
	}
	// What each decision describes.
	if r := asked[6]; r.ListName == nil || *r.ListName != ld("DS") || !slices.Equal(r.Variables, []ObjectName{ld("V")}) {
		t.Errorf("Read of a list: ListName %v Variables %v", r.ListName, r.Variables)
	}
	if r := asked[11]; !slices.Equal(r.Lists, []ObjectName{ld("DS")}) {
		t.Errorf("DeleteNamedVariableList: Lists %v", r.Lists)
	}
	if r := asked[12]; r.Lists != nil || r.Scope != ObjectScopeDomain || r.Domain != "LD" {
		t.Errorf("DeleteAllDomainNVLs: %+v", r)
	}
	if r := asked[17]; !slices.Equal(r.Files, []string{"f", "g"}) {
		t.Errorf("FileRename: Files %v", r.Files)
	}
	if r := asked[15]; r.FRSM != 1 || r.Files != nil {
		t.Errorf("FileRead of an unknown FRSM: FRSM %d Files %v", r.FRSM, r.Files)
	}
	if r := asked[21]; r.Journal == nil || *r.Journal != ld("J") {
		t.Errorf("ReadJournal: Journal %v", r.Journal)
	}
	if r := asked[3]; r.ObjectClass != ObjectClassJournal || r.Scope != ObjectScopeDomain || r.Domain != "LD" {
		t.Errorf("GetNameList: %+v", r)
	}
	if r := asked[23]; r.Domain != "LD" || r.Service != ServiceGetDomainAttributes {
		t.Errorf("GetDomainAttributes: %+v", r)
	}
	if r := asked[0]; r.Conn == nil || r.Conn.ID() == 0 || r.InvokeID == 0 {
		t.Errorf("Identify: Conn %v InvokeID %d", r.Conn, r.InvokeID)
	}
}

// TestAuthorizer_EveryServiceTag: a refuse-all Authorizer over every
// ConfirmedServiceRequest tag: no handler, provider or callback is
// reached, whatever the request body.
func TestAuthorizer_EveryServiceTag(t *testing.T) {
	fx := &effects{}
	srv := spyServer(t, ServerOptions{Authorize: func(context.Context, AuthorizationRequest) error {
		return errors.New("no")
	}}, fx)
	for tag := range 128 {
		for _, body := range [][]byte{nil, hx(t, "a0028000"), []byte("LD")} {
			_ = serverExchange(t, srv, 10, confReq(t, 1, tag, true, body))
		}
	}
	if got := fx.list(); len(got) != 0 {
		t.Fatalf("effects reached: %v", got)
	}
}

// TestAuthorizer_RefusalForms: the error type selects the refusal.
func TestAuthorizer_RefusalForms(t *testing.T) {
	var reason atomic.Pointer[any]
	set := func(v any) { reason.Store(&v) }
	set(nil)
	fx := &effects{}
	srv := spyServer(t, ServerOptions{Authorize: func(context.Context, AuthorizationRequest) error {
		switch r := (*reason.Load()).(type) {
		case string:
			panic(r)
		case error:
			return r
		}
		return nil
	}}, fx)
	c, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Allowed: the request is carried out.
	set(nil)
	if _, err := c.Read(ctx, ReadRequest{DomainID: "LD", ItemID: "V"}); err != nil {
		t.Fatalf("allowed read: %v", err)
	}

	// *ServiceError: its class and code.
	set(error(&ServiceError{Class: ErrorClassResource, Code: 1}))
	_, err = c.Identify(ctx)
	if se, ok := errors.AsType[*ServiceError](err); !ok || se.Class != ErrorClassResource || se.Code != 1 {
		t.Fatalf("ServiceError refusal: %v", err)
	}

	// *DataAccessError for Read and Write: every variable fails.
	set(error(&DataAccessError{Code: DataAccessErrorObjectAccessDenied}))
	res, err := c.ReadVariables(ctx, []VariableSpec{{Name: ld("V")}, {Name: ld("V")}})
	if err != nil || len(res) != 2 || res[0].ErrorCode != DataAccessErrorObjectAccessDenied || res[1].ErrorCode != DataAccessErrorObjectAccessDenied {
		t.Fatalf("per-variable read refusal: %v %+v", err, res)
	}
	wres, err := c.WriteVariables(ctx, []VariableSpec{{Name: ld("V")}}, []*Value{NewInteger(3)})
	if err != nil || len(wres) != 1 || wres[0].Success || wres[0].ErrorCode != DataAccessErrorObjectAccessDenied {
		t.Fatalf("per-variable write refusal: %v %+v", err, wres)
	}
	// ... and for a list that does not exist, the default refusal.
	if _, err := c.ReadNamedVariableList(ctx, ld("NONE")); !accessDenied(err) {
		t.Fatalf("refused read of a missing list: %v", err)
	}
	if _, err := c.WriteNamedVariableList(ctx, ld("NONE"), []*Value{NewInteger(1)}); !accessDenied(err) {
		t.Fatalf("refused write of a missing list: %v", err)
	}
	// Another service: the default refusal.
	if _, err := c.Status(ctx); !accessDenied(err) {
		t.Fatalf("DataAccessError refusal of Status: %v", err)
	}
	// A DataAccessError with an invalid code: the default refusal.
	set(error(&DataAccessError{Code: DataAccessErrorCode(99)}))
	if _, err := c.Read(ctx, ReadRequest{DomainID: "LD", ItemID: "V"}); !accessDenied(err) {
		t.Fatalf("invalid DataAccessError refusal: %v", err)
	}

	// A panic: vmd-state vmd-operational-problem, also for Read.
	set("decision panicked")
	for _, call := range []func() error{
		func() error { _, err := c.Identify(ctx); return err },
		func() error { _, err := c.Read(ctx, ReadRequest{DomainID: "LD", ItemID: "V"}); return err },
	} {
		err := call()
		if se, ok := errors.AsType[*ServiceError](err); !ok || se.Class != ErrorClassVMDState || se.Code != 2 {
			t.Fatalf("panicking decision: %v", err)
		}
	}
	if got := fx.list(); !slices.Equal(got, []string{"V.Read"}) {
		t.Fatalf("effects: %v, want only the allowed read", got)
	}
	// The association goes on.
	set(nil)
	if _, err := c.Identify(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestAuthorizer_LateAllow: a decision that allows after Shutdown
// started, after the association was aborted or after the context of
// Serve ended refuses (ErrDecisionEnded): the operation does not start.
func TestAuthorizer_LateAllow(t *testing.T) {
	cases := map[string]func(srv *Server, req AuthorizationRequest, cancel context.CancelFunc){
		"shutdown": func(srv *Server, _ AuthorizationRequest, _ context.CancelFunc) {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_ = srv.Shutdown(ctx)
			}()
			for !srv.isShutdown() {
				time.Sleep(time.Millisecond)
			}
		},
		"abort": func(_ *Server, req AuthorizationRequest, _ context.CancelFunc) {
			_ = req.Conn.Abort(context.Background())
		},
		"serve context": func(_ *Server, _ AuthorizationRequest, cancel context.CancelFunc) {
			cancel()
		},
	}
	for name, end := range cases {
		t.Run(name, func(t *testing.T) {
			fx := &effects{}
			sec := &securityLog{}
			var srv *Server
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			srv = spyServer(t, ServerOptions{SecurityEvents: sec.observe, Authorize: func(_ context.Context, req AuthorizationRequest) error {
				end(srv, req, cancel)
				return nil
			}}, fx)
			clientConn, serverConn := loopbackPair()
			t.Cleanup(func() { _ = clientConn.Close(); _ = serverConn.Close() })
			serveErr := make(chan error, 1)
			go func() { serveErr <- srv.Serve(ctx, serverConn) }()
			c, err := NewClient(context.Background(), clientConn, DialOptions{})
			if err != nil {
				t.Fatal(err)
			}
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer rcancel()
			_, _ = c.Write(rctx, WriteRequest{DomainID: "LD", ItemID: "V", Value: NewInteger(5)})
			_ = waitServe(t, serveErr)
			if got := fx.list(); len(got) != 0 {
				t.Fatalf("effects reached: %v", got)
			}
			srv.flushLanes()
			d := sec.of(SecurityDecision)
			if len(d) != 1 || !errors.Is(d[0].Err, ErrDecisionEnded) || d[0].Service != ServiceWrite || !d[0].HasInvokeID {
				t.Fatalf("decision events: %+v", d)
			}
		})
	}
}

// TestAuthorizer_BlocksHoldsTheAssociation: a decision that blocks
// grants nothing while it blocks; the association's other requests wait
// and other associations go on.
func TestAuthorizer_BlocksHoldsTheAssociation(t *testing.T) {
	fx := &effects{}
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var first atomic.Bool
	srv := spyServer(t, ServerOptions{Authorize: func(context.Context, AuthorizationRequest) error {
		if first.CompareAndSwap(false, true) {
			entered <- struct{}{}
			<-release
		}
		return nil
	}}, fx)
	c1, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c2, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := c1.Write(context.Background(), WriteRequest{DomainID: "LD", ItemID: "V", Value: NewInteger(1)})
		done <- err
	}()
	<-entered
	if _, err := c2.Identify(context.Background()); err != nil {
		t.Fatalf("other association: %v", err)
	}
	if got := fx.list(); !slices.Equal(got, []string{"Identify"}) {
		t.Fatalf("effects while the decision blocks: %v", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := fx.list(); !slices.Equal(got, []string{"Identify", "V.Write"}) {
		t.Fatalf("effects: %v", got)
	}
}

// TestAuthorizer_Unset: without an Authorizer nothing is asked and every
// request is served as before.
func TestAuthorizer_Unset(t *testing.T) {
	fx := &effects{}
	sec := &securityLog{}
	srv := spyServer(t, ServerOptions{SecurityEvents: sec.observe}, fx)
	c, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Read(context.Background(), ReadRequest{DomainID: "LD", ItemID: "V"}); err != nil {
		t.Fatal(err)
	}
	srv.flushLanes()
	if len(sec.of(SecurityDecision)) != 0 {
		t.Fatal("a decision was reported without an Authorizer")
	}
	if got := fx.list(); !slices.Equal(got, []string{"V.Read"}) {
		t.Fatalf("effects: %v", got)
	}
}

// TestAuthorizer_InvokeIDAndConn: the request carries the association
// and the invokeID that InvokeIDFromContext reports to the callbacks.
func TestAuthorizer_InvokeIDAndConn(t *testing.T) {
	type seen struct {
		id     InvokeID
		ok     bool
		connID uint64
	}
	var mu sync.Mutex
	var decided, read []seen
	srv := NewServer(ServerOptions{
		Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
			return AuthResult{Accept: true, Token: "operator"}, nil
		},
		Authorize: func(ctx context.Context, req AuthorizationRequest) error {
			id, ok := InvokeIDFromContext(ctx)
			mu.Lock()
			defer mu.Unlock()
			if req.Conn.AuthToken() != "operator" || id != req.InvokeID || ServerConnFromContext(ctx) != req.Conn {
				return errors.New("inconsistent request")
			}
			decided = append(decided, seen{id, ok, req.Conn.ID()})
			return nil
		},
	})
	_ = srv.RegisterDomain("LD")
	var kept context.Context
	_ = srv.RegisterVariable(Variable{
		Name:     ld("V"),
		TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
		Read: func(ctx context.Context) (*Value, error) {
			id, ok := InvokeIDFromContext(ctx)
			mu.Lock()
			defer mu.Unlock()
			kept = ctx
			read = append(read, seen{id, ok, ServerConnFromContext(ctx).ID()})
			return NewInteger(1), nil
		},
	})
	c, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := c.Read(context.Background(), ReadRequest{DomainID: "LD", ItemID: "V"}); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(decided) != 2 || !slices.Equal(decided, read) || decided[0].id == decided[1].id || !decided[0].ok || decided[0].connID == 0 {
		t.Fatalf("decided %+v read %+v", decided, read)
	}
	if _, ok := InvokeIDFromContext(kept); ok {
		t.Fatal("InvokeIDFromContext reported a request after it was answered")
	}
	if _, ok := InvokeIDFromContext(context.Background()); ok {
		t.Fatal("InvokeIDFromContext reported a request without an association")
	}
}

// TestServerConn_AuthContext: what the Authenticator saw is kept
// without the password, as a copy, with the called application.
func TestServerConn_AuthContext(t *testing.T) {
	var conn atomic.Pointer[ServerConn]
	srv := NewServer(ServerOptions{
		Authenticate: func(_ context.Context, ac *AuthContext) (AuthResult, error) {
			if ac.CalledApplication == nil || !ac.CalledApplication.APTitle.Equal([]int{1, 3, 9999, 2}) || ac.CalledApplication.AEQualifier == nil || *ac.CalledApplication.AEQualifier != 7 {
				return AuthResult{}, errors.New("called application missing")
			}
			return AuthResult{Accept: true}, nil
		},
	})
	srv.HandleIdentify(func(ctx context.Context, _ IdentifyRequest) (*ServerIdentity, error) {
		conn.Store(ServerConnFromContext(ctx))
		return &ServerIdentity{}, nil
	})
	c, _, err := dialServer(t, srv, DialOptions{
		ISO: ISOOptions{
			Password:     []byte("secret"),
			LocalAPTitle: []int{1, 3, 9999, 1}, LocalAEQualifier: 3,
			RemoteAPTitle: []int{1, 3, 9999, 2}, RemoteAEQualifier: 7,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Identify(context.Background()); err != nil {
		t.Fatal(err)
	}
	sc := conn.Load()
	ac := sc.AuthContext()
	if ac.Password != nil || ac.Mechanism != AuthMechanismACSEPassword || ac.CallingApplication == nil || ac.CalledApplication == nil {
		t.Fatalf("AuthContext = %+v", ac)
	}
	ac.CallingApplication.APTitle[0] = 42
	*ac.CalledApplication.AEQualifier = 42
	if again := sc.AuthContext(); again.CallingApplication.APTitle[0] != 1 || *again.CalledApplication.AEQualifier != 7 {
		t.Fatal("AuthContext shares memory with the association")
	}
	if (&ServerConn{}).AuthContext() == nil {
		t.Fatal("AuthContext of an unassociated ServerConn is nil")
	}
}

// TestSecurityEvents_Association: accepted, authentication, decision,
// rejected and closed facts, keyed by the association, in order; a
// panicking observer changes nothing.
func TestSecurityEvents_Association(t *testing.T) {
	sec := &securityLog{}
	var panicked atomic.Bool
	srv := NewServer(ServerOptions{
		Authenticate: func(context.Context, *AuthContext) (AuthResult, error) { return AuthResult{Accept: true}, nil },
		Authorize:    func(context.Context, AuthorizationRequest) error { return nil },
		SecurityEvents: func(e SecurityEvent) {
			sec.observe(e)
			if panicked.CompareAndSwap(false, true) {
				panic("observer panicked")
			}
		},
	})
	srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
	c, serveErr, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Identify(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An unrecognized service: Rejected with its invokeID.
	if _, err := c.ReadJournalTimeRange(context.Background(), "LD", "J", time.Unix(0, 0), time.Now()); err == nil {
		t.Fatal("ReadJournal without a provider succeeded")
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := waitServe(t, serveErr); err != nil {
		t.Fatal(err)
	}
	want := []SecurityEventKind{SecurityAuthentication, SecurityAssociationAccepted, SecurityDecision, SecurityRejected, SecurityAssociationClosed}
	srv.flushLanes()
	if got := sec.kinds(); !slices.Equal(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	sec.mu.Lock()
	defer sec.mu.Unlock()
	id := sec.events[0].AssociationID
	for _, e := range sec.events {
		if e.AssociationID != id || id == 0 {
			t.Fatalf("event %s keyed %d, want %d", e.Kind, e.AssociationID, id)
		}
	}
	rej := sec.events[3]
	if re, ok := errors.AsType[*RejectError](rej.Err); !ok || !rej.HasInvokeID || rej.Service != ServiceReadJournal || !re.HasInvokeID {
		t.Fatalf("rejected event = %+v", rej)
	}
	if sec.events[4].Err != nil {
		t.Fatalf("closed event Err = %v", sec.events[4].Err)
	}
	for k := SecurityAssociationAccepted; k <= SecurityCallbackExited+1; k++ {
		if k.String() == "" {
			t.Fatal("empty kind name")
		}
	}
}

// TestSecurityEvents_RefusedAssociations: refusals by the Authenticator,
// by MaxAssociations and by a late accept are reported with their reason.
func TestSecurityEvents_RefusedAssociations(t *testing.T) {
	t.Run("authenticator", func(t *testing.T) {
		sec := &securityLog{}
		srv := NewServer(ServerOptions{SecurityEvents: sec.observe, Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
			return AuthResult{}, nil
		}})
		_, serveErr, err := dialServer(t, srv, DialOptions{})
		if err == nil {
			t.Fatal("association accepted")
		}
		_ = waitServe(t, serveErr)
		srv.flushLanes()
		if got := sec.kinds(); !slices.Equal(got, []SecurityEventKind{SecurityAuthentication, SecurityAssociationRefused}) {
			t.Fatalf("kinds = %v", got)
		}
		srv.flushLanes()
		if e := sec.of(SecurityAuthentication)[0]; !errors.Is(e.Err, ErrAuthenticationFailed) {
			t.Fatalf("authentication Err = %v", e.Err)
		}
	})
	t.Run("late accept after the association timeout", func(t *testing.T) {
		sec := &securityLog{}
		srv := NewServer(ServerOptions{SecurityEvents: sec.observe, AssociationTimeout: 50 * time.Millisecond,
			Authenticate: func(ctx context.Context, _ *AuthContext) (AuthResult, error) {
				<-ctx.Done()
				return AuthResult{Accept: true}, nil
			}})
		_, serveErr, err := dialServer(t, srv, DialOptions{})
		if err == nil {
			t.Fatal("association accepted")
		}
		if err := waitServe(t, serveErr); !errors.Is(err, ErrDecisionEnded) || !errors.Is(err, ErrAuthenticationFailed) {
			t.Fatalf("Serve = %v", err)
		}
		srv.flushLanes()
		if e := sec.of(SecurityAuthentication); len(e) != 1 || !errors.Is(e[0].Err, ErrDecisionEnded) {
			t.Fatalf("authentication events = %+v", e)
		}
	})
	t.Run("late accept after shutdown", func(t *testing.T) {
		var srv *Server
		srv = NewServer(ServerOptions{Authenticate: func(context.Context, *AuthContext) (AuthResult, error) {
			go func() { _ = srv.Shutdown(context.Background()) }()
			for !srv.isShutdown() {
				time.Sleep(time.Millisecond)
			}
			return AuthResult{Accept: true}, nil
		}})
		_, serveErr, err := dialServer(t, srv, DialOptions{})
		if err == nil {
			t.Fatal("association accepted")
		}
		if err := waitServe(t, serveErr); !errors.Is(err, ErrDecisionEnded) {
			t.Fatalf("Serve = %v", err)
		}
	})
	t.Run("limit", func(t *testing.T) {
		sec := &securityLog{}
		srv := NewServer(ServerOptions{SecurityEvents: sec.observe, MaxAssociations: -1})
		_, serveErr, err := dialServer(t, srv, DialOptions{})
		if err == nil {
			t.Fatal("association accepted")
		}
		_ = waitServe(t, serveErr)
		srv.flushLanes()
		if e := sec.of(SecurityAssociationRefused); len(e) != 1 || !errors.Is(e[0].Err, ErrLimitReached) {
			t.Fatalf("refused events = %+v", e)
		}
	})
}

// TestRequestEvent_AfterTheWrite: the server reports a request after its
// answer was written, with the write's error when it failed, and keyed
// by the association (OBS-R02 "it names its stage").
func TestRequestEvent_AfterTheWrite(t *testing.T) {
	ev := &eventLog{}
	srv := NewServer(ServerOptions{Metrics: ev})
	srv.HandleIdentify(func(context.Context, IdentifyRequest) (*ServerIdentity, error) { return &ServerIdentity{}, nil })
	failSend := errors.New("write failed")
	sc := &ServerConn{busy: make(chan struct{}, 1), frsmTable: newFRSMTable(), id: 77}
	r := srv.responded(sc, srv.logger)
	h := srv.handler(sc, srv.logger)
	ctx := context.WithValue(context.Background(), serverConnCtxKey{}, sc)
	if _, _, _, err := h(ctx, 4, asn1util.TagNumIdentify, nil); err != nil {
		t.Fatal(err)
	}
	srv.flushLanes()
	if len(ev.requests) != 0 {
		t.Fatal("request reported before the answer was written")
	}
	r(4, failSend)
	r(4, nil) // no request in progress: nothing more
	srv.flushLanes()
	if len(ev.requests) != 1 || !errors.Is(ev.requests[0].Err, failSend) || ev.requests[0].AssociationID != 77 || ev.requests[0].InvokeID != 4 {
		t.Fatalf("requests = %+v", ev.requests)
	}
}

// TestService_NewKinds: InitializeJournal and GetDomainAttributes have
// their own Service, and ServiceUnknown keeps its value.
func TestService_NewKinds(t *testing.T) {
	if serviceFromTag(asn1util.TagNumInitializeJournal) != ServiceInitializeJournal || ServiceInitializeJournal.String() != "InitializeJournal" {
		t.Fatal("InitializeJournal")
	}
	if serviceFromTag(asn1util.TagNumGetDomainAttributes) != ServiceGetDomainAttributes || ServiceGetDomainAttributes.String() != "GetDomainAttributes" {
		t.Fatal("GetDomainAttributes")
	}
	if ServiceUnknown != 17 || Service(20).String() != "Service(20)" {
		t.Fatal("ServiceUnknown changed")
	}
}

// TestAllocs_RequestPathUnset pins the allocations of a Read through the
// server's request path with no Authorizer, SecurityEvents or Metrics
// configured: the decision point and the observations add none. Measured
// with go1.27.4 and go1.26.10 on darwin/arm64: 15 to 16 allocations at
// v1.12.0 (three runs), 16 with this change; 18 with an Authorizer and
// SecurityEvents set.
func TestAllocs_RequestPathUnset(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes allocation counts")
	}
	srv := NewServer(ServerOptions{})
	_ = srv.RegisterDomain("LD")
	v := NewInteger(1)
	_ = srv.RegisterVariable(Variable{Name: ld("V"), TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
		Read: func(context.Context) (*Value, error) { return v, nil }})
	sc := &ServerConn{busy: make(chan struct{}, 1), frsmTable: newFRSMTable(), id: 1}
	h := srv.handler(sc, srv.logger)
	r := srv.responded(sc, srv.logger)
	ctx := context.WithValue(context.Background(), serverConnCtxKey{}, sc)
	body := readRequestBody(t)
	allocs := testing.AllocsPerRun(200, func() {
		if _, _, _, err := h(ctx, 1, asn1util.TagNumRead, body); err != nil {
			t.Fatal(err)
		}
		r(1, nil)
	})
	if allocs > readPathAllocBudget {
		t.Fatalf("Read path allocates %.0f, budget %d", allocs, readPathAllocBudget)
	}
}

// readPathAllocBudget is the allocation count of TestAllocs_RequestPathUnset,
// measured with go1.26.10 and go1.27.4 on darwin/arm64: v1.12.0 made 15
// to 16 on the same path.
const readPathAllocBudget = 16

// readRequestBody returns the body of a Read of LD/V.
func readRequestBody(t *testing.T) []byte {
	t.Helper()
	// variableAccessSpecification listOfVariable { name domain-specific
	// { "LD", "V" } }.
	return hx(t, "a10fa00d300ba009a1071a024c441a0156")
}

// TestAuthorizer_DescribesTheObject: a decision names the object the
// request acts on also where the request names it indirectly: the file
// of an open FRSM, and the association scope of a delete.
func TestAuthorizer_DescribesTheObject(t *testing.T) {
	fx := &effects{}
	var mu sync.Mutex
	var asked []AuthorizationRequest
	srv := spyServer(t, ServerOptions{Authorize: func(_ context.Context, req AuthorizationRequest) error {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, req)
		if req.Service == ServiceFileOpen {
			return nil
		}
		return errors.New("refused by policy")
	}}, fx)
	c, _, err := dialServer(t, srv, DialOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	open, err := c.FileOpen(ctx, "f")
	if err != nil {
		t.Fatalf("allowed FileOpen: %v", err)
	}
	if _, err := c.FileRead(ctx, open.FrsmID); !accessDenied(err) {
		t.Fatalf("FileRead: %v", err)
	}
	// DeleteNamedVariableList scopeOfDelete [0] aa-specific (1).
	got := serverExchange(t, srv, 10, confReq(t, 9, asn1util.TagNumDeleteNamedVariableList, true, hx(t, "800101")))
	expectPDUs(t, got, "a20a800109a205a003870103")

	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 3 {
		t.Fatalf("asked %d times", len(asked))
	}
	if r := asked[1]; r.Service != ServiceFileRead || r.FRSM != open.FrsmID || !slices.Equal(r.Files, []string{"f"}) {
		t.Errorf("FileRead: %+v", r)
	}
	if r := asked[2]; r.Service != ServiceDeleteNamedVariableList || r.Scope != ObjectScopeAssociation || r.Lists != nil {
		t.Errorf("DeleteNamedVariableList aa-specific: %+v", r)
	}
	if got := fx.list(); !slices.Equal(got, []string{"Files.Open"}) {
		t.Errorf("effects: %v", got)
	}
}

// shutdownOnAccept is a transport that marks its server shut down when
// the association response is written: the association is refused after
// it was accepted, before it is registered.
type shutdownOnAccept struct {
	scriptConn
	srv *Server
}

func (s *shutdownOnAccept) Send(ctx context.Context, data []byte) error {
	s.srv.connsMu.Lock()
	s.srv.shutdown = true
	s.srv.connsMu.Unlock()
	return s.scriptConn.Send(ctx, data)
}

// TestSecurityEvents_RefusedAtRegistration: an association accepted while
// the server shuts down is aborted and reported refused.
func TestSecurityEvents_RefusedAtRegistration(t *testing.T) {
	var log securityLog
	srv := NewServer(ServerOptions{SecurityEvents: log.observe})
	initBytes, err := pdu.MarshalInitiateRequest(pdu.DefaultInitiateRequest(65000, 5, 5, 10))
	if err != nil {
		t.Fatal(err)
	}
	aarq, err := isostack.EncodeAssociateRequest(isostack.Params{}, initBytes)
	if err != nil {
		t.Fatal(err)
	}
	tr := &shutdownOnAccept{scriptConn: scriptConn{in: [][]byte{aarq}}, srv: srv}
	if err := srv.Serve(context.Background(), tr); !errors.Is(err, ErrServerClosed) {
		t.Fatalf("Serve = %v, want ErrServerClosed", err)
	}
	srv.flushLanes()
	refused := log.of(SecurityAssociationRefused)
	if len(refused) != 1 || !errors.Is(refused[0].Err, ErrServerClosed) || refused[0].AssociationID == 0 {
		t.Fatalf("events %v", log.kinds())
	}
	if len(log.of(SecurityAssociationAccepted)) != 0 {
		t.Fatal("reported accepted")
	}
}
