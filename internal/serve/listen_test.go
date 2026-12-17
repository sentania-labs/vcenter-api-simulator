package serve

import (
	"bufio"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// A client cannot hold a connection by sending a body a few bytes at a time,
// or by keeping it open and asking for nothing: the request is cut off after
// the read timeout and an idle connection is closed after the idle timeout.
// A request that was read in time is answered however long its answer takes,
// as a parked WaitForUpdatesEx needs, over HTTP/1.1 and HTTP/2.
func TestListenerTimesOutSlowAndIdleClients(t *testing.T) {
	oldRead, oldIdle := readTimeout, idleTimeout
	readTimeout, idleTimeout = 300*time.Millisecond, 300*time.Millisecond
	defer func() { readTimeout, idleTimeout = oldRead, oldIdle }()
	cert, err := LoadOrCreateCertificate(t.TempDir(), []string{"localhost", "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	bodyRead := make(chan error, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		bodyRead <- err
		if r.URL.Path == "/long" {
			// three read timeouts: the answer of a long poll
			time.Sleep(900 * time.Millisecond)
			if r.Context().Err() != nil {
				http.Error(w, "the request was cancelled while it was being answered", http.StatusInternalServerError)
				return
			}
		}
		_, _ = io.WriteString(w, "ok")
	})
	l, err := Listen([]string{"127.0.0.1:0"}, handler, cert)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	dial := func() *tls.Conn {
		t.Helper()
		conn, err := tls.Dial("tcp", l.Addrs[0], &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // a test listener
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}

	// a body that never arrives in full
	slow := dial()
	if _, err := io.WriteString(slow, "POST / HTTP/1.1\r\nHost: localhost\r\nContent-Length: 1000\r\n\r\nabc"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-bodyRead:
		if err == nil {
			t.Error("a body that was never sent in full was read without an error")
		}
	case <-time.After(2 * time.Second):
		t.Error("the server was still waiting for the rest of a body after 2s")
	}

	// a long answer, then nothing more on the same connection
	conn := dial()
	if _, err := io.WriteString(conn, "POST /long HTTP/1.1\r\nHost: localhost\r\nContent-Length: 3\r\n\r\nabc"); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	res, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatalf("long answer: %v", err)
	}
	answer, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK || string(answer) != "ok" {
		t.Errorf("long answer: %d %q", res.StatusCode, answer)
	}
	<-bodyRead
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	// the server closing it reads as the end of the stream, not as our deadline
	if _, err := reader.ReadByte(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("an idle connection was still open after 2s: %v", err)
	}

	// the same long answer over HTTP/2
	h2 := &http.Client{Transport: &http.Transport{ForceAttemptHTTP2: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // a test listener
	defer h2.CloseIdleConnections()
	res, err = h2.Post("https://"+l.Addrs[0]+"/long", "text/plain", strings.NewReader("abc"))
	if err != nil {
		t.Fatalf("long answer over HTTP/2: %v", err)
	}
	answer, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.ProtoMajor != 2 || res.StatusCode != http.StatusOK || string(answer) != "ok" {
		t.Errorf("long answer over HTTP/2: %s %d %q", res.Proto, res.StatusCode, answer)
	}
}
