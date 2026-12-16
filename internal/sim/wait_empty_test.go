package sim_test

import (
	"context"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// A real vCenter answers an empty-version WaitForUpdatesEx whose snapshot
// holds nothing (no filter, or filters that match nothing) by blocking for
// maxWaitSeconds and then sending a response without returnval. Answering at
// once with a bare version made VMware's Java client re-ask in a tight loop.

type waitResult struct {
	update  *types.UpdateSet
	err     error
	elapsed time.Duration
}

func waitEx(ctx context.Context, c *vim25.Client, pc types.ManagedObjectReference, version string, maxWait *int32) <-chan waitResult {
	out := make(chan waitResult, 1)
	go func() {
		start := time.Now()
		req := &types.WaitForUpdatesEx{This: pc, Version: version, Options: &types.WaitOptions{MaxWaitSeconds: maxWait, MaxObjectUpdates: 50}}
		res, err := methods.WaitForUpdatesEx(ctx, c, req)
		r := waitResult{err: err, elapsed: time.Since(start)}
		if err == nil {
			r.update = res.Returnval
		}
		out <- r
	}()
	return out
}

func receive(t *testing.T, ch <-chan waitResult, within time.Duration) waitResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(within):
		t.Fatalf("wait did not answer within %v", within)
		return waitResult{}
	}
}

func stillBlocked(t *testing.T, ch <-chan waitResult, d time.Duration) {
	t.Helper()
	select {
	case r := <-ch:
		t.Fatalf("wait answered after %v instead of blocking: %+v", r.elapsed, r)
	case <-time.After(d):
	}
}

func isFault[T any](err error) bool {
	if err == nil || !soap.IsSoapFault(err) {
		return false
	}
	_, ok := soap.ToSoapFault(err).VimFault().(T)
	return ok
}

// emptyViewFilter makes a filter that is valid but matches no object: a
// container view over a type the inventory does not have.
func emptyViewFilter(t *testing.T, e *env, pc types.ManagedObjectReference) types.ManagedObjectReference {
	t.Helper()
	ctx := context.Background()
	v, err := methods.CreateContainerView(ctx, e.client, &types.CreateContainerView{This: *e.client.ServiceContent.ViewManager, Container: e.client.ServiceContent.RootFolder, Type: []string{"VirtualApp"}, Recursive: true})
	if err != nil {
		t.Fatal(err)
	}
	f, err := methods.CreateFilter(ctx, e.client, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{
		PropSet:   []types.PropertySpec{{Type: "VirtualApp", PathSet: []string{"name"}}},
		ObjectSet: []types.ObjectSpec{{Obj: v.Returnval, Skip: types.NewBool(true), SelectSet: []types.BaseSelectionSpec{&types.TraversalSpec{Type: "ContainerView", Path: "view"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return f.Returnval
}

func clusterFilter(t *testing.T, e *env, c *vim25.Client, pc types.ManagedObjectReference) types.ManagedObjectReference {
	t.Helper()
	f, err := methods.CreateFilter(context.Background(), c, &types.CreateFilter{This: pc, Spec: types.PropertyFilterSpec{PropSet: []types.PropertySpec{{Type: "ClusterComputeResource", PathSet: []string{"name"}}}, ObjectSet: []types.ObjectSpec{{Obj: e.cl().Ref}}}})
	if err != nil {
		t.Fatal(err)
	}
	return f.Returnval
}

// secondSession opens another session on the same simulator and returns its
// client and session key.
func secondSession(t *testing.T, e *env) (*vim25.Client, string) {
	t.Helper()
	other := &env{t: t, sim: e.sim, srv: e.srv}
	if err := other.login("user", "pass"); err != nil {
		t.Fatal(err)
	}
	return other.client, other.cookie
}

func TestEmptySnapshotWaitBlocks(t *testing.T) {
	e := start(t, "wait-empty")
	pc := e.client.ServiceContent.PropertyCollector
	ctx := context.Background()

	t.Run("NoFilter", func(t *testing.T) {
		r := receive(t, waitEx(ctx, e.client, pc, "", types.NewInt32(1)), 5*time.Second)
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.elapsed < 900*time.Millisecond {
			t.Fatalf("answered after %v, want about maxWaitSeconds", r.elapsed)
		}
		if r.update != nil {
			t.Fatalf("got returnval %+v, want none", r.update)
		}
	})

	t.Run("NoFilterRawResponse", func(t *testing.T) {
		body := `<?xml version='1.0' encoding='UTF-8'?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><WaitForUpdatesEx xmlns="urn:vim25"><_this type="PropertyCollector">propertyCollector</_this><version></version><options><maxWaitSeconds>1</maxWaitSeconds><maxObjectUpdates>50</maxObjectUpdates></options></WaitForUpdatesEx></soapenv:Body></soapenv:Envelope>`
		r, _ := http.NewRequest("POST", e.srv.URL+"/sdk", strings.NewReader(body))
		r.Header.Set("Content-Type", "text/xml; charset=utf-8")
		r.Header.Set("SOAPAction", "urn:vim25/9.0.0.0")
		r.AddCookie(&http.Cookie{Name: soap.SessionCookieName, Value: e.cookie})
		start := time.Now()
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusOK || !strings.Contains(string(b), `<WaitForUpdatesExResponse xmlns="urn:vim25"></WaitForUpdatesExResponse>`) {
			t.Fatalf("%d %s", res.StatusCode, b)
		}
		if time.Since(start) < 900*time.Millisecond {
			t.Fatalf("answered after %v", time.Since(start))
		}
	})

	t.Run("FilterMatchingNothing", func(t *testing.T) {
		c, _ := secondSession(t, e)
		pc := c.ServiceContent.PropertyCollector
		emptyViewFilter(t, &env{t: t, sim: e.sim, srv: e.srv, client: c}, pc)
		r := receive(t, waitEx(ctx, c, pc, "", types.NewInt32(1)), 5*time.Second)
		if r.err != nil || r.update != nil || r.elapsed < 900*time.Millisecond {
			t.Fatalf("got %+v after %v (err %v), want no returnval after about 1 s", r.update, r.elapsed, r.err)
		}
	})

	t.Run("MaxWaitZero", func(t *testing.T) {
		r := receive(t, waitEx(ctx, e.client, pc, "", types.NewInt32(0)), 5*time.Second)
		if r.err != nil || r.update != nil || r.elapsed > 500*time.Millisecond {
			t.Fatalf("got %+v after %v (err %v), want no returnval at once", r.update, r.elapsed, r.err)
		}
	})

	// Without maxWaitSeconds the vendored simulator's incremental wait has no
	// deadline; the empty snapshot waits the same way, until cancelled.
	t.Run("NoMaxWait", func(t *testing.T) {
		ch := waitEx(ctx, e.client, pc, "", nil)
		defer func() { _, _ = methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}) }()
		stillBlocked(t, ch, 1200*time.Millisecond)
		if _, err := methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}); err != nil {
			t.Fatal(err)
		}
		if r := receive(t, ch, 2*time.Second); !isFault[types.RequestCanceled](r.err) {
			t.Fatalf("got %+v, want RequestCanceled", r)
		}
	})

	t.Run("LegacyWaitForUpdates", func(t *testing.T) {
		ch := make(chan error, 1)
		go func() {
			_, err := methods.WaitForUpdates(ctx, e.client, &types.WaitForUpdates{This: pc})
			ch <- err
		}()
		defer func() { _, _ = methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}) }()
		select {
		case err := <-ch:
			t.Fatalf("WaitForUpdates answered at once: %v", err)
		case <-time.After(500 * time.Millisecond):
		}
		if _, err := methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-ch:
			if !isFault[types.RequestCanceled](err) {
				t.Fatalf("got %v, want RequestCanceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cancel did not end the wait")
		}
	})
}

// Waits with something to report still answer at once, as before.
func TestSnapshotWithDataAnswersAtOnce(t *testing.T) {
	e := start(t, "wait-data")
	pc := e.client.ServiceContent.PropertyCollector
	f := clusterFilter(t, e, e.client, pc)
	r := receive(t, waitEx(context.Background(), e.client, pc, "", types.NewInt32(5)), 2*time.Second)
	if r.err != nil || r.update == nil || r.update.Version == "" || len(r.update.FilterSet) != 1 || r.update.FilterSet[0].Filter != f {
		t.Fatalf("got %+v (err %v)", r.update, r.err)
	}
	if r.elapsed > 500*time.Millisecond {
		t.Fatalf("answered after %v", r.elapsed)
	}
	// The incremental wait that follows still blocks for maxWaitSeconds.
	r = receive(t, waitEx(context.Background(), e.client, pc, r.update.Version, types.NewInt32(1)), 5*time.Second)
	if r.err != nil || r.update != nil || r.elapsed < 900*time.Millisecond {
		t.Fatalf("incremental: %+v after %v (err %v)", r.update, r.elapsed, r.err)
	}
}

func serverWaiting() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Contains(string(buf[:n]), "(*propertyCollector).waitEmpty")
}

func TestEmptySnapshotWaitEndsEarly(t *testing.T) {
	ctx := context.Background()
	long := types.NewInt32(30)

	t.Run("ClientDisconnect", func(t *testing.T) {
		e := start(t, "wait-disconnect")
		pc := e.client.ServiceContent.PropertyCollector
		cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		r := receive(t, waitEx(cctx, e.client, pc, "", long), 5*time.Second)
		if r.err == nil {
			t.Fatal("client wait should have been cut off")
		}
		deadline := time.Now().Add(3 * time.Second)
		for serverWaiting() {
			if time.Now().After(deadline) {
				t.Fatal("server wait still running after the client went away")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("CancelWaitForUpdates", func(t *testing.T) {
		e := start(t, "wait-cancel")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 300*time.Millisecond)
		if _, err := methods.CancelWaitForUpdates(ctx, e.client, &types.CancelWaitForUpdates{This: pc}); err != nil {
			t.Fatal(err)
		}
		if r := receive(t, ch, 2*time.Second); !isFault[types.RequestCanceled](r.err) {
			t.Fatalf("got %+v, want RequestCanceled", r)
		}
	})

	t.Run("Logout", func(t *testing.T) {
		e := start(t, "wait-logout")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 300*time.Millisecond)
		if err := session.NewManager(e.client).Logout(ctx); err != nil {
			t.Fatal(err)
		}
		if r := receive(t, ch, 2*time.Second); !isFault[types.NotAuthenticated](r.err) {
			t.Fatalf("got %+v, want NotAuthenticated", r)
		}
	})

	t.Run("TerminateSession", func(t *testing.T) {
		e := start(t, "wait-terminate")
		c, key := secondSession(t, e)
		pc := c.ServiceContent.PropertyCollector
		ch := waitEx(ctx, c, pc, "", long)
		stillBlocked(t, ch, 300*time.Millisecond)
		if _, err := methods.TerminateSession(ctx, e.client, &types.TerminateSession{This: *e.client.ServiceContent.SessionManager, SessionId: []string{key}}); err != nil {
			t.Fatal(err)
		}
		if r := receive(t, ch, 2*time.Second); !isFault[types.NotAuthenticated](r.err) {
			t.Fatalf("got %+v, want NotAuthenticated", r)
		}
	})

	t.Run("SimulatorClose", func(t *testing.T) {
		e := start(t, "wait-close")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 300*time.Millisecond)
		closed := make(chan struct{})
		go func() { e.sim.Close(); close(closed) }()
		receive(t, ch, 3*time.Second)
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("Close blocked behind the wait")
		}
	})

	t.Run("FilterCreated", func(t *testing.T) {
		e := start(t, "wait-filter")
		pc := e.client.ServiceContent.PropertyCollector
		ch := waitEx(ctx, e.client, pc, "", long)
		stillBlocked(t, ch, 300*time.Millisecond)
		f := clusterFilter(t, e, e.client, pc)
		r := receive(t, ch, 2*time.Second)
		if r.err != nil || r.update == nil || r.update.Version == "" {
			t.Fatalf("got %+v (err %v), want the new filter's initial set", r.update, r.err)
		}
		if len(r.update.FilterSet) != 1 || r.update.FilterSet[0].Filter != f || len(r.update.FilterSet[0].ObjectSet) != 1 {
			t.Fatalf("filter set %+v", r.update.FilterSet)
		}
		o := r.update.FilterSet[0].ObjectSet[0]
		if o.Kind != types.ObjectUpdateKindEnter || o.Obj != e.cl().Ref || len(o.ChangeSet) != 1 || o.ChangeSet[0].Name != "name" {
			t.Fatalf("object %+v", o)
		}
		// The version it answered with continues incrementally.
		r = receive(t, waitEx(ctx, e.client, pc, r.update.Version, types.NewInt32(1)), 5*time.Second)
		if r.err != nil || r.update != nil || r.elapsed < 900*time.Millisecond {
			t.Fatalf("incremental: %+v after %v (err %v)", r.update, r.elapsed, r.err)
		}
	})
}
