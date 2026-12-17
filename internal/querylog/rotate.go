package querylog

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Defaults for the full query log. They fit well inside the chart's default
// state volume, together with the identity registry, the saved users, the
// capture settings and the certificate.
const (
	defaultMaxFileBytes = 4 << 20 // 4 MiB uncompressed per file
	defaultMaxFiles     = 4       // the active file plus up to 3 archives
	defaultMaxTotal     = 24 << 20
	// stateHeadroom is what the state files keep for themselves; the log's
	// total cap never grows past volume size minus this.
	stateHeadroom = 8 << 20
)

// errCapTooSmall marks a record that cannot fit into the operator's cap.
var errCapTooSmall = errors.New("query log cap smaller than one record")

// Limits bounds the full query log on disk. A zero value means the default.
// The total cap never exceeds the space the volume actually has, so a small
// existing claim cannot be filled by the log.
type Limits struct {
	MaxFileBytes int64
	MaxFiles     int
	MaxTotal     int64
}

// LimitsFrom applies the operator's values over the defaults, then over the
// space the volume actually holds. totalBytes is the claim's capacity, or 0
// when it is unknown.
func LimitsFrom(fileBytes int64, files, total int, totalBytes int64) Limits {
	lim := Limits{MaxFileBytes: defaultMaxFileBytes, MaxFiles: defaultMaxFiles, MaxTotal: defaultMaxTotal}
	if fileBytes > 0 {
		lim.MaxFileBytes = fileBytes
	}
	if files > 0 {
		lim.MaxFiles = files
	}
	if total > 0 {
		lim.MaxTotal = int64(total)
	}
	if totalBytes > 0 {
		room := totalBytes - stateHeadroom
		if room < 1 {
			room = 1
		}
		if lim.MaxTotal <= 0 || lim.MaxTotal > room {
			lim.MaxTotal = room
		}
	}
	if lim.MaxTotal < lim.MaxFileBytes {
		// the active file alone has to fit inside the cap
		lim.MaxFileBytes = lim.MaxTotal
	}
	if lim.MaxFileBytes < 1 {
		lim.MaxFileBytes = defaultMaxFileBytes
	}
	if lim.MaxFiles < 1 {
		lim.MaxFiles = defaultMaxFiles
	}
	if lim.MaxTotal < 1 {
		lim.MaxTotal = defaultMaxTotal
	}
	return lim
}

// rot is one file of the log, newest first: its size and its generation. The
// active file has the highest generation so it sorts first.
type rot struct {
	name string
	size int64
	gen  int64
}

const activeGen = 1 << 62

// rotator writes the full log as one active file plus gzip archives:
// query-log.jsonl, then query-log.N.jsonl.gz with N counting down from the
// newest. It is used under the Capture's mutex, so writes never interleave.
type rotator struct {
	base string // <dir>/query-log, or the path as given when it has an odd suffix
	lim  Limits
	// active is the path of the file being appended to, as given.
	activePath string
	// state is the list of files, newest first, rebuilt after every write.
	state []rot
	total int64
	gen   int64
	// cut counts the times the active file had to be cut back in place
	// (see empty). A download still reading the file sees the count move
	// and fails.
	cut int64
}

func newRotator(path string, lim Limits) *rotator {
	base := strings.TrimSuffix(path, ".jsonl")
	if base == "" {
		base = "query-log" // no directory: the file sits next to the other state
	}
	return &rotator{base: filepath.Clean(base), lim: lim, activePath: path}
}

// active is the file being appended to: the one the operator named.
func (r *rotator) active() string {
	if r.activePath != "" {
		return r.activePath
	}
	return r.base + ".jsonl"
}

// scan lists the log's files, newest first, and their combined size.
func (r *rotator) scan() {
	r.state, r.total = nil, 0
	dir := filepath.Dir(r.active())
	if info, err := os.Stat(r.active()); err == nil {
		r.state = append(r.state, rot{name: r.active(), size: info.Size(), gen: activeGen})
		r.total += info.Size()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := filepath.Base(r.base) + "."
	for _, e := range entries {
		n := e.Name()
		if !strings.HasPrefix(n, prefix) || !strings.HasSuffix(n, ".jsonl.gz") {
			continue
		}
		k, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(n, prefix), ".jsonl.gz"))
		if err != nil || k < 1 || filepath.Join(dir, n) == r.active() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		r.state = append(r.state, rot{name: filepath.Join(dir, n), size: info.Size(), gen: int64(k)})
		r.total += info.Size()
	}
	sort.Slice(r.state, func(i, j int) bool { return r.state[i].gen > r.state[j].gen })
}

// put writes one encoded line and then applies the caps.
func (r *rotator) put(line []byte) error {
	f, err := os.OpenFile(r.active(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, werr := f.Write(line)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil || n != len(line) {
		if werr != nil {
			return werr
		}
		return io.ErrShortWrite
	}
	r.scan()
	return r.enforce()
}

// enforce rotates when the active file is full, then keeps the number of files
// and the total inside the caps by removing the oldest first.
func (r *rotator) enforce() error {
	// 1. the active file is full: make it the newest archive. A failure
	// here does not stop the caps below from freeing room.
	var rotateErr error
	if len(r.state) > 0 && r.state[0].gen == activeGen && r.state[0].size >= r.lim.MaxFileBytes {
		rotateErr = r.compress(r.state[0].name)
	}
	// 2. not too many files
	for len(r.state) > r.lim.MaxFiles {
		last := r.state[len(r.state)-1]
		if err := removeFile(last.name); err != nil {
			return err
		}
		r.total -= last.size
		if r.total < 0 {
			r.total = 0
		}
		r.state = r.state[:len(r.state)-1]
	}
	// 3. the total stays inside the cap, oldest first. The active file is
	// last to go, so the newest lines are what survives.
	for r.total > r.lim.MaxTotal && len(r.state) > 0 {
		last := r.state[len(r.state)-1]
		if err := removeFile(last.name); err != nil {
			return err
		}
		r.total -= last.size
		if r.total < 0 {
			r.total = 0
		}
		r.state = r.state[:len(r.state)-1]
	}
	return rotateErr
}

// open makes sure the active file exists, so a later append starts from a
// known state. The highest generation already on disk becomes the base the
// next archive numbers from.
func (r *rotator) open() error {
	r.scan()
	for _, f := range r.state {
		if f.gen != activeGen && f.gen > r.gen {
			r.gen = f.gen
		}
	}
	f, err := os.OpenFile(r.active(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	// A log left over the caps by an earlier run is cut down now; a failure
	// here is reported again by the first write that still cannot fit.
	_ = r.enforce()
	return nil
}

// compress turns the active file into the newest archive. The archive is
// complete before the active file is emptied, so no line can be lost between
// the two.
func (r *rotator) compress(active string) error {
	in, err := os.Open(active)
	if err != nil {
		return err
	}
	defer in.Close()
	name := r.base + "." + strconv.FormatInt(r.gen+1, 10) + ".jsonl.gz"
	out, err := os.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	if _, err = io.Copy(zw, in); err == nil {
		err = zw.Close()
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return err
	}
	if err = r.empty(); err != nil {
		return err
	}
	r.gen++
	r.scan()
	return nil
}

func removeFile(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// empty leaves the active file with nothing in it. The file is not cut
// back in place: it is removed and a new one put under its name, so a
// download that has the old one open goes on reading the lines it held. A
// file that is not there is empty already.
//
// A file that cannot be removed (one mounted on its own, say) is cut back
// in place after all. A download reading it then has lost the lines it had
// not reached, and fails (see activeReader).
func (r *rotator) empty() error {
	if err := os.Remove(r.active()); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return r.cutBack()
	}
	f, err := os.OpenFile(r.active(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return f.Close()
}

func (r *rotator) cutBack() error {
	r.cut++
	return os.Truncate(r.active(), 0)
}

// pinned is one file of the log held open for a download. Being open, it
// stays readable when rotation or a clearing of the log removes it meanwhile.
type pinned struct {
	*os.File
	// active is set for the file still being written, of which the download
	// takes only what it held when the download began.
	active *activeReader
}

// pin opens the log's files for a download, oldest first: the archives from
// the oldest up, then the active file. It is called under mu, the lock the
// rotator is used under, and whatever it returns is the caller's to close,
// also with an error.
func (r *rotator) pin(mu *sync.Mutex) ([]pinned, error) {
	r.scan()
	var files []pinned
	for i := len(r.state) - 1; i >= 0; i-- {
		f, err := os.Open(r.state[i].name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return files, err
		}
		p := pinned{File: f}
		if r.state[i].gen == activeGen {
			// the size is asked of the open file: it is the one the
			// download reads, whatever the name points at by now
			info, err := f.Stat()
			if err != nil {
				f.Close()
				return files, err
			}
			p.active = &activeReader{mu: mu, r: r, f: f, end: info.Size(), cut: r.cut}
		}
		files = append(files, p)
	}
	return files, nil
}

// errCut ends, as a failure, the reading of an active file that was cut
// back in place while a download was reading it: the download is not whole.
var errCut = errors.New("query log cut back during the download")

// activeReader reads the active file as far as it went when the download
// began. The file is appended to under mu, and normally never changed
// below that point for as long as the download has it open: rotation and
// clearing put a new file in its place. Where they had to cut it back in
// place instead, the read fails, so lines written later over the same
// offsets are never taken for the old ones, and a download with lines
// missing does not pass for a whole one. Each read takes mu for as long as
// it reads from disk.
type activeReader struct {
	mu      *sync.Mutex
	r       *rotator
	f       *os.File
	at, end int64
	cut     int64
}

func (a *activeReader) Read(p []byte) (int, error) {
	if a.at >= a.end {
		return 0, io.EOF
	}
	if rest := a.end - a.at; int64(len(p)) > rest {
		p = p[:rest]
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.r.cut != a.cut {
		return 0, errCut
	}
	n, err := a.f.ReadAt(p, a.at)
	a.at += int64(n)
	if n > 0 {
		err = nil
	}
	return n, err
}

// writeLines streams a file's non-empty lines, one per line, transparently
// for gzip. Both the compressed and the decompressed form are read through a
// buffered reader rather than as one block, so a large legacy log never has
// to be held in memory all at once.
func (p pinned) writeLines(w io.Writer) error {
	var src io.Reader = p.File
	switch {
	case p.active != nil:
		src = p.active
	case strings.HasSuffix(p.Name(), ".gz"):
		zr, err := gzip.NewReader(p.File)
		if err != nil {
			return err
		}
		defer zr.Close()
		src = zr
	}
	br := bufio.NewReaderSize(src, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if _, werr := w.Write(line); werr != nil {
				return werr
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
