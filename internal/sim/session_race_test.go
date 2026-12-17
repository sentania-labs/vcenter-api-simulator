package sim

import (
	"context"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/soap"

	"github.com/sentania/vcenter-api-simulator/internal/topology"
)

// Sign-ins of one user that arrive together leave that user with exactly the
// cap: none slips past the count, and two that count together do not each end
// a session where only one was over.
func TestConcurrentSignInsStayWithinCap(t *testing.T) {
	old := maxUserSessions
	maxUserSessions = 4
	defer func() { maxUserSessions = old }()
	s, err := New(Options{Topology: topology.Phase1("capped")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewTLSServer(s.Handler)
	defer srv.Close()
	ctx := context.Background()
	h := s.Handler.(*handler)

	login := func() error {
		u, _ := url.Parse(srv.URL + "/sdk")
		vc, err := vim25.NewClient(ctx, soap.NewClient(u, true))
		if err != nil {
			return err
		}
		return session.NewManager(vc).Login(ctx, url.UserPassword("crowd", "anything"))
	}
	held := func() int {
		n := 0
		h.signedMu.Lock()
		defer h.signedMu.Unlock()
		for _, session := range h.soapSessions() {
			if _, signed := h.signedIn[session.Key]; signed && session.UserName == "crowd" {
				n++
			}
		}
		return n
	}
	for i := 0; i < maxUserSessions-1; i++ {
		if err := login(); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 25; round++ {
		var wg sync.WaitGroup
		start := make(chan struct{})
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs <- login()
			}()
		}
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		if got := held(); got != maxUserSessions {
			t.Fatalf("round %d: the user holds %d sessions, want %d", round, got, maxUserSessions)
		}
	}
}

// A request that passes the idle check while a sweep is under way keeps its
// session: the sweep decides on the session's use as it is now, not as it was
// when the sweep listed the sessions.
func TestSweepSparesSessionUsedSinceItsSnapshot(t *testing.T) {
	s, err := New(Options{Topology: topology.Phase1("swept")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	srv := httptest.NewTLSServer(s.Handler)
	defer srv.Close()
	ctx := context.Background()
	h := s.Handler.(*handler)

	u, _ := url.Parse(srv.URL + "/sdk")
	vc, err := vim25.NewClient(ctx, soap.NewClient(u, true))
	if err != nil {
		t.Fatal(err)
	}
	m := session.NewManager(vc)
	if err := m.Login(ctx, url.UserPassword("busy", "anything")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)

	// The sweep starts with a timeout the session has outlived, and lists the
	// sessions. Before it decides, the client's request arrives and is let in
	// (the stored timeout is long while it does, standing in for a request
	// that arrived just inside the timeout), which is use of the session.
	h.timeout.Store(int64(200 * time.Millisecond))
	var once sync.Once
	h.sweepListed = func() {
		once.Do(func() {
			h.timeout.Store(int64(time.Hour))
			if current, err := m.UserSession(ctx); err != nil || current == nil {
				t.Errorf("the request during the sweep: session %v, error %v", current, err)
			}
		})
	}
	h.reapSessions()
	h.sweepListed = nil

	current, err := m.UserSession(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if current == nil {
		t.Fatal("the sweep logged out a session that was used after the sweep listed it")
	}
}
