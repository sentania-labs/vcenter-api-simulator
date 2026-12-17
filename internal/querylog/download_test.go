package querylog

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stalled is a download's reader that takes the first write and then stops
// reading until it is let go.
type stalled struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *stalled) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.started) })
	<-s.release
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

// A download whose reader has stopped reading holds nothing the API needs:
// requests are still answered and captured while it waits, and what it then
// delivers is whole lines in the order they were written.
func TestStalledDownloadDoesNotBlockRequests(t *testing.T) {
	dir := t.TempDir()
	c, err := NewCapture(dir, "", Settings{Full: true}, nil, 0, Limits{MaxFileBytes: 3000, MaxFiles: 1000, MaxTotal: 10 << 20})
	if err != nil {
		t.Fatal(err)
	}
	h := c.Wrap(http.NotFoundHandler())
	send := func(n int) {
		for i := 0; i < n; i++ {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/sdk", strings.NewReader(soap(i%9))))
		}
	}
	// far more than the download hands over in one piece, so that it stalls
	// on its first piece with the active file still unread
	const before = 400
	send(before)
	if info, err := os.Stat(filepath.Join(dir, "query-log.jsonl")); len(archives(t, dir)) == 0 || err != nil || info.Size() == 0 {
		t.Fatalf("the test wants an archive and an active file with lines in it: %v", err)
	}
	dl := &stalled{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.WriteJSONL(dl, false) }()
	<-dl.started

	// with the download stalled: enough requests to rotate the active file
	// away under it, more than once
	served := make(chan struct{})
	go func() { send(30); _ = c.State(); close(served) }()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		close(dl.release)
		t.Fatal("requests wait for a download nobody is reading")
	}
	close(dl.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := dl.buf.String()
	if !strings.HasSuffix(got, "\n") {
		t.Fatalf("the download ends inside a line: %q", got[max(0, len(got)-80):])
	}
	lines := strings.Split(strings.TrimSpace(got), "\n")
	// the download is of the log as it stood when it began: every request
	// made before it, also those still in the active file when it rotated
	if len(lines) != before {
		t.Fatalf("%d lines, want those of the %d requests made before the download", len(lines), before)
	}
	var prev time.Time
	for i, line := range lines {
		var rec record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("line %d is not a record: %v: %.80s", i+1, err, line)
		}
		if rec.Time.Before(prev) {
			t.Fatalf("line %d is out of order", i+1)
		}
		prev = rec.Time
	}
	// a download made now has every request
	var all bytes.Buffer
	if err := c.WriteJSONL(&all, false); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(all.String(), "\n"); n != before+30 {
		t.Fatalf("%d lines after the stalled download, want %d", n, before+30)
	}
}

// Clearing the log while a download waits leaves the download what it was
// when it began: every line of the log as it stood, and nothing written
// afterwards mixed into it.
func TestDownloadEndsCleanlyWhenTheLogIsCleared(t *testing.T) {
	c, err := NewCapture(t.TempDir(), "", Settings{Full: true}, nil, 0, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	h := c.Wrap(http.NotFoundHandler())
	const before = 2000 // many times one 64 KiB read of the active file
	for i := 0; i < before; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/sdk", strings.NewReader(soap(i%9))))
	}
	dl := &stalled{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.WriteJSONL(dl, false) }()
	<-dl.started
	if err := c.Clear(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 400; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/later", strings.NewReader(soap(i%9))))
	}
	close(dl.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := dl.buf.String()
	if got == "" || !strings.HasSuffix(got, "\n") {
		t.Fatalf("the download ends inside a line: %q", got[max(0, len(got)-80):])
	}
	cleared := strings.Split(strings.TrimSpace(got), "\n")
	if len(cleared) != before {
		t.Fatalf("%d lines, want the %d the log held when the download began", len(cleared), before)
	}
	for i, line := range cleared {
		var rec record
		if err := json.Unmarshal([]byte(line), &rec); err != nil || rec.Path != "/sdk" {
			t.Fatalf("line %d is not one of the cleared log's records: %v: %.120s", i+1, err, line)
		}
	}
}

// A client that stops reading a download does not keep it open for ever:
// a write that makes no progress for downloadStall ends it.
func TestDownloadGivesUpOnAClientThatStopsReading(t *testing.T) {
	defer func(d time.Duration) { downloadStall = d }(downloadStall)
	downloadStall = 300 * time.Millisecond
	dir := t.TempDir()
	// 48 MiB of log, far more than the sockets between the two ends hold
	line := []byte(`{"time":"2026-01-01T00:00:00Z","method":"POST","path":"/sdk","prop":"` + strings.Repeat("z", 950) + `"}` + "\n")
	if err := os.WriteFile(filepath.Join(dir, "query-log.jsonl"), bytes.Repeat(line, 48<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewCapture(dir, "", Settings{}, nil, 0, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { done <- c.WriteJSONL(w, false) }))
	defer srv.Close()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: sim.test\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Read(make([]byte, 128)); err != nil {
		t.Fatal(err)
	}
	// ... and reads no more
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("48 MiB went to a client that read 128 bytes")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the download is still waiting for a client that stopped reading")
	}
}

// Where the active file could not be replaced and was cut back in place, a
// download that was still reading it fails: it does not end as if whole.
func TestDownloadFailsWhenTheActiveFileIsCutBack(t *testing.T) {
	c, err := NewCapture(t.TempDir(), "", Settings{Full: true}, nil, 0, Limits{})
	if err != nil {
		t.Fatal(err)
	}
	h := c.Wrap(http.NotFoundHandler())
	for i := 0; i < 2000; i++ {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/sdk", strings.NewReader(soap(i%9))))
	}
	dl := &stalled{started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- c.WriteJSONL(dl, false) }()
	<-dl.started
	c.mu.Lock()
	err = c.rot.cutBack()
	c.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/later", strings.NewReader(soap(1))))
	close(dl.release)
	if err := <-done; err == nil {
		t.Fatalf("a download with lines missing ended without an error, after %d lines", strings.Count(dl.buf.String(), "\n"))
	}
	if strings.Contains(dl.buf.String(), "/later") {
		t.Fatal("a line written after the download began is in it")
	}
}
