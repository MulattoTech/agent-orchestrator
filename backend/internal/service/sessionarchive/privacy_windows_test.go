//go:build windows

package sessionarchive

import (
	"context"
	"os"
	"os/exec"
	"testing"
)

func TestMaintenanceJournalRejectsExplicitPublicRecordACL(t *testing.T) {
	f := newGuardFixture(t)
	g := f.open(t)
	path, err := g.journal.write("private-test", map[string]bool{"synthetic": true})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(context.Background(), "icacls.exe", path, "/grant", "*S-1-1-0:(R)")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("set synthetic public-file ACL: %v %s", err, output)
	}
	var value map[string]bool
	if err := g.journal.read("private-test", &value); err == nil {
		t.Fatal("existing record with public read access accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func TestMaintenanceJournalRejectsPublicDirectoryACL(t *testing.T) {
	f := newGuardFixture(t)
	cmd := exec.Command("icacls.exe", f.journal, "/grant", "*S-1-1-0:(OI)(CI)(R)")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("set synthetic public-directory ACL: %v %s", err, output)
	}
	if _, err := openJournal(f.journal, f.dir); err == nil {
		t.Fatal("journal with public access accepted")
	}
}
