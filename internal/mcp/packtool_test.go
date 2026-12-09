package mcp

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jig/internal/pack"
	"jig/internal/session"
)

type fakeWorkerHandler func(tool string, args map[string]any) (any, error)

func startFakeWorker(t *testing.T, hubAddr, instanceID, targetPath string, handler fakeWorkerHandler) func() {
	t.Helper()
	conn, err := net.Dial("tcp", hubAddr)
	if err != nil {
		t.Fatalf("dial hub: %v", err)
	}
	send := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		var hdr [4]byte
		binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
		if _, err := conn.Write(hdr[:]); err != nil {
			return err
		}
		_, err = conn.Write(b)
		return err
	}
	if err := send(map[string]any{
		"type":       "hello",
		"instanceId": instanceID,
		"payload": map[string]any{
			"inputPath":    targetPath,
			"databasePath": targetPath + ".i64",
			"alias":        strings.TrimSuffix(filepath.Base(targetPath), filepath.Ext(targetPath)),
		},
	}); err != nil {
		t.Fatalf("send hello: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(conn, hdr[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(hdr[:])
			buf := make([]byte, n)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			var msg struct {
				Type    string         `json:"type"`
				ID      string         `json:"id"`
				Payload map[string]any `json:"payload"`
			}
			if err := json.Unmarshal(buf, &msg); err != nil {
				return
			}
			if msg.Type == "shutdown" {
				return
			}
			if msg.Type == "tool_call" {
				tool, _ := msg.Payload["tool"].(string)
				args, _ := msg.Payload["arguments"].(map[string]any)
				res, herr := handler(tool, args)
				payload := map[string]any{"ok": herr == nil, "result": res}
				if herr != nil {
					payload["error"] = herr.Error()
				}
				_ = send(map[string]any{
					"type":       "tool_result",
					"id":         msg.ID,
					"instanceId": instanceID,
					"payload":    payload,
				})
			}
		}
	}()
	return func() {
		_ = conn.Close()
		<-done
	}
}

func waitReady(t *testing.T, m *session.Manager, id string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := m.ResolveReadyID(id); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("session %s did not become ready", id)
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func TestMCPPackToolsEndToEnd(t *testing.T) {
	hubAddr := freeLocalAddr(t)
	m := session.NewManager()
	if err := m.StartHub(hubAddr); err != nil {
		t.Fatal(err)
	}
	defer m.CloseHub()

	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.tsv")
	codecPath := filepath.Join(dir, "codec.tsv")
	dstrPath := filepath.Join(dir, "dstr.tsv")

	if err := os.WriteFile(catPath, []byte(
		"category\tpacket_id\tpacket_id_hex\tpacket_name\tis_end\thandler_va\tcontext_va\tinsert_seq\tinsert_times\n"+
			"CMD\t516\t0x204\tENUM_CMDPACKET_USE_STACKABLE_ACTION\tfalse\t0x01d12340\t0x0\t0\t0\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codecPath, []byte(
		"category\tpacket_id\tpacket_id_hex\tpacket_name\thandler_va\tfield_index\tdepth\treader\tsize\tcall_va\treader_va\n"+
			"CMD\t516\t0x204\tENUM_CMDPACKET_USE_STACKABLE_ACTION\t0x01d12340\t0\t0\tu8\t1\t0x01d12360\t0x02e00c70\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstrPath, []byte("id\ttext\n40501\t宠物已满级无法升级\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	packJSON := `{
  "id": "dnf90",
  "name": "DNF90",
  "tools": [
    {"name": "ida_dnf90_packet_fields", "kind": "fields_from_calls", "config": {"catalog": "catalog.tsv", "codec": "codec.tsv", "depth": 0}},
    {"name": "ida_dnf90_packet_dossier", "kind": "packet_dossier", "config": {
      "catalog": "catalog.tsv", "codec": "codec.tsv", "strings": "dstr.tsv",
      "putHeaderVa": "0x02d7c660", "dynamicRegisterVas": ["0x01c09060"],
      "globalErrorFuncs": ["0x02c283f0"], "stackPrefixLen": 13,
      "stackPrefixWrappers": ["0x01cd2ac0"],
      "stackPrefixRanges": [{"start": "0x055ba000", "end": "0x05c8c000"}],
      "refTarget": "df_game_r"
    }},
    {"name": "ida_dnf90_error_table", "kind": "error_table", "config": {"catalog": "catalog.tsv", "strings": "dstr.tsv", "globalErrorFuncs": ["0x02c283f0"]}},
    {"name": "ida_dnf90_c2s_senders", "kind": "c2s_senders", "config": {
      "catalog": "catalog.tsv", "strings": "dstr.tsv",
      "putHeaderVa": "0x02d7c660", "dynamicRegisterVas": ["0x01c09060"],
      "stackPrefixLen": 13, "stackPrefixWrappers": ["0x01cd2ac0"],
      "stackPrefixRanges": [{"start": "0x055ba000", "end": "0x05c8c000"}]
    }},
    {"name": "ida_dnf90_dstr", "kind": "string_lookup", "config": {"strings": "dstr.tsv"}}
  ]
}`
	if err := os.WriteFile(filepath.Join(dir, "pack.json"), []byte(packJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	stopClient := startFakeWorker(t, hubAddr, "cli11111", "/tmp/DNF.unpacked.exe", func(tool string, args map[string]any) (any, error) {
		switch tool {
		case "analysis.get_function":
			addr, _ := args["address"].(string)
			switch addr {
			case "0x1d12360":
				return map[string]any{"addr": "0x1d12340", "name": "sub_1D12340"}, nil
			case "0x2d7c660":
				return map[string]any{"addr": "0x2d7c660", "name": "PacketBuf::put_header"}, nil
			case "0x1c09060":
				return map[string]any{"addr": "0x1c09060", "name": "RegisterCmdHandler"}, nil
			case "0x1cd2ac0":
				return map[string]any{"addr": "0x1cd2ac0", "name": "sub_1CD2AC0"}, nil
			}
			return map[string]any{"addr": addr, "name": "fn"}, nil
		case "analysis.calls":
			return map[string]any{
				"calls": []any{
					map[string]any{"callSite": "0x1d12360", "callee": "0x2e00c70", "assignedTo": "errCode", "assignedNice": true},
				},
			}, nil
		case "analysis.decompile":
			return map[string]any{
				"addr":       "0x1d12340",
				"name":       "sub_1D12340",
				"totalLines": 8,
				"startLine":  1,
				"endLine":    8,
				"truncated":  false,
				"code":       "int sub_1D12340(int errCode) {\n  switch ( errCode ) {\n    case 23:\n      sub_2C283F0(40501);\n      break;\n  }\n  return 0;\n}",
			}, nil
		case "analysis.search_imm":
			return map[string]any{
				"value": 516,
				"n":     2,
				"hits": []any{
					map[string]any{"addr": "0x1900108", "funcAddr": "0x1900100", "function": "SendUseStackableAction", "text": "push 204h"},
					map[string]any{"addr": "0x1c09908", "funcAddr": "0x1c09900", "function": "InitHandlers", "text": "push 204h"},
				},
				"truncated": false,
			}, nil
		case "analysis.disassemble":
			addr, _ := args["address"].(string)
			if addr == "0x1900108" {
				return map[string]any{"text": "0x1900108: push 204h\n0x190010d: call sub_1CD2AC0\n0x1900112: call PacketBuf::put_header"}, nil
			}
			return map[string]any{"text": "0x1c09908: push 204h\n0x1c0990d: call RegisterCmdHandler"}, nil
		case "analysis.xrefs":
			return map[string]any{
				"data": []any{
					map[string]any{"addr": "0x1800050", "function": "OnClickUseItem", "funcAddr": "0x1800000"},
				},
			}, nil
		case "analysis.list_strings":
			return map[string]any{"data": []any{}, "total": 0}, nil
		}
		return map[string]any{}, nil
	})
	defer stopClient()

	stopRef := startFakeWorker(t, hubAddr, "ref22222", "/tmp/df_game_r.i64", func(tool string, args map[string]any) (any, error) {
		if tool == "analysis.list_functions" {
			return map[string]any{
				"data": []any{
					map[string]any{"addr": "0x8051234", "name": "Dispatcher_UseStackableAction::dispatch", "size": 312},
				},
			}, nil
		}
		return map[string]any{}, nil
	})
	defer stopRef()

	waitReady(t, m, "cli11111")
	waitReady(t, m, "ref22222")
	if _, err := m.AttachPack("cli11111", dir); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Sessions: m}

	// 1. Unknown argument rejected immediately with valid arg hints.
	_, _, err := srv.dispatchTool(context.Background(), "ida_list_strings", map[string]any{
		"target": "dnf90",
		"query":  "should_fail",
	})
	if err == nil || !strings.Contains(err.Error(), "不支持参数 query") || !strings.Contains(err.Error(), "filter") {
		t.Fatalf("expected unknown arg rejection, got %v", err)
	}

	// 2. Readable target alias works for core tool.
	_, label, err := srv.dispatchTool(context.Background(), "ida_list_strings", map[string]any{
		"target": "dnf90",
		"filter": "ok",
	})
	if err != nil || label != "DNF.unpacked.exe" {
		t.Fatalf("expected target alias dispatch ok, label=%q err=%v", label, err)
	}

	// 3. Packet dossier works WITHOUT instanceId/target even though 2 sessions are open!
	rawDossier, label, err := srv.dispatchTool(context.Background(), "ida_dnf90_packet_dossier", map[string]any{
		"packetName": "ENUM_CMDPACKET_USE_STACKABLE_ACTION",
	})
	if err != nil {
		t.Fatalf("packet_dossier failed: %v", err)
	}
	if label != "DNF.unpacked.exe" {
		t.Fatalf("unexpected label %q", label)
	}
	dossier := rawDossier.(map[string]any)
	fields := dossier["fields"].([]pack.Field)
	if len(fields) != 1 || fields[0].Name != "errCode" {
		t.Fatalf("unexpected fields: %+v", fields)
	}
	warn, _ := dossier["stackPrefixWarning"].(string)
	if !strings.Contains(warn, "13 字节") {
		t.Fatalf("expected 13B stackPrefixWarning, got %q", warn)
	}
	decompileObj := dossier["handlerDecompile"].(map[string]any)
	if !strings.Contains(decompileObj["code"].(string), "dstr[40501]") {
		t.Fatalf("expected inline dstr annotation in dossier code: %v", decompileObj["code"])
	}
	refObj := dossier["ref"].(map[string]any)
	if len(refObj["matches"].([]map[string]any)) != 1 {
		t.Fatalf("expected 1 df_game_r ref match: %+v", refObj)
	}

	// 4. Error table + explicit dstrIds.
	rawErrTbl, _, err := srv.dispatchTool(context.Background(), "ida_dnf90_error_table", map[string]any{
		"packetName": "USE_STACKABLE_ACTION",
		"dstrIds":    []any{float64(40501)},
	})
	if err != nil {
		t.Fatalf("error_table failed: %v", err)
	}
	errTbl := rawErrTbl.(map[string]any)
	if len(errTbl["errorTable"].([]pack.ErrorEntry)) != 1 {
		t.Fatalf("unexpected errorTable: %+v", errTbl)
	}

	// 5. String lookup with findXrefs.
	rawStr, _, err := srv.dispatchTool(context.Background(), "ida_dnf90_dstr", map[string]any{
		"query":     "满级",
		"findXrefs": true,
	})
	if err != nil {
		t.Fatalf("string_lookup failed: %v", err)
	}
	strRes := rawStr.(map[string]any)
	if strRes["n"].(int) != 1 {
		t.Fatalf("unexpected string_lookup result: %+v", strRes)
	}
}
