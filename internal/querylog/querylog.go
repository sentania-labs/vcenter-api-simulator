// Package querylog captures client requests without recording credentials.
package querylog

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	listener "github.com/sentania/vcenter-api-simulator/internal/serve"
)

const maxBody = listener.MaxRequestBody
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
			// the object's type is read from an attribute, and goes with
			// the others
			rec.Request, rec.Properties, rec.ObjectType = Shape(rec.Request), nil, ""
		}
		if verdict.set {
			// the handler knows why it answered as it did: a refused sign-in,
			// a deliberate refusal and a switched-on fault are not unanswered
			rec.Unanswered, rec.Client, rec.Agent = verdict.unanswered, verdict.client, verdict.agent
		}
		save(rec)
	}()
	if r.Body != nil {
		data, err := listener.Body(r)
		if errors.Is(err, listener.ErrBodyTooLarge) {
			http.Error(rw, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		if err != nil {
			http.Error(rw, "cannot read request body", http.StatusBadRequest)
			return
		}
		body = data
		key := sessionKey(r)
		rec.Operation, rec.ObjectType, rec.Properties, rec.Request = inspect(data, key)
		rec.ObjectType = hideRead(rec.ObjectType, key)
		for i, p := range rec.Properties {
			rec.Properties[i] = hideRead(p, key)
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

// inspect reads a request body: the operation, the type of the object it is
// sent to, the properties it asks for, and the body as it may be kept. key
// is the key of the session the request is made in, or empty; the body is
// returned without it. The properties and the type are returned as read.
func inspect(data []byte, key string) (op, target string, props []string, body string) {
	if len(data) == 0 {
		return
	}
	d := xml.NewDecoder(bytes.NewReader(data))
	var spans [][2]int64
	var depth int
	inBody := false
	opDepth := 0
	propDepth := 0
	// open are the elements being read, innermost last, each with its own
	// text as far as it was read. The text of one element can come in
	// pieces (around a comment, a CDATA section or an element inside it)
	// which a reader puts together, so it is judged whole, when it ends.
	type element struct {
		name string
		text strings.Builder
	}
	var open []*element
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
			open = append(open, &element{name: t.Name.Local})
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
				open = open[:len(open)-1]
				continue
			}
		case xml.CharData:
			if len(open) > 0 && inBody {
				switch open[len(open)-1].name {
				case "type", "pathSet", "prop", "name", "extensionKey":
					open[len(open)-1].text.Write(t)
				}
			}
		case xml.EndElement:
			if len(open) > 0 {
				current, v := open[len(open)-1].name, strings.TrimSpace(open[len(open)-1].text.String())
				open = open[:len(open)-1]
				if inBody && v != "" && current == "type" && propDepth > 0 {
					target = v
				}
				if inBody && v != "" && (current == "pathSet" || (op == "Fetch" && current == "prop") || ((op == "QueryOptions" || op == "FindExtension") && (current == "name" || current == "extensionKey"))) {
					props = append(props, v)
				}
			}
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
	return op, target, props, hideSessionXML(out.String(), key)
}

// Redact returns a safe SOAP request body, or an empty string when the body
// cannot be parsed safely or belongs to a session operation.
func Redact(data []byte) string { _, _, _, body := inspect(data, ""); return body }

// RedactRequest is Redact for the body of r, which also loses the key of
// the session r is made in wherever else the body carries it.
func RedactRequest(r *http.Request, data []byte) string {
	_, _, _, body := inspect(data, sessionKey(r))
	return body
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

// hideSession removes session keys from text as it is written: the key
// part of every session reference, and key itself (when there is one)
// wherever else it stands. Text that is XML goes through hideSessionXML,
// which also finds a key that is not written out.
func hideSession(s, key string) string {
	if strings.Contains(s, "session[") {
		s = sessionRef.ReplaceAllLiteralString(s, hiddenSession)
	}
	if key != "" && strings.Contains(s, key) {
		s = strings.ReplaceAll(s, key, "redacted")
	}
	return s
}

// readRef is a session reference in text an XML reader has put together,
// where nothing is markup any more.
var readRef = regexp.MustCompile(`session\[[^\]]*\]`)

// hideRead is hideSession for text as an XML reader hands it over.
func hideRead(s, key string) string {
	if strings.Contains(s, "session[") {
		s = readRef.ReplaceAllLiteralString(s, hiddenSession)
	}
	if key != "" && strings.Contains(s, key) {
		s = strings.ReplaceAll(s, key, "redacted")
	}
	return s
}

// hideSessionXML removes session keys from an XML body that is about to be
// kept, judging by what a reader of the body gets and not by how it is
// written. A reference can be spelled so that no search of the text finds
// it: its brackets or any letter of the key as character references, or the
// key cut in two by a comment, a CDATA section or an element. A reader puts
// all of these together into the same reference, and the simulator takes it.
//
// So the text of each element is put together as a reader would, and each
// attribute's value is read; where either holds a session reference or key,
// it is written back plainly without the key. Everything else is kept to
// the letter. Text that is not XML is searched as it stands.
func hideSessionXML(s, key string) string {
	if !strings.ContainsAny(s, "<&") {
		return hideSession(s, key)
	}
	data := []byte(s)
	d := xml.NewDecoder(bytes.NewReader(data))
	d.Strict = false
	type edit struct {
		from, to int64
		with     string
	}
	// one element's own text: what it reads as, and where its pieces stand
	type element struct {
		text   strings.Builder
		pieces [][2]int64
	}
	var edits []edit
	open := []*element{{}} // the first is for text outside every element
	closeElement := func(e *element) {
		read := e.text.String()
		hidden := hideRead(read, key)
		if hidden == read {
			return
		}
		// the whole text goes where its first piece stood
		for i, p := range e.pieces {
			with := ""
			if i == 0 {
				with = escapeXML(hidden, false)
			}
			edits = append(edits, edit{p[0], p[1], with})
		}
	}
	name := func(n xml.Name) string {
		if n.Space != "" {
			return n.Space + ":" + n.Local
		}
		return n.Local
	}
	end := int64(len(data))
	tail := ""
	for {
		before := d.InputOffset()
		tok, err := d.RawToken()
		if err != nil {
			if err != io.EOF {
				// what cannot be read is not kept when the text is XML;
				// other text (JSON, a form) is searched as it stands
				end = before
				if trimmed := bytes.TrimLeft(data, " \t\r\n\xef\xbb\xbf"); len(trimmed) > 0 && trimmed[0] == '<' {
					tail = placeholder("unparsed", len(data)-int(before))
				} else {
					tail = string(data[before:])
				}
			}
			break
		}
		after := d.InputOffset()
		switch t := tok.(type) {
		case xml.StartElement:
			rewrite := false
			for _, a := range t.Attr {
				if hideRead(a.Value, key) != a.Value {
					rewrite = true
				}
			}
			if rewrite {
				var tag strings.Builder
				tag.WriteString("<" + name(t.Name))
				for _, a := range t.Attr {
					tag.WriteString(" " + name(a.Name) + `="` + escapeXML(hideRead(a.Value, key), true) + `"`)
				}
				if bytes.HasSuffix(data[before:after], []byte("/>")) {
					tag.WriteString("/")
				}
				tag.WriteString(">")
				edits = append(edits, edit{before, after, tag.String()})
			}
			open = append(open, &element{})
		case xml.EndElement:
			if len(open) > 1 {
				closeElement(open[len(open)-1])
				open = open[:len(open)-1]
			}
		case xml.CharData:
			e := open[len(open)-1]
			e.text.Write(t)
			e.pieces = append(e.pieces, [2]int64{before, after})
		}
	}
	for _, e := range open {
		closeElement(e)
	}
	if len(edits) == 0 && tail == "" && end == int64(len(data)) {
		return hideSession(s, key)
	}
	sort.Slice(edits, func(i, j int) bool { return edits[i].from < edits[j].from })
	var out strings.Builder
	at := int64(0)
	for _, e := range edits {
		out.Write(data[at:e.from])
		out.WriteString(e.with)
		at = e.to
	}
	out.Write(data[at:end])
	out.WriteString(tail)
	return hideSession(out.String(), key)
}

// escapeXML writes text so that an XML reader gets it back: as an element's
// text, or as an attribute's value between double quotes.
func escapeXML(s string, attr bool) string {
	pairs := []string{"&", "&amp;", "<", "&lt;", ">", "&gt;"}
	if attr {
		pairs = append(pairs, `"`, "&quot;", "\t", "&#9;", "\n", "&#10;", "\r", "&#13;")
	}
	return strings.NewReplacer(pairs...).Replace(s)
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
