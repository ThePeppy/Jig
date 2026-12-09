package pack

import (
	"bufio"
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PacketEntry is one row from a packet catalog TSV (or synthesized from codec TSV).
type PacketEntry struct {
	Category    string `json:"category"`
	PacketID    int    `json:"packetId"`
	PacketIDHex string `json:"packetIdHex"`
	PacketName  string `json:"packetName"`
	IsEnd       bool   `json:"isEnd,omitempty"`
	HandlerVA   string `json:"handlerVa"`
	ContextVA   string `json:"contextVa,omitempty"`
	InsertSeq   int    `json:"insertSeq,omitempty"`
	InsertTimes int    `json:"insertTimes,omitempty"`
	Source      string `json:"source,omitempty"` // catalog | codec
}

// PacketQuery identifies one packet by name, category+id, or handler address.
type PacketQuery struct {
	PacketName  string
	Category    string
	PacketID    int
	HasPacketID bool
	Handler     string
}

// StringEntry is one id -> text entry from an external string table TSV.
type StringEntry struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

// StringTable holds an indexed external string table (e.g. dstr FILE_102.tsv).
type StringTable struct {
	ByID    map[int]string
	Ordered []StringEntry
}

// ErrorEntry describes one error-code branch extracted from decompiled pseudocode.
type ErrorEntry struct {
	Code    int           `json:"code"`
	CodeHex string        `json:"codeHex,omitempty"`
	Line    int           `json:"line"`
	Snippet string        `json:"snippet"`
	Strings []StringEntry `json:"strings,omitempty"`
	Calls   []string      `json:"calls,omitempty"`
}

type cachedFile[T any] struct {
	modTime time.Time
	size    int64
	value   T
}

type fileCache[T any] struct {
	mu    sync.RWMutex
	items map[string]cachedFile[T]
}

func newFileCache[T any]() *fileCache[T] {
	return &fileCache[T]{items: map[string]cachedFile[T]{}}
}

func (c *fileCache[T]) getOrLoad(path string, loader func(string) (T, error)) (T, error) {
	var zero T
	st, err := os.Stat(path)
	if err != nil {
		return zero, err
	}
	c.mu.RLock()
	if entry, ok := c.items[path]; ok && entry.size == st.Size() && entry.modTime.Equal(st.ModTime()) {
		c.mu.RUnlock()
		return entry.value, nil
	}
	c.mu.RUnlock()

	val, err := loader(path)
	if err != nil {
		return zero, err
	}
	c.mu.Lock()
	c.items[path] = cachedFile[T]{
		modTime: st.ModTime(),
		size:    st.Size(),
		value:   val,
	}
	c.mu.Unlock()
	return val, nil
}

var (
	codecTSVCache   = newFileCache[[]codecRow]()
	catalogTSVCache = newFileCache[[]PacketEntry]()
	stringsTSVCache = newFileCache[*StringTable]()
)

// LoadCatalog reads and caches all configured packet catalog TSV files.
func LoadCatalog(paths []string) ([]PacketEntry, error) {
	var all []PacketEntry
	for _, path := range paths {
		rows, err := catalogTSVCache.getOrLoad(path, readCatalogTSV)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("打不开 catalog %s", path)
			}
			return nil, err
		}
		all = append(all, rows...)
	}
	return all, nil
}

func readCatalogTSV(path string) ([]PacketEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打不开 catalog %s", path)
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comma = '\t'
	r.FieldsPerRecord = -1
	r.ReuseRecord = true
	r.LazyQuotes = true
	header, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("catalog 是空的: %s", path)
	}
	col := map[string]int{}
	for i, name := range header {
		col[strings.TrimSpace(name)] = i
	}
	for _, need := range []string{"category", "packet_id", "packet_name", "handler_va"} {
		if _, ok := col[need]; !ok {
			return nil, fmt.Errorf("catalog 缺列 %s: %s", need, path)
		}
	}
	var out []PacketEntry
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("catalog 读失败: %s", path)
		}
		id, err := strconv.Atoi(at(rec, col["packet_id"]))
		if err != nil {
			continue
		}
		handler, err := CanonicalEA(at(rec, col["handler_va"]))
		if err != nil {
			handler = "0x0"
		}
		ctxVA := ""
		if idx, ok := col["context_va"]; ok {
			if c, cerr := CanonicalEA(at(rec, idx)); cerr == nil && c != "0x0" {
				ctxVA = c
			}
		}
		idHex := ""
		if idx, ok := col["packet_id_hex"]; ok {
			idHex = at(rec, idx)
		}
		if idHex == "" {
			idHex = fmt.Sprintf("0x%x", id)
		}
		isEnd := false
		if idx, ok := col["is_end"]; ok {
			isEnd = strings.EqualFold(at(rec, idx), "true") || at(rec, idx) == "1"
		}
		insertSeq := 0
		if idx, ok := col["insert_seq"]; ok {
			insertSeq, _ = strconv.Atoi(at(rec, idx))
		}
		insertTimes := 0
		if idx, ok := col["insert_times"]; ok {
			insertTimes, _ = strconv.Atoi(at(rec, idx))
		}
		out = append(out, PacketEntry{
			Category:    strings.ToUpper(at(rec, col["category"])),
			PacketID:    id,
			PacketIDHex: idHex,
			PacketName:  at(rec, col["packet_name"]),
			IsEnd:       isEnd,
			HandlerVA:   handler,
			ContextVA:   ctxVA,
			InsertSeq:   insertSeq,
			InsertTimes: insertTimes,
			Source:      "catalog",
		})
	}
	return out, nil
}

// LookupPacket resolves a packet entry from cfg.Catalog (preferred) or cfg.Codec.
func LookupPacket(cfg Config, q PacketQuery) (PacketEntry, error) {
	name := strings.TrimSpace(q.PacketName)
	cat := strings.ToUpper(strings.TrimSpace(q.Category))
	handlerCanon := ""
	if strings.TrimSpace(q.Handler) != "" {
		c, err := CanonicalEA(q.Handler)
		if err != nil {
			return PacketEntry{}, fmt.Errorf("handler 地址无效: %s", q.Handler)
		}
		handlerCanon = c
	}
	if name == "" && !q.HasPacketID && handlerCanon == "" {
		return PacketEntry{}, fmt.Errorf("需要 packetName、category+packetId 或 address")
	}

	if len(cfg.Catalog) > 0 {
		entries, err := LoadCatalog(cfg.Catalog)
		if err != nil {
			return PacketEntry{}, err
		}
		if entry, ok, err := matchPacketEntries(entries, name, cat, q.PacketID, q.HasPacketID, handlerCanon); err != nil {
			return PacketEntry{}, err
		} else if ok {
			return entry, nil
		}
	}

	if len(cfg.Codec) > 0 {
		rows, err := loadCodec(cfg.Codec)
		if err != nil {
			return PacketEntry{}, err
		}
		synth := synthesizeEntriesFromCodec(rows)
		if entry, ok, err := matchPacketEntries(synth, name, cat, q.PacketID, q.HasPacketID, handlerCanon); err != nil {
			return PacketEntry{}, err
		} else if ok {
			return entry, nil
		}
	}

	return PacketEntry{}, fmt.Errorf("catalog/codec 里找不到匹配的包")
}

func synthesizeEntriesFromCodec(rows []codecRow) []PacketEntry {
	type key struct {
		cat string
		id  int
	}
	seen := map[key]struct{}{}
	var out []PacketEntry
	for _, r := range rows {
		cat := strings.ToUpper(r.category)
		k := key{cat: cat, id: r.packetID}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, PacketEntry{
			Category:    cat,
			PacketID:    r.packetID,
			PacketIDHex: fmt.Sprintf("0x%x", r.packetID),
			PacketName:  r.packetName,
			HandlerVA:   r.handler,
			Source:      "codec",
		})
	}
	return out
}

func matchPacketEntries(entries []PacketEntry, name, cat string, packetID int, hasPacketID bool, handler string) (PacketEntry, bool, error) {
	// 1. Name matching (exact -> normalized suffix -> unique substring).
	if name != "" {
		upper := strings.ToUpper(name)
		var exact []PacketEntry
		for _, e := range entries {
			if cat != "" && e.Category != cat {
				continue
			}
			if strings.ToUpper(e.PacketName) == upper {
				exact = append(exact, e)
			}
		}
		if len(exact) == 1 {
			return exact[0], true, nil
		}
		if len(exact) > 1 {
			return PacketEntry{}, false, fmt.Errorf("包名 %s 存在多条匹配: %s", name, formatPacketChoices(exact))
		}

		// Normalized suffix (e.g. SEAL_CREATURE matches ENUM_CMDPACKET_SEAL_CREATURE).
		normQuery := stripPacketPrefix(upper)
		var suffix []PacketEntry
		for _, e := range entries {
			if cat != "" && e.Category != cat {
				continue
			}
			if stripPacketPrefix(strings.ToUpper(e.PacketName)) == normQuery {
				suffix = append(suffix, e)
			}
		}
		if len(suffix) == 1 {
			return suffix[0], true, nil
		}
		if len(suffix) > 1 {
			return PacketEntry{}, false, fmt.Errorf("包名 %s 同时匹配多条，请补充 category 或全名: %s", name, formatPacketChoices(suffix))
		}

		// Unique substring match as fallback.
		var sub []PacketEntry
		for _, e := range entries {
			if cat != "" && e.Category != cat {
				continue
			}
			if strings.Contains(strings.ToUpper(e.PacketName), upper) {
				sub = append(sub, e)
			}
		}
		if len(sub) == 1 {
			return sub[0], true, nil
		}
		if len(sub) > 1 {
			return PacketEntry{}, false, fmt.Errorf("包名 %s 匹配到 %d 条，请使用精确包名: %s", name, len(sub), formatPacketChoices(sub))
		}
		return PacketEntry{}, false, nil
	}

	// 2. Category + packetID.
	if hasPacketID {
		var hits []PacketEntry
		for _, e := range entries {
			if cat != "" && e.Category != cat {
				continue
			}
			if e.PacketID == packetID {
				hits = append(hits, e)
			}
		}
		if len(hits) == 1 {
			return hits[0], true, nil
		}
		if len(hits) > 1 {
			return PacketEntry{}, false, fmt.Errorf("packetId %d 同时匹配多条，请传 category: %s", packetID, formatPacketChoices(hits))
		}
		return PacketEntry{}, false, nil
	}

	// 3. Handler address.
	if handler != "" && handler != "0x0" {
		var hits []PacketEntry
		for _, e := range entries {
			if cat != "" && e.Category != cat {
				continue
			}
			if e.HandlerVA == handler {
				hits = append(hits, e)
			}
		}
		if len(hits) >= 1 {
			return hits[0], true, nil
		}
	}
	return PacketEntry{}, false, nil
}

func formatPacketChoices(list []PacketEntry) string {
	maxShow := 6
	if len(list) < maxShow {
		maxShow = len(list)
	}
	parts := make([]string, 0, maxShow+1)
	for i := 0; i < maxShow; i++ {
		parts = append(parts, list[i].PacketName)
	}
	if len(list) > maxShow {
		parts = append(parts, fmt.Sprintf("...(+%d)", len(list)-maxShow))
	}
	return strings.Join(parts, ", ")
}

func stripPacketPrefix(upper string) string {
	for _, p := range []string{
		"ENUM_CMDPACKET_",
		"ENUM_NOTIPACKET_",
		"ENUM_INTERNALPACKET_",
		"CMDPACKET_",
		"NOTIPACKET_",
		"ENUM_",
	} {
		if strings.HasPrefix(upper, p) {
			return strings.TrimPrefix(upper, p)
		}
	}
	return upper
}

// LoadStrings reads and caches a two-column id\ttext string table.
func LoadStrings(path string) (*StringTable, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	tbl, err := stringsTSVCache.getOrLoad(path, readStringsTSV)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("打不开字符串表 %s", path)
		}
		return nil, err
	}
	return tbl, nil
}

func readStringsTSV(path string) (*StringTable, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("打不开字符串表 %s", path)
	}
	defer f.Close()
	st := &StringTable{
		ByID: make(map[int]string, 16384),
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	first := true
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if line == "" {
			continue
		}
		if first {
			first = false
			line = strings.TrimPrefix(line, "\ufeff")
			if strings.HasPrefix(strings.ToLower(line), "id\t") {
				continue
			}
		}
		rawID, text, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		id, err := strconv.Atoi(strings.TrimSpace(rawID))
		if err != nil {
			continue
		}
		st.ByID[id] = text
		st.Ordered = append(st.Ordered, StringEntry{ID: id, Text: text})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("字符串表读失败: %s", path)
	}
	return st, nil
}

// Lookup returns the text for id.
func (st *StringTable) Lookup(id int) (string, bool) {
	if st == nil {
		return "", false
	}
	v, ok := st.ByID[id]
	return v, ok
}

// Search performs case-insensitive substring matching on text (and exact ID if query is numeric).
func (st *StringTable) Search(query string, limit int) []StringEntry {
	if st == nil {
		return nil
	}
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return nil
	}
	var out []StringEntry
	seen := map[int]struct{}{}
	if id, err := strconv.Atoi(q); err == nil {
		if text, ok := st.ByID[id]; ok {
			out = append(out, StringEntry{ID: id, Text: text})
			seen[id] = struct{}{}
		}
	}
	lower := strings.ToLower(q)
	for _, e := range st.Ordered {
		if len(out) >= limit {
			break
		}
		if _, dup := seen[e.ID]; dup {
			continue
		}
		if strings.Contains(strings.ToLower(e.Text), lower) {
			out = append(out, e)
			seen[e.ID] = struct{}{}
		}
	}
	return out
}

// IsStackPrefixAddr reports whether ea matches any configured stack-prefix wrapper or VA range.
func IsStackPrefixAddr(cfg Config, ea string) bool {
	canon, err := CanonicalEA(ea)
	if err != nil {
		return false
	}
	for _, w := range cfg.StackPrefixWrappers {
		if w == canon {
			return true
		}
	}
	n, err := ParseEA(canon)
	if err != nil {
		return false
	}
	for _, rg := range cfg.StackPrefixRanges {
		if n >= rg.Start && n < rg.End {
			return true
		}
	}
	return false
}

// RefSearchKeywords derives ordered search terms from a packet enum name for finding
// related dispatcher functions in a reference binary.
func RefSearchKeywords(packetName string) []string {
	norm := stripPacketPrefix(strings.ToUpper(strings.TrimSpace(packetName)))
	if norm == "" {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if len(s) < 4 {
			return
		}
		key := strings.ToLower(s)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, s)
	}
	add(norm)
	parts := strings.Split(norm, "_")
	if len(parts) >= 2 {
		// Joined without underscores (matches CamelCase like Enchant3rdChronicleItem).
		add(strings.Join(parts, ""))
		// Trailing 2-3 tokens and leading 2 tokens often match renamed/shortened dispatchers.
		if len(parts) >= 3 {
			add(strings.Join(parts[:2], "_"))
			add(strings.Join(parts[len(parts)-2:], "_"))
		}
		// Longest distinctive token (skip generic words).
		generic := map[string]bool{
			"REQ": true, "RES": true, "REQUEST": true, "RESPONSE": true,
			"GET": true, "SET": true, "LOAD": true, "SAVE": true,
			"LIST": true, "INFO": true, "DATA": true, "ITEM": true,
			"USER": true, "CHAR": true, "CHARAC": true, "PACKET": true,
			"CMD": true, "NOTI": true, "START": true, "END": true,
			"CHECK": true, "RESULT": true, "UPDATE": true, "CHANGE": true,
		}
		best := ""
		for _, p := range parts {
			if generic[p] {
				continue
			}
			if len(p) > len(best) {
				best = p
			}
		}
		if len(best) >= 5 {
			add(best)
		}
	}
	if len(out) > 4 {
		out = out[:4]
	}
	return out
}

var (
	msgHintLineRe  = regexp.MustCompile(`(?i)(str|msg|notice|popup|error|text|toast|alert|dialog|notify|chat|system)`)
	caseBranchRe   = regexp.MustCompile(`^\s*case\s+(-?\d+|0x[0-9a-fA-F]+)[uUlL]*\s*:`)
	ifEqBranchRe   = regexp.MustCompile(`\b(?:if|else\s+if)\s*\([^)]*?(?:==|!=)\s*(-?\d+|0x[0-9a-fA-F]+)[uUlL]*\b`)
	funcCallNameRe = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_]{2,})\s*\(`)
)

// extractCallArgInts returns integer literals that appear directly as function call
// arguments (delimited by '(' or ',' on the left and ',' or ')' on the right),
// handling consecutive arguments like foo(1000, 2000, 3000) without overlap misses.
func extractCallArgInts(line string) []int {
	var out []int
	n := len(line)
	for i := 0; i < n; i++ {
		if line[i] != '(' && line[i] != ',' {
			continue
		}
		j := i + 1
		for j < n && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		start := j
		if j < n && line[j] == '-' {
			j++
		}
		if j+1 < n && line[j] == '0' && (line[j+1] == 'x' || line[j+1] == 'X') {
			j += 2
			hexStart := j
			for j < n && isHexDigit(line[j]) {
				j++
			}
			if j == hexStart {
				continue
			}
		} else {
			decStart := j
			for j < n && line[j] >= '0' && line[j] <= '9' {
				j++
			}
			if j == decStart {
				continue
			}
		}
		litEnd := j
		for j < n && (line[j] == 'u' || line[j] == 'U' || line[j] == 'l' || line[j] == 'L') {
			j++
		}
		for j < n && (line[j] == ' ' || line[j] == '\t') {
			j++
		}
		if j < n && (line[j] == ',' || line[j] == ')') {
			if val, ok := parseIntLiteral(line[start:litEnd]); ok {
				out = append(out, val)
			}
		}
	}
	return out
}

func isHexDigit(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}

func lineHasHint(line string, hintFuncs []string) bool {
	if msgHintLineRe.MatchString(line) {
		return true
	}
	lower := strings.ToLower(line)
	for _, h := range hintFuncs {
		if h != "" && strings.Contains(lower, strings.ToLower(h)) {
			return true
		}
	}
	return false
}

// HintTokensFromEAs builds lowercase hex/sub_ tokens from canonical addresses
// so callers can treat calls to configured error/message dispatchers as string-hinted lines.
func HintTokensFromEAs(eas []string) []string {
	var out []string
	for _, ea := range eas {
		canon, err := CanonicalEA(ea)
		if err != nil {
			continue
		}
		hexPart := strings.TrimPrefix(canon, "0x")
		if hexPart != "" {
			out = append(out, "sub_"+hexPart)
		}
	}
	return out
}

// extractLookupFuncFirstIntArgs finds calls matching any token in lookupTokens
// (case-insensitive, e.g. "sub_2f722b0") and extracts the first integer literal argument
// of each matching call.
func extractLookupFuncFirstIntArgs(line string, lookupTokens []string) []int {
	if len(lookupTokens) == 0 {
		return nil
	}
	lower := strings.ToLower(line)
	var out []int
	for _, tok := range lookupTokens {
		ltok := strings.ToLower(tok)
		if ltok == "" {
			continue
		}
		searchFrom := 0
		for searchFrom < len(lower) {
			idx := strings.Index(lower[searchFrom:], ltok)
			if idx < 0 {
				break
			}
			pos := searchFrom + idx
			searchFrom = pos + len(ltok)
			// Require identifier boundary before token.
			if pos > 0 && isIdentChar(lower[pos-1]) {
				continue
			}
			j := pos + len(ltok)
			for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
				j++
			}
			if j >= len(line) || line[j] != '(' {
				continue
			}
			j++ // skip '('
			for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
				j++
			}
			start := j
			if j < len(line) && line[j] == '-' {
				j++
			}
			if j+1 < len(line) && line[j] == '0' && (line[j+1] == 'x' || line[j+1] == 'X') {
				j += 2
				hexStart := j
				for j < len(line) && isHexDigit(line[j]) {
					j++
				}
				if j == hexStart {
					continue
				}
			} else {
				decStart := j
				for j < len(line) && line[j] >= '0' && line[j] <= '9' {
					j++
				}
				if j == decStart {
					continue
				}
			}
			litEnd := j
			for j < len(line) && (line[j] == 'u' || line[j] == 'U' || line[j] == 'l' || line[j] == 'L') {
				j++
			}
			for j < len(line) && (line[j] == ' ' || line[j] == '\t') {
				j++
			}
			if j < len(line) && (line[j] == ',' || line[j] == ')') {
				if val, ok := parseIntLiteral(line[start:litEnd]); ok {
					out = append(out, val)
				}
			}
		}
	}
	return out
}

func isIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// AnnotatePseudocode appends inline // dstr[ID]="..." comments for string table IDs.
// When lookupFuncs is non-empty, only first integer arguments of those specific lookup
// functions are annotated (preventing false positives on buffer sizes or unrelated constants).
func AnnotatePseudocode(code string, st *StringTable, hintFuncs ...string) (string, []StringEntry) {
	return AnnotatePseudocodeStrict(code, st, nil, hintFuncs)
}

// AnnotatePseudocodeStrict is like AnnotatePseudocode with an optional strict list of
// string-lookup function tokens (from Config.StringLookupFuncs).
func AnnotatePseudocodeStrict(code string, st *StringTable, lookupFuncs, hintFuncs []string) (string, []StringEntry) {
	if st == nil || code == "" {
		return code, nil
	}
	lines := strings.Split(code, "\n")
	var refs []StringEntry
	seenRef := map[int]struct{}{}
	strict := len(lookupFuncs) > 0

	for i, line := range lines {
		var vals []int
		if strict {
			vals = extractLookupFuncFirstIntArgs(line, lookupFuncs)
		} else {
			vals = extractCallArgInts(line)
		}
		if len(vals) == 0 {
			continue
		}
		hinted := strict || lineHasHint(line, hintFuncs)
		var notes []string
		seenLine := map[int]struct{}{}
		for _, val := range vals {
			if val < 0 || val > 10000000 {
				continue
			}
			if val < 100 && !hinted {
				continue
			}
			if _, dup := seenLine[val]; dup {
				continue
			}
			text, found := st.ByID[val]
			if !found {
				continue
			}
			seenLine[val] = struct{}{}
			notes = append(notes, fmt.Sprintf("dstr[%d]=%q", val, clipRunes(text, 72)))
			if _, dup := seenRef[val]; !dup {
				seenRef[val] = struct{}{}
				refs = append(refs, StringEntry{ID: val, Text: text})
			}
		}
		if len(notes) > 0 {
			lines[i] = line + " // " + strings.Join(notes, "; ")
		}
	}
	return strings.Join(lines, "\n"), refs
}

// ExtractErrorTable scans decompiled pseudocode for case / equality error branches
// and pairs each branch code with nearby string table lookups and callees.
func ExtractErrorTable(code string, st *StringTable, hintFuncs ...string) []ErrorEntry {
	return ExtractErrorTableStrict(code, st, nil, hintFuncs)
}

// ExtractErrorTableStrict is like ExtractErrorTable with an optional strict list of
// string-lookup function tokens (from Config.StringLookupFuncs).
func ExtractErrorTableStrict(code string, st *StringTable, lookupFuncs, hintFuncs []string) []ErrorEntry {
	if code == "" {
		return nil
	}
	lines := strings.Split(code, "\n")
	var out []ErrorEntry
	strict := len(lookupFuncs) > 0

	for i, line := range lines {
		codeVal, ok := matchBranchCode(line)
		if !ok {
			continue
		}
		// Skip implausible large constants (e.g. pointer/magic values) unless small signed negative.
		if codeVal > 100000 || codeVal < -100000 {
			continue
		}
		entry := ErrorEntry{
			Code:    codeVal,
			Line:    i + 1,
			Snippet: strings.TrimSpace(line),
		}
		if codeVal < 0 {
			entry.CodeHex = fmt.Sprintf("0x%x", uint32(int32(codeVal)))
		}
		// Scan up to 16 lines within this branch for string IDs and function calls.
		seenStr := map[int]struct{}{}
		seenCall := map[string]struct{}{}
		end := i + 16
		if end > len(lines) {
			end = len(lines)
		}
		for j := i; j < end; j++ {
			cur := lines[j]
			if j > i {
				trimmed := strings.TrimSpace(cur)
				if caseBranchRe.MatchString(cur) || strings.HasPrefix(trimmed, "default:") {
					break
				}
			}
			if st != nil {
				var vals []int
				if strict {
					vals = extractLookupFuncFirstIntArgs(cur, lookupFuncs)
				} else {
					vals = extractCallArgInts(cur)
				}
				hinted := strict || lineHasHint(cur, hintFuncs)
				for _, val := range vals {
					if val < 0 || val > 10000000 {
						continue
					}
					if val < 100 && !hinted {
						continue
					}
					if _, dup := seenStr[val]; dup {
						continue
					}
					if text, found := st.ByID[val]; found {
						seenStr[val] = struct{}{}
						entry.Strings = append(entry.Strings, StringEntry{ID: val, Text: text})
					}
				}
			}
			for _, cm := range funcCallNameRe.FindAllStringSubmatch(cur, -1) {
				fn := cm[1]
				if isControlKeyword(fn) {
					continue
				}
				if _, dup := seenCall[fn]; dup {
					continue
				}
				seenCall[fn] = struct{}{}
				entry.Calls = append(entry.Calls, fn)
			}
			if j > i {
				trimmed := strings.TrimSpace(cur)
				if trimmed == "break;" || strings.HasPrefix(trimmed, "return ") || trimmed == "return;" {
					break
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

func matchBranchCode(line string) (int, bool) {
	if m := caseBranchRe.FindStringSubmatch(line); len(m) == 2 {
		return parseSigned32(m[1])
	}
	if m := ifEqBranchRe.FindStringSubmatch(line); len(m) == 2 {
		// Ignore pointer/NULL checks like "== 0" when line is clearly allocation/pointer guard?
		// Keep small error codes including 0 and negative values so caller sees full table.
		return parseSigned32(m[1])
	}
	return 0, false
}

func parseIntLiteral(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		u, err := strconv.ParseUint(s[2:], 16, 64)
		if err != nil {
			return 0, false
		}
		return int(u), true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

func parseSigned32(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
		u, err := strconv.ParseUint(s[2:], 16, 64)
		if err != nil {
			return 0, false
		}
		if u <= 0xffffffff {
			return int(int32(uint32(u))), true
		}
		return int(u), true
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

func isControlKeyword(name string) bool {
	switch name {
	case "if", "for", "while", "switch", "sizeof", "return", "catch", "LOBYTE", "HIBYTE", "LOWORD", "HIWORD", "LODWORD", "HIDWORD", "BYTE1", "BYTE2", "BYTE3":
		return true
	default:
		return false
	}
}

func clipRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}
