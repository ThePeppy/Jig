package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"jig/internal/pack"
)

func (s *Server) resolvePackTarget(instanceRef, toolName string) (string, *pack.Pack, pack.Tool, error) {
	if instanceRef != "" {
		resolvedID, err := s.Sessions.ResolveReadyID(instanceRef)
		if err != nil {
			return "", nil, pack.Tool{}, err
		}
		p := s.Sessions.PackOf(resolvedID)
		if p == nil {
			return resolvedID, nil, pack.Tool{}, fmt.Errorf("这个会话没有挂分析包")
		}
		tool, ok := p.Lookup(toolName)
		if !ok {
			return resolvedID, p, pack.Tool{}, fmt.Errorf("分析包 %s 没有工具 %s", p.ID, toolName)
		}
		return resolvedID, p, tool, nil
	}

	// When instanceId/target is omitted, prefer the unique ready session whose pack owns toolName.
	var matchedIDs []string
	var matchedPack *pack.Pack
	var matchedTool pack.Tool
	for _, sess := range s.Sessions.Sessions() {
		p := s.Sessions.PackOf(sess.ID)
		if p == nil {
			continue
		}
		if t, ok := p.Lookup(toolName); ok {
			matchedIDs = append(matchedIDs, sess.ID)
			matchedPack = p
			matchedTool = t
		}
	}
	if len(matchedIDs) == 1 {
		return matchedIDs[0], matchedPack, matchedTool, nil
	}
	if len(matchedIDs) > 1 {
		return "", nil, pack.Tool{}, fmt.Errorf("多个会话挂载了包含 %s 的分析包，请传 instanceId 或 target", toolName)
	}
	// Fallback to standard ready-session resolution for clearer errors.
	resolvedID, err := s.Sessions.ResolveReadyID("")
	if err != nil {
		return "", nil, pack.Tool{}, err
	}
	p := s.Sessions.PackOf(resolvedID)
	if p == nil {
		return resolvedID, nil, pack.Tool{}, fmt.Errorf("这个会话没有挂分析包")
	}
	tool, ok := p.Lookup(toolName)
	if !ok {
		return resolvedID, p, pack.Tool{}, fmt.Errorf("分析包 %s 没有工具 %s", p.ID, toolName)
	}
	return resolvedID, p, tool, nil
}

func (s *Server) runPackTool(ctx context.Context, instanceRef, name string, args map[string]any) (any, string, error) {
	instanceID, p, tool, err := s.resolvePackTarget(instanceRef, name)
	if err != nil {
		return nil, instanceRef, err
	}
	if err := validateArgsAgainstSchema(tool.Name, inputSchemaForPackTool(tool), args); err != nil {
		return nil, instanceID, err
	}
	targetLabel := instanceID
	if sess, ok := s.Sessions.Get(instanceID); ok && sess.TargetName != "" {
		targetLabel = sess.TargetName
	}

	var out any
	switch tool.Kind {
	case pack.KindFieldsFromCalls:
		out, err = s.fieldsFromCalls(ctx, instanceID, p, tool, args)
	case pack.KindPacketDossier:
		out, err = s.packetDossier(ctx, instanceID, p, tool, args)
	case pack.KindErrorTable:
		out, err = s.errorTable(ctx, instanceID, p, tool, args)
	case pack.KindC2SSenders:
		out, err = s.c2sSenders(ctx, instanceID, p, tool, args)
	case pack.KindStringLookup:
		out, err = s.stringLookup(ctx, instanceID, p, tool, args)
	default:
		return nil, targetLabel, fmt.Errorf("不支持 kind %s", tool.Kind)
	}
	return out, targetLabel, err
}

func resolvePacketFromArgs(cfg pack.Config, args map[string]any) (pack.PacketEntry, bool, error) {
	packetName := stringArg(args, "packetName")
	category := stringArg(args, "category")
	address := stringArg(args, "address", "query")
	packetID, hasID := intArgOK(args, "packetId", "packet_id")
	if packetName == "" && !hasID && address == "" {
		return pack.PacketEntry{}, false, fmt.Errorf("需要 packetName、category+packetId 或 address")
	}
	entry, err := pack.LookupPacket(cfg, pack.PacketQuery{
		PacketName:  packetName,
		Category:    category,
		PacketID:    packetID,
		HasPacketID: hasID,
		Handler:     address,
	})
	if err != nil {
		// Allow raw address queries even when the address isn't listed in catalog/codec.
		if address != "" && packetName == "" && !hasID {
			canon, cerr := pack.CanonicalEA(address)
			if cerr != nil {
				return pack.PacketEntry{}, false, fmt.Errorf("address 无效: %s", address)
			}
			return pack.PacketEntry{
				Category:  strings.ToUpper(category),
				HandlerVA: canon,
				Source:    "address",
			}, false, nil
		}
		return pack.PacketEntry{}, false, err
	}
	return entry, true, nil
}

func (s *Server) fieldsFromCalls(ctx context.Context, instanceID string, p *pack.Pack, tool pack.Tool, args map[string]any) (any, error) {
	packetName := stringArg(args, "packetName")
	address := stringArg(args, "address", "query")
	category := stringArg(args, "category")
	packetID, hasID := intArgOK(args, "packetId", "packet_id")

	var resolved pack.PacketEntry
	var resolvedOK bool
	if packetName != "" {
		entry, err := pack.LookupPacket(tool.Config, pack.PacketQuery{
			PacketName:  packetName,
			Category:    category,
			PacketID:    packetID,
			HasPacketID: hasID,
			Handler:     address,
		})
		if err != nil {
			return nil, err
		}
		resolved = entry
		resolvedOK = true
		category = entry.Category
		packetID = entry.PacketID
		if address == "" && entry.HandlerVA != "" && entry.HandlerVA != "0x0" {
			address = entry.HandlerVA
		}
	}
	if address == "" && category == "" && !hasID {
		return nil, fmt.Errorf("需要 packetName、address 或 category+packetId")
	}

	handler, err := pack.HandlerFromCodec(tool.Config, category, packetID, address)
	if err != nil && address == "" {
		return nil, err
	}
	if handler == "" {
		handler = address
	}

	sites, err := pack.CallSites(tool.Config, category, packetID, handler)
	if err != nil {
		return nil, err
	}

	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	funcs := s.functionsForSites(cctx, instanceID, sites, handler)
	var calls []pack.Call
	for _, fn := range funcs {
		fctx, done := context.WithTimeout(cctx, 25*time.Second)
		raw, err := s.Sessions.CallTool(fctx, instanceID, "analysis.calls", map[string]any{
			"address": fn,
			"query":   fn,
			"max":     500,
		})
		done()
		if err != nil {
			continue
		}
		calls = append(calls, parseCalls(raw)...)
	}
	fields, err := pack.FieldsFromCalls(tool.Config, category, packetID, handler, calls)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"pack":      p.ID,
		"tool":      tool.Name,
		"handler":   handler,
		"functions": funcs,
		"fields":    fields,
		"n":         len(fields),
	}
	if resolvedOK {
		out["category"] = resolved.Category
		out["packetId"] = resolved.PacketID
		out["packetName"] = resolved.PacketName
	}
	return out, nil
}

func (s *Server) packetDossier(ctx context.Context, instanceID string, p *pack.Pack, tool pack.Tool, args map[string]any) (any, error) {
	entry, foundInTable, err := resolvePacketFromArgs(tool.Config, args)
	if err != nil {
		return nil, err
	}
	includeDecompile := boolArgDefault(args, "includeDecompile", true)
	includeSenders := boolArgDefault(args, "includeSenders", true)
	includeRef := boolArgDefault(args, "includeRef", true)
	maxCodeLines := intArgDefault(args, "maxCodeLines", 220)
	if maxCodeLines < 20 {
		maxCodeLines = 20
	}
	if maxCodeLines > 2000 {
		maxCodeLines = 2000
	}

	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()

	st, _ := pack.LoadStrings(tool.Config.Strings)
	lookupFuncs := pack.HintTokensFromEAs(tool.Config.StringLookupFuncs)
	hintFuncs := pack.HintTokensFromEAs(tool.Config.GlobalErrorFuncs)

	hasStaticHandler := entry.HandlerVA != "" && entry.HandlerVA != "0x0"

	out := map[string]any{
		"pack":             p.ID,
		"tool":             tool.Name,
		"packet":           entry,
		"foundInTable":     foundInTable,
		"hasStaticHandler": hasStaticHandler,
	}

	// 1. Named fields from codec TSV (if available).
	if len(tool.Config.Codec) > 0 && (entry.Category != "" || entry.HandlerVA != "") {
		sites, serr := pack.CallSites(tool.Config, entry.Category, entry.PacketID, "")
		if serr == nil && len(sites) > 0 {
			funcs := s.functionsForSites(cctx, instanceID, sites, entry.HandlerVA)
			var calls []pack.Call
			for _, fn := range funcs {
				fctx, done := context.WithTimeout(cctx, 20*time.Second)
				raw, cerr := s.Sessions.CallTool(fctx, instanceID, "analysis.calls", map[string]any{
					"address": fn,
					"max":     400,
				})
				done()
				if cerr == nil {
					calls = append(calls, parseCalls(raw)...)
				}
			}
			if fields, ferr := pack.FieldsFromCalls(tool.Config, entry.Category, entry.PacketID, "", calls); ferr == nil {
				out["fields"] = fields
				out["fieldCount"] = len(fields)
			}
		}
	}

	// 2. Static handler decompilation + inline string annotations + error branches.
	if includeDecompile && hasStaticHandler {
		fctx, done := context.WithTimeout(cctx, 35*time.Second)
		raw, derr := s.Sessions.CallTool(fctx, instanceID, "analysis.decompile", map[string]any{
			"address":      entry.HandlerVA,
			"includeLvars": false,
			"maxLines":     maxCodeLines,
		})
		done()
		if derr != nil {
			out["handlerDecompileError"] = derr.Error()
		} else if m, ok := raw.(map[string]any); ok {
			code := asString(m["code"])
			annotated, refs := pack.AnnotatePseudocodeStrict(code, st, lookupFuncs, hintFuncs)
			errTable := pack.ExtractErrorTableStrict(code, st, lookupFuncs, hintFuncs)
			decompileObj := map[string]any{
				"addr":       m["addr"],
				"name":       m["name"],
				"totalLines": m["totalLines"],
				"startLine":  m["startLine"],
				"endLine":    m["endLine"],
				"truncated":  m["truncated"],
				"code":       annotated,
			}
			if e := asString(m["error"]); e != "" {
				decompileObj["error"] = e
			}
			out["handlerDecompile"] = decompileObj
			if len(refs) > 0 {
				out["referencedStrings"] = refs
			}
			if len(errTable) > 0 {
				out["errorTable"] = errTable
			}
		}
	}

	// 3. C2S senders, dynamic registrations, and stack-prefix check.
	hasDynamicReg := false
	hasC2SSender := false
	usesStackPrefix := false
	if includeSenders && (foundInTable || entry.PacketID != 0) {
		sr, serr := s.discoverPacketSenders(cctx, instanceID, tool.Config, entry.PacketID, false, 0)
		if serr != nil {
			out["sendersError"] = serr.Error()
		} else {
			out["c2sSenders"] = sr.Senders
			out["dynamicRegistrations"] = sr.DynamicRegistrations
			out["immHitsTotal"] = sr.TotalImmHits
			out["immHitsTruncated"] = sr.Truncated
			hasDynamicReg = len(sr.DynamicRegistrations) > 0
			hasC2SSender = len(sr.Senders) > 0
			usesStackPrefix = sr.UsesStackPrefix
			if sr.StackPrefixWarning != "" {
				out["stackPrefixWarning"] = sr.StackPrefixWarning
			}
		}
	}

	// 4. Optional historical reference binary lookup (e.g. df_game_r).
	if includeRef && tool.Config.RefTarget != "" && entry.PacketName != "" {
		if refID, rerr := s.Sessions.ResolveReadyID(tool.Config.RefTarget); rerr == nil && refID != instanceID {
			matches := s.searchRefFunctions(cctx, refID, entry.PacketName)
			refObj := map[string]any{
				"target":  tool.Config.RefTarget,
				"matches": matches,
				"note":    "historical reference only; verify against primary binary",
			}
			out["ref"] = refObj
		}
	}

	out["verdict"] = map[string]any{
		"hasStaticHandler":       hasStaticHandler,
		"hasDynamicRegistration": hasDynamicReg,
		"hasC2SSender":           hasC2SSender,
		"usesStackPrefix":        usesStackPrefix,
		"likelyImplemented":      hasStaticHandler || hasDynamicReg || hasC2SSender,
	}
	return out, nil
}

func (s *Server) errorTable(ctx context.Context, instanceID string, p *pack.Pack, tool pack.Tool, args map[string]any) (any, error) {
	dstrIDs := intSliceArg(args, "dstrIds")
	hasTargetArg := stringArg(args, "packetName") != "" || stringArg(args, "address", "query") != "" || hasKey(args, "packetId") || hasKey(args, "packet_id")
	if !hasTargetArg && len(dstrIDs) == 0 {
		return nil, fmt.Errorf("需要 packetName、address、category+packetId 或 dstrIds")
	}

	st, err := pack.LoadStrings(tool.Config.Strings)
	if err != nil {
		return nil, err
	}
	lookupFuncs := pack.HintTokensFromEAs(tool.Config.StringLookupFuncs)
	hintFuncs := pack.HintTokensFromEAs(tool.Config.GlobalErrorFuncs)

	out := map[string]any{
		"pack": p.ID,
		"tool": tool.Name,
	}

	if len(dstrIDs) > 0 {
		var resolved []pack.StringEntry
		var missing []int
		for _, id := range dstrIDs {
			if text, ok := st.Lookup(id); ok {
				resolved = append(resolved, pack.StringEntry{ID: id, Text: text})
			} else {
				missing = append(missing, id)
			}
		}
		out["resolvedStrings"] = resolved
		if len(missing) > 0 {
			out["missingIds"] = missing
		}
	}

	if hasTargetArg {
		entry, _, rerr := resolvePacketFromArgs(tool.Config, args)
		if rerr != nil {
			return nil, rerr
		}
		out["packet"] = entry
		if entry.HandlerVA == "" || entry.HandlerVA == "0x0" {
			out["errorTable"] = []pack.ErrorEntry{}
			out["note"] = "该包静态 handler_va 为 0，请用 c2s_senders 或 dynamicRegistrations 定位动态处理器"
			return out, nil
		}
		cctx, cancel := context.WithTimeout(ctx, 45*time.Second)
		defer cancel()
		raw, derr := s.Sessions.CallTool(cctx, instanceID, "analysis.decompile", map[string]any{
			"address":      entry.HandlerVA,
			"includeLvars": false,
			"maxLines":     600,
		})
		if derr != nil {
			return nil, derr
		}
		m, _ := raw.(map[string]any)
		code := asString(m["code"])
		_, refs := pack.AnnotatePseudocodeStrict(code, st, lookupFuncs, hintFuncs)
		table := pack.ExtractErrorTableStrict(code, st, lookupFuncs, hintFuncs)
		out["handler"] = entry.HandlerVA
		out["functionName"] = asString(m["name"])
		out["errorTable"] = table
		out["referencedStrings"] = refs
		out["n"] = len(table)
	}
	return out, nil
}

func (s *Server) c2sSenders(ctx context.Context, instanceID string, p *pack.Pack, tool pack.Tool, args map[string]any) (any, error) {
	entry, found, err := resolvePacketFromArgs(tool.Config, args)
	if err != nil {
		return nil, err
	}
	if !found && entry.PacketID == 0 {
		return nil, fmt.Errorf("需要可解析出 packetId 的 packetName 或 category+packetId")
	}
	decompile := boolArgDefault(args, "decompile", false)
	maxDecompile := intArgDefault(args, "maxDecompile", 4)
	if maxDecompile < 1 {
		maxDecompile = 1
	}
	if maxDecompile > 6 {
		maxDecompile = 6
	}

	cctx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	sr, err := s.discoverPacketSenders(cctx, instanceID, tool.Config, entry.PacketID, decompile, maxDecompile)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"pack":                 p.ID,
		"tool":                 tool.Name,
		"packet":               entry,
		"senders":              sr.Senders,
		"dynamicRegistrations": sr.DynamicRegistrations,
		"usesStackPrefix":      sr.UsesStackPrefix,
		"immHitsTotal":         sr.TotalImmHits,
		"immHitsTruncated":     sr.Truncated,
	}
	if tool.Config.StackPrefixLen > 0 {
		out["stackPrefixLen"] = tool.Config.StackPrefixLen
	}
	if sr.StackPrefixWarning != "" {
		out["stackPrefixWarning"] = sr.StackPrefixWarning
	}
	return out, nil
}

func (s *Server) stringLookup(ctx context.Context, instanceID string, p *pack.Pack, tool pack.Tool, args map[string]any) (any, error) {
	if tool.Config.Strings == "" {
		return nil, fmt.Errorf("分析包未配置 strings 字符串表")
	}
	st, err := pack.LoadStrings(tool.Config.Strings)
	if err != nil {
		return nil, err
	}
	singleID, hasSingleID := intArgOK(args, "id")
	ids := intSliceArg(args, "ids")
	query := stringArg(args, "query")
	limit := intArgDefault(args, "limit", 30)
	findXrefs := boolArgDefault(args, "findXrefs", false)

	if !hasSingleID && len(ids) == 0 && query == "" {
		return nil, fmt.Errorf("需要 id、ids 或 query")
	}

	var matched []pack.StringEntry
	var missing []int
	seen := map[int]struct{}{}
	addID := func(id int) {
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		if text, ok := st.Lookup(id); ok {
			matched = append(matched, pack.StringEntry{ID: id, Text: text})
		} else {
			missing = append(missing, id)
		}
	}
	if hasSingleID {
		addID(singleID)
	}
	for _, id := range ids {
		addID(id)
	}
	if query != "" {
		for _, e := range st.Search(query, limit) {
			if _, dup := seen[e.ID]; dup {
				continue
			}
			seen[e.ID] = struct{}{}
			matched = append(matched, e)
		}
	}

	rows := make([]map[string]any, 0, len(matched))
	xrefCount := 0
	for _, e := range matched {
		row := map[string]any{
			"id":   e.ID,
			"text": e.Text,
		}
		if findXrefs && xrefCount < 5 {
			xrefCount++
			fctx, done := context.WithTimeout(ctx, 20*time.Second)
			raw, xerr := s.Sessions.CallTool(fctx, instanceID, "analysis.search_imm", map[string]any{
				"value":        e.ID,
				"uniqueByFunc": true,
				"limit":        20,
			})
			done()
			if xerr == nil {
				if m, ok := raw.(map[string]any); ok {
					row["xrefs"] = m["hits"]
					row["xrefCount"] = m["n"]
				}
			}
		}
		rows = append(rows, row)
	}

	out := map[string]any{
		"pack":  p.ID,
		"tool":  tool.Name,
		"total": len(st.Ordered),
		"n":     len(rows),
		"items": rows,
	}
	if len(missing) > 0 {
		out["missingIds"] = missing
	}
	return out, nil
}

type senderResult struct {
	Senders              []map[string]any
	DynamicRegistrations []map[string]any
	UsesStackPrefix      bool
	StackPrefixWarning   string
	TotalImmHits         int
	Truncated            bool
}

type targetMatcher struct {
	ea     string
	tokens []string
}

var disasmSubRe = regexp.MustCompile(`\b(?:sub_|loc_|j_sub_)([0-9a-fA-F]{4,16})\b`)

func (s *Server) buildTargetMatchers(ctx context.Context, instanceID string, eas []string) []targetMatcher {
	var out []targetMatcher
	for _, raw := range eas {
		canon, err := pack.CanonicalEA(raw)
		if err != nil || canon == "0x0" {
			continue
		}
		hexPart := strings.ToLower(strings.TrimPrefix(canon, "0x"))
		m := targetMatcher{
			ea:     canon,
			tokens: []string{"sub_" + hexPart},
		}
		fctx, done := context.WithTimeout(ctx, 5*time.Second)
		res, ferr := s.Sessions.CallTool(fctx, instanceID, "analysis.get_function", map[string]any{
			"address": canon,
		})
		done()
		if ferr == nil {
			if obj, ok := res.(map[string]any); ok {
				if name := strings.TrimSpace(asString(obj["name"])); name != "" {
					m.tokens = append(m.tokens, strings.ToLower(name))
				}
			}
		}
		out = append(out, m)
	}
	return out
}

func matchesAnyTarget(lowerText string, matchers []targetMatcher) (string, bool) {
	for _, m := range matchers {
		for _, tok := range m.tokens {
			if tok != "" && strings.Contains(lowerText, tok) {
				return m.ea, true
			}
		}
	}
	return "", false
}

func windowHitsStackRange(cfg pack.Config, text string) string {
	if len(cfg.StackPrefixRanges) == 0 {
		return ""
	}
	for _, m := range disasmSubRe.FindAllStringSubmatch(text, -1) {
		ea := "0x" + m[1]
		if pack.IsStackPrefixAddr(cfg, ea) {
			if canon, err := pack.CanonicalEA(ea); err == nil {
				return canon
			}
		}
	}
	return ""
}

func (s *Server) discoverPacketSenders(ctx context.Context, instanceID string, cfg pack.Config, packetID int, decompile bool, maxDecompile int) (*senderResult, error) {
	res := &senderResult{
		Senders:              []map[string]any{},
		DynamicRegistrations: []map[string]any{},
	}

	var putMatchers []targetMatcher
	if cfg.PutHeaderVA != "" {
		putMatchers = s.buildTargetMatchers(ctx, instanceID, []string{cfg.PutHeaderVA})
	}
	regMatchers := s.buildTargetMatchers(ctx, instanceID, cfg.DynamicRegisterVAs)
	wrapMatchers := s.buildTargetMatchers(ctx, instanceID, cfg.StackPrefixWrappers)

	fctx, done := context.WithTimeout(ctx, 30*time.Second)
	rawImm, err := s.Sessions.CallTool(fctx, instanceID, "analysis.search_imm", map[string]any{
		"value":        packetID,
		"limit":        120,
		"uniqueByFunc": false,
	})
	done()
	if err != nil {
		return nil, err
	}
	immObj, _ := rawImm.(map[string]any)
	hits, _ := immObj["hits"].([]any)
	res.TotalImmHits = len(hits)
	res.Truncated = asBool(immObj["truncated"])

	seenSender := map[string]struct{}{}
	seenReg := map[string]struct{}{}
	var prefixTriggers []string
	seenPrefixTrigger := map[string]struct{}{}
	addPrefixTrigger := func(ea string) {
		if ea == "" {
			return
		}
		if _, dup := seenPrefixTrigger[ea]; !dup {
			seenPrefixTrigger[ea] = struct{}{}
			prefixTriggers = append(prefixTriggers, ea)
		}
	}

	const maxWindowChecks = 60
	checked := 0
	for _, item := range hits {
		if checked >= maxWindowChecks {
			break
		}
		hit, _ := item.(map[string]any)
		if hit == nil {
			continue
		}
		hitAddr := asString(hit["addr"])
		funcAddr := asString(hit["funcAddr"])
		funcName := asString(hit["function"])
		if hitAddr == "" {
			continue
		}
		checked++

		wctx, wdone := context.WithTimeout(ctx, 8*time.Second)
		wraw, werr := s.Sessions.CallTool(wctx, instanceID, "analysis.disassemble", map[string]any{
			"address": hitAddr,
			"mode":    "window",
			"before":  4,
			"after":   24,
			"compact": true,
		})
		wdone()
		if werr != nil {
			continue
		}
		wobj, _ := wraw.(map[string]any)
		wtext := asString(wobj["text"])
		lowerText := strings.ToLower(wtext)

		key := funcAddr
		if key == "" {
			key = hitAddr
		}

		// Check dynamic handler registration first.
		if regEA, ok := matchesAnyTarget(lowerText, regMatchers); ok {
			if _, dup := seenReg[key]; !dup {
				seenReg[key] = struct{}{}
				res.DynamicRegistrations = append(res.DynamicRegistrations, map[string]any{
					"addr":        hitAddr,
					"funcAddr":    funcAddr,
					"function":    funcName,
					"registrarVa": regEA,
					"insn":        asString(hit["text"]),
				})
			}
			continue
		}

		// Check C2S sender (put_header OR stack-prefix wrapper OR direct .text1 call).
		matchedVia := ""
		hitPrefix := false
		if ea, ok := matchesAnyTarget(lowerText, putMatchers); ok {
			matchedVia = ea
		}
		if ea, ok := matchesAnyTarget(lowerText, wrapMatchers); ok {
			if matchedVia == "" {
				matchedVia = ea
			}
			hitPrefix = true
			addPrefixTrigger(ea)
		}
		if rangeEA := windowHitsStackRange(cfg, wtext); rangeEA != "" {
			if matchedVia == "" {
				matchedVia = rangeEA
			}
			hitPrefix = true
			addPrefixTrigger(rangeEA)
		}
		if funcAddr != "" && pack.IsStackPrefixAddr(cfg, funcAddr) {
			hitPrefix = true
			addPrefixTrigger(funcAddr)
		}
		if matchedVia == "" {
			continue
		}
		if _, dup := seenSender[key]; dup {
			continue
		}
		seenSender[key] = struct{}{}

		entry := map[string]any{
			"addr":            hitAddr,
			"funcAddr":        funcAddr,
			"function":        funcName,
			"matchedVia":      matchedVia,
			"insn":            asString(hit["text"]),
			"usesStackPrefix": hitPrefix,
		}
		res.Senders = append(res.Senders, entry)
	}

	// Enrich confirmed senders with callees (secondary stack-prefix check), 1-hop callers, and optional decompile.
	st, _ := pack.LoadStrings(cfg.Strings)
	lookupFuncs := pack.HintTokensFromEAs(cfg.StringLookupFuncs)
	hintFuncs := pack.HintTokensFromEAs(cfg.GlobalErrorFuncs)
	for i, entry := range res.Senders {
		if i >= 12 {
			break
		}
		funcAddr := asString(entry["funcAddr"])
		if funcAddr == "" {
			continue
		}
		// Check callees for stack-prefix wrappers / ranges.
		if !asBool(entry["usesStackPrefix"]) && (len(cfg.StackPrefixWrappers) > 0 || len(cfg.StackPrefixRanges) > 0) {
			cctx, cdone := context.WithTimeout(ctx, 12*time.Second)
			craw, cerr := s.Sessions.CallTool(cctx, instanceID, "analysis.callees", map[string]any{
				"address": funcAddr,
				"max":     100,
			})
			cdone()
			if cerr == nil {
				if cobj, ok := craw.(map[string]any); ok {
					if callees, ok := cobj["callees"].([]any); ok {
						for _, ci := range callees {
							cm, _ := ci.(map[string]any)
							cea := asString(cm["callee"])
							if cea != "" && pack.IsStackPrefixAddr(cfg, cea) {
								entry["usesStackPrefix"] = true
								entry["stackPrefixCallee"] = cea
								addPrefixTrigger(cea)
								break
							}
						}
					}
				}
			}
		}
		// Fetch 1-hop callers.
		xctx, xdone := context.WithTimeout(ctx, 10*time.Second)
		xraw, xerr := s.Sessions.CallTool(xctx, instanceID, "analysis.xrefs", map[string]any{
			"address":      funcAddr,
			"direction":    "to",
			"kind":         "code",
			"uniqueByFunc": true,
			"max":          12,
		})
		xdone()
		if xerr == nil {
			if xobj, ok := xraw.(map[string]any); ok {
				if data, ok := xobj["data"].([]any); ok && len(data) > 0 {
					var callers []map[string]any
					for _, xi := range data {
						xm, _ := xi.(map[string]any)
						if xm == nil {
							continue
						}
						callAddr := xm["from"]
						if callAddr == nil || asString(callAddr) == "" {
							callAddr = xm["addr"]
						}
						callers = append(callers, map[string]any{
							"addr":     callAddr,
							"function": xm["function"],
							"funcAddr": xm["funcAddr"],
						})
					}
					entry["callers"] = callers
				}
			}
		}
		// Optional decompile.
		if decompile && i < maxDecompile {
			dctx, ddone := context.WithTimeout(ctx, 25*time.Second)
			draw, derr := s.Sessions.CallTool(dctx, instanceID, "analysis.decompile", map[string]any{
				"address":      funcAddr,
				"includeLvars": false,
				"maxLines":     160,
			})
			ddone()
			if derr == nil {
				if dobj, ok := draw.(map[string]any); ok {
					code := asString(dobj["code"])
					annotated, _ := pack.AnnotatePseudocodeStrict(code, st, lookupFuncs, hintFuncs)
					entry["code"] = annotated
					entry["codeTruncated"] = asBool(dobj["truncated"])
				}
			}
		}
	}

	if len(prefixTriggers) > 0 {
		res.UsesStackPrefix = true
		if cfg.StackPrefixLen > 0 {
			res.StackPrefixWarning = fmt.Sprintf(
				"检测到虚拟化/封装发包路径（%s），可能携带 %d 字节未初始化栈前缀，请核对真实 payload 偏移",
				strings.Join(prefixTriggers, ", "),
				cfg.StackPrefixLen,
			)
		} else {
			res.StackPrefixWarning = fmt.Sprintf(
				"检测到受保护/封装发包路径（%s），请核对真实 payload 偏移",
				strings.Join(prefixTriggers, ", "),
			)
		}
	}
	return res, nil
}

func (s *Server) searchRefFunctions(ctx context.Context, refID, packetName string) []map[string]any {
	keywords := pack.RefSearchKeywords(packetName)
	var matches []map[string]any
	seen := map[string]struct{}{}
	for _, kw := range keywords {
		fctx, done := context.WithTimeout(ctx, 10*time.Second)
		raw, err := s.Sessions.CallTool(fctx, refID, "analysis.list_functions", map[string]any{
			"filter": kw,
			"count":  15,
		})
		done()
		if err != nil {
			continue
		}
		obj, _ := raw.(map[string]any)
		data, _ := obj["data"].([]any)
		for _, item := range data {
			row, _ := item.(map[string]any)
			if row == nil {
				continue
			}
			addr := asString(row["addr"])
			if addr == "" {
				continue
			}
			if _, dup := seen[addr]; dup {
				continue
			}
			seen[addr] = struct{}{}
			matches = append(matches, map[string]any{
				"addr":    addr,
				"name":    row["name"],
				"size":    row["size"],
				"keyword": kw,
			})
		}
		if len(matches) >= 5 {
			break
		}
	}
	return matches
}

const maxFieldFuncs = 24

func (s *Server) functionsForSites(ctx context.Context, instanceID string, sites []string, fallback string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, site := range sites {
		if len(out) >= maxFieldFuncs {
			break
		}
		fctx, done := context.WithTimeout(ctx, 15*time.Second)
		raw, err := s.Sessions.CallTool(fctx, instanceID, "analysis.get_function", map[string]any{
			"address": site,
			"query":   site,
		})
		done()
		if err != nil {
			continue
		}
		root, _ := raw.(map[string]any)
		if root == nil {
			continue
		}
		start := asString(root["addr"])
		if start == "" {
			continue
		}
		canon, err := pack.CanonicalEA(start)
		if err != nil {
			continue
		}
		if _, ok := seen[canon]; ok {
			continue
		}
		seen[canon] = struct{}{}
		out = append(out, canon)
	}
	if len(out) == 0 && fallback != "" {
		return []string{fallback}
	}
	return out
}

func parseCalls(raw any) []pack.Call {
	root, _ := raw.(map[string]any)
	if root == nil {
		return nil
	}
	data, _ := root["calls"].([]any)
	if data == nil {
		data, _ = root["data"].([]any)
	}
	var out []pack.Call
	for _, item := range data {
		row, _ := item.(map[string]any)
		if row == nil {
			continue
		}
		out = append(out, pack.Call{
			CallSite:     asString(row["callSite"]),
			Callee:       asString(row["callee"]),
			CalleeName:   asString(row["calleeName"]),
			AssignedTo:   asString(row["assignedTo"]),
			AssignedNice: asBool(row["assignedNice"]),
		})
	}
	return out
}

func hasKey(args map[string]any, key string) bool {
	_, ok := args[key]
	return ok
}

func stringArg(args map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func intArgOK(args map[string]any, keys ...string) (int, bool) {
	for _, k := range keys {
		raw, ok := args[k]
		if !ok || raw == nil {
			continue
		}
		switch v := raw.(type) {
		case float64:
			return int(v), true
		case int:
			return v, true
		case int64:
			return int(v), true
		case json.Number:
			if n, err := v.Int64(); err == nil {
				return int(n), true
			}
		}
	}
	return 0, false
}

func intArgDefault(args map[string]any, key string, def int) int {
	if v, ok := intArgOK(args, key); ok {
		return v
	}
	return def
}

func intSliceArg(args map[string]any, key string) []int {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		if ints, ok := raw.([]int); ok {
			return ints
		}
		return nil
	}
	var out []int
	for _, item := range arr {
		switch v := item.(type) {
		case float64:
			out = append(out, int(v))
		case int:
			out = append(out, v)
		case int64:
			out = append(out, int(v))
		case json.Number:
			if n, err := v.Int64(); err == nil {
				out = append(out, int(n))
			}
		}
	}
	return out
}

func boolArgDefault(args map[string]any, key string, def bool) bool {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def
	}
	if b, ok := raw.(bool); ok {
		return b
	}
	return def
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asBool(v any) bool {
	b, _ := v.(bool)
	return b
}
