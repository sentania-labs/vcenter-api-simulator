package sim

import (
	"net/http"
	"net/http/httptest"
	"net/url"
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

// soapSessions lists the /sdk sessions, clone tickets included.
func (h *handler) soapSessions() []types.UserSession {
	probe := &simulator.Session{Map: h.registry, Registry: simulator.NewRegistry()}
	return probe.Get(h.registry.SessionManager().Reference()).(*simulator.SessionManager).SessionList
}

const logoutEnvelope = `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><Logout xmlns="urn:vim25"><_this type="SessionManager">SessionManager</_this></Logout></soapenv:Body></soapenv:Envelope>`

// endSOAPSession ends an idle session the way its own Logout does, by sending vcsim
// that Logout: TerminateSession only forgets the session, and leaves the
// filters and views it registered listening to every inventory change.
func (h *handler) endSOAPSession(session types.UserSession) {
	req := httptest.NewRequest(http.MethodPost, "/sdk", strings.NewReader(logoutEnvelope))
	req.AddCookie(&http.Cookie{Name: soap.SessionCookieName, Value: session.Key})
	// vcsim stamps the session with the request's origin before it logs the
	// logout event: keep the client's
	req.RemoteAddr = session.IpAddress + ":0"
	req.Header.Set("User-Agent", session.UserAgent)
	h.mux.ServeHTTP(httptest.NewRecorder(), req)
	h.signedMu.Lock()
	if _, signed := h.signedIn[session.Key]; signed {
		delete(h.signedIn, session.Key)
		if h.timedOut == nil {
			h.timedOut = map[string]struct{}{}
		}
		h.timedOut[session.Key] = struct{}{}
	}
	h.signedMu.Unlock()
}

// reapSessions ends every session that has been idle for the timeout, on
// /sdk, REST and the license service. A session is also checked when it is
// presented; this is for the ones no client comes back with.
func (h *handler) reapSessions() {
	timeout := time.Duration(h.timeout.Load())
	if timeout <= 0 {
		return
	}
	for _, session := range h.soapSessions() {
		if time.Since(h.lastActive(session)) >= timeout {
			h.endSOAPSession(session)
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
