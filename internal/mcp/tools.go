package mcp

import (
	"fmt"
	"sort"
	"strings"

	"jig/internal/pack"
)

type toolDef struct {
	name        string
	title       string
	desc        string
	worker      string // empty: handled in this process
	readOnly    bool
	destructive bool
	idempotent  bool
	required    []string
	properties  map[string]any
}

func coreTools() []toolDef {
	addr := map[string]any{
		"type":        "string",
		"description": "Address or name. 0xhex, sub_X, or a symbol. Alias: query.",
	}
	instance := map[string]any{
		"type":        "string",
		"description": "idalib session id, alias, targetName, or packId (from ida_list_targets). Required when more than one session is ready.",
	}
	target := map[string]any{
		"type":        "string",
		"description": "Human-readable alias for instanceId (e.g. packId, binary stem, or session id).",
	}
	offset := map[string]any{"type": "integer", "description": "Page start.", "default": 0}
	count := map[string]any{"type": "integer", "description": "Page size, 1–1000.", "default": 100}
	filter := map[string]any{"type": "string", "description": "Case-insensitive substring."}

	loadOptions := map[string]any{
		"type":        "object",
		"description": "Optional IDA import switches for a newly spawned worker (raw binaries / firmware).",
		"properties": map[string]any{
			"processor":  map[string]any{"type": "string", "description": "IDA processor module name (e.g. metapc, arm, arm64)."},
			"fileType":   map[string]any{"type": "string", "description": "IDA loader/file type selector (passed to -T)."},
			"imageBase":  map[string]any{"type": "string", "description": "16-byte aligned image base address (hex or integer, e.g. \"0x08000000\")."},
			"entryPoint": map[string]any{"type": "string", "description": "Optional entry point address for raw blobs."},
		},
	}

	return []toolDef{
		{name: "ida_list_targets", title: "List active IDA sessions", desc: "List active headless idalib sessions.", readOnly: true, idempotent: true},
		{name: "ida_open", title: "Open binary or IDB", desc: "Open a binary or IDA database in a headless idalib worker. Probes .id0 lock/crash state before launch.",
			required: []string{"path"},
			properties: map[string]any{
				"path":        map[string]any{"type": "string", "description": "File to open. Not rewritten to a sibling .i64."},
				"pack":        map[string]any{"type": "string", "description": "Optional pack.json or its directory."},
				"readOnly":    map[string]any{"type": "boolean", "description": "Open in read-only mode (blocks rename, comments, type edits, save, and create=true).", "default": false},
				"loadOptions": loadOptions,
			}},
		{name: "ida_close_target", title: "Close IDA session", desc: "Close an active idalib session. UI-opened sessions require force=true.", destructive: true,
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"force":      map[string]any{"type": "boolean", "description": "Force closing a protected session that was opened in the Jig UI.", "default": false},
			}},
		{name: "ida_save_target", title: "Save IDA database", desc: "Save the IDA database for an active session.", worker: "session.save", idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target}},
		{name: "ida_ping_target", title: "Ping IDA worker", desc: "Ping one idalib worker.", worker: "target.ping", readOnly: true, idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target}},
		{name: "ida_get_metadata", title: "Get database metadata", desc: "Return binary and database metadata for a session.", worker: "target.get_metadata", readOnly: true, idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target}},
		{name: "ida_start_auto_analysis", title: "Start auto-analysis", desc: "Enable background auto-analysis pumping.", worker: "session.start_auto_analysis", idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target}},
		{name: "ida_stop_auto_analysis", title: "Stop auto-analysis", desc: "Stop background auto-analysis pumping.", worker: "session.stop_auto_analysis", idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target}},
		{name: "ida_list_functions", title: "List functions", desc: "List functions from an IDA database.", worker: "analysis.list_functions", readOnly: true, idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target, "offset": offset, "count": count, "filter": filter}},
		{name: "ida_get_function", title: "Get function info", desc: "Resolve one function by address or name.", worker: "analysis.get_function", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId": instance, "target": target, "address": addr, "query": addr,
				"create": map[string]any{"type": "boolean", "description": "Create a function if none exists (blocked in readOnly mode).", "default": false},
			}},
		{name: "ida_decompile", title: "Decompile function", desc: "Decompile one function with Hex-Rays. Supports line slicing (startLine/endLine/maxLines), grep filtering, and optional lvars.", worker: "analysis.decompile", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId":   instance,
				"target":       target,
				"address":      addr,
				"query":        addr,
				"create":       map[string]any{"type": "boolean", "default": false},
				"includeLvars": map[string]any{"type": "boolean", "description": "Include Hex-Rays local variables array.", "default": false},
				"startLine":    map[string]any{"type": "integer", "description": "1-based first line to return.", "default": 1},
				"endLine":      map[string]any{"type": "integer", "description": "1-based last line to return (0 = to end).", "default": 0},
				"maxLines":     map[string]any{"type": "integer", "description": "Maximum lines to return (0 = unlimited).", "default": 0},
				"grep":         map[string]any{"type": "string", "description": "Case-insensitive line filter (returns matching lines with ±2 lines of context)."},
			}},
		{name: "ida_decompile_batch", title: "Batch decompile functions", desc: "Decompile up to 8 functions in a single round-trip.", worker: "analysis.decompile_batch", readOnly: true, idempotent: true,
			required: []string{"addresses"},
			properties: map[string]any{
				"instanceId":      instance,
				"target":          target,
				"addresses":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Up to 8 function addresses or names."},
				"includeLvars":    map[string]any{"type": "boolean", "default": false},
				"maxLinesPerFunc": map[string]any{"type": "integer", "default": 250},
				"create":          map[string]any{"type": "boolean", "default": false},
			}},
		{name: "ida_disassemble", title: "Disassemble instructions", desc: "Return disassembly for a function or an instruction window around an address (auto-switches to window mode when address is mid-function or before/after is set).", worker: "analysis.disassemble", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"address":    addr,
				"query":      addr,
				"mode":       map[string]any{"type": "string", "enum": []string{"function", "window"}, "description": "Disassembly mode. Auto-selects window when address is not a function start or before/after is set."},
				"before":     map[string]any{"type": "integer", "description": "Instructions before address in window mode.", "default": 8},
				"after":      map[string]any{"type": "integer", "description": "Instructions from address onward in window mode.", "default": 40},
				"maxLines":   map[string]any{"type": "integer", "default": 200},
				"compact":    map[string]any{"type": "boolean", "description": "Return compact multi-line text instead of structured per-line objects.", "default": true},
			}},
		{name: "ida_xrefs", title: "List cross-references", desc: "List code and data cross-references to or from an address.", worker: "analysis.xrefs", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId":   instance,
				"target":       target,
				"address":      addr,
				"query":        addr,
				"kind":         map[string]any{"type": "string", "enum": []string{"code", "data", "both"}, "default": "both"},
				"direction":    map[string]any{"type": "string", "enum": []string{"to", "from", "both"}, "default": "both"},
				"max":          map[string]any{"type": "integer", "default": 200},
				"uniqueByFunc": map[string]any{"type": "boolean", "description": "Deduplicate references by containing function.", "default": false},
				"filterFunc":   map[string]any{"type": "string", "description": "Case-insensitive substring filter on containing function name."},
			}},
		{name: "ida_xrefs_batch", title: "Batch cross-references", desc: "List cross-references for up to 16 addresses or symbols in a single round-trip.", worker: "analysis.xrefs_batch", readOnly: true, idempotent: true,
			required: []string{"addresses"},
			properties: map[string]any{
				"instanceId":   instance,
				"target":       target,
				"addresses":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Up to 16 addresses or symbol names."},
				"kind":         map[string]any{"type": "string", "enum": []string{"code", "data", "both"}, "default": "both"},
				"direction":    map[string]any{"type": "string", "enum": []string{"to", "from", "both"}, "default": "to"},
				"maxPerAddr":   map[string]any{"type": "integer", "description": "Maximum references per address (1–200).", "default": 50},
				"uniqueByFunc": map[string]any{"type": "boolean", "description": "Deduplicate references by containing function.", "default": true},
				"filterFunc":   map[string]any{"type": "string", "description": "Case-insensitive substring filter on containing function name."},
			}},
		{name: "ida_callgraph", title: "Traverse call graph", desc: "Traverse multi-hop callers and/or callees starting from a function (depth 1–4).", worker: "analysis.callgraph", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"address":    addr,
				"query":      addr,
				"direction":  map[string]any{"type": "string", "enum": []string{"callers", "callees", "both"}, "default": "callers"},
				"depth":      map[string]any{"type": "integer", "description": "Traversal hop depth (1–4).", "default": 2},
				"maxNodes":   map[string]any{"type": "integer", "description": "Maximum distinct functions to return (1–200).", "default": 60},
				"maxEdges":   map[string]any{"type": "integer", "description": "Maximum call edges to return (1–400).", "default": 120},
				"filterFunc": map[string]any{"type": "string", "description": "Optional case-insensitive substring filter on discovered neighbor function names."},
			}},
		{name: "ida_callees", title: "List direct callees", desc: "Distinct call targets inside one function body.", worker: "analysis.callees", readOnly: true, idempotent: true,
			required:   []string{"address"},
			properties: map[string]any{"instanceId": instance, "target": target, "address": addr, "query": addr, "max": map[string]any{"type": "integer", "default": 200}}},
		{name: "ida_calls", title: "List Hex-Rays call sites", desc: "Hex-Rays call sites in one function, with assigned lvar or out-pointer arg when present.", worker: "analysis.calls", readOnly: true, idempotent: true,
			required:   []string{"address"},
			properties: map[string]any{"instanceId": instance, "target": target, "address": addr, "query": addr, "max": map[string]any{"type": "integer", "default": 200}}},
		{name: "ida_lvars", title: "List Hex-Rays local variables", desc: "Hex-Rays local variables for one function.", worker: "analysis.lvars", readOnly: true, idempotent: true,
			required:   []string{"address"},
			properties: map[string]any{"instanceId": instance, "target": target, "address": addr, "query": addr}},
		{name: "ida_list_strings", title: "List strings", desc: "List cached strings from an IDA database, with optional regex and data xrefs.", worker: "analysis.list_strings", readOnly: true, idempotent: true,
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"offset":     offset,
				"count":      count,
				"filter":     filter,
				"regex":      map[string]any{"type": "boolean", "description": "Treat filter as a regular expression.", "default": false},
				"withXrefs":  map[string]any{"type": "boolean", "description": "Include up to 8 data xrefs per returned string.", "default": false},
			}},
		{name: "ida_list_imports", title: "List imports", desc: "List imports from an IDA database.", worker: "analysis.list_imports", readOnly: true, idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target, "offset": offset, "count": count, "filter": filter}},
		{name: "ida_get_bytes", title: "Read raw bytes", desc: "Read raw bytes from an IDA database.", worker: "analysis.get_bytes", readOnly: true, idempotent: true,
			required:   []string{"address"},
			properties: map[string]any{"instanceId": instance, "target": target, "address": addr, "query": addr, "size": map[string]any{"type": "integer", "default": 16}}},
		{name: "ida_read_string", title: "Read string at address", desc: "Read a NUL-terminated ASCII, UTF-8, or UTF-16LE string at an address.", worker: "analysis.read_string", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"address":    addr,
				"query":      addr,
				"encoding":   map[string]any{"type": "string", "enum": []string{"auto", "ascii", "utf8", "utf16"}, "default": "auto"},
				"maxLen":     map[string]any{"type": "integer", "description": "Maximum code units to read (1–8192).", "default": 512},
			}},
		{name: "ida_read_table", title: "Read pointer/integer table", desc: "Read a contiguous table of integers or pointers (e.g. vtable, jump table, handler table) with optional symbol resolution.", worker: "analysis.read_table", readOnly: true, idempotent: true,
			required: []string{"address"},
			properties: map[string]any{
				"instanceId":   instance,
				"target":       target,
				"address":      addr,
				"query":        addr,
				"count":        map[string]any{"type": "integer", "description": "Number of entries (1–2000).", "default": 32},
				"entrySize":    map[string]any{"type": "integer", "description": "Bytes per entry: 1, 2, 4, or 8 (defaults to binary pointer width)."},
				"resolveNames": map[string]any{"type": "boolean", "description": "Resolve symbol names for pointer-sized entries.", "default": true},
			}},
		{name: "ida_get_type", title: "Inspect local types", desc: "Inspect a local struct/union/enum layout by name, or list/search local types when name is omitted.", worker: "analysis.get_type", readOnly: true, idempotent: true,
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"name":       map[string]any{"type": "string", "description": "Exact local type name to inspect."},
				"filter":     filter,
				"offset":     offset,
				"count":      count,
			}},
		{name: "ida_set_type", title: "Apply C type declaration", desc: "Apply a C prototype or type declaration to a function, data address, or Hex-Rays local variable.", worker: "analysis.set_type", idempotent: true,
			required: []string{"address", "decl"},
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"address":    addr,
				"query":      addr,
				"decl":       map[string]any{"type": "string", "description": "C declaration or type (e.g. \"int __thiscall fn(MyStruct *this, int a2)\" or \"MyStruct *\")."},
				"kind":       map[string]any{"type": "string", "enum": []string{"auto", "function", "data", "lvar"}, "default": "auto"},
				"lvarName":   map[string]any{"type": "string", "description": "Hex-Rays local variable name (required when kind is lvar)."},
			}},
		{name: "ida_define_type", title: "Define local C types", desc: "Parse and store C struct, union, enum, or typedef declarations into the database Local Types.", worker: "analysis.define_type", idempotent: true,
			required: []string{"decl"},
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"decl":       map[string]any{"type": "string", "description": "One or more C type declarations (e.g. \"struct Foo { int a; short b; };\")."},
				"replace":    map[string]any{"type": "boolean", "description": "Overwrite existing local types with the same name.", "default": true},
			}},
		{name: "ida_search_imm", title: "Search immediate operands", desc: "Search executable code (default) or the entire binary for instructions containing an immediate integer operand (e.g. opcode, error code, string ID).", worker: "analysis.search_imm", readOnly: true, idempotent: true,
			required: []string{"value"},
			properties: map[string]any{
				"instanceId":   instance,
				"target":       target,
				"value":        map[string]any{"description": "Immediate value as integer or hex string (e.g. 1032 or \"0x408\")."},
				"start":        map[string]any{"type": "string", "description": "Optional start address to resume search."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum hits (1–500).", "default": 50},
				"uniqueByFunc": map[string]any{"type": "boolean", "description": "Return at most one hit per containing function.", "default": false},
				"codeOnly":     map[string]any{"type": "boolean", "description": "Restrict search to executable code instructions (skip .rdata/.data bytes).", "default": true},
			}},
		{name: "ida_search_bytes", title: "Search byte patterns", desc: "Search segments for a hex byte pattern with wildcards (e.g. \"68 08 04 00 00 E8 ?? ?? ?? ??\").", worker: "analysis.search_bytes", readOnly: true, idempotent: true,
			required: []string{"pattern"},
			properties: map[string]any{
				"instanceId": instance,
				"target":     target,
				"pattern":    map[string]any{"type": "string", "description": "Space-separated hex bytes with ?? wildcards."},
				"start":      map[string]any{"type": "string", "description": "Optional start address."},
				"limit":      map[string]any{"type": "integer", "description": "Maximum hits (1–500).", "default": 50},
				"codeOnly":   map[string]any{"type": "boolean", "description": "Restrict search to executable segments.", "default": false},
			}},
		{name: "ida_search_text", title: "Search disassembly text", desc: "Search IDA's rendered listing with a bounded paged scanner.", worker: "analysis.search_text", readOnly: true, idempotent: true,
			required: []string{"pattern"},
			properties: map[string]any{
				"instanceId":    instance,
				"target":        target,
				"pattern":       map[string]any{"type": "string"},
				"start":         map[string]any{"type": "string", "description": "Optional resume address."},
				"limit":         map[string]any{"type": "integer", "default": 30},
				"scanLimit":     map[string]any{"type": "integer", "default": 25000},
				"timeLimitMs":   map[string]any{"type": "integer", "default": 10000},
				"regex":         map[string]any{"type": "boolean", "default": false},
				"caseSensitive": map[string]any{"type": "boolean", "default": false},
				"include":       map[string]any{"type": "string", "enum": []string{"all", "disasm", "name", "comment"}, "default": "all"},
				"codeOnly":      map[string]any{"type": "boolean", "default": true},
			}},
		{name: "ida_rename", title: "Rename symbol or lvar", desc: "Rename a function, data address, or Hex-Rays lvar.", worker: "analysis.rename", idempotent: true,
			required: []string{"address", "newName"},
			properties: map[string]any{
				"instanceId": instance, "target": target, "address": addr, "query": addr,
				"newName": map[string]any{"type": "string"},
				"oldName": map[string]any{"type": "string", "description": "Required when kind is lvar."},
				"kind":    map[string]any{"type": "string", "enum": []string{"function", "data", "lvar"}, "default": "function"},
			}},
		{name: "ida_set_comment", title: "Set address comment", desc: "Set a regular or repeatable comment at an address.", worker: "analysis.set_comment", idempotent: true,
			required:   []string{"address", "text"},
			properties: map[string]any{"instanceId": instance, "target": target, "address": addr, "query": addr, "text": map[string]any{"type": "string"}, "repeatable": map[string]any{"type": "boolean", "default": false}}},
		{name: "ida_attach_pack", title: "Attach analysis pack", desc: "Attach a project analysis pack to a session.", idempotent: true,
			required:   []string{"path"},
			properties: map[string]any{"instanceId": instance, "target": target, "path": map[string]any{"type": "string", "description": "pack.json or the directory that contains it."}}},
		{name: "ida_detach_pack", title: "Detach analysis pack", desc: "Detach the analysis pack from a session.", idempotent: true,
			properties: map[string]any{"instanceId": instance, "target": target}},
	}
}

func workerToolMap() map[string]string {
	m := map[string]string{}
	for _, t := range coreTools() {
		if t.worker != "" {
			m[t.name] = t.worker
		}
	}
	return m
}

func coreToolNames() map[string]struct{} {
	m := map[string]struct{}{}
	for _, t := range coreTools() {
		m[t.name] = struct{}{}
	}
	return m
}

func coreToolByName(name string) (toolDef, bool) {
	for _, t := range coreTools() {
		if t.name == name {
			return t, true
		}
	}
	return toolDef{}, false
}

func inputSchemaForPackTool(t pack.Tool) map[string]any {
	instance := map[string]any{"type": "string", "description": "idalib session id, alias, targetName, or packId."}
	target := map[string]any{"type": "string", "description": "Alias for instanceId."}
	packetName := map[string]any{"type": "string", "description": "Full or short packet enum name (e.g. ENUM_CMDPACKET_SEAL_CREATURE or SEAL_CREATURE)."}
	category := map[string]any{"type": "string", "description": "CMD or NOTI."}
	packetID := map[string]any{"type": "integer", "description": "Numeric packet id (optional when packetName is provided)."}
	address := map[string]any{"type": "string", "description": "Handler address (0xhex or sub_X)."}

	switch t.Kind {
	case pack.KindPacketDossier:
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"instanceId":       instance,
				"target":           target,
				"packetName":       packetName,
				"category":         category,
				"packetId":         packetID,
				"address":          address,
				"query":            address,
				"includeDecompile": map[string]any{"type": "boolean", "description": "Decompile handler and annotate string IDs.", "default": true},
				"includeSenders":   map[string]any{"type": "boolean", "description": "Search C2S senders and dynamic registrations by packet immediate.", "default": true},
				"includeRef":       map[string]any{"type": "boolean", "description": "Query configured refTarget session for historical dispatchers.", "default": true},
				"maxCodeLines":     map[string]any{"type": "integer", "description": "Maximum lines of handler pseudocode to return.", "default": 220},
			},
		}
	case pack.KindErrorTable:
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"instanceId": instance,
				"target":     target,
				"packetName": packetName,
				"category":   category,
				"packetId":   packetID,
				"address":    address,
				"query":      address,
				"dstrIds":    map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Optional explicit string IDs to resolve alongside handler error branches."},
			},
		}
	case pack.KindC2SSenders:
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"instanceId":   instance,
				"target":       target,
				"packetName":   packetName,
				"category":     category,
				"packetId":     packetID,
				"decompile":    map[string]any{"type": "boolean", "description": "Decompile top matched sender functions.", "default": false},
				"maxDecompile": map[string]any{"type": "integer", "description": "Maximum sender functions to decompile when decompile=true (1–6).", "default": 4},
			},
		}
	case pack.KindStringLookup:
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"instanceId": instance,
				"target":     target,
				"id":         map[string]any{"type": "integer", "description": "Exact string table ID."},
				"ids":        map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "Batch of exact string IDs."},
				"query":      map[string]any{"type": "string", "description": "Case-insensitive substring (or numeric ID) to search in the string table."},
				"limit":      map[string]any{"type": "integer", "description": "Maximum results for query search (1–200).", "default": 30},
				"findXrefs":  map[string]any{"type": "boolean", "description": "Also search binary immediates for referencing client functions (up to 5 matched IDs).", "default": false},
			},
		}
	default: // KindFieldsFromCalls
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"instanceId": instance,
				"target":     target,
				"packetName": packetName,
				"address":    address,
				"query":      address,
				"category":   category,
				"packetId":   packetID,
			},
		}
	}
}

func validateArgsAgainstSchema(toolName string, schema map[string]any, args map[string]any) error {
	if len(args) == 0 {
		return nil
	}
	props, _ := schema["properties"].(map[string]any)
	var unknown []string
	for k := range args {
		if _, ok := props[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	valid := make([]string, 0, len(props))
	for k := range props {
		valid = append(valid, k)
	}
	sort.Strings(valid)
	return fmt.Errorf("%s 不支持参数 %s（支持: %s）", toolName, strings.Join(unknown, ", "), strings.Join(valid, ", "))
}

func toolDefinitionsFor(packs []*pack.Pack) []map[string]any {
	out := make([]map[string]any, 0, 44)
	seen := map[string]struct{}{}
	for _, t := range coreTools() {
		seen[t.name] = struct{}{}
		props := t.properties
		if props == nil {
			props = map[string]any{}
		}
		schema := map[string]any{"type": "object", "properties": props}
		if len(t.required) > 0 {
			schema["required"] = t.required
		}
		annotations := map[string]any{
			"readOnlyHint":    t.readOnly,
			"destructiveHint": t.destructive,
			"idempotentHint":  t.idempotent,
			"openWorldHint":   false,
		}
		entry := map[string]any{
			"name":        t.name,
			"description": t.desc,
			"inputSchema": schema,
			"annotations": annotations,
		}
		if t.title != "" {
			entry["title"] = t.title
		}
		out = append(out, entry)
	}
	for _, p := range packs {
		if p == nil {
			continue
		}
		for _, t := range p.Tools {
			if _, ok := seen[t.Name]; ok {
				continue
			}
			seen[t.Name] = struct{}{}
			out = append(out, map[string]any{
				"name":        t.Name,
				"title":       t.Name + " (" + p.ID + ")",
				"description": t.Description + " (pack " + p.ID + ")",
				"inputSchema": inputSchemaForPackTool(t),
				"annotations": map[string]any{
					"readOnlyHint":    true,
					"destructiveHint": false,
					"idempotentHint":  true,
					"openWorldHint":   false,
				},
			})
		}
	}
	return out
}
