package provision

import (
	"strings"
	"testing"
)

func TestPreview(t *testing.T) {
	p, err := Preview("family_notes")
	if err != nil {
		t.Fatal(err)
	}
	if p.Database != "gc_family_notes" || p.Mode != "offline-preview" || len(p.Steps) != 5 {
		t.Fatalf("unexpected plan: %+v", p)
	}
	roles := map[string]bool{}
	for _, role := range []string{p.OwnerRole, p.MigrationRole, p.ApplicationRole, p.ReaderRole, p.DeployRole, p.APIRole} {
		if roles[role] || len(role) > 63 {
			t.Fatalf("invalid or duplicate role: %s", role)
		}
		roles[role] = true
	}
}
func TestInvalidProject(t *testing.T) {
	for _, name := range []string{"", "UPPER", "1first", "a-b", "a;DROP", "a b", "é", "abc\n", strings.Repeat("a", 33)} {
		if _, err := Preview(name); err == nil {
			t.Errorf("accepted invalid name %q", name)
		}
	}
}
func TestProjectIsolation(t *testing.T) {
	a, _ := Preview("a")
	b, _ := Preview("a_owner")
	if a.Database == b.Database || a.OwnerRole == b.OwnerRole {
		t.Fatal("unexpected same-kind resource collision")
	}
	// Cross-kind collisions must be detected by reservation before execution.
	if a.OwnerRole != b.Database {
		t.Fatal("fixture must exercise separate role/database namespaces")
	}
}
func TestMaxLength(t *testing.T) {
	p, err := Preview(strings.Repeat("a", 32))
	if err != nil || len(p.MigrationRole) > 63 {
		t.Fatal("invalid max-length preview")
	}
}

func TestReservedProject(t *testing.T) {
	for _, name := range []string{"control", "provisioner"} {
		if _, err := Preview(name); err == nil {
			t.Errorf("accepted reserved platform name %q", name)
		}
	}
	if _, err := Preview("controls"); err != nil {
		t.Errorf("rejected a name that is not reserved: %v", err)
	}
}
