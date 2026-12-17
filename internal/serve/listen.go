package serve

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// How long a client may take to send a request, body included, and how long
// a connection may stay open with no request on it. An upload of a disk
// image fits in the first, and a tool that collects every five minutes keeps
// its connection under the second.
var readTimeout, idleTimeout = 10 * time.Minute, 10 * time.Minute

// NewServer is a server with the time limits every listener of the simulator
// has. None of them limits how long an answer takes: a parked
// WaitForUpdatesEx is answered whenever it is.
func NewServer(handler http.Handler) *http.Server {
	srv := &http.Server{Handler: handler}
	Limit(srv)
	return srv
}

// Limit gives srv the time limits every listener of the simulator has, vcsim's
// loopback listener included. A body on the API listeners also has Guard's
// bodyReadTimeout, far shorter.
func Limit(srv *http.Server) {
	srv.ReadHeaderTimeout, srv.ReadTimeout, srv.IdleTimeout = 30*time.Second, readTimeout, idleTimeout
}

// Listeners serves one handler on several TLS addresses.
type Listeners struct {
	servers []*http.Server
	Addrs   []string
}

// Listen binds every address and starts serving. Binding is synchronous so a
// port in use is reported before the simulator claims to be up. Each
// handshake takes the certificate from cert, so a rotated pair is served
// without a restart.
func Listen(addrs []string, handler http.Handler, cert *Certificate) (*Listeners, error) {
	l := &Listeners{}
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			l.Close()
			return nil, fmt.Errorf("listen %s: %w", addr, err)
		}
		srv := NewServer(handler)
		srv.TLSConfig = &tls.Config{GetCertificate: cert.GetCertificate, MinVersion: tls.VersionTLS12}
		l.servers = append(l.servers, srv)
		l.Addrs = append(l.Addrs, ln.Addr().String())
		go func() {
			if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				fmt.Println("serve:", err)
			}
		}()
	}
	return l, nil
}

// Close shuts the listeners down.
func (l *Listeners) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, s := range l.servers {
		_ = s.Shutdown(ctx)
	}
}
