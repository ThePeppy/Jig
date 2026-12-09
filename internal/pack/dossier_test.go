package pack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleCatalog = `category	packet_id	packet_id_hex	packet_name	is_end	handler_va	context_va	insert_seq	insert_times
CMD	1	0x1	ENUM_CMDPACKET_LOGIN	false	0x016e69c0	0x00000000	0	0
CMD	1011	0x3f3	ENUM_CMDPACKET_SEAL_CREATURE	false	0x00000000	0x00000000	0	0
NOTI	1011	0x3f3	ENUM_NOTIPACKET_SEAL_CREATURE	false	0x01c51230	0x00000000	0	0
CMD	516	0x204	ENUM_CMDPACKET_USE_STACKABLE_ACTION	false	0x01d12340	0x00000000	0	0
`

const sampleStrings = `id	text
12	普通错误提示
135	正在连接服务器……
40501	该宠物已达到最高阶段，无法继续升级。
40502	包含"引号"的提示文本
`

func TestLookupPacketNameAndAmbiguity(t *testing.T) {
	dir := t.TempDir()
	catPath := filepath.Join(dir, "catalog.tsv")
	if err := os.WriteFile(catPath, []byte(sampleCatalog), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Catalog: []string{catPath}}

	// Exact match.
	e, err := LookupPacket(cfg, PacketQuery{PacketName: "ENUM_CMDPACKET_USE_STACKABLE_ACTION"})
	if err != nil || e.PacketID != 516 || e.HandlerVA != "0x1d12340" {
		t.Fatalf("got %+v, err=%v", e, err)
	}
	// Short suffix unique match.
	e, err = LookupPacket(cfg, PacketQuery{PacketName: "LOGIN"})
	if err != nil || e.PacketID != 1 || e.Category != "CMD" {
		t.Fatalf("got %+v, err=%v", e, err)
	}
	// Ambiguous short suffix across CMD and NOTI.
	if _, err := LookupPacket(cfg, PacketQuery{PacketName: "SEAL_CREATURE"}); err == nil || !strings.Contains(err.Error(), "ENUM_CMDPACKET_SEAL_CREATURE") {
		t.Fatalf("expected ambiguity error, got %v", err)
	}
	// Disambiguated with category.
	e, err = LookupPacket(cfg, PacketQuery{PacketName: "SEAL_CREATURE", Category: "NOTI"})
	if err != nil || e.HandlerVA != "0x1c51230" {
		t.Fatalf("got %+v, err=%v", e, err)
	}
	// Lookup by category + packetId.
	e, err = LookupPacket(cfg, PacketQuery{Category: "CMD", PacketID: 1011, HasPacketID: true})
	if err != nil || e.PacketName != "ENUM_CMDPACKET_SEAL_CREATURE" || e.HandlerVA != "0x0" {
		t.Fatalf("got %+v, err=%v", e, err)
	}
}

func TestStringTableAnnotateAndErrorTable(t *testing.T) {
	dir := t.TempDir()
	strPath := filepath.Join(dir, "dstr.tsv")
	if err := os.WriteFile(strPath, []byte(sampleStrings), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := LoadStrings(strPath)
	if err != nil {
		t.Fatal(err)
	}
	if txt, ok := st.Lookup(40502); !ok || txt != `包含"引号"的提示文本` {
		t.Fatalf("lookup 40502 = (%q, %v)", txt, ok)
	}
	hits := st.Search("最高阶段", 10)
	if len(hits) != 1 || hits[0].ID != 40501 {
		t.Fatalf("search hits = %+v", hits)
	}

	code := `int handler(int errCode) {
  switch ( errCode ) {
    case 23:
      show_notice(40501, 40502);
      break;
    case -1:
      sub_2c283f0(12);
      return 0;
  }
  return helper(1, 2);
}`
	hints := HintTokensFromEAs([]string{"0x02c283f0"})
	annotated, refs := AnnotatePseudocode(code, st, hints...)
	if !strings.Contains(annotated, "dstr[40501]") || !strings.Contains(annotated, "dstr[40502]") || !strings.Contains(annotated, "dstr[12]") {
		t.Fatalf("annotated missing expected notes:\n%s", annotated)
	}
	if len(refs) != 3 {
		t.Fatalf("expected 3 referenced strings, got %+v", refs)
	}

	table := ExtractErrorTable(code, st, hints...)
	if len(table) != 2 {
		t.Fatalf("expected 2 error branches, got %+v", table)
	}
	if table[0].Code != 23 || len(table[0].Strings) != 2 {
		t.Fatalf("branch 0 = %+v", table[0])
	}
	if table[1].Code != -1 || table[1].CodeHex != "0xffffffff" || len(table[1].Strings) != 1 || table[1].Strings[0].ID != 12 {
		t.Fatalf("branch 1 = %+v", table[1])
	}

	// Strict stringLookupFuncs ignores unrelated buffer sizes like sub_551840(buf, 40501).
	strictCode := `void f() {
  sub_551840(buf, 40501);
  sub_2F722B0(40502);
}`
	strictAnn, strictRefs := AnnotatePseudocodeStrict(strictCode, st, HintTokensFromEAs([]string{"0x02f722b0"}), nil)
	if strings.Contains(strictAnn, "dstr[40501]") || !strings.Contains(strictAnn, "dstr[40502]") || len(strictRefs) != 1 {
		t.Fatalf("strict annotation failed:\n%s\nrefs=%+v", strictAnn, strictRefs)
	}
}

func TestIsStackPrefixAddrAndRefKeywords(t *testing.T) {
	cfg := Config{
		StackPrefixWrappers: []string{"0x1cd2ac0"},
		StackPrefixRanges:   []AddrRange{{Start: 0x055ba000, End: 0x05c8c000}},
	}
	if !IsStackPrefixAddr(cfg, "0x01cd2ac0") {
		t.Fatal("wrapper should match")
	}
	if !IsStackPrefixAddr(cfg, "0x05600010") {
		t.Fatal("range interior should match")
	}
	if IsStackPrefixAddr(cfg, "0x05c8c000") {
		t.Fatal("range end is exclusive")
	}
	if IsStackPrefixAddr(cfg, "0x016e69c0") {
		t.Fatal("normal .text address should not match")
	}

	kws := RefSearchKeywords("ENUM_CMDPACKET_ENCHANT_3RD_CHRONICLE_ITEM")
	if len(kws) == 0 || kws[0] != "ENCHANT_3RD_CHRONICLE_ITEM" {
		t.Fatalf("keywords = %v", kws)
	}
}

func TestSiblingDNF90PackAllFiveTools(t *testing.T) {
	path := filepath.Join("..", "..", "..", "90DNF", ".jig", "pack.json")
	if _, err := os.Stat(path); err != nil {
		t.Skip("90DNF pack not beside Jig")
	}
	p, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Tools) != 5 {
		t.Fatalf("expected 5 tools, got %d", len(p.Tools))
	}
	dossier, ok := p.Lookup("ida_dnf90_packet_dossier")
	if !ok || dossier.Kind != KindPacketDossier {
		t.Fatalf("missing dossier tool: %+v", dossier)
	}
	e, err := LookupPacket(dossier.Config, PacketQuery{PacketName: "ENUM_CMDPACKET_LOGIN"})
	if err != nil || e.PacketID != 1 || e.HandlerVA == "0x0" {
		t.Fatalf("real catalog lookup failed: %+v, err=%v", e, err)
	}
	st, err := LoadStrings(dossier.Config.Strings)
	if err != nil || len(st.Ordered) < 1000 {
		t.Fatalf("real FILE_102.tsv load failed: err=%v, count=%d", err, len(st.Ordered))
	}
}
