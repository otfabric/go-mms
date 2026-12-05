// SPDX-License-Identifier: MIT

package mms

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// lastApplError is the VMD-specific variable of IEC 61850-8-1:2011 20.11.
var lastApplError = ObjectName{Scope: ObjectScopeVMD, ItemID: "LastApplError"}

// controlServer serves domain LD with a variable Oper whose Write sends
// the InformationReport of a LastApplError on its association and then
// refuses the write, as IEC 61850-8-1:2011 20.8.5 orders the PDUs of a
// negative Operate response. A positive write (value 1) is answered, and
// then a CommandTermination-like report of LD/Oper follows it.
func controlServer(t *testing.T) *Server {
	t.Helper()
	srv := NewServer(ServerOptions{})
	if err := srv.RegisterDomain("LD"); err != nil {
		t.Fatal(err)
	}
	oper := ObjectName{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "Oper"}
	if err := srv.RegisterVariable(Variable{
		Name:     oper,
		TypeSpec: TypeSpec{Type: ValueTypeInteger, Size: 32},
		Read:     func(context.Context) (*Value, error) { return NewInteger(0), nil },
		Write: func(ctx context.Context, v *Value) error {
			sc := ServerConnFromContext(ctx)
			if n, _ := v.Int64(); n == 1 {
				go func() {
					// After the response: the termination.
					time.Sleep(time.Millisecond)
					_ = sc.SendInformationReport(context.Background(), &InformationReportRequest{
						Variables: []ObjectName{oper}, Values: []*Value{NewInteger(1)},
					})
				}()
				return nil
			}
			if err := sc.SendInformationReport(ctx, &InformationReportRequest{
				Variables: []ObjectName{lastApplError}, Values: []*Value{NewInteger(7)},
			}); err != nil {
				t.Errorf("send LastApplError: %v", err)
			}
			return &ServiceError{Class: ErrorClassAccess, Code: 3}
		},
	}); err != nil {
		t.Fatal(err)
	}
	return srv
}

func writeOper(ctx context.Context, c *Client, v int64) error {
	_, err := c.Write(ctx, WriteRequest{DomainID: "LD", ItemID: "Oper", Value: NewInteger(v)})
	return err
}

// The LastApplError a server sends before the negative response to a
// control write is in a watch opened before the write by the time the
// write returns, with no application code on the reader; the report is
// consumed by the watch. Requests go on while the handler and the
// interceptor are held.
func TestWatchReports_LastApplErrorBeforeNegativeResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := controlServer(t)
		c, served := serveLoopback(t, srv, DialOptions{})
		g := newGate()
		c.OnInformationReport(func(*InformationReportIndication) { g.hold() })
		c.SetInformationReportInterceptor(func(*InformationReportIndication) bool { g.hold(); return false })
		synctest.Wait()
		sendReports(t, srv, 1) // holds the delivery goroutine
		<-g.entered

		for i := range 3 {
			w, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{lastApplError}})
			if err != nil {
				t.Fatal(err)
			}
			if err := writeOper(context.Background(), c, 0); err == nil {
				t.Fatalf("write %d succeeded, want the refusal", i)
			}
			select {
			case ind := <-w.Reports():
				if v, _ := ind.Values[0].Int64(); v != 7 || ind.Variables[0] != lastApplError {
					t.Errorf("watch got %+v", ind)
				}
			default:
				t.Fatalf("write %d returned before its LastApplError was in the watch", i)
			}
			w.Close()
			if _, ok := <-w.Reports(); ok {
				t.Error("a closed watch delivers more")
			}
		}
		if st := c.ReportStats(); st.Queued != 0 {
			t.Errorf("ReportStats = %+v: a watched report entered the report queue", st)
		}
		close(g.open)
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = waitServe(t, served)
	})
}

// A report read after the response (a CommandTermination) arrives in the
// watch later; it is received with a context.
func TestWatchReports_ReportAfterResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, served := serveLoopback(t, controlServer(t), DialOptions{})
		w, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "Oper"}}})
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		if err := writeOper(context.Background(), c, 1); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		select {
		case ind := <-w.Reports():
			if v, _ := ind.Values[0].Int64(); v != 1 {
				t.Errorf("termination = %+v", ind)
			}
		case <-ctx.Done():
			t.Fatal("the report after the response did not reach the watch")
		}
		if err := c.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
		_ = waitServe(t, served)
	})
}

// A full watch keeps the reports it holds and counts the one it lost; a
// report that matches no open watch goes to the handler; a watch closed
// after the reader matched it takes nothing.
func TestWatchReports_FullDropsNewest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		sink := newReportSink()
		close(sink.gate)
		srv, c := queueClient(t, DialOptions{}, sink)
		w, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "v"}}, Length: 2})
		if err != nil {
			t.Fatal(err)
		}
		sendReports(t, srv, 1, 2, 3)
		if n := w.Dropped(); n != 1 {
			t.Errorf("Dropped = %d, want 1", n)
		}
		for _, want := range []int64{1, 2} {
			ind := <-w.Reports()
			if v, _ := ind.Values[0].Int64(); v != want {
				t.Errorf("watch got %d, want %d", v, want)
			}
		}
		if got := sink.delivered(); len(got) != 0 {
			t.Errorf("handler got %v, want nothing (the watch consumed them)", got)
		}
		w.Close()
		w.Close()                             // idempotent
		w.put(&InformationReportIndication{}) // the reader matched it before Close
		sendReports(t, srv, 4)
		if got := sink.delivered(); len(got) != 1 || got[0] != 4 {
			t.Errorf("handler got %v after the watch closed, want [4]", got)
		}
		_ = c.Abort(context.Background())
	})
}

// A report sent with a named variable list, or one that names none of the
// watched variables, matches no watch.
func TestWatchReports_ListNameNotMatched(t *testing.T) {
	w := &ReportWatch{names: []ObjectName{lastApplError}}
	if w.matches(&InformationReportIndication{ListName: &lastApplError, Variables: []ObjectName{lastApplError}}) {
		t.Error("a report with a list name matched")
	}
	if w.matches(&InformationReportIndication{Variables: []ObjectName{{Scope: ObjectScopeDomain, Domain: "LD", ItemID: "v"}}}) {
		t.Error("a report that names no watched variable matched")
	}
}

// When the association ends every watch is closed, and WatchReports
// fails with ErrClosed; invalid options fail with ErrInvalidArgument.
func TestWatchReports_EndAndInvalid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, served := serveLoopback(t, identifyServer(t), DialOptions{})
		if _, err := c.WatchReports(ReportWatchOptions{}); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("WatchReports without variables = %v, want ErrInvalidArgument", err)
		}
		if _, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{{Scope: ObjectScopeDomain, ItemID: "x"}}}); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("WatchReports with a domain name without domain = %v, want ErrInvalidArgument", err)
		}
		a, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{lastApplError}})
		if err != nil {
			t.Fatal(err)
		}
		b, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{lastApplError}})
		if err != nil {
			t.Fatal(err)
		}
		a.Close()
		if err := c.Abort(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := <-b.Reports(); ok {
			t.Error("the watch is not closed when the association ended")
		}
		b.Close()
		if _, err := c.WatchReports(ReportWatchOptions{Variables: []ObjectName{lastApplError}}); !errors.Is(err, ErrClosed) {
			t.Errorf("WatchReports after the end = %v, want ErrClosed", err)
		}
		_ = waitServe(t, served)
	})
}
