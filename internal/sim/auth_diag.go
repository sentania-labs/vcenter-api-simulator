package sim

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// A storage call refused with NotAuthenticated prints one line on stdout that
// says why. A client that sends a session the server does not accept looks the
// same from outside as one that sends none, and the request log hides the
// header. The line holds no value from the request: the length of the session
// text, whether it is wrapped in double quotes, and the names of the header
// elements.
var (
	authDiagMu  sync.Mutex
	authDiagOut io.Writer = os.Stdout
)

type storageRefusal struct {
	Event          string    `json:"event"`
	Time           time.Time `json:"time"`
	Path           string    `json:"path"`
	Operation      string    `json:"operation"`
	Reason         string    `json:"reason"`
	ValueLength    int       `json:"valueLength"`
	ValueQuoted    bool      `json:"valueQuoted"`
	HeaderElements []string  `json:"headerElements"`
	// SessionElementNamespace is vim25, other or none: whether a
	// vcSessionCookie element is there, and whether in the vim25 namespace.
	// No namespace is printed.
	SessionElementNamespace string `json:"sessionElementNamespace"`
}

// diagElements are the header elements a name is printed for. A client
// chooses the other names, and a name must never be logged.
var diagElements = map[string]bool{"vcSessionCookie": true, "Security": true, "operationID": true}

const maxDiagElements = 8

func (h *handler) logStorageRefusal(path, op string, body []byte) {
	hdr := readStorageHeader(body)
	line := storageRefusal{
		Event: "storage-auth-refused", Time: time.Now().UTC(), Path: path, Operation: op,
		ValueLength: len(hdr.value), HeaderElements: []string{}, SessionElementNamespace: hdr.sessionNS,
	}
	line.ValueQuoted = len(hdr.value) >= 2 && strings.HasPrefix(hdr.value, `"`) && strings.HasSuffix(hdr.value, `"`)
	for _, name := range hdr.elements {
		if len(line.HeaderElements) == maxDiagElements {
			break
		}
		if !diagElements[name] {
			name = "other"
		}
		line.HeaderElements = append(line.HeaderElements, name)
	}
	switch {
	case !hdr.hasHeader:
		line.Reason = "no-header"
	case !hdr.hasSession:
		line.Reason = "no-session-element"
	case hdr.key == "":
		line.Reason = "empty-value"
	default:
		line.Reason = h.sessionState(hdr.key)
		if line.Reason == "" {
			// the session was live a moment ago and is gone now
			line.Reason = "unknown-session"
		}
	}
	b, err := json.Marshal(line)
	if err != nil {
		return
	}
	authDiagMu.Lock()
	defer authDiagMu.Unlock()
	_, _ = authDiagOut.Write(append(b, '\n'))
}
