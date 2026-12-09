package session

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSessionManagerLifecycle(t *testing.T) {
	m := NewManager()

	s := &Session{
		ID:           "test-session-1",
		TargetName:   "firmware.bin",
		SourcePath:   "/tmp/firmware.bin",
		DatabasePath: "/tmp/firmware.i64",
		PID:          12345,
		State:        StateReady,
	}

	m.Register(s)

	if len(m.Sessions()) != 1 {
		t.Fatalf("expected 1 session, got %d", len(m.Sessions()))
	}

	found, ok := m.FindByPath("/tmp/firmware.bin")
	if !ok || found.ID != "test-session-1" {
		t.Fatalf("expected to find session by source path")
	}

	foundDB, okDB := m.FindByPath("/tmp/firmware.i64")
	if !okDB || foundDB.ID != "test-session-1" {
		t.Fatalf("expected to find session by database path")
	}

	if err := m.Close("test-session-1"); err != nil {
		t.Fatalf("unexpected close error: %v", err)
	}

	if len(m.Sessions()) != 0 {
		t.Fatalf("expected 0 sessions after close")
	}
}

func TestAttachPack(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codec.tsv"), []byte("category\tpacket_id\tpacket_name\thandler_va\tfield_index\tdepth\treader\tsize\tcall_va\treader_va\nCMD\t1\tLOGIN\t0x1\t0\t0\tu8\t1\t0x2\t0x3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), []byte(`{"id":"dnf90","tools":[{"name":"ida_dnf90_packet_fields","kind":"fields_from_calls","config":{"codec":"codec.tsv"}}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	s := &Session{ID: "sess", TargetName: "a.bin", SourcePath: "/tmp/a.bin", State: StateReady}
	m.Register(s)
	p, err := m.AttachPack("sess", dir)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != "dnf90" {
		t.Fatalf("%s", p.ID)
	}
	if m.PackOf("sess") == nil {
		t.Fatal("pack missing")
	}
	if len(m.AttachedPacks()) != 1 {
		t.Fatalf("attached %d", len(m.AttachedPacks()))
	}
	if err := m.DetachPack("sess"); err != nil {
		t.Fatal(err)
	}
	if m.PackOf("sess") != nil {
		t.Fatal("detach failed")
	}
}

func TestSessionLaunchValidation(t *testing.T) {
	m := NewManager()
	_, err := m.Launch(context.Background(), "", "", "", "")
	if err == nil {
		t.Fatal("expected error launching with empty target path")
	}
}

func TestLaunchDoesNotStartAWorker(t *testing.T) {
	m := NewManager()
	dir := t.TempDir()
	_, err := m.Launch(context.Background(), "sample", filepath.Join(dir, "sample"), filepath.Join(dir, "sample"), dir)
	if err == nil || !strings.Contains(err.Error(), "libidalib") {
		t.Fatal(err)
	}
	if len(m.Sessions()) != 0 {
		t.Fatal("launch registered a session")
	}
}

func TestShortSessionID(t *testing.T) {
	m := NewManager()
	m.Register(&Session{ID: "aaaaaaaa"})
	id, err := m.newID()
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 8 || id == "aaaaaaaa" {
		t.Fatalf("id %q", id)
	}
	for _, c := range id {
		if c < '0' || (c > '9' && c < 'a') || c > 'f' {
			t.Fatalf("id %q", id)
		}
	}
}

func TestWorkerCandidatesPreferTheBundle(t *testing.T) {
	exe := filepath.Join("/Applications", "Jig.app", "Contents", "MacOS", "Jig")
	wd := filepath.Join("/work", "Jig")
	got := workerCandidates(exe, wd)
	want := filepath.Join("/Applications", "Jig.app", "Contents", "Resources", "jig-idalib")
	if len(got) == 0 || got[0] != want {
		t.Fatalf("first candidate %q, want %s", got, want)
	}
	repo := filepath.Join(wd, "native", "idalib-worker", "jig-idalib")
	if !slicesContains(got, repo) {
		t.Fatalf("checkout walk missing: %v", got)
	}
}

func TestWorkerCandidatesWalkFromAPackageDir(t *testing.T) {
	wd := filepath.Join("/work", "Jig", "internal", "session")
	got := workerCandidates("/tmp/go-build123/b001/exe", wd)
	want := filepath.Join("/work", "Jig", "native", "idalib-worker", "jig-idalib")
	if !slicesContains(got, want) {
		t.Fatalf("%v", got)
	}
	if bundleResources("/tmp/go-build123/b001/exe") != "" {
		t.Fatal("a go test binary is not a bundle")
	}
}

func slicesContains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func TestResolveReadyIDAliases(t *testing.T) {
	m := NewManager()
	s1 := &Session{
		ID:         "f86ce939",
		TargetName: "DNF.unpacked.exe",
		PackID:     "dnf90",
		State:      StateReady,
		Metadata:   map[string]any{"alias": "dnf-unpacked"},
	}
	s2 := &Session{
		ID:         "7bcf3fde",
		TargetName: "df_game_r.i64",
		State:      StateReady,
		Metadata:   map[string]any{"alias": "df_game_r"},
	}
	m.Register(s1)
	m.Register(s2)

	// Empty ref fails with choices when multiple sessions are ready.
	if _, err := m.ResolveReadyID(""); err == nil || !strings.Contains(err.Error(), "dnf90") {
		t.Fatalf("expected ambiguity error with choices, got %v", err)
	}
	cases := map[string]string{
		"f86ce939":         "f86ce939",
		"dnf90":            "f86ce939",
		"DNF90":            "f86ce939",
		"DNF.unpacked.exe": "f86ce939",
		"DNF.unpacked":     "f86ce939",
		"dnf-unpacked":     "f86ce939",
		"unpacked":         "f86ce939",
		"df_game_r":        "7bcf3fde",
		"df_game_r.i64":    "7bcf3fde",
		"game_r":           "7bcf3fde",
	}
	for ref, want := range cases {
		got, err := m.ResolveReadyID(ref)
		if err != nil || got != want {
			t.Fatalf("ResolveReadyID(%q) = (%q, %v), want %q", ref, got, err, want)
		}
	}
	// Ambiguous substring ("d" matches both DNF and df_game_r).
	if _, err := m.ResolveReadyID("d"); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("expected ambiguous error, got %v", err)
	}
	// Unknown target lists available choices.
	if _, err := m.ResolveReadyID("nonexistent"); err == nil || !strings.Contains(err.Error(), "df_game_r.i64") {
		t.Fatalf("expected not-found error with choices, got %v", err)
	}
}
