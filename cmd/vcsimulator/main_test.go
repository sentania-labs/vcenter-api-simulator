package main

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sentania/vcenter-api-simulator/internal/leaktest"
)

func TestStartupRefusesNoVSANScenario(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	data := t.TempDir()
	cmd := exec.CommandContext(ctx, os.Args[0], "-scenario", "../../examples/scenarios/nfs-only.yaml",
		"-data", data, "-listen", "127.0.0.1:0", "-admin", "127.0.0.1:0")
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "clusters without vSAN are not supported yet") {
		t.Fatalf("startup: %v\n%s", err, out)
	}
	empty(t, data, "startup refused the scenario")
}

// runMainEnv makes the test binary be the simulator: the tests below start
// it as a child process to see what a real run leaves behind.
const runMainEnv = "VCSIM_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		return
	}
	leaktest.Main(m)
}

// process is a running simulator with a temporary directory of its own.
type process struct {
	t    *testing.T
	cmd  *exec.Cmd
	out  *bufio.Scanner
	done chan error
}

// start runs the simulator on the data directory with tmp as its temporary
// directory. It does not wait for it to serve.
func start(t *testing.T, tmp, data string, args ...string) *process {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-data", data, "-listen", "127.0.0.1:0", "-seed", "leak", "-any-login"}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "VCSIM_") && !strings.HasPrefix(kv, "TMPDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, runMainEnv+"=1", "TMPDIR="+tmp, "VCSIM_ADMIN=")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &process{t: t, cmd: cmd, out: bufio.NewScanner(stdout), done: make(chan error, 1)}
	p.out.Buffer(make([]byte, 0, 1<<20), 1<<20)
	t.Cleanup(func() {
		// only reached with the process alive when the test has failed
		cmd.Process.Kill()
		cmd.Wait()
	})
	return p
}

// serving waits for the line the simulator prints once it answers requests.
func (p *process) serving() {
	p.t.Helper()
	for p.out.Scan() {
		if strings.HasPrefix(p.out.Text(), "VCSIM_JSON ") {
			return
		}
	}
	p.t.Fatalf("the simulator stopped before it served: %v", p.cmd.Wait())
}

// exit waits for the process to end and returns how.
func (p *process) exit() error {
	p.t.Helper()
	go func() {
		for p.out.Scan() {
		}
		p.done <- p.cmd.Wait()
	}()
	select {
	case err := <-p.done:
		return err
	case <-time.After(time.Minute):
		p.t.Fatal("the simulator did not stop")
		return nil
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// wrote fails the test unless the simulator keeps its temporary files in
// exactly one directory, and returns that directory. Without it a test that
// finds nothing left behind would prove nothing.
func wrote(t *testing.T, tmp string) string {
	t.Helper()
	got := names(t, tmp)
	if len(got) != 1 {
		t.Fatalf("a serving simulator has %d entries in the temporary directory, want its one directory: %v", len(got), got)
	}
	dir := filepath.Join(tmp, got[0])
	if inside := names(t, dir); len(inside) == 0 {
		t.Fatalf("the simulator wrote nothing to its temporary directory, so this test proves nothing: %v", inside)
	}
	return dir
}

func empty(t *testing.T, tmp, when string) {
	t.Helper()
	for _, name := range names(t, tmp) {
		t.Errorf("left behind %s: %s", when, name)
	}
}

// A simulator told to stop leaves nothing in the temporary directory.
func TestStopLeavesNoTemporaryFilesBehind(t *testing.T) {
	for name, sig := range map[string]os.Signal{"interrupt": os.Interrupt, "terminate": syscall.SIGTERM} {
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			p := start(t, tmp, t.TempDir())
			p.serving()
			wrote(t, tmp)
			if err := p.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if err := p.exit(); err != nil {
				t.Errorf("stopped with: %v", err)
			}
			empty(t, tmp, "after "+name)
		})
	}
}

// A stop that arrives while the inventory is still being built cleans up as
// well: the signal is listened for from the moment the first file is written.
func TestStopDuringStartupLeavesNoTemporaryFilesBehind(t *testing.T) {
	tmp := t.TempDir()
	p := start(t, tmp, t.TempDir())
	deadline := time.Now().Add(time.Minute)
	for len(names(t, tmp)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the simulator never wrote to the temporary directory")
		}
		time.Sleep(time.Millisecond)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.exit(); err != nil {
		t.Errorf("stopped with: %v", err)
	}
	empty(t, tmp, "after a stop during start-up")
}

// A simulator that cannot finish starting removes what it had already
// written: here the inventory is built, then the console's address turns out
// to be taken.
func TestFailedStartLeavesNoTemporaryFilesBehind(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	tmp := t.TempDir()
	p := start(t, tmp, t.TempDir(), "-admin", taken.Addr().String())
	if err := p.exit(); err == nil {
		t.Fatal("the simulator started with its console address taken")
	}
	empty(t, tmp, "after a failed start")
}

// A killed simulator cannot clean up. It leaves one directory, and the next
// start on the same data directory takes that directory over and empties it
// instead of adding another.
func TestKilledRunIsCleanedUpByTheNextStart(t *testing.T) {
	tmp, data := t.TempDir(), t.TempDir()
	p := start(t, tmp, data)
	p.serving()
	dir := wrote(t, tmp)
	stale := names(t, dir)
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	p.exit()
	if got := names(t, tmp); len(got) != 1 {
		t.Fatalf("a killed simulator left %d entries, want its one directory: %v", len(got), got)
	}

	p = start(t, tmp, data)
	p.serving()
	if again := wrote(t, tmp); again != dir {
		t.Fatalf("the next start used %s, want the killed run's %s", again, dir)
	}
	now := map[string]bool{}
	for _, name := range names(t, dir) {
		now[name] = true
	}
	for _, name := range stale {
		if now[name] {
			t.Errorf("the next start kept the killed run's %s", name)
		}
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := p.exit(); err != nil {
		t.Errorf("stopped with: %v", err)
	}
	empty(t, tmp, "after the run that followed a killed one")
}

func TestSecondSimulatorOnTheSameDataIsRefused(t *testing.T) {
	tmp, data := t.TempDir(), t.TempDir()
	first := start(t, tmp, data)
	first.serving()
	dir := wrote(t, tmp)
	before := names(t, dir)
	statePath := filepath.Join(data, "console.json")
	state, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}

	second := start(t, tmp, data)
	if err := second.exit(); err == nil {
		t.Fatal("a second simulator started on the same data directory")
	}
	if got := wrote(t, tmp); got != dir {
		t.Fatalf("first simulator's temporary directory changed: %s, was %s", got, dir)
	}
	if after := names(t, dir); strings.Join(after, " ") != strings.Join(before, " ") {
		t.Fatalf("the second simulator changed the first one's files: %v, were %v", after, before)
	}
	if after, err := os.ReadFile(statePath); err != nil || !bytes.Equal(after, state) {
		t.Fatalf("second simulator changed saved state: %v", err)
	}
	if err := first.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := first.exit(); err != nil {
		t.Errorf("stopped with: %v", err)
	}
	empty(t, tmp, "after both stopped")
}

// Sessions time out after an idle hour unless the operator says otherwise:
// with no timeout, a tool that never signs out leaves every session, and what
// it holds, behind for good.
func TestSessionTimeoutIsOnByDefault(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-help")
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	out, _ := cmd.CombinedOutput()
	_, usage, found := strings.Cut(string(out), "-session-timeout duration\n")
	if !found {
		t.Fatalf("no -session-timeout in the usage:\n%s", out)
	}
	usage, _, _ = strings.Cut(usage, "\n")
	if !strings.Contains(usage, "(default 1h0m0s)") || !strings.Contains(usage, "0: sessions never expire") {
		t.Errorf("-session-timeout: %s", strings.TrimSpace(usage))
	}
}
