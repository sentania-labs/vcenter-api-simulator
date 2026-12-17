package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"path"
	"strings"
	"time"
)

// MaxRequestBody is the largest request body the API listener reads. The
// largest request the test suite sends is 330 kB and the captured requests
// are under 2 kB; a performance query or property spec over the large
// inventory is of the same order. Four MiB leaves an order of magnitude.
const MaxRequestBody = 4 << 20

// MaxBodiesInFlight is the most request-body bytes the API listener holds at
// once, across every request in flight: a request takes its share before its
// body is read (its declared length, or MaxRequestBody until it has been read
// when the length is not declared) and keeps it until it is answered. A body
// byte costs about sixteen live heap bytes by the time vcsim has decoded it,
// and the collector lets the heap reach twice what is live, so this keeps the
// process under about 250 MiB however many clients send at once (measured
// with 40 to 200 clients sending bodies just under MaxRequestBody). It still holds about fifty of the
// largest request a client sends (330 kB), and a long WaitForUpdatesEx holds
// only its own few hundred bytes.
const MaxBodiesInFlight = 16 << 20

// budgetWait is how long a request waits for its share of MaxBodiesInFlight
// before it is answered 503.
var budgetWait = 30 * time.Second

// MaxRequestDepth is the deepest element or value nesting the API listener
// accepts in a request body. Captured and tested requests nest at most 10
// deep (a PBM content read); a property spec with inline traversals adds a
// few levels per hop.
const MaxRequestDepth = 64

// APIPath reports whether the API listener serves p: the vSphere SOAP and
// REST services, the vSAN, lookup, sign-on, token, license, storage policy
// and storage provider services, the WCP probe and the health checks. Every
// other path, including vcsim's own file, NFC, guest file and /about routes,
// is not found. A path that is not in clean form (., .., //) is not served.
func APIPath(p string) bool {
	if p == "" || p[0] != '/' {
		return false
	}
	clean := path.Clean(p)
	if clean != p && clean+"/" != p {
		return false
	}
	switch clean {
	case "/", "/healthz", "/readyz", "/stats", "/wcp", "/api", "/rest", "/pbm", "/ls", "/lookupservice", "/sms", "/sts", "/sso-adminserver", "/sdk", "/vsanHealth":
		return true
	}
	for _, prefix := range []string{"/sdk/", "/vsanHealth/", "/api/", "/rest/", "/ls/", "/lookupservice/", "/sso-adminserver/", "/sts/", "/sms/"} {
		if strings.HasPrefix(clean+"/", prefix) {
			return true
		}
	}
	return false
}

// Guard is the API listener's first handler. It answers 404 for a path
// APIPath does not serve, so nothing behind it sees one; refuses a body over
// MaxRequestBody with 413 without reading past the limit; refuses a body
// nested deeper than MaxRequestDepth with 400 before anything parses it; and
// reads the body once, so the layers behind it share one copy (Body).
func Guard(next http.Handler) http.Handler {
	inFlight := newBudget(MaxBodiesInFlight)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !APIPath(r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		if r.ContentLength > MaxRequestBody {
			tooLarge(w)
			return
		}
		share := r.ContentLength
		if share < 0 {
			share = MaxRequestBody
		}
		ctx, cancel := context.WithTimeout(r.Context(), budgetWait)
		err := inFlight.acquire(ctx, share)
		cancel()
		if err != nil {
			w.Header().Set("Retry-After", "5")
			http.Error(w, "too many request bodies in flight", http.StatusServiceUnavailable)
			return
		}
		defer func() { inFlight.release(share) }()
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBody))
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				tooLarge(w)
				return
			}
			http.Error(w, "cannot read request body", http.StatusBadRequest)
			return
		}
		if extra := share - int64(len(data)); extra > 0 {
			inFlight.release(extra)
			share = int64(len(data))
		}
		if tooDeep(data, MaxRequestDepth) {
			http.Error(w, "request body is nested too deeply", http.StatusBadRequest)
			return
		}
		SetBody(r, data)
		next.ServeHTTP(w, r)
	})
}

func tooLarge(w http.ResponseWriter) {
	w.Header().Set("Connection", "close")
	http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
}

// body is a request body Guard has read: Body hands its bytes on without a
// copy.
type body struct {
	*bytes.Reader
	data []byte
}

func (*body) Close() error { return nil }

// ErrBodyTooLarge is Body's answer for a body over MaxRequestBody.
var ErrBodyTooLarge = errors.New("request body too large")

// Body returns the request body and leaves r.Body readable from the start.
// A body Guard read is returned without being read again; any other is read
// up to MaxRequestBody (ErrBodyTooLarge past it) and replaced by one Body
// can hand on the same way.
func Body(r *http.Request) ([]byte, error) {
	if b, ok := r.Body.(*body); ok {
		_, _ = b.Seek(0, io.SeekStart)
		return b.data, nil
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, MaxRequestBody+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRequestBody {
		return nil, ErrBodyTooLarge
	}
	SetBody(r, data)
	return data, nil
}

// BodyError answers a request whose body Body could not read: 413 for one
// over MaxRequestBody, 400 otherwise.
func BodyError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrBodyTooLarge) {
		tooLarge(w)
		return
	}
	http.Error(w, err.Error(), http.StatusBadRequest)
}

// SetBody makes data the request body, readable from the start and handed
// on by Body without a copy.
func SetBody(r *http.Request, data []byte) {
	r.Body = &body{Reader: bytes.NewReader(data), data: data}
}

// tooDeep reports whether an XML or JSON body nests deeper than limit. It
// tokenizes without building anything and stops at the first level past
// the limit; a body that is neither, or does not tokenize, is left for the
// handler to refuse.
func tooDeep(data []byte, limit int) bool {
	trimmed := bytes.TrimLeft(data, " \t\r\n\ufeff")
	if len(trimmed) == 0 {
		return false
	}
	switch trimmed[0] {
	case '<':
		d := xml.NewDecoder(bytes.NewReader(trimmed))
		d.Strict = false
		depth := 0
		for {
			tok, err := d.RawToken()
			if err != nil {
				return false
			}
			switch tok.(type) {
			case xml.StartElement:
				if depth++; depth > limit {
					return true
				}
			case xml.EndElement:
				// an end with no start is not XML any parser here accepts
				if depth--; depth < 0 {
					return true
				}
			}
		}
	case '{', '[':
		d := json.NewDecoder(bytes.NewReader(trimmed))
		depth := 0
		for {
			tok, err := d.Token()
			if err != nil {
				return false
			}
			if delim, ok := tok.(json.Delim); ok {
				switch delim {
				case '{', '[':
					if depth++; depth > limit {
						return true
					}
				default:
					if depth--; depth < 0 {
						return true
					}
				}
			}
		}
	}
	return false
}
