package sim

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"

	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// A user that keeps signing in without signing out holds a bounded number of
// sessions, with no idle timeout set: past the cap each new sign-in ends that
// user's least recently used session. The newest sessions work, the oldest is
// gone, and another user's sessions are not touched.
func TestSessionsPerUserAreCapped(t *testing.T) {
	old := maxUserSessions
	maxUserSessions = 5
	defer func() { maxUserSessions = old }()
	s, err := New(Options{Topology: topology.Phase1("capped")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewTLSServer(s.Handler)
	defer srv.Close()
	ctx := context.Background()

	soapLogin := func(user string) *session.Manager {
		t.Helper()
		u, _ := url.Parse(srv.URL + "/sdk")
		vc, err := vim25.NewClient(ctx, soap.NewClient(u, true))
		if err != nil {
			t.Fatal(err)
		}
		m := session.NewManager(vc)
		if err := m.Login(ctx, url.UserPassword(user, "anything")); err != nil {
			t.Fatal(err)
		}
		return m
	}
	signedIn := func(m *session.Manager) bool {
		t.Helper()
		current, err := m.UserSession(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return current != nil
	}
	restLogin := func(user string) string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/session", nil)
		req.SetBasicAuth(user, "anything")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var token string
		if err := json.NewDecoder(res.Body).Decode(&token); err != nil || res.StatusCode != http.StatusCreated {
			t.Fatalf("REST login: %d %v", res.StatusCode, err)
		}
		return token
	}
	restStatus := func(token string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/vcenter/cluster", nil)
		req.Header.Set("vmware-api-session-id", token)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	other, otherToken := soapLogin("someone-else"), restLogin("someone-else")
	var managers []*session.Manager
	var tokens []string
	for i := 0; i < 8; i++ {
		managers = append(managers, soapLogin("collector"))
		tokens = append(tokens, restLogin("collector"))
	}
	if soapSessions, restTokens := sessionCounts(s); soapSessions != 6 || restTokens != 6 {
		t.Errorf("after 8 sign-ins as one user and 1 as another: %d /sdk sessions and %d REST tokens, want 6 of each", soapSessions, restTokens)
	}
	for i := range managers {
		if got, want := signedIn(managers[i]), i >= 3; got != want {
			t.Errorf("/sdk session %d of 8: signed in %v, want %v", i+1, got, want)
		}
		want := http.StatusOK
		if i < 3 {
			want = http.StatusUnauthorized
		}
		if got := restStatus(tokens[i]); got != want {
			t.Errorf("REST session %d of 8: status %d, want %d", i+1, got, want)
		}
	}
	if !signedIn(other) || restStatus(otherToken) != http.StatusOK {
		t.Error("another user's sessions were ended")
	}
}
