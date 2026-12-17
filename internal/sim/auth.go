package sim

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

// installAuth makes vcsim check logins against the scenario's users. With
// no users vcsim keeps its default: any non-empty user name and password.
// A session idle timeout, when set, expires sessions the way a vCenter's
// config.vmacore.soap.sessionTimeout does.
func installAuth(m *simulator.Model, creds map[string]string, check func(string, string) bool, timeout time.Duration) {
	sm := m.Service.Context.Map.SessionManager()
	if len(creds) > 0 || check != nil {
		// a non-default Listen.User switches SessionManager.Authenticate to
		// ValidLogin; the password in the URL is never used
		m.Service.Listen.User = url.UserPassword("vcsimulator", "")
		sm.ValidLogin = func(req *types.Login) bool {
			if check != nil {
				return check(req.UserName, req.Password)
			}
			p, ok := creds[req.UserName]
			return ok && p == req.Password
		}
	}
	if timeout > 0 {
		om := m.Service.Context.Map.OptionManager()
		om.UpdateOptions(&types.UpdateOptions{ChangedValue: []types.BaseOptionValue{
			&types.OptionValue{Key: "config.vmacore.soap.sessionTimeout", Value: timeout.String()},
		}})
	}
}

// maxUserSessions is how many sessions one user holds on /sdk, and as many
// again on REST. A tool that signs in again and again without signing out
// ends its own least recently used session with each sign-in past it.
var maxUserSessions = 100

// soapSessions lists the /sdk sessions, clone tickets included.
func (h *handler) soapSessions() []types.UserSession {
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	return probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager).SessionList
}

const logoutEnvelope = `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><Logout xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></Logout></soapenv:Body></soapenv:Envelope>`

// endSOAPSession ends a session the way its own Logout does, by sending vcsim
// that Logout: TerminateSession only forgets the session, and leaves the
// filters and views it registered listening to every inventory change. idle
// says the session timed out, which a later refusal of its key reports. An
// unused clone ticket, which is in the same list, registered nothing and
// never signed in: it is only forgotten.
func (h *handler) endSOAPSession(session types.UserSession, idle bool) {
	h.signedMu.Lock()
	_, signed := h.signedIn[session.Key]
	h.signedMu.Unlock()
	if !signed {
		h.registry.SessionManager().TerminateSession(&simulator.Context{Session: &simulator.Session{}, Map: h.registry}, &types.TerminateSession{SessionId: []string{session.Key}})
		return
	}
	req := httptest.NewRequest(http.MethodPost, "/sdk", strings.NewReader(logoutEnvelope))
	req.AddCookie(&http.Cookie{Name: soap.SessionCookieName, Value: session.Key})
	// vcsim stamps the session with the request's origin before it logs the
	// logout event: keep the client's
	req.RemoteAddr = session.IpAddress + ":0"
	req.Header.Set("User-Agent", session.UserAgent)
	h.mux.ServeHTTP(httptest.NewRecorder(), req)
	h.signedMu.Lock()
	delete(h.signedIn, session.Key)
	if idle {
		if h.timedOut == nil {
			h.timedOut = map[string]struct{}{}
		}
		h.timedOut[session.Key] = struct{}{}
	}
	h.signedMu.Unlock()
}

// capSOAPSessions keeps the user of the session just signed in as key within
// maxUserSessions, ending the least recently used of that user's others.
func (h *handler) capSOAPSessions(key string) {
	// one sign-in at a time: two that counted together would each end a
	// session where one was over
	h.capMu.Lock()
	defer h.capMu.Unlock()
	sessions := h.soapSessions()
	user, found := "", false
	for _, session := range sessions {
		if session.Key == key {
			user, found = session.UserName, true
		}
	}
	if !found {
		return
	}
	var others []types.UserSession
	h.signedMu.Lock()
	for _, session := range sessions {
		// a clone ticket in the list is not a session
		if used, signed := h.signedIn[session.Key]; signed && session.UserName == user && session.Key != key {
			session.LastActiveTime = laterOf(session.LastActiveTime, used)
			others = append(others, session)
		}
	}
	h.signedMu.Unlock()
	excess := len(others) + 1 - maxUserSessions
	if excess <= 0 {
		return
	}
	sort.SliceStable(others, func(i, j int) bool { return others[i].LastActiveTime.Before(others[j].LastActiveTime) })
	for _, session := range others[:excess] {
		h.endSOAPSession(session, false)
	}
}

// reapSessions ends every session that has been idle for the timeout, on
// /sdk, REST and the license service. A session is also checked when it is
// presented; this is for the ones no client comes back with. The list is a
// snapshot: whether a session in it is idle is decided when its turn comes,
// against any request let in since.
func (h *handler) reapSessions() {
	timeout := time.Duration(h.timeout.Load())
	if timeout <= 0 {
		return
	}
	sessions := h.soapSessions()
	if h.sweepListed != nil {
		h.sweepListed()
	}
	for _, session := range sessions {
		if h.idle(session, timeout, false) {
			h.endSOAPSession(session, true)
		}
	}
	h.rest.expire(timeout)
	h.license.expire(timeout)
}

// reapLoop runs reapSessions twice per timeout, at least once a minute, until
// the simulator closes. A change of the timeout restarts the wait.
func (h *handler) reapLoop(closed <-chan struct{}) {
	defer close(h.reaped)
	for {
		every := time.Minute
		if timeout := time.Duration(h.timeout.Load()); timeout > 0 && timeout/2 < every {
			every = max(timeout/2, 10*time.Millisecond)
		}
		wait := time.NewTimer(every)
		select {
		case <-closed:
			wait.Stop()
			return
		case <-h.reapKick:
			wait.Stop()
			continue
		case <-wait.C:
		}
		h.reapSessions()
	}
}
