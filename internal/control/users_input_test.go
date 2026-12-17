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

// An access level the console does not have is an error on the form, not
// read-only access under another name.
func TestUnknownRoleIsRefused(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	const name = "tool-9@vsphere.local"
	r := do(t, c, "add-user", nil, map[string]any{"name": name, "pw": "made-up-pw-1", "role": "root"})
	wantContains(t, r.Errors["role"], `"root" is not an access level. Use full or read.`)
	if r.Outcome != nil || c.auth.Snapshot().Has(name) {
		t.Fatal("a user with an unknown role was added")
	}
	must(t, c, "add-user", nil, map[string]any{"name": name, "pw": "made-up-pw-1", "role": "read"})
	r = do(t, c, "change-user", map[string]string{"name": name}, map[string]any{"role": "root"})
	wantContains(t, r.Errors["role"], `"root" is not an access level. Use full or read.`)
	if got := c.auth.Snapshot().Role(name); got != "read-only" {
		t.Errorf("role after a refused change: %q", got)
	}
}

// A name with a character that cannot be shown, or one that differs from an
// existing user only in upper and lower case, is refused.
func TestOddUserNamesAreRefused(t *testing.T) {
	c := newCtl(t, small(t), "", "t")
	for name, want := range map[string]string{
		"nu\x00ll@vsphere.local":      "cannot contain control characters",
		"bell\x07@vsphere.local":      "cannot contain control characters",
		"ADMINISTRATOR@vsphere.local": "There is already a user called administrator@vsphere.local",
	} {
		r := do(t, c, "add-user", nil, map[string]any{"name": name, "pw": "made-up-pw-1", "role": "read"})
		wantContains(t, r.Errors["name"], want)
		if r.Outcome != nil || c.auth.Snapshot().Has(name) {
			t.Errorf("user %q was added", name)
		}
	}
	// names in other scripts stay allowed
	must(t, c, "add-user", nil, map[string]any{"name": "مستخدم@vsphere.local", "pw": "made-up-pw-1", "role": "read"})
}
