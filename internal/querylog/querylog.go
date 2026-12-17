// Package querylog captures client requests without recording credentials.
package querylog

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const maxBody = 32 << 20
const maxRecordedBody = 64 << 10

type record struct {
	Time                time.Time `json:"time"`
	Path                string    `json:"path"`
	Method              string    `json:"method"`
	Operation           string    `json:"operation,omitempty"`
	ObjectType          string    `json:"objectType,omitempty"`
	Properties          []string  `json:"properties,omitempty"`
	Request             string    `json:"request,omitempty"`
	RequestTruncated    bool      `json:"requestTruncated,omitempty"`
	PropertiesTruncated bool      `json:"propertiesTruncated,omitempty"`
	PathTruncated       bool      `json:"pathTruncated,omitempty"`
	Fault               string    `json:"fault,omitempty"`
	Unanswered          bool      `json:"unanswered,omitempty"`
	Client              string    `json:"client,omitempty"`
	Agent               string    `json:"agent,omitempty"`
	Status              int       `json:"status"`
	Bytes               int       `json:"bytes"`
	DurationMS          float64   `json:"durationMs"`
	// SessionTag names the session of a request on /sdk, /pbm or /sms/sdk
	// (see sessionTags); it is absent for other paths and empty when the
	// request carries no session.
	SessionTag     *string  `json:"sessionTag,omitempty"`
	TerminatedTags []string `json:"terminatedTags,omitempty"`
}

type response struct {
	http.ResponseWriter
	status, bytes int
	head          []byte
}

func (w *response) WriteHeader(n int) {
	if w.status == 0 {
		w.status = n
		w.ResponseWriter.WriteHeader(n)
	}
}
func (w *response) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if len(w.head) < 256<<10 {
		w.head = append(w.head, b[:min(len(b), (256<<10)-len(w.head))]...)
	}
	n, e := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, e
}
func (w *response) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

type logger struct {
	next http.Handler
	mu   sync.Mutex
	enc  *json.Encoder
}

// Wrap writes a redacted JSON line for every request, including missing paths.
func Wrap(next http.Handler, dst io.Writer) http.Handler {
	return &logger{next: next, enc: json.NewEncoder(dst)}
}
func (l *logger) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	serve(w, r, l.next, nil, func(rec record) { l.mu.Lock(); defer l.mu.Unlock(); _ = l.enc.Encode(rec) })
}
func serve(w http.ResponseWriter, r *http.Request, next http.Handler, enabled func() bool, save func(record)) {
	if enabled != nil && !enabled() {
		next.ServeHTTP(w, r)
		return
	}
	start := time.Now()
	rw := &response{ResponseWriter: w}
	rec := record{Time: start.UTC(), Path: r.URL.Path, Method: r.Method}
	var body []byte
	verdict := &noted{}
	r = r.WithContext(context.WithValue(r.Context(), notedKey{}, verdict))
	defer func() {
		if rw.status == 0 {
			rw.status = http.StatusOK
		}
		rec.Status = rw.status
		rec.Bytes = rw.bytes
		rec.DurationMS = float64(time.Since(start)) / float64(time.Millisecond)
		rec.Fault = fault(rw.head)
		if tag, terminated, ok := sessionTags(r, rec.Operation, body, rw.Header()); ok {
			rec.SessionTag, rec.TerminatedTags = &tag, terminated
		}
		rec.Unanswered = rw.status == 404 || rw.status == 405 || isUnansweredFault(rec.Fault) || (rw.status >= 500 && rec.Fault == "")
		if Unrecognised(rec.Fault) {
			rec.Request, rec.Properties = Shape(rec.Request), nil
		}
		if verdict.set {
			// the handler knows why it answered as it did: a refused sign-in,
			// a deliberate refusal and a switched-on fault are not unanswered
			rec.Unanswered, rec.Client, rec.Agent = verdict.unanswered, verdict.client, verdict.agent
		}
		save(rec)
	}()
	if r.Body != nil {
		data, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
		if err != nil {
			http.Error(rw, "cannot read request body", http.StatusBadRequest)
			return
		}
		if len(data) > maxBody {
			http.Error(rw, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		body = data
		rec.Operation, rec.ObjectType, rec.Properties, rec.Request = inspect(data)
		key := sessionKey(r)
		rec.ObjectType, rec.Request = hideSession(rec.ObjectType, key), hideSession(rec.Request, key)
		for i, p := range rec.Properties {
			rec.Properties[i] = hideSession(p, key)
		}
	}
	next.ServeHTTP(rw, r)
}

var sensitiveWords = []string{"password", "passwd", "secret", "token", "cookie", "ticket", "credential", "authorization", "session", "hash", "assertion", "privatekey", "licensekey", "signedentitlement", "ssltrust", "user", "ownerid", "principal"}

type notedKey struct{}

type noted struct {
	set, unanswered bool
	client, agent   string
}

// Note tells the capture wrapped around a handler whether the request it is
// serving went unanswered (the simulator has no answer for it) and which
// tool sent it. Without a note the capture judges by status and fault alone.
// A handler that noted its own answer as answered keeps that verdict when a
// layer around it, which reads only status and fault, notes the request again.
func Note(r *http.Request, unanswered bool, client, agent string) {
	if v, ok := r.Context().Value(notedKey{}).(*noted); ok {
		if v.set && !v.unanswered {
			unanswered = false
		}
		v.set, v.unanswered, v.client, v.agent = true, unanswered, client, agent
	}
}

// captureWords are further words a credential-bearing name can hold. They
// are kept apart from sensitiveWords, which the debug log's scrubber shares.
var captureWords = []string{"pwd", "pass", "auth", "key"}

// sensitive recognizes credential-bearing elements and attributes regardless
// of case and namespace. Unknown or malformed bodies are omitted entirely.
//
// The bare names key and extensionKey are not taken for credentials: they
// are what names an option, a device or an extension, and the request
// would say nothing without them. What is set under a key is another
// element (see optionValue).
func sensitive(s string) bool {
	s = strings.ToLower(s)
	for _, word := range sensitiveWords {
		if strings.Contains(s, word) {
			return true
		}
	}
	if s == "key" || s == "extensionkey" {
		return false
	}
	for _, word := range captureWords {
		if strings.Contains(s, word) {
			return true
		}
	}
	return false
}

// Unrecognised reports a fault that says the simulator did not know the
// operation at all. Of such a request only the shape is kept (see Shape).
//
// A request to a path that is not served (a 404) is not counted: the
// operation in it is read all the same, and what a tool asks of a service
// the simulator lacks is what the unanswered list is for.
func Unrecognised(fault string) bool {
	return fault == "MethodNotFound" || fault == "InvalidRequest"
}

// Shape reduces a request body to its elements: their names, in order and
// nested as they were, with no attribute and no text. It is what is kept of
// an operation the simulator does not know, whose elements cannot be told
// apart by name into those that carry a secret and those that do not.
func Shape(body string) string {
	d := xml.NewDecoder(strings.NewReader(body))
	d.Strict = false
	var out strings.Builder
	name := func(n xml.Name) string {
		if n.Space != "" {
			return n.Space + ":" + n.Local
		}
		return n.Local
	}
	for {
		tok, err := d.RawToken()
		if err != nil {
			return out.String()
		}
		switch t := tok.(type) {
		case xml.StartElement:
			out.WriteString("<" + name(t.Name) + ">")
		case xml.EndElement:
			out.WriteString("</" + name(t.Name) + ">")
		}
	}
}
func inspect(data []byte) (op, target string, props []string, body string) {
	if len(data) == 0 {
		return
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	var spans [][2]int64
	var depth int
	inBody := false
	opDepth := 0
	propDepth := 0
	var current string
	isSOAP := false
	sessionOp := false
	sessionTarget := false
	extraDepth := 0
	for {
		before := d.InputOffset()
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return op, target, props, ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			if t.Name.Local == "Envelope" {
				isSOAP = true
			}
			if t.Name.Local == "Body" {
				inBody = true
				continue
			}
			isOp := false
			if inBody && op == "" {
				op = t.Name.Local
				opDepth = depth
				isOp = true
				// an operation whose own name is a sensitive word is about
				// credentials or an account: none of its body is kept
				sessionOp = sensitive(op) || strings.Contains(strings.ToLower(op), "login")
			}
			if inBody && t.Name.Local == "propSet" {
				propDepth = depth
			}
			if inBody && t.Name.Local == "extraConfig" && extraDepth == 0 {
				extraDepth = depth
			}
			if inBody && t.Name.Local == "_this" {
				for _, a := range t.Attr {
					if a.Name.Local == "type" {
						target = a.Value
						if a.Value == "SessionManager" {
							sessionTarget = true
						}
					}
				}
			}
			// the value of an option being set: of a vCenter or host setting,
			// or of a virtual machine's extra configuration
			optionValue := t.Name.Local == "value" && (op == "UpdateOptions" || extraDepth > 0)
			redact := t.Name.Local == "Header" || (sensitive(t.Name.Local) && !isOp) || optionValue
			for _, a := range t.Attr {
				if sensitive(a.Name.Local) || (a.Name.Local == "type" && sensitive(a.Value)) {
					redact = true
				}
			}
			if redact {
				if err := d.Skip(); err != nil {
					return op, target, props, ""
				}
				spans = append(spans, [2]int64{before, d.InputOffset()})
				depth--
				continue
			}
			current = t.Name.Local
		case xml.CharData:
			if inBody && current == "type" && propDepth > 0 {
				if v := strings.TrimSpace(string(t)); v != "" {
					target = v
				}
			}
			if inBody && (current == "pathSet" || (op == "Fetch" && current == "prop") || ((op == "QueryOptions" || op == "FindExtension") && (current == "name" || current == "extensionKey"))) {
				v := strings.TrimSpace(string(t))
				if v != "" {
					props = append(props, v)
				}
			}
		case xml.EndElement:
			if depth == propDepth {
				propDepth = 0
			}
			if depth == extraDepth {
				extraDepth = 0
			}
			if depth == opDepth {
				inBody = false
			}
			depth--
			current = ""
		}
	}
	if !isSOAP || op == "" || sessionTarget || sessionOp {
		return op, target, props, ""
	}
	var out bytes.Buffer
	at := int64(0)
	for _, s := range spans {
		out.Write(data[at:s[0]])
		out.WriteString("<redacted/>")
		at = s[1]
	}
	out.Write(data[at:])
	return op, target, props, hideSession(out.String(), "")
}

// Redact returns a safe SOAP request body, or an empty string when the body
// cannot be parsed safely or belongs to a session operation.
func Redact(data []byte) string { _, _, _, body := inspect(data); return body }

// RedactRequest is Redact for the body of r, which also loses the key of
// the session r is made in wherever else the body carries it.
func RedactRequest(r *http.Request, data []byte) string {
	return hideSession(Redact(data), sessionKey(r))
}

// A reference to an object that belongs to a session (a property collector
// or a view the session created) is written "session[<key>]<id>", and the
// key is the value of the session cookie. The reference is kept without it.
var sessionRef = regexp.MustCompile(`session\[[^\]<]*\]`)

const hiddenSession = "session[redacted]"

// minSessionKey is the shortest cookie value taken for a session key: a
// shorter one is nothing a server issued, and removing it would only eat
// the text around it.
const minSessionKey = 8

// sessionKey is the key of the session a request is made in.
func sessionKey(r *http.Request) string {
	if c, err := r.Cookie(sessionCookie); err == nil && len(c.Value) >= minSessionKey {
		return c.Value
	}
	return ""
}

// hideSession removes session keys from text that is about to be kept: the
// key part of every session reference, and key itself (when there is one)
// wherever else it stands, such as in a reference whose brackets were
// written as character references.
func hideSession(s, key string) string {
	if strings.Contains(s, "session[") {
		s = sessionRef.ReplaceAllLiteralString(s, hiddenSession)
	}
	if key != "" && strings.Contains(s, key) {
		s = strings.ReplaceAll(s, key, "redacted")
	}
	return s
}

func isUnansweredFault(f string) bool {
	switch f {
	case "NotAuthenticated", "MethodNotFound", "InvalidRequest", "NotSupported", "InvalidProperty", "ManagedObjectNotFound":
		return true
	}
	return false
}
func fault(data []byte) string {
	d := xml.NewDecoder(bytes.NewReader(data))
	inDetail := false
	for {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if t.Name.Local == "detail" {
				inDetail = true
				continue
			}
			name := strings.TrimSuffix(t.Name.Local, "Fault")
			for _, a := range t.Attr {
				if a.Name.Local == "type" {
					name = a.Value
					if i := strings.LastIndex(name, ":"); i >= 0 {
						name = name[i+1:]
					}
					name = strings.TrimSuffix(name, "Fault")
					if isUnansweredFault(name) {
						return name
					}
				}
			}
			if inDetail || isUnansweredFault(name) {
				return name
			}
		case xml.EndElement:
			if t.Name.Local == "detail" {
				inDetail = false
			}
		}
	}
	return ""
}
