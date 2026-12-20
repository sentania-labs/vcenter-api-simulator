// © Broadcom. All Rights Reserved.
// The term "Broadcom" refers to Broadcom Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package simulator

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/vmware/govmomi/session"
	"github.com/vmware/govmomi/vim25"
	"github.com/vmware/govmomi/vim25/methods"
	"github.com/vmware/govmomi/vim25/mo"
	"github.com/vmware/govmomi/vim25/soap"
	"github.com/vmware/govmomi/vim25/types"
)

type SessionManager struct {
	mo.SessionManager
	nopLocker

	ServiceHostName string
	TLS             func() *tls.Config
	ValidLogin      func(*types.Login) bool

	sessions map[string]Session
}

func (m *SessionManager) init(*Registry) {
	m.sessions = make(map[string]Session)
}

var (
	sessionMutex sync.Mutex

	// secureCookies enables Set-Cookie.Secure=true
	// We can't do this by default as simulator.Service defaults to no TLS by default and
	// Go's cookiejar does not send Secure cookies unless the URL scheme is https.
	secureCookies = os.Getenv("VCSIM_SECURE_COOKIES") == "true"
)

func createSession(ctx *Context, name string, locale string) types.UserSession {
	now := time.Now().UTC()

	if locale == "" {
		locale = session.Locale
	}

	session := Session{
		UserSession: types.UserSession{
			Key:              uuid.New().String(),
			UserName:         name,
			FullName:         name,
			LoginTime:        now,
			LastActiveTime:   now,
			Locale:           locale,
			MessageLocale:    locale,
			ExtensionSession: false,
		},
		Registry: NewRegistry(),
		Map:      ctx.Map,
	}

	ctx.SetSession(session, true)

	return ctx.Session.UserSession
}

func (m *SessionManager) getSession(id string) (Session, bool) {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *SessionManager) findSession(user string) (Session, bool) {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()
	for _, session := range m.sessions {
		if session.UserName == user {
			return session, true
		}
	}
	return Session{}, false
}

func (m *SessionManager) delSession(id string) {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()
	delete(m.sessions, id)
}

func (m *SessionManager) putSession(s Session) {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()
	m.sessions[s.Key] = s
}

// refreshSession stores s, the activity of a session in use, only if the
// session still exists, under the lock that deletes it, and reports whether
// it did. Local change: an ended session cannot be put back.
func (m *SessionManager) refreshSession(s Session) bool {
	sessionMutex.Lock()
	defer sessionMutex.Unlock()
	if _, ok := m.sessions[s.Key]; !ok {
		return false
	}
	m.sessions[s.Key] = s
	return true
}

func (s *SessionManager) Authenticate(u url.URL, req *types.Login) bool {
	if u.User == nil || u.User == DefaultLogin {
		return req.UserName != "" && req.Password != ""
	}

	if s.ValidLogin != nil {
		return s.ValidLogin(req)
	}

	pass, _ := u.User.Password()
	return req.UserName == u.User.Username() && req.Password == pass
}

func (s *SessionManager) TLSCert() string {
	if s.TLS == nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(s.TLS().Certificates[0].Certificate[0])
}

func (s *SessionManager) Login(ctx *Context, req *types.Login) soap.HasFault {
	body := new(methods.LoginBody)

	if ctx.Session == nil && s.Authenticate(*ctx.svc.Listen, req) {
		body.Res = &types.LoginResponse{
			Returnval: createSession(ctx, req.UserName, req.Locale),
		}
	} else {
		body.Fault_ = invalidLogin
	}

	return body
}

func (s *SessionManager) LoginExtensionByCertificate(ctx *Context, req *types.LoginExtensionByCertificate) soap.HasFault {
	body := new(methods.LoginExtensionByCertificateBody)

	if ctx.req.TLS == nil || len(ctx.req.TLS.PeerCertificates) == 0 {
		body.Fault_ = Fault("", new(types.NoClientCertificate))
		return body
	}

	if req.ExtensionKey == "" || ctx.Session != nil {
		body.Fault_ = invalidLogin
	} else {
		body.Res = &types.LoginExtensionByCertificateResponse{
			Returnval: createSession(ctx, req.ExtensionKey, req.Locale),
		}
	}

	return body
}

func (s *SessionManager) LoginByToken(ctx *Context, req *types.LoginByToken) soap.HasFault {
	body := new(methods.LoginByTokenBody)

	if ctx.Session != nil {
		body.Fault_ = invalidLogin
	} else {
		var subject struct {
			ID string `xml:"Assertion>Subject>NameID"`
		}

		if s, ok := ctx.Header.Security.(*Element); ok {
			_ = s.Decode(&subject)
		}

		if subject.ID == "" {
			body.Fault_ = invalidLogin
			return body
		}

		body.Res = &types.LoginByTokenResponse{
			Returnval: createSession(ctx, subject.ID, req.Locale),
		}
	}

	return body
}

// endSession forgets session and unregisters its objects' update listeners.
// Local change: this was Logout's own; TerminateSession, which the idle
// sign-out also uses, left the session's collectors and filters listening.
// The session is forgotten first: AddSessionHandler registers nothing for a
// session that is gone, so a request still running for it adds no listener
// after these are removed.
func (s *SessionManager) endSession(ctx *Context, session *Session) {
	s.delSession(session.Key)
	pc := ctx.Map.content().PropertyCollector

	// Local change: the listeners are listed under the session's registry
	// lock and removed after it is released. Removing one tells every
	// ContainerView, which takes the view's lock; a reader holds that lock
	// while it looks up the session's objects, so removing them under the
	// registry lock could deadlock with it, and then every later Put.
	var listeners []types.ManagedObjectReference
	if session.Registry != nil {
		session.Registry.m.Lock()
		for ref, obj := range session.Registry.objects {
			if ref == pc {
				continue // don't unregister the PropertyCollector singleton
			}
			if _, ok := obj.(RegisterObject); ok {
				listeners = append(listeners, ref)
			}
		}
		session.Registry.m.Unlock()
	}
	for _, ref := range listeners {
		ctx.Map.Remove(ctx, ref) // Remove RegisterObject handlers
	}

	// The session's default collector listens under a key of its own (see
	// collectorListener); it ends with the session.
	ctx.Map.RemoveHandler(collectorListener{key: collectorListenerKey(ctx.Map, session.Key, pc)})
}

// sessionAlive reports whether the session of an HTTP request still exists.
// A context without a request or a session has none to end.
func (c *Context) sessionAlive() bool {
	if c.req == nil || c.Session == nil {
		return true
	}
	_, ok := c.Map.SessionManager().getSession(c.Session.Key)
	return ok
}

// AddSessionHandler registers h as an update listener for the context's
// session and reports whether it did: not when the session of an HTTP
// request has ended. Local change: a request dispatched before its session
// ended registered listeners after the session's had been removed.
func (c *Context) AddSessionHandler(h RegisterObject) bool {
	if c.req == nil || c.Session == nil {
		c.Map.AddHandler(h)
		return true
	}
	sessionMutex.Lock()
	defer sessionMutex.Unlock()
	if _, ok := c.Map.SessionManager().sessions[c.Session.Key]; !ok {
		return false
	}
	c.Map.AddHandler(h)
	return true
}

func (s *SessionManager) Logout(ctx *Context, _ *types.Logout) soap.HasFault {
	session := ctx.Session
	s.endSession(ctx, session)

	ctx.postEvent(&types.UserLogoutSessionEvent{
		IpAddress: session.IpAddress,
		UserAgent: session.UserAgent,
		SessionId: session.Key,
		LoginTime: &session.LoginTime,
	})

	return &methods.LogoutBody{Res: new(types.LogoutResponse)}
}

func (s *SessionManager) TerminateSession(ctx *Context, req *types.TerminateSession) soap.HasFault {
	body := new(methods.TerminateSessionBody)

	for _, id := range req.SessionId {
		if id == ctx.Session.Key {
			body.Fault_ = Fault("", new(types.InvalidArgument))
			return body
		}
		session, ok := s.getSession(id)
		if !ok {
			body.Fault_ = Fault("", new(types.NotFound))
			return body
		}
		// Local change: as in Logout.
		s.endSession(ctx, &session)
	}

	body.Res = new(types.TerminateSessionResponse)
	return body
}

func (s *SessionManager) SessionIsActive(ctx *Context, req *types.SessionIsActive) soap.HasFault {
	body := new(methods.SessionIsActiveBody)

	if ctx.Map.IsESX() {
		body.Fault_ = Fault("", new(types.NotImplemented))
		return body
	}

	body.Res = new(types.SessionIsActiveResponse)

	if session, exists := s.getSession(req.SessionID); exists {
		body.Res.Returnval = session.UserName == req.UserName
	}

	return body
}

func (s *SessionManager) AcquireCloneTicket(ctx *Context, _ *types.AcquireCloneTicket) soap.HasFault {
	session := *ctx.Session
	session.Key = uuid.New().String()
	s.putSession(session)

	return &methods.AcquireCloneTicketBody{
		Res: &types.AcquireCloneTicketResponse{
			Returnval: session.Key,
		},
	}
}

func (s *SessionManager) CloneSession(ctx *Context, ticket *types.CloneSession) soap.HasFault {
	body := new(methods.CloneSessionBody)

	session, exists := s.getSession(ticket.CloneTicket)

	if exists {
		s.delSession(ticket.CloneTicket) // A clone ticket can only be used once
		session.Key = uuid.New().String()
		ctx.SetSession(session, true)

		body.Res = &types.CloneSessionResponse{
			Returnval: session.UserSession,
		}
	} else {
		body.Fault_ = invalidLogin
	}

	return body
}

func (s *SessionManager) ImpersonateUser(ctx *Context, req *types.ImpersonateUser) soap.HasFault {
	body := new(methods.ImpersonateUserBody)

	session, exists := s.findSession(req.UserName)

	if exists {
		session.Key = uuid.New().String()
		ctx.SetSession(session, true)

		body.Res = &types.ImpersonateUserResponse{
			Returnval: session.UserSession,
		}
	} else {
		body.Fault_ = invalidLogin
	}

	return body
}

func (s *SessionManager) AcquireGenericServiceTicket(ticket *types.AcquireGenericServiceTicket) soap.HasFault {
	return &methods.AcquireGenericServiceTicketBody{
		Res: &types.AcquireGenericServiceTicketResponse{
			Returnval: types.SessionManagerGenericServiceTicket{
				Id:       uuid.New().String(),
				HostName: s.ServiceHostName,
			},
		},
	}
}

var invalidLogin = Fault("Login failure", new(types.InvalidLogin))

// Context provides per-request Session management.
type Context struct {
	req *http.Request
	res http.ResponseWriter
	svc *Service

	context.Context
	Session *Session
	Header  soap.Header
	Caller  *types.ManagedObjectReference
	Map     *Registry
}

func SOAPCookie(ctx *Context) string {
	if cookie := ctx.Header.Cookie; cookie != nil {
		return cookie.Value
	}
	return ""
}

func HTTPCookie(ctx *Context) string {
	if cookie, err := ctx.req.Cookie(soap.SessionCookieName); err == nil {
		return cookie.Value
	}
	return ""
}

func (c *Context) sessionManager() *SessionManager {
	return c.svc.sdk[vim25.Path].SessionManager()
}

// mapSession maps an HTTP cookie to a Session.
func (c *Context) mapSession() {
	cookie := c.Map.Cookie
	if cookie == nil {
		cookie = HTTPCookie
	}

	if val, ok := c.sessionManager().getSession(cookie(c)); ok {
		c.SetSession(val, false)
	}
}

func (m *SessionManager) expiredSession(id string, now time.Time, timeout time.Duration) bool {
	expired := true

	s, ok := m.getSession(id)
	if ok {
		expired = now.Sub(s.LastActiveTime) > timeout
		if expired {
			m.delSession(id)
		}
	}

	return expired
}

// SessionIdleWatch starts a goroutine that calls func expired() at timeout intervals.
// The goroutine exits if the func returns true.
func SessionIdleWatch(ctx *Context, id string, expired func(string, time.Time, time.Duration) bool) {
	opt := ctx.Map.OptionManager().find("config.vmacore.soap.sessionTimeout")
	if opt == nil {
		return
	}

	timeout, err := time.ParseDuration(opt.Value.(string))
	if err != nil {
		panic(err)
	}

	go func() {
		for t := time.NewTimer(timeout); ; {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				if expired(id, now, timeout) {
					return
				}
				t.Reset(timeout)
			}
		}
	}()
}

// SetSession should be called after successful authentication.
func (c *Context) SetSession(session Session, login bool) {
	session.UserAgent = c.req.UserAgent()
	session.IpAddress = strings.Split(c.req.RemoteAddr, ":")[0]
	session.LastActiveTime = time.Now()
	session.CallCount++

	m := c.sessionManager()
	if login {
		m.putSession(session)
	} else if !m.refreshSession(session) {
		// Local change: the session ended after the request looked it up.
		// Storing it again put an ended session back, with its call able
		// to register listeners that nothing would remove. The request
		// goes on without a session.
		return
	}
	c.Session = &session

	if login {
		http.SetCookie(c.res, &http.Cookie{
			Name:     soap.SessionCookieName,
			Value:    session.Key,
			Secure:   secureCookies,
			HttpOnly: true,
		})

		c.postEvent(&types.UserLoginSessionEvent{
			SessionId: session.Key,
			IpAddress: session.IpAddress,
			UserAgent: session.UserAgent,
			Locale:    session.Locale,
		})

		SessionIdleWatch(c, session.Key, m.expiredSession)
	}
}

// For returns a Context with Registry Map for the given path.
// This is intended for calling into other namespaces internally,
// such as vslm simulator methods calling vim25 methods for example.
func (c *Context) For(path string) *Context {
	clone := *c
	clone.Map = c.svc.sdk[path]
	return &clone
}

// WithLock holds a lock for the given object while the given function is run.
// It will skip locking if this context already holds the given object's lock.
func (c *Context) WithLock(obj mo.Reference, f func()) {
	// TODO: This is not always going to be correct. An object should
	// really be locked by the registry that "owns it", which is not always
	// Map. This function will need to take the Registry as an additional
	// argument to accomplish this.
	// Basic mutex locking will work even if obj doesn't belong to Map, but
	// if obj implements sync.Locker, that custom locking will not be used.
	c.Map.WithLock(c, obj, f)
}

func (c *Context) Update(obj mo.Reference, changes []types.PropertyChange) {
	c.Map.Update(c, obj, changes)
}

// Checkpoint takes a locked snapshot of obj's managed-object state and returns it.
// The lock is acquired and released within this call. obj may be a simulator
// wrapper type; the returned snapshot is always the embedded *mo.T.
//
// The returned snapshot is suitable as the "old" argument to ctx.PropertyDiff.
// Any field modifications to obj between Checkpoint and PropertyDiff must also
// be performed under ctx.WithLock to avoid races with concurrent SOAP handlers.
// For the common checkpoint → modify → diff → update pattern, prefer ctx.AutoUpdate.
func (c *Context) Checkpoint(obj mo.Reference) mo.Reference {
	var snapshot mo.Reference
	c.WithLock(obj, func() {
		snapshot = Checkpoint(obj)
	})
	return snapshot
}

// UpdateDiff computes property changes from old to the current state of obj
// (under the object lock) and applies them via Update. old is typically a snapshot
// returned by ctx.Checkpoint taken before modifications to obj.
//
// Field modifications to obj between ctx.Checkpoint and ctx.PropertyDiff must also
// be performed under ctx.WithLock to avoid races. For the common
// checkpoint → modify → diff → update pattern, prefer ctx.AutoUpdate.
func (c *Context) UpdateDiff(old, obj mo.Reference) {
	c.WithLock(obj, func() {
		changes := PropertyDiff(old, obj)
		if len(changes) > 0 {
			c.Update(obj, changes)
		}
	})
}

// AutoUpdate is the correct way to modify a managed object from outside the normal
// SOAP dispatch path (e.g. background goroutines such as container watchers).
// Under a single lock acquisition it: takes a Checkpoint, calls f (which should
// modify the object's fields), computes a PropertyDiff, and applies the changes
// via Update.
//
// Using one lock for the entire sequence prevents the data race that would occur
// if Checkpoint and PropertyDiff were called with separate lock acquisitions while
// field writes between them remained unprotected.
//
// Callers that need to inspect the generated []types.PropertyChange directly should
// use ctx.WithLock + the package-level Checkpoint, PropertyDiff, and Update.
func (c *Context) AutoUpdate(obj mo.Reference, f func()) {
	c.WithLock(obj, func() {
		snapshot := Checkpoint(obj)
		f()
		changes := PropertyDiff(snapshot, obj)
		if len(changes) > 0 {
			c.Update(obj, changes)
		}
	})
}

// postEvent wraps EventManager.PostEvent for internal use, with a lock on the EventManager.
func (c *Context) postEvent(events ...types.BaseEvent) {
	m := c.Map.EventManager()
	c.WithLock(m, func() {
		for _, event := range events {
			m.PostEvent(c, &types.PostEvent{EventToPost: event})
		}
	})
}

// Session combines a UserSession and a Registry for per-session managed objects.
type Session struct {
	types.UserSession
	*Registry
	Map *Registry
}

func (s *Session) setReference(item mo.Reference) {
	ref := item.Reference()
	if ref.Value == "" {
		ref.Value = fmt.Sprintf("session[%s]%s", s.Key, uuid.New())
	}
	if ref.Type == "" {
		ref.Type = typeName(item)
	}
	s.Registry.setReference(item, ref)
}

// Put wraps Registry.Put, setting the moref value to include the session key.
func (s *Session) Put(item mo.Reference) mo.Reference {
	s.setReference(item)
	return s.Registry.Put(item)
}

// Get wraps Registry.Get, session-izing singleton objects such as SessionManager and the root PropertyCollector.
func (s *Session) Get(ref types.ManagedObjectReference) mo.Reference {
	obj := s.Registry.Get(ref)
	if obj != nil {
		return obj
	}

	// Return a session "view" of certain singleton objects
	switch ref.Type {
	case "SessionManager":
		// Clone SessionManager so the PropertyCollector can properly report CurrentSession
		m := *s.Map.SessionManager()
		m.CurrentSession = &s.UserSession

		// TODO: we could maintain SessionList as part of the SessionManager singleton
		sessionMutex.Lock()
		for _, session := range m.sessions {
			m.SessionList = append(m.SessionList, session.UserSession)
		}
		sessionMutex.Unlock()

		return &m
	case "PropertyCollector":
		if ref == s.Map.content().PropertyCollector {
			// Per-session instance of the PropertyCollector singleton.
			// Using reflection here as PropertyCollector might be wrapped with a custom type.
			// Local change: made and registered in one step, so that the
			// first calls of a session made in parallel share one
			// instance; each made its own, and the last registered won,
			// with the others' filters and continuation tokens.
			obj = s.Map.Get(ref)
			pc := reflect.New(reflect.TypeOf(obj).Elem())
			obj = pc.Interface().(mo.Reference)
			s.Registry.setReference(obj, ref)
			return s.Registry.putFirst(obj)
		}
	}

	return s.Map.Get(ref)
}
