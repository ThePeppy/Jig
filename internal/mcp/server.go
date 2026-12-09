// Package mcp implements the Streamable HTTP / JSON-RPC 2.0 MCP server on 127.0.0.1:9401.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"jig/internal/intake"
	"jig/internal/pack"
	"jig/internal/session"
	"jig/internal/trace"
)

// Server serves /mcp and /health over HTTP.
type Server struct {
	Addr     string
	Sessions *session.Manager
	Traces   *trace.Store
	IdaDir   func() string

	OnChange func()

	ln  net.Listener
	srv *http.Server

	mu   sync.Mutex
	subs map[chan []byte]struct{}
	seq  atomic.Uint64
}

type rpcRequest struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Method  string         `json:"method"`
	Params  map[string]any `json:"params"`
}

// Start begins listening on s.Addr (defaults to "127.0.0.1:9401").
func (s *Server) Start() error {
	addr := s.Addr
	if addr == "" {
		addr = "127.0.0.1:9401"
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.ln = ln

	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/mcp", s.handleMCP)

	s.srv = &http.Server{Handler: mux}
	go func() {
		_ = s.srv.Serve(ln)
	}()
	return nil
}

// URL returns the active MCP endpoint URL.
func (s *Server) URL() string {
	if s.ln != nil {
		return "http://" + s.ln.Addr().String() + "/mcp"
	}
	return "http://127.0.0.1:9401/mcp"
}

// Close shuts down the HTTP server.
func (s *Server) Close() error {
	s.closeSubs()
	if s.srv != nil {
		return s.srv.Close()
	}
	return nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status": "ok",
		"mcp":    s.URL(),
	})
}

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleSSE(w, r)
		return
	case http.MethodDelete:
		w.WriteHeader(http.StatusOK)
		return
	case http.MethodPost:
		s.handleRPC(w, r)
		return
	default:
		w.Header().Set("Allow", "GET, POST, DELETE")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
	}
}

func (s *Server) handleRPC(w http.ResponseWriter, r *http.Request) {
	var req rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, rpcError(nil, -32700, "Parse error."))
		return
	}
	// JSON-RPC notifications (no id) get 202 Accepted
	if req.ID == nil && req.Method != "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	switch req.Method {
	case "initialize":
		proto := "2025-06-18"
		if v, ok := req.Params["protocolVersion"].(string); ok && v != "" {
			proto = v
		}
		w.Header().Set("Mcp-Session-Id", newMCPSessionID())
		writeJSON(w, http.StatusOK, rpcResult(req.ID, map[string]any{
			"protocolVersion": proto,
			"capabilities": map[string]any{
				"tools": map[string]any{"listChanged": true},
			},
			"serverInfo": map[string]any{
				"name":    "jig",
				"title":   "Jig",
				"version": "0.3.0",
			},
			"instructions": "Address tools accept address or query. Pass instanceId or target (readable alias: packId, binary stem, or session id) when more than one session is ready. Unknown argument keys are rejected immediately. ida_decompile omits lvars by default (pass includeLvars=true) and supports startLine/endLine/maxLines/grep. ida_disassemble auto-switches to window mode for mid-function addresses. Pack tools appear on tools/list after attach and honor notifications/tools/list_changed.",
		}))
	case "ping":
		writeJSON(w, http.StatusOK, rpcResult(req.ID, map[string]any{}))
	case "tools/list":
		var packs []*pack.Pack
		if s.Sessions != nil {
			packs = s.Sessions.AttachedPacks()
		}
		writeJSON(w, http.StatusOK, rpcResult(req.ID, map[string]any{
			"tools": toolDefinitionsFor(packs),
		}))
	case "tools/call":
		res := s.callTool(r.Context(), req.Params)
		writeJSON(w, http.StatusOK, rpcResult(req.ID, res))
	case "resources/list":
		writeJSON(w, http.StatusOK, rpcResult(req.ID, map[string]any{"resources": []any{}}))
	case "prompts/list":
		writeJSON(w, http.StatusOK, rpcResult(req.ID, map[string]any{"prompts": []any{}}))
	default:
		writeJSON(w, http.StatusOK, rpcError(req.ID, -32601, "Method not found: "+req.Method))
	}
}

func (s *Server) callTool(ctx context.Context, params map[string]any) map[string]any {
	name, _ := params["name"].(string)
	args, _ := params["arguments"].(map[string]any)
	if args == nil {
		args = map[string]any{}
	}

	start := time.Now()
	out, target, err := s.dispatchTool(ctx, name, args)
	dur := time.Since(start)

	var text string
	if err != nil {
		text = err.Error()
	} else {
		b, _ := json.MarshalIndent(out, "", "  ")
		text = string(b)
	}

	if s.Traces != nil {
		status := "ok"
		summary := text
		if err != nil {
			status = "error"
		} else {
			var compact bytes.Buffer
			if json.Compact(&compact, []byte(text)) == nil {
				summary = compact.String()
			}
			if len(summary) > 120 {
				summary = summary[:120] + "..."
			}
		}
		if target == "" {
			target = "local"
		}
		var argText string
		if len(args) > 0 {
			if b, jerr := json.MarshalIndent(args, "", "  "); jerr == nil {
				argText = trace.Clip(string(b))
			}
		}
		s.Traces.Append(trace.Entry{
			Timestamp: time.Now(),
			Function:  name,
			Target:    target,
			Duration:  dur,
			Status:    status,
			Summary:   summary,
			Args:      argText,
			Result:    trace.Clip(text),
		})
		if s.OnChange != nil {
			s.OnChange()
		}
	}

	return map[string]any{
		"isError": err != nil,
		"content": []map[string]any{
			{"type": "text", "text": text},
		},
	}
}

func (s *Server) dispatchTool(ctx context.Context, name string, args map[string]any) (any, string, error) {
	if def, isCore := coreToolByName(name); isCore {
		props := def.properties
		if props == nil {
			props = map[string]any{}
		}
		if err := validateArgsAgainstSchema(name, map[string]any{"properties": props}, args); err != nil {
			return nil, "", err
		}
	}

	instanceRef := stringArg(args, "instanceId", "target")

	switch name {
	case "ida_list_targets":
		var list []map[string]any
		for _, sess := range s.Sessions.Sessions() {
			alias := ""
			if sess.Metadata != nil {
				alias, _ = sess.Metadata["alias"].(string)
			}
			item := map[string]any{
				"instanceId":   sess.ID,
				"targetName":   sess.TargetName,
				"sourcePath":   sess.SourcePath,
				"databasePath": sess.DatabasePath,
				"sessionState": sess.State,
				"pid":          sess.PID,
				"packId":       sess.PackID,
				"packPath":     sess.PackPath,
			}
			if alias != "" {
				item["alias"] = alias
			}
			list = append(list, item)
		}
		return map[string]any{"targets": list}, "center", nil

	case "ida_open":
		rawPath, _ := args["path"].(string)
		decision, err := intake.Accept(rawPath)
		if err != nil {
			return nil, filepath.Base(rawPath), err
		}
		idaDir := ""
		if s.IdaDir != nil {
			idaDir = s.IdaDir()
		}
		sess, err := s.Sessions.Launch(ctx, decision.Name, decision.Source, decision.OpenPath, idaDir)
		if err != nil {
			return nil, decision.Name, err
		}
		out := map[string]any{
			"instanceId":   sess.ID,
			"targetName":   sess.TargetName,
			"databasePath": sess.DatabasePath,
			"pid":          sess.PID,
			"state":        sess.State,
		}
		if packPath, _ := args["pack"].(string); packPath != "" {
			p, perr := s.Sessions.AttachPack(sess.ID, packPath)
			if perr != nil {
				out["packError"] = perr.Error()
			} else {
				out["packId"] = p.ID
				out["packPath"] = p.Path
				s.ToolsChanged()
			}
		}
		return out, decision.Name, nil

	case "ida_close_target":
		if instanceRef == "" {
			return nil, "", fmt.Errorf("instanceId or target is required")
		}
		closeID := instanceRef
		if _, ok := s.Sessions.Get(closeID); !ok {
			if resolved, rerr := s.Sessions.ResolveReadyID(instanceRef); rerr == nil {
				closeID = resolved
			}
		}
		err := s.Sessions.Close(closeID)
		if err == nil {
			s.ToolsChanged()
		}
		return map[string]any{"ok": err == nil, "instanceId": closeID}, closeID, err

	case "ida_attach_pack":
		path, _ := args["path"].(string)
		resolvedID, err := s.Sessions.ResolveReadyID(instanceRef)
		if err != nil {
			return nil, instanceRef, err
		}
		p, err := s.Sessions.AttachPack(resolvedID, path)
		if err != nil {
			return nil, resolvedID, err
		}
		s.ToolsChanged()
		return map[string]any{"ok": true, "packId": p.ID, "packPath": p.Path, "instanceId": resolvedID}, resolvedID, nil

	case "ida_detach_pack":
		resolvedID, err := s.Sessions.ResolveReadyID(instanceRef)
		if err != nil {
			return nil, instanceRef, err
		}
		err = s.Sessions.DetachPack(resolvedID)
		if err == nil {
			s.ToolsChanged()
		}
		return map[string]any{"ok": err == nil, "instanceId": resolvedID}, resolvedID, err
	}

	workerTool, isWorker := workerToolMap()[name]
	if !isWorker {
		return s.runPackTool(ctx, instanceRef, name, args)
	}

	resolvedID, err := s.Sessions.ResolveReadyID(instanceRef)
	if err != nil {
		return nil, instanceRef, err
	}
	targetLabel := resolvedID
	if sess, ok := s.Sessions.Get(resolvedID); ok && sess.TargetName != "" {
		targetLabel = sess.TargetName
	}

	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res, err := s.Sessions.CallTool(cctx, resolvedID, workerTool, args)
	return res, targetLabel, err
}

func rpcResult(id any, result any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	}
}

func rpcError(id any, code int, msg string) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
