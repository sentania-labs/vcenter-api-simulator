package sim

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/view"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"

	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// sessionCounts are the live /sdk sessions and REST tokens.
func sessionCounts(s *Simulator) (soapSessions, restTokens int) {
	h := s.Handler.(*handler)
	h.rest.mu.Lock()
	defer h.rest.mu.Unlock()
	return len(h.soapSessions()), len(h.rest.tokens)
}

// listeners counts the registry's listeners: the filters and views sessions
// register. vcsim does not export the count. Call it on a closed simulator,
// when nothing else touches the map.
func listeners(s *Simulator) int {
	return reflect.ValueOf(s.Handler.(*handler).registry).Elem().FieldByName("handlers").Len()
}

// A client that signs in and goes away without signing out does not keep its
// session: with an idle timeout, abandoned /sdk and REST sessions and the
// views they registered are removed although nobody presents them again.
func TestAbandonedSessionsExpire(t *testing.T) {
	s, err := New(Options{Topology: topology.Phase1("abandoned")})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			s.Close()
		}
	}()
	srv := httptest.NewTLSServer(s.Handler)
	defer srv.Close()
	ctx := context.Background()
	// no sweep runs yet: the count is of the simulator's own listeners
	before := listeners(s)
	s.SetSessionTimeout(100 * time.Millisecond)

	for round := 0; round < 2; round++ {
		for i := 0; i < 20; i++ {
			u, _ := url.Parse(srv.URL + "/sdk")
			sc := soap.NewClient(u, true)
			vc, err := vim25.NewClient(ctx, sc)
			if err != nil {
				t.Fatal(err)
			}
			if err := session.NewManager(vc).Login(ctx, url.UserPassword("someone", "anything")); err != nil {
				t.Fatal(err)
			}
			if _, err := view.NewManager(vc).CreateContainerView(ctx, vc.ServiceContent.RootFolder, []string{"VirtualMachine"}, true); err != nil {
				t.Fatal(err)
			}
			sc.CloseIdleConnections()

			login, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/session", nil)
			login.SetBasicAuth("someone", "anything")
			res, err := srv.Client().Do(login)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("REST login status %d", res.StatusCode)
			}
		}
		srv.Client().CloseIdleConnections()

		deadline := time.Now().Add(2 * time.Second)
		for {
			soapSessions, restTokens := sessionCounts(s)
			if soapSessions == 0 && restTokens == 0 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("round %d, 2s after 20 abandoned logins each: %d /sdk sessions and %d REST tokens are left", round+1, soapSessions, restTokens)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	srv.Close()
	s.Close()
	closed = true
	if after := listeners(s); after != before {
		t.Errorf("the abandoned sessions left %d views listening", after-before)
	}
}
