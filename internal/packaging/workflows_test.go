// Package packaging checks the repository's build and release files.
package packaging

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every action a workflow runs is named by a full commit id, never by a tag
// or branch that its owner can move, least of all in the release job, which
// may write to the repository (#113). An action in this repository (./...)
// is the checked-out commit already.
func TestWorkflowActionsArePinnedByCommit(t *testing.T) {
	files, err := filepath.Glob("../../.github/workflows/*.yml")
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	uses := regexp.MustCompile(`^\s*(?:-\s+)?uses:\s*["']?([^"'\s#]+)`)
	pinned := regexp.MustCompile(`@[0-9a-f]{40}$`)
	seen := 0
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(text), "\n") {
			m := uses.FindStringSubmatch(line)
			if m == nil || strings.HasPrefix(m[1], "./") {
				continue
			}
			seen++
			if !pinned.MatchString(m[1]) {
				t.Errorf("%s:%d: %s is not pinned by commit", filepath.Base(file), i+1, m[1])
			}
		}
	}
	if seen == 0 {
		t.Fatal("no uses: lines found; the check reads nothing")
	}
}
