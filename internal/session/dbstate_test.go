package session

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func makeBTreeHeader(dirty byte) []byte {
	hdr := make([]byte, 64)
	hdr[btreeDirtyOffset] = dirty
	copy(hdr[btreeSigOffset:], btreeSignature)
	return hdr
}

func TestProbeAndPrepareDatabaseStates(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "sample.bin")
	idb := bin + ".i64"
	id0 := bin + ".id0"
	id1 := bin + ".id1"

	// 1. Missing
	if p := ProbeDatabaseState(bin); p.State != DBStateMissing {
		t.Fatalf("expected missing, got %s", p.State)
	}

	// 2. Packed only
	if err := os.WriteFile(idb, []byte("packed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p := ProbeDatabaseState(bin); p.State != DBStatePacked {
		t.Fatalf("expected packed, got %s", p.State)
	}

	// 3. Clean unpacked
	if err := os.WriteFile(id0, makeBTreeHeader(0), 0o600); err != nil {
		t.Fatal(err)
	}
	if p := ProbeDatabaseState(bin); p.State != DBStateUnpacked {
		t.Fatalf("expected unpacked, got %s (%s)", p.State, p.Error)
	}

	// 4. Locked .id0 -> in_use
	lockF, err := os.OpenFile(id0, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lockF.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lockF.Close()
		t.Fatalf("flock failed: %v", err)
	}
	if p := ProbeDatabaseState(bin); p.State != DBStateInUse {
		_ = syscall.Flock(int(lockF.Fd()), syscall.LOCK_UN)
		_ = lockF.Close()
		t.Fatalf("expected in_use, got %s", p.State)
	}
	if _, _, err := PrepareDatabaseForOpen(bin); err == nil || !strings.Contains(err.Error(), "占用") {
		_ = syscall.Flock(int(lockF.Fd()), syscall.LOCK_UN)
		_ = lockF.Close()
		t.Fatalf("expected busy error, got %v", err)
	}
	_ = syscall.Flock(int(lockF.Fd()), syscall.LOCK_UN)
	_ = lockF.Close()

	// 5. Dirty unpacked with packed base -> restored + backed up
	if err := os.WriteFile(id0, makeBTreeHeader(1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(id1, []byte("dirty-id1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if p := ProbeDatabaseState(bin); p.State != DBStateCrashed {
		t.Fatalf("expected crashed, got %s", p.State)
	}
	rec, backupDir, err := PrepareDatabaseForOpen(bin)
	if err != nil {
		t.Fatalf("PrepareDatabaseForOpen: %v", err)
	}
	if rec != "restored" || backupDir == "" {
		t.Fatalf("rec=%q backupDir=%q", rec, backupDir)
	}
	if _, err := os.Stat(id0); !os.IsNotExist(err) {
		t.Fatalf("dirty id0 should be removed after backup")
	}
	if _, err := os.Stat(filepath.Join(backupDir, filepath.Base(id0))); err != nil {
		t.Fatalf("backup id0 missing: %v", err)
	}
	if _, err := os.Stat(idb); err != nil {
		t.Fatalf("packed base should remain: %v", err)
	}

	// 6. Dirty unpacked without packed base -> repaired in place
	unpackedOnly := filepath.Join(dir, "only.bin")
	if err := os.WriteFile(unpackedOnly+".id0", makeBTreeHeader(1), 0o600); err != nil {
		t.Fatal(err)
	}
	rec2, backup2, err := PrepareDatabaseForOpen(unpackedOnly)
	if err != nil {
		t.Fatal(err)
	}
	if rec2 != "repaired" || backup2 != "" {
		t.Fatalf("rec2=%q backup2=%q", rec2, backup2)
	}
	if _, err := os.Stat(unpackedOnly + ".id0"); err != nil {
		t.Fatalf("unpacked-only id0 should remain for IDA repair")
	}
}

func TestValidateLaunchOptions(t *testing.T) {
	if err := validateLaunchOptions(LaunchOptions{ImageBase: "0x08000000", EntryPoint: "0x08000100"}); err != nil {
		t.Fatalf("valid options failed: %v", err)
	}
	if err := validateLaunchOptions(LaunchOptions{ImageBase: "0x1001"}); err == nil {
		t.Fatal("expected alignment error for 0x1001")
	}
	if err := validateLaunchOptions(LaunchOptions{EntryPoint: "not-a-num"}); err == nil {
		t.Fatal("expected parse error for invalid entryPoint")
	}
}

func TestCallToolSendsCancelOnContextDone(t *testing.T) {
	m := NewManager()
	if err := m.StartHub("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.CloseHub)

	conn, err := net.Dial("tcp", m.hubAddr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if err := writeWireMessage(conn, map[string]any{
		"type":       "hello",
		"instanceId": "w1",
		"payload":    map[string]any{"inputPath": "/tmp/foo.bin"},
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for {
		if s, ok := m.Get("w1"); ok && s.State == StateReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not become ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	gotCall := make(chan string, 1)
	gotCancel := make(chan string, 1)
	go func() {
		msg1, err := readWireMessage(conn)
		if err != nil {
			return
		}
		if msg1.Type == "tool_call" {
			gotCall <- msg1.ID
		}
		msg2, err := readWireMessage(conn)
		if err != nil {
			return
		}
		if msg2.Type == "cancel" {
			gotCancel <- msg2.ID
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, cerr := m.CallTool(ctx, "w1", "analysis.decompile", map[string]any{"address": "0x1000"})
		errCh <- cerr
	}()

	var reqID string
	select {
	case reqID = <-gotCall:
	case <-time.After(time.Second):
		t.Fatal("did not receive tool_call")
	}
	cancel()

	select {
	case cerr := <-errCh:
		if cerr != context.Canceled {
			t.Fatalf("expected context.Canceled, got %v", cerr)
		}
	case <-time.After(time.Second):
		t.Fatal("CallTool did not return after cancel")
	}

	select {
	case cancelID := <-gotCancel:
		if cancelID != reqID {
			t.Fatalf("cancel id %q != req id %q", cancelID, reqID)
		}
	case <-time.After(time.Second):
		t.Fatal("worker did not receive cancel frame")
	}
}
