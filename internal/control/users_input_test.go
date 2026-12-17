package control

import (
	"strings"
	"testing"
)

// Removing the last user with full access would leave nobody able to
// change the simulated vCenter, so it is refused and says what to do.
func TestRemoveLastFullAccessUserIsRefused(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	const admin, reader, second = "administrator@vsphere.local", "reader@vsphere.local", "second@vsphere.local"
	must(t, c, "add-user", nil, map[string]any{"name": reader, "pw": "made-up-pw-1", "role": "read"})
	_, _, err := c.RemoveUser(admin)
	if err == nil || !strings.Contains(err.Error(), "only user with full access") {
		t.Fatalf("removing the last full-access user: %v", err)
	}
	if !c.auth.Snapshot().Has(admin) {
		t.Fatal("the refused removal still removed the user")
	}
	// with another full-access user it goes, and a read-only one always does
	must(t, c, "add-user", nil, map[string]any{"name": second, "pw": "made-up-pw-2", "role": "full"})
	if _, _, err := c.RemoveUser(admin); err != nil {
		t.Errorf("removing one of two full-access users: %v", err)
	}
	if _, _, err := c.RemoveUser(reader); err != nil {
		t.Errorf("removing a read-only user: %v", err)
	}
}
