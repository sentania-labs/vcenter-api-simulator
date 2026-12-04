// Package leaktest keeps a package's tests from leaving anything in the
// temporary directory, and fails them when they try.
//
// Every simulated vCenter writes a directory tree per datastore under the
// temporary directory and removes it on Close. A test that builds one and
// does not close it, or a test run that is interrupted or times out, leaves
// hundreds of files behind each time; enough runs fill the volume. A package
// whose tests build a simulator calls Main from its TestMain:
//
//	func TestMain(m *testing.M) { leaktest.Main(m) }
package leaktest

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/sentania/vcenter-api-simulator/internal/scratch"
)

// Main runs the tests with the temporary directory pointed at one directory
// that belongs to this package's tests, fails the run if a test leaves
// anything in it, and removes it.
//
// The directory is named for the package's source directory. A run that is
// interrupted removes it on the way out; a run that is killed, or that the
// testing package ends at its timeout, cannot, and leaves that one
// directory, which the next run of the same package's tests empties.
func Main(m *testing.M) {
	os.Exit(run(m.Run))
}

func run(tests func() int) int {
	// tests run in their package's source directory
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, "leaktest:", err)
		return 1
	}
	dir, err := scratch.Open(filepath.Join(wd, "leaktest"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "leaktest:", err)
		return 1
	}
	if err := dir.Use(); err != nil {
		dir.Close()
		fmt.Fprintln(os.Stderr, "leaktest:", err)
		return 1
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		dir.Close()
		os.Exit(1)
	}()

	code := tests()

	signal.Stop(sig)
	left, err := dir.Entries()
	if err != nil {
		fmt.Fprintln(os.Stderr, "leaktest:", err)
		code = 1
	}
	for _, name := range left {
		fmt.Fprintf(os.Stderr, "leaktest: left behind in the temporary directory: %s\n", name)
	}
	if len(left) > 0 {
		fmt.Fprintln(os.Stderr, "leaktest: FAIL: a test built a simulator and did not close it (use t.Cleanup(s.Close)), or wrote to os.TempDir instead of t.TempDir")
		code = 1
	}
	if err := dir.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "leaktest:", err)
		code = 1
	}
	return code
}
