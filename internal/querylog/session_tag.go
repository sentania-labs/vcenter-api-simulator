package querylog

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"github.com/vmware/govmomi/vim25/xml"
)

// A session tag names a session in the logs without giving its id away: the
// first 8 hex characters of HMAC-SHA256 over the id, keyed with tagKey. The
// key is made at process start and never written anywhere, so a tag cannot
// be turned back into an id and the same session has another tag in another
// process.

const maxTerminatedTags = 16

var tagKey = newTagKey()

func newTagKey() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("querylog: no randomness for the session tag key: " + err.Error())
	}
	return key
}

func tagWith(key []byte, id string) string {
	if id == "" {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil))[:8]
}

func sessionTag(id string) string { return tagWith(tagKey, id) }

const sessionCookie = "vmware_soap_session"

// sessionTags returns the tags a request on /sdk, /pbm or /sms/sdk is logged
// with, and ok false for any other path. tag is the session the request is
// made in: on /sdk the session cookie's, for a login the session its answer
// creates, and on /pbm and /sms/sdk the vcSessionCookie header element's.
// terminated are the sessions a TerminateSession names.
func sessionTags(r *http.Request, op string, body []byte, answer http.Header) (tag string, terminated []string, ok bool) {
	switch {
	case r.URL.Path == "/sdk" || strings.HasPrefix(r.URL.Path, "/sdk/"):
		if strings.HasPrefix(op, "Login") || op == "CloneSession" {
			return sessionTag(createdSession(answer)), nil, true
		}
		if c, err := r.Cookie(sessionCookie); err == nil {
			tag = sessionTag(c.Value)
		}
		if op == "TerminateSession" {
			for _, id := range sessionIDs(body) {
				terminated = append(terminated, sessionTag(id))
			}
		}
		return tag, terminated, true
	case r.URL.Path == "/pbm" || r.URL.Path == "/sms/sdk":
		return sessionTag(headerSession(body)), nil, true
	}
	return "", nil, false
}

// createdSession is the session cookie an answer sets.
func createdSession(answer http.Header) string {
	for _, c := range (&http.Response{Header: answer}).Cookies() {
		if c.Name == sessionCookie {
			return c.Value
		}
	}
	return ""
}

// sessionIDs are the sessionId parameters of the TerminateSession
// operation in the SOAP Body, at most maxTerminatedTags, as the decoder
// reads them: untrimmed, and none from the Header or nested deeper.
func sessionIDs(body []byte) []string {
	var ids []string
	d := xml.NewDecoder(bytes.NewReader(body))
	var path []string
	for len(ids) < maxTerminatedTags {
		tok, err := d.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.EndElement:
			if len(path) > 0 {
				path = path[:len(path)-1]
			}
		case xml.StartElement:
			if len(path) == 3 && path[0] == "Envelope" && path[1] == "Body" && path[2] == "TerminateSession" && t.Name.Local == "sessionId" {
				var v struct {
					Value string `xml:",chardata"`
				}
				if d.DecodeElement(&v, &t) != nil {
					return ids
				}
				ids = append(ids, v.Value)
				continue
			}
			path = append(path, t.Name.Local)
		}
	}
	return ids
}

// headerSession is the session id a storage service acts on.
func headerSession(body []byte) string { return ReadStorageHeader(body).Key }
