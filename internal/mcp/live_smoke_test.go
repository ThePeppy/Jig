package mcp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jig/internal/idalib"
	"jig/internal/session"
)

// TestLiveIdalibSmoke exercises the real compiled native/idalib-worker/jig-idalib
// against a tiny freshly compiled Mach-O binary in t.TempDir().
// Run explicitly with: JIG_LIVE_SMOKE=1 go test -v -run TestLiveIdalibSmoke ./internal/mcp
func TestLiveIdalibSmoke(t *testing.T) {
	if os.Getenv("JIG_LIVE_SMOKE") != "1" {
		t.Skip("set JIG_LIVE_SMOKE=1 to run live IDA 9.3 idalib worker smoke test")
	}
	st := idalib.Probe("", idalib.ApplicationsDir())
	if !st.Found {
		t.Skip("no local IDA installation detected")
	}
	idaDir := st.Install

	dir := t.TempDir()
	src := filepath.Join(dir, "sample.c")
	bin := filepath.Join(dir, "sample")
	code := `#include <stdio.h>
static const char *kMsg = "hello_jig_smoke_token";
static const unsigned int kTable[4] = { 0x1111, 0x2222, 0x3333, 0x4444 };
__attribute__((noinline)) int add_magic(int x) {
    if (x == 0x1337) {
        puts(kMsg);
        return (int)kTable[2];
    }
    return x + 0x1337;
}
int main(int argc, char **argv) {
    return add_magic(argc);
}
`
	if err := os.WriteFile(src, []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("clang", "-O1", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("clang failed: %v\n%s", err, string(out))
	}

	m := session.NewManager()
	if err := m.StartHub(freeLocalAddr(t)); err != nil {
		t.Fatal(err)
	}
	defer m.CloseHub()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	sess, err := m.Launch(ctx, "sample", bin, bin, idaDir)
	if err != nil {
		t.Fatalf("launch worker: %v", err)
	}
	defer func() {
		_ = m.Close(sess.ID)
		time.Sleep(300 * time.Millisecond)
	}()

	srv := &Server{Sessions: m}

	// Ensure auto-analysis completes on this freshly compiled binary so code heads exist.
	_, _, _ = srv.dispatchTool(ctx, "ida_start_auto_analysis", map[string]any{"target": "sample"})
	for range 40 {
		rawMeta, _, merr := srv.dispatchTool(ctx, "ida_get_metadata", map[string]any{"target": "sample"})
		if merr == nil {
			if mm, ok := rawMeta.(map[string]any); ok && asBool(mm["autoAnalysisComplete"]) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 1. ida_list_strings with filter + withXrefs.
	rawStrs, _, err := srv.dispatchTool(ctx, "ida_list_strings", map[string]any{
		"target":    "sample",
		"filter":    "hello_jig_smoke",
		"withXrefs": true,
	})
	if err != nil {
		t.Fatalf("ida_list_strings: %v", err)
	}
	strsObj := rawStrs.(map[string]any)
	strRows, _ := strsObj["data"].([]any)
	if len(strRows) == 0 {
		t.Fatalf("expected hello_jig_smoke string hit, got %+v", strsObj)
	}
	strAddr := strRows[0].(map[string]any)["addr"].(string)

	// 2. ida_read_string.
	rawReadStr, _, err := srv.dispatchTool(ctx, "ida_read_string", map[string]any{
		"target":  "sample",
		"address": strAddr,
	})
	if err != nil {
		t.Fatalf("ida_read_string: %v", err)
	}
	if txt := rawReadStr.(map[string]any)["text"].(string); !strings.Contains(txt, "hello_jig_smoke_token") {
		t.Fatalf("ida_read_string got %q", txt)
	}

	// 3. ida_search_bytes (ASCII "hello_jig").
	rawBytes, _, err := srv.dispatchTool(ctx, "ida_search_bytes", map[string]any{
		"target":  "sample",
		"pattern": "68 65 6c 6c 6f 5f 6a 69 67",
	})
	if err != nil {
		t.Fatalf("ida_search_bytes: %v", err)
	}
	if n := int(rawBytes.(map[string]any)["n"].(float64)); n < 1 {
		t.Fatalf("expected byte search hit, got %+v", rawBytes)
	}

	// 4. ida_search_imm (0x1337).
	rawImm, _, err := srv.dispatchTool(ctx, "ida_search_imm", map[string]any{
		"target":       "sample",
		"value":        0x1337,
		"uniqueByFunc": true,
	})
	if err != nil {
		t.Fatalf("ida_search_imm: %v", err)
	}
	immHits, _ := rawImm.(map[string]any)["hits"].([]any)
	if len(immHits) == 0 {
		t.Fatalf("expected 0x1337 imm hit, got %+v", rawImm)
	}
	hitAddr := immHits[0].(map[string]any)["addr"].(string)
	funcAddr := immHits[0].(map[string]any)["funcAddr"].(string)

	// 5. ida_disassemble compact window mode around mid-function hit.
	rawDis, _, err := srv.dispatchTool(ctx, "ida_disassemble", map[string]any{
		"target":  "sample",
		"address": hitAddr,
		"before":  2,
		"after":   6,
	})
	if err != nil {
		t.Fatalf("ida_disassemble: %v", err)
	}
	disObj := rawDis.(map[string]any)
	if disObj["mode"] != "window" || asString(disObj["text"]) == "" {
		t.Fatalf("expected compact window disassembly, got %+v", disObj)
	}

	// 6. ida_decompile default omits lvars & supports maxLines / grep.
	rawDec, _, err := srv.dispatchTool(ctx, "ida_decompile", map[string]any{
		"target":   "sample",
		"address":  funcAddr,
		"maxLines": 5,
	})
	if err != nil {
		t.Fatalf("ida_decompile: %v", err)
	}
	decObj := rawDec.(map[string]any)
	if _, hasLvars := decObj["lvars"]; hasLvars {
		t.Fatalf("expected lvars omitted by default, got %+v", decObj)
	}
	if asString(decObj["code"]) == "" {
		t.Fatalf("expected non-empty decompiled code, got %+v", decObj)
	}

	// 7. ida_decompile_batch.
	rawBatch, _, err := srv.dispatchTool(ctx, "ida_decompile_batch", map[string]any{
		"target":    "sample",
		"addresses": []any{funcAddr, "_main"},
	})
	if err != nil {
		t.Fatalf("ida_decompile_batch: %v", err)
	}
	if len(rawBatch.(map[string]any)["results"].([]any)) != 2 {
		t.Fatalf("unexpected batch result: %+v", rawBatch)
	}

	// 8. ida_read_table.
	rawTbl, _, err := srv.dispatchTool(ctx, "ida_read_table", map[string]any{
		"target":    "sample",
		"address":   strAddr,
		"count":     4,
		"entrySize": 4,
	})
	if err != nil {
		t.Fatalf("ida_read_table: %v", err)
	}
	if int(rawTbl.(map[string]any)["count"].(float64)) != 4 {
		t.Fatalf("unexpected table result: %+v", rawTbl)
	}

	// 9. ida_get_type (list mode).
	rawType, _, err := srv.dispatchTool(ctx, "ida_get_type", map[string]any{
		"target": "sample",
		"count":  10,
	})
	if err != nil {
		t.Fatalf("ida_get_type: %v", err)
	}
	if _, ok := rawType.(map[string]any)["data"]; !ok {
		t.Fatalf("unexpected get_type result: %+v", rawType)
	}

	// 10. Verify x86_64 exec-byte-prefilter fast path on both 2-byte (0x1337) and 4-byte (0x11D10) immediates.
	x86Src := filepath.Join(dir, "sample_x86.c")
	x86Bin := filepath.Join(dir, "sample_x86")
	x86Code := `int check_vals(int x) {
    if (x == 0x1337) return 0x11D10;
    return x + 0x11D10;
}
int main(int argc, char **argv) { return check_vals(argc); }
`
	if err := os.WriteFile(x86Src, []byte(x86Code), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("clang", "-arch", "x86_64", "-O1", "-o", x86Bin, x86Src).CombinedOutput(); err != nil {
		t.Fatalf("clang x86_64 failed: %v\n%s", err, string(out))
	}
	sess86, err := m.Launch(ctx, "sample_x86", x86Bin, x86Bin, idaDir)
	if err != nil {
		t.Fatalf("launch x86 worker: %v", err)
	}
	defer func() {
		_ = m.Close(sess86.ID)
		time.Sleep(250 * time.Millisecond)
	}()
	_, _, _ = srv.dispatchTool(ctx, "ida_start_auto_analysis", map[string]any{"target": "sample_x86"})
	for range 40 {
		rawMeta, _, merr := srv.dispatchTool(ctx, "ida_get_metadata", map[string]any{"target": "sample_x86"})
		if merr == nil {
			if mm, ok := rawMeta.(map[string]any); ok && asBool(mm["autoAnalysisComplete"]) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, wantImm := range []int{0x1337, 0x11D10} {
		rawFast, _, ferr := srv.dispatchTool(ctx, "ida_search_imm", map[string]any{
			"target": "sample_x86",
			"value":  wantImm,
		})
		if ferr != nil {
			t.Fatalf("x86 ida_search_imm(0x%x): %v", wantImm, ferr)
		}
		fm := rawFast.(map[string]any)
		if fm["engine"] != "exec-byte-prefilter" {
			t.Fatalf("expected exec-byte-prefilter engine for 0x%x, got %+v", wantImm, fm)
		}
		if int(fm["n"].(float64)) < 1 {
			t.Fatalf("expected hit for 0x%x, got %+v", wantImm, fm)
		}
	}

	// 11. ida_callgraph (callers from add_magic should include _main).
	rawCG, _, err := srv.dispatchTool(ctx, "ida_callgraph", map[string]any{
		"target":    "sample",
		"address":   funcAddr,
		"direction": "callers",
		"depth":     2,
	})
	if err != nil {
		t.Fatalf("ida_callgraph: %v", err)
	}
	cgObj := rawCG.(map[string]any)
	if int(cgObj["edgeCount"].(float64)) < 1 {
		t.Fatalf("expected caller edge in callgraph, got %+v", cgObj)
	}

	// 12. ida_xrefs_batch.
	rawXB, _, err := srv.dispatchTool(ctx, "ida_xrefs_batch", map[string]any{
		"target":    "sample",
		"addresses": []any{strAddr, funcAddr},
		"direction": "to",
	})
	if err != nil {
		t.Fatalf("ida_xrefs_batch: %v", err)
	}
	xbObj := rawXB.(map[string]any)
	if int(xbObj["count"].(float64)) != 2 {
		t.Fatalf("expected 2 batch xref entries, got %+v", xbObj)
	}

	// 13. ida_define_type + ida_get_type + ida_set_type.
	if _, _, err := srv.dispatchTool(ctx, "ida_define_type", map[string]any{
		"target": "sample",
		"decl":   "struct JigSmokeCtx { int magic; int flags; };",
	}); err != nil {
		t.Fatalf("ida_define_type: %v", err)
	}
	rawDef, _, err := srv.dispatchTool(ctx, "ida_get_type", map[string]any{
		"target": "sample",
		"name":   "JigSmokeCtx",
	})
	if err != nil {
		t.Fatalf("ida_get_type(JigSmokeCtx): %v", err)
	}
	if rawDef.(map[string]any)["kind"] != "struct" {
		t.Fatalf("unexpected defined type: %+v", rawDef)
	}
	if _, _, err := srv.dispatchTool(ctx, "ida_set_type", map[string]any{
		"target":  "sample",
		"address": funcAddr,
		"kind":    "function",
		"decl":    "int add_magic(int magic_in);",
	}); err != nil {
		t.Fatalf("ida_set_type: %v", err)
	}

	// 14. Read-only worker enforces read-only both in MCP and inside C++ worker.
	roBin := filepath.Join(dir, "sample_ro")
	if out, err := exec.Command("clang", "-O1", "-o", roBin, src).CombinedOutput(); err != nil {
		t.Fatalf("clang ro failed: %v\n%s", err, string(out))
	}
	sessRO, err := m.LaunchWithOptions(ctx, "sample_ro", roBin, roBin, idaDir, session.LaunchOptions{
		ReadOnly: true,
		LogDir:   filepath.Join(dir, "logs"),
	})
	if err != nil {
		t.Fatalf("launch read-only worker: %v", err)
	}
	defer func() {
		_ = m.Close(sessRO.ID)
		time.Sleep(250 * time.Millisecond)
	}()
	rawROMeta, _, err := srv.dispatchTool(ctx, "ida_get_metadata", map[string]any{"target": "sample_ro"})
	if err != nil {
		t.Fatalf("ro metadata: %v", err)
	}
	if !asBool(rawROMeta.(map[string]any)["readOnly"]) {
		t.Fatalf("expected worker metadata readOnly=true, got %+v", rawROMeta)
	}
	if _, _, err := srv.dispatchTool(ctx, "ida_rename", map[string]any{
		"target":  "sample_ro",
		"address": "_main",
		"newName": "blocked_name",
	}); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("expected MCP readOnly error, got %v", err)
	}
	if _, err := m.CallTool(ctx, sessRO.ID, "analysis.rename", map[string]any{
		"address": "_main",
		"newName": "blocked_name",
	}); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("expected worker-side readOnly error, got %v", err)
	}
	if sessRO.LogPath == "" {
		t.Fatal("expected worker logPath to be recorded")
	}
	if _, err := os.Stat(sessRO.LogPath); err != nil {
		t.Fatalf("worker log file missing: %v", err)
	}
}
