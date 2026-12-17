package admin

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/sentania/vcenter-api-simulator/internal/control"

	"github.com/sentania/vcenter-api-simulator/internal/storage"
)

var errClaimed = errors.New("console already claimed")
var errCredentials = errors.New("incorrect password")
var errRateLimited = errors.New("too many attempts")
var errShort = errors.New("password too short")

const (
	idleTimeout     = 30 * time.Minute
	sessionLifetime = 12 * time.Hour
	pollHeader      = "X-Console-Poll"
	sessionCookie   = "vcsim_console"
	// minPassword is the shortest console password a person may choose. A
	// password supplied by the deployment is taken as it is.
	minPassword = 8
	// perClientFailures is how many wrong passwords one address may send
	// in a minute before it is told to wait. allFailures is the ceiling
	// for every address together, so that guessing from many addresses is
	// still bounded; it also bounds what is remembered.
	perClientFailures = 5
	allFailures       = 50
)

var writeFile = (*os.File).Write

type consoleSession struct{ started, active time.Time }

// consoleAuth keeps sessions in memory so a restart invalidates them. The
// password file is linked atomically to make even simultaneous claims safe.
type consoleAuth struct {
	mu           sync.Mutex
	path         string
	sessions     map[string]consoleSession
	managed      bool
	volatileHash []byte
	// claimCode, when set, must be given to claim the console. It is set
	// before the console serves and never changed.
	claimCode string
	// failures is when each sender last sent wrong passwords, by address
	// (behind a proxy every client shares the proxy's).
	failures map[string][]time.Time
	now      func() time.Time
	// accountNeeded reports whether first-run set-up still has a second
	// step: choosing the password tools sign in with.
	accountNeeded func() bool
}

func newConsoleAuth(dir, seed string) (*consoleAuth, error) {
	a := &consoleAuth{path: filepath.Join(dir, "console-password"), sessions: make(map[string]consoleSession), now: time.Now, managed: seed != ""}
	if seed != "" {
		err := a.claim(seed)
		if errors.Is(err, errClaimed) {
			stored, readErr := os.ReadFile(a.path)
			if readErr != nil {
				return nil, readErr
			}
			if bcrypt.CompareHashAndPassword(stored, []byte(seed)) != nil {
				if err := a.replace(seed); err != nil {
					if err := a.unsavedSeed(seed, err); err != nil {
						return nil, err
					}
				}
				log.Print("console password set from the deployment")
			}
		} else if err != nil {
			if err := a.unsavedSeed(seed, err); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}

// requireClaimCode makes claiming need a code, when there is still a claim
// to make: the deployment supplied no password and nobody has chosen one.
// The code is printed to the log, which only whoever runs the simulator can
// read, and is made anew at each start until the console is claimed.
func (a *consoleAuth) requireClaimCode() error {
	if claimed, err := a.claimed(); err != nil || claimed || a.managed {
		return err
	}
	var raw [10]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	code := base32.StdEncoding.EncodeToString(raw[:]) // 16 letters and digits
	a.claimCode = code
	log.Printf("console: nobody has chosen the console password yet, and the console can be reached from other machines. Its Welcome page asks for this claim code: %s-%s-%s-%s", code[:4], code[4:8], code[8:12], code[12:])
	return nil
}

// rightClaimCode reports whether typed is the claim code, however it was
// typed: in either case, with or without the hyphens.
func (a *consoleAuth) rightClaimCode(typed string) bool {
	typed = strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(typed))
	return subtle.ConstantTimeCompare([]byte(typed), []byte(a.claimCode)) == 1
}

func (a *consoleAuth) replace(password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(a.path), ".console-password-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = writeFile(f, hash); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), a.path)
}

// change replaces the console password with next once current is shown to
// be right. The session that asked stays signed in; every other session
// ends.
func (a *consoleAuth) change(current, next, keep string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.managed {
		return errors.New("the console password is set by the deployment")
	}
	if len([]rune(next)) < minPassword {
		return errShort
	}
	// counted against the session that asks, not against sign-in
	now, who := a.now(), "session "+keep
	if a.limited(who, now) {
		return errRateLimited
	}
	hash, err := a.readHash()
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(current)) != nil {
		a.failed(who, now)
		return control.ErrWrongConsolePassword
	}
	delete(a.failures, who)
	if err := a.replace(next); err != nil {
		return err
	}
	for token := range a.sessions {
		if token != keep {
			delete(a.sessions, token)
		}
	}
	return nil
}

func (a *consoleAuth) readHash() ([]byte, error) {
	if a.volatileHash != nil {
		return a.volatileHash, nil
	}
	return os.ReadFile(a.path)
}
func (a *consoleAuth) unsavedSeed(seed string, err error) error {
	if !storage.Full(err) {
		return err
	}
	hash, hashErr := bcrypt.GenerateFromPassword([]byte(seed), bcrypt.DefaultCost)
	if hashErr != nil {
		return hashErr
	}
	a.volatileHash = hash
	log.Printf("console: data volume full; deployment password kept in memory; continuing to serve; free space or enlarge the volume: %v", err)
	return nil
}
func (a *consoleAuth) claimed() (bool, error) {
	if a.volatileHash != nil {
		return true, nil
	}
	_, err := os.Stat(a.path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (a *consoleAuth) claim(password string) error {
	if password == "" {
		return errCredentials
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(a.path), ".console-password-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = writeFile(f, hash); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Link(f.Name(), a.path); errors.Is(err, os.ErrExist) {
		return errClaimed
	} else if err != nil {
		return err
	}
	return nil
}

// limited forgets wrong passwords older than a minute, then reports whether
// client has sent too many since, or everyone together has. a.mu is held.
func (a *consoleAuth) limited(client string, now time.Time) bool {
	all := 0
	for who, times := range a.failures {
		recent := times[:0]
		for _, t := range times {
			if now.Sub(t) < time.Minute {
				recent = append(recent, t)
			}
		}
		if len(recent) == 0 {
			delete(a.failures, who)
			continue
		}
		a.failures[who] = recent
		all += len(recent)
	}
	return len(a.failures[client]) >= perClientFailures || all >= allFailures
}

// failed counts a wrong password against client. a.mu is held.
func (a *consoleAuth) failed(client string, now time.Time) {
	if a.failures == nil {
		a.failures = map[string][]time.Time{}
	}
	a.failures[client] = append(a.failures[client], now)
}

func (a *consoleAuth) login(password string) (string, error) { return a.loginFrom("", password) }

// loginFrom signs in the client at an address. Wrong passwords are counted
// against that address, so one client guessing does not keep another out.
func (a *consoleAuth) loginFrom(client, password string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := a.now()
	if a.limited(client, now) {
		return "", errRateLimited
	}
	hash, err := a.readHash()
	if err != nil {
		return "", err
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil {
		a.failed(client, now)
		return "", errCredentials
	}
	delete(a.failures, client)
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	a.sessions[token] = consoleSession{started: now, active: now}
	return token, nil
}

// clientAddr is the address a request came from, without its port. It is
// the connection's own address: a forwarding header is the sender's to
// write, so it is not believed.
func clientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *consoleAuth) valid(token string, activity bool) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	session, ok := a.sessions[token]
	if !ok {
		return false
	}
	now := a.now()
	if now.Sub(session.active) >= idleTimeout || now.Sub(session.started) >= sessionLifetime {
		delete(a.sessions, token)
		return false
	}
	if activity {
		session.active = now
		a.sessions[token] = session
	}
	return true
}

func (a *consoleAuth) logout(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, token)
}

// protectConsole exposes authentication operations and protects the console API.
// The host and origin guard must wrap this handler as well as its child.
func (a *consoleAuth) protectConsole(next http.Handler, secureProxy ...bool) http.Handler {
	forceSecure := len(secureProxy) > 0 && secureProxy[0]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		path := r.URL.Path
		activity := r.Method != http.MethodGet || r.Header.Get(pollHeader) == ""
		if path == "/api/auth/status" && r.Method == http.MethodGet {
			claimed, err := a.claimed()
			if err != nil {
				http.Error(w, "console authentication unavailable", http.StatusInternalServerError)
				return
			}
			authenticated := false
			if cookie, err := r.Cookie(sessionCookie); err == nil {
				authenticated = a.valid(cookie.Value, activity)
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]bool{"claimed": claimed, "authenticated": authenticated, "managed": a.managed,
				"claimCode":     !claimed && a.claimCode != "",
				"accountNeeded": a.accountNeeded != nil && a.accountNeeded()})
			return
		}
		if (path == "/api/auth/claim" || path == "/api/auth/login") && r.Method == http.MethodPost {
			var input struct {
				Password string `json:"password"`
				Code     string `json:"code"`
			}
			if err := oneJSON(http.MaxBytesReader(w, r.Body, 4096), &input); err != nil {
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if path == "/api/auth/claim" {
				// a claimed console is refused first: hashing a password
				// costs work that anyone could ask for
				err := errShort
				if claimed, statErr := a.claimed(); statErr != nil {
					err = statErr
				} else if claimed {
					err = errClaimed
				} else if a.claimCode != "" && !a.rightClaimCode(input.Code) {
					http.Error(w, "claim code required", http.StatusForbidden)
					return
				} else if len([]rune(input.Password)) >= minPassword {
					err = a.claim(input.Password)
				}
				if err != nil {
					status := http.StatusInternalServerError
					if errors.Is(err, errClaimed) {
						status = http.StatusConflict
					} else if errors.Is(err, errCredentials) || errors.Is(err, errShort) || errors.Is(err, bcrypt.ErrPasswordTooLong) {
						status = http.StatusBadRequest
					}
					http.Error(w, "unable to claim console", status)
					return
				}
			}
			token, err := a.loginFrom(clientAddr(r), input.Password)
			if err != nil {
				status := http.StatusUnauthorized
				if errors.Is(err, errRateLimited) {
					status = http.StatusTooManyRequests
				}
				http.Error(w, "unable to sign in", status)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: token, Path: "/", HttpOnly: true, Secure: r.TLS != nil || forceSecure, SameSite: http.SameSiteStrictMode})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		cookie, err := r.Cookie(sessionCookie)
		authed := err == nil && a.valid(cookie.Value, activity)
		if r.Method == http.MethodGet && (path == "/auth.js" || path == "/app.css" || path == "/lattice/tokens.css" || path == "/lattice/lattice.css") {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet && (path == "/claim" || path == "/login") {
			if authed {
				http.Redirect(w, r, "/", http.StatusSeeOther)
				return
			}
			claimed, err := a.claimed()
			if err != nil {
				http.Error(w, "console authentication unavailable", http.StatusInternalServerError)
				return
			}
			if claimed && path == "/claim" {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
			if !claimed && path == "/login" {
				http.Redirect(w, r, "/claim", http.StatusSeeOther)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if !authed {
			if strings.HasPrefix(path, "/api/") || r.Method != http.MethodGet {
				http.Error(w, "sign in required", http.StatusUnauthorized)
				return
			}
			claimed, err := a.claimed()
			if err != nil {
				http.Error(w, "console authentication unavailable", http.StatusInternalServerError)
				return
			}
			if claimed {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			} else {
				http.Redirect(w, r, "/claim", http.StatusSeeOther)
			}
			return
		}
		if path == "/api/auth/logout" && r.Method == http.MethodPost {
			a.logout(cookie.Value)
			http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/", HttpOnly: true, Secure: r.TLS != nil || forceSecure, SameSite: http.SameSiteStrictMode, MaxAge: -1})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
