#include "tools.hpp"

#include <idalib.hpp>
#include <auto.hpp>
#include <err.h>
#include <bytes.hpp>
#include <entry.hpp>
#include <funcs.hpp>
#include <hexrays.hpp>
#include <idp.hpp>
#include <kernwin.hpp>
#include <lines.hpp>
#include <loader.hpp>
#include <diskio.hpp>
#include <nalt.hpp>
#include <name.hpp>
#include <search.hpp>
#include <segment.hpp>
#include <strlist.hpp>
#include <typeinf.hpp>
#include <ua.hpp>
#include <xref.hpp>
#include <iostream>


#include <algorithm>
#include <cctype>
#include <chrono>
#include <cstdarg>
#include <cstdio>
#include <cstring>
#include <filesystem>
#include <map>
#include <queue>
#include <regex>
#include <set>
#include <sstream>
#include <stdexcept>
#include <unordered_set>

namespace jig {
namespace {

bool g_open = false;
bool g_dirty = false;
bool g_pump = false;
bool g_hexrays = false;
bool g_read_only = false;

void require_writable(const char *op) {
  if (g_read_only) {
    throw std::runtime_error(std::string("该会话为只读模式，禁止写操作（") + op + "）");
  }
}

void flush_after_mutation() {
  g_dirty = true;
  // Best-effort buffer flush so crash/kill does not lose recent renames/comments/types.
  flush_buffers();
}

void check_cancelled() {
  if (user_cancelled()) {
    throw std::runtime_error("operation cancelled");
  }
}

struct CachedString {
  ea_t ea = BADADDR;
  std::string text;
  std::string folded;
};

std::vector<CachedString> g_strings_cache;
bool g_strings_ready = false;

struct CachedExecSeg {
  ea_t start = BADADDR;
  ea_t end = BADADDR;
  std::vector<uint8_t> bytes;
};

std::vector<CachedExecSeg> g_exec_segs;
bool g_exec_segs_ready = false;

void reset_caches() {
  g_strings_cache.clear();
  g_strings_ready = false;
  g_exec_segs.clear();
  g_exec_segs_ready = false;
}

void ensure_exec_segs_cache() {
  if (g_exec_segs_ready) return;
  g_exec_segs.clear();
  constexpr size_t kMaxSegBytes = 256ULL * 1024 * 1024;
  int qty = get_segm_qty();
  for (int i = 0; i < qty; ++i) {
    segment_t *seg = getnseg(i);
    if (seg == nullptr || seg->end_ea <= seg->start_ea) continue;
    if ((seg->perm & SEGPERM_EXEC) == 0) continue;
    uint64_t len = static_cast<uint64_t>(seg->end_ea - seg->start_ea);
    if (len == 0 || len > kMaxSegBytes) continue;
    CachedExecSeg entry;
    entry.start = seg->start_ea;
    entry.end = seg->end_ea;
    entry.bytes.resize(static_cast<size_t>(len), 0);
    get_bytes(entry.bytes.data(), entry.bytes.size(), seg->start_ea, GMB_READALL);
    g_exec_segs.push_back(std::move(entry));
  }
  g_exec_segs_ready = true;
}

void ensure_strings_cache() {
  if (g_strings_ready) return;
  g_strings_cache.clear();
  build_strlist();
  size_t qty = get_strlist_qty();
  g_strings_cache.reserve(qty);
  for (size_t i = 0; i < qty; ++i) {
    string_info_t item;
    if (!get_strlist_item(&item, i)) continue;
    qstring text;
    get_strlit_contents(&text, item.ea, static_cast<size_t>(item.length), item.type, 0);
    std::string s = text.c_str();
    std::string folded = s;
    for (char &c : folded) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
    g_strings_cache.push_back({item.ea, std::move(s), std::move(folded)});
  }
  g_strings_ready = true;
}

int clamp_int(const Json *value, int fallback, int lo, int hi) {
  int parsed = fallback;
  if (value != nullptr && value->type == Json::NUM) parsed = static_cast<int>(value->n);
  if (value != nullptr && value->type == Json::STR) {
    try {
      parsed = std::stoi(value->s);
    } catch (...) {
      parsed = fallback;
    }
  }
  return std::max(lo, std::min(hi, parsed));
}

int clamp_arg(const Json &args, const char *a, const char *b, int fallback, int lo, int hi) {
  const Json *value = args.find(a);
  if (value == nullptr && b != nullptr) value = args.find(b);
  return clamp_int(value, fallback, lo, hi);
}

std::string hex_ea(ea_t ea) {
  std::ostringstream out;
  out << "0x" << std::hex << std::nouppercase << static_cast<unsigned long long>(ea);
  return out.str();
}

std::string lower_copy(std::string s) {
  for (char &c : s) c = static_cast<char>(std::tolower(static_cast<unsigned char>(c)));
  return s;
}

std::string func_name(ea_t ea) {
  qstring name;
  if (get_func_name(&name, ea) > 0 && !name.empty()) return name.c_str();
  std::ostringstream out;
  out << "sub_" << std::hex << std::nouppercase << static_cast<unsigned long long>(ea);
  return out.str();
}

ea_t parse_address(const Json *query) {
  if (query == nullptr) throw std::runtime_error("address query must be a non-empty string or integer");
  if (query->type == Json::NUM) return static_cast<ea_t>(query->n);
  if (query->type != Json::STR || query->s.find_first_not_of(" \t") == std::string::npos) {
    throw std::runtime_error("address query must be a non-empty string or integer");
  }
  std::string text = query->s;
  text.erase(0, text.find_first_not_of(" \t"));
  text.erase(text.find_last_not_of(" \t") + 1);
  char *end = nullptr;
  unsigned long long value = std::strtoull(text.c_str(), &end, 0);
  if (end != text.c_str() && *end == 0) return static_cast<ea_t>(value);
  if (text.rfind("sub_", 0) == 0) {
    value = std::strtoull(text.c_str() + 4, &end, 16);
    if (end != text.c_str() + 4 && *end == 0) return static_cast<ea_t>(value);
  }
  ea_t ea = get_name_ea(BADADDR, text.c_str());
  if (ea == BADADDR) throw std::runtime_error("unable to resolve address: " + text);
  return ea;
}

const Json *addr_arg(const Json &args) {
  const Json *v = args.find("address");
  if (v == nullptr) v = args.find("query");
  return v;
}

ea_t parse_function_start(const Json &args) {
  ea_t ea = parse_address(addr_arg(args));
  func_t *func = get_func(ea);
  if (func != nullptr) {
    if (func->start_ea == BADADDR) throw std::runtime_error("invalid function address: " + hex_ea(ea));
    return func->start_ea;
  }
  if (!args.bool_or("create", false)) {
    throw std::runtime_error("not in a function: " + hex_ea(ea));
  }
  require_writable("create_function");
  if (!is_code(get_flags(ea))) {
    if (create_insn(ea) <= 0) throw std::runtime_error("无法在 " + hex_ea(ea) + " 定义为代码");
  }
  if (!add_func(ea, BADADDR)) throw std::runtime_error("无法在 " + hex_ea(ea) + " 创建函数");
  func = get_func(ea);
  if (func == nullptr || func->start_ea == BADADDR) throw std::runtime_error("创建函数后仍无法解析: " + hex_ea(ea));
  flush_after_mutation();
  return func->start_ea;
}

bool load_decompiler(const char *name) {
  if (name == nullptr || name[0] == 0 || load_plugin(name) == nullptr) return false;
  return init_hexrays_plugin();
}

bool ensure_hexrays() {
  if (g_hexrays) return true;
  const char *primary = nullptr;
  const char *fallback = nullptr;
  switch (PH.id) {
  case PLFM_386:
    primary = inf_is_64bit() ? "hexx64" : "hexrays";
    fallback = "hexx64";
    break;
  case PLFM_ARM:
    primary = inf_is_64bit() ? "hexarm64" : "hexarm";
    fallback = "hexarm";
    break;
  case PLFM_PPC:
    primary = inf_is_64bit() ? "hexppc64" : "hexppc";
    fallback = "hexppc";
    break;
  case PLFM_MIPS:
    primary = inf_is_64bit() ? "hexmips64" : "hexmips";
    fallback = "hexmips";
    break;
  case PLFM_RISCV:
    primary = "hexrv";
    break;
  case PLFM_ARC:
    primary = "hexarc";
    break;
  case PLFM_NEC_V850X:
    primary = "hexv850";
    break;
  default:
    break;
  }
  g_hexrays = load_decompiler(primary) || load_decompiler(fallback);
  return g_hexrays;
}

std::string auto_state_name(atype_t state) {
  struct Item { atype_t value; const char *name; };
  const Item items[] = {
      {AU_NONE, "AU_NONE"}, {AU_UNK, "AU_UNK"}, {AU_CODE, "AU_CODE"}, {AU_WEAK, "AU_WEAK"},
      {AU_PROC, "AU_PROC"}, {AU_TAIL, "AU_TAIL"}, {AU_FCHUNK, "AU_FCHUNK"}, {AU_USED, "AU_USED"},
      {AU_USD2, "AU_USD2"}, {AU_TYPE, "AU_TYPE"}, {AU_LIBF, "AU_LIBF"}, {AU_LBF2, "AU_LBF2"},
      {AU_LBF3, "AU_LBF3"}, {AU_CHLB, "AU_CHLB"}, {AU_FINAL, "AU_FINAL"},
  };
  for (const Item &item : items) {
    if (item.value == state) return item.name;
  }
  return "AU_" + std::to_string(state);
}

std::string alias_from_name(const std::string &name) {
  std::filesystem::path path(name);
  std::string base = path.stem().string();
  if (base.empty()) base = name;
  std::string out;
  for (char c : base) {
    if (std::isalnum(static_cast<unsigned char>(c))) out.push_back(static_cast<char>(std::tolower(static_cast<unsigned char>(c))));
    else out.push_back('_');
  }
  while (!out.empty() && out.front() == '_') out.erase(out.begin());
  while (!out.empty() && out.back() == '_') out.pop_back();
  return out.empty() ? "ida" : out;
}

std::string file_ext(const std::string &path) {
  std::string ext = lower_copy(std::filesystem::path(path).extension().string());
  if (!ext.empty() && ext.front() == '.') ext.erase(ext.begin());
  return ext;
}

// Ask the installed loaders. An empty list means none accepted the file.
// Database extensions are not loader inputs; open_database handles those.
std::string loaders_or_error(const std::string &path) {
  std::string ext = file_ext(path);
  if (!ext.empty() && is_database_ext(ext.c_str())) return "";
  linput_t *li = open_linput(path.c_str(), false);
  if (li == nullptr) {
    const char *why = qstrerror(get_qerrno());
    if (why != nullptr && why[0] != 0) return std::string("打不开这个文件: ") + why;
    return "打不开这个文件";
  }
  load_info_t *list = build_loaders_list(li, path.c_str());
  close_linput(li);
  if (list == nullptr) return "没有装载器接受这个文件";
  free_loaders_list(list);
  return "";
}
struct msg_sink : event_listener_t {
  std::string text;
  ssize_t idaapi on_event(ssize_t code, va_list va) override {
    if (code != ui_msg) return 0;
    const char *fmt = va_arg(va, const char *);
    if (fmt == nullptr || fmt[0] == 0) return 0;
    va_list incoming = va_arg(va, va_list);
    va_list args;
    va_copy(args, incoming);
    qstring line;
    line.vsprnt(fmt, args);
    va_end(args);
    if (line.empty()) return 0;
    if (!text.empty() && text.back() != '\n') text.push_back('\n');
    text += line.c_str();
    return 0;
  }
};

std::string trim_copy(std::string text) {
  while (!text.empty() && (text.back() == '\n' || text.back() == '\r' || text.back() == ' ')) text.pop_back();
  return text;
}

std::string output_lines() {
  qstrvec_t lines;
  msg_get_lines(&lines, -1);
  std::string text;
  for (ssize_t i = static_cast<ssize_t>(lines.size()) - 1; i >= 0; --i) {
    if (!text.empty() && text.back() != '\n') text.push_back('\n');
    text += lines[i].c_str();
  }
  return trim_copy(text);
}

Json function_row(func_t *func) {
  Json row = Json::obj();
  row["addr"] = Json::str(hex_ea(func->start_ea));
  row["name"] = Json::str(func_name(func->start_ea));
  row["size"] = Json::integer(static_cast<long long>(func->end_ea - func->start_ea));
  row["end"] = Json::str(hex_ea(func->end_ea));
  return row;
}

Json list_functions(const Json &args) {
  int offset = clamp_arg(args, "offset", nullptr, 0, 0, 1000000);
  int count = clamp_arg(args, "count", nullptr, 100, 1, 1000);
  std::string filter = lower_copy(args.str_or("filter"));
  std::vector<Json> rows;
  size_t qty = get_func_qty();
  for (size_t i = 0; i < qty; ++i) {
    func_t *func = getn_func(i);
    if (func == nullptr) continue;
    std::string name = func_name(func->start_ea);
    if (!filter.empty() && lower_copy(name).find(filter) == std::string::npos) continue;
    rows.push_back(function_row(func));
  }
  Json page = Json::arr();
  for (int i = offset; i < static_cast<int>(rows.size()) && i < offset + count; ++i) page.push(rows[static_cast<size_t>(i)]);
  Json out = Json::obj();
  out["data"] = std::move(page);
  out["nextOffset"] = (offset + count < static_cast<int>(rows.size())) ? Json::integer(offset + count) : Json::nul();
  out["total"] = Json::integer(static_cast<long long>(rows.size()));
  return out;
}

Json get_function(const Json &args) {
  ea_t start = parse_function_start(args);
  func_t *func = get_func(start);
  if (func == nullptr) throw std::runtime_error("no function at " + hex_ea(start));
  return function_row(func);
}

Json lvar_row(const lvar_t &lv) {
  Json row = Json::obj();
  row["name"] = Json::str(lv.name.c_str());
  qstring ts;
  if (!lv.tif.empty()) lv.tif.print(&ts);
  row["type"] = ts.empty() ? Json::nul() : Json::str(ts.c_str());
  row["isArg"] = Json::boolean(lv.is_arg_var());
  row["isResult"] = Json::boolean(lv.is_result_var());
  row["userName"] = Json::boolean(lv.has_user_name());
  row["niceName"] = Json::boolean(lv.has_nice_name());
  row["width"] = Json::integer(lv.width);
  return row;
}

Json decompile_one(ea_t start, bool include_lvars, int start_line, int end_line, int max_lines, const std::string &grep_filter) {
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(start));
  out["name"] = Json::str(func_name(start));
  if (!ensure_hexrays()) {
    out["code"] = Json::nul();
    out["error"] = Json::str("Hex-Rays plugin is not available for this processor");
    return out;
  }
  func_t *func = get_func(start);
  if (func == nullptr) {
    out["code"] = Json::nul();
    out["error"] = Json::str("no function at " + hex_ea(start));
    return out;
  }
  hexrays_failure_t hf;
  cfuncptr_t cfunc = decompile(func, &hf, 0);
  if (cfunc == nullptr) {
    qstring why = hf.desc();
    out["code"] = Json::nul();
    out["error"] = Json::str(why.empty() ? "Hex-Rays returned no decompilation" : why.c_str());
    return out;
  }
  const strvec_t &lines = cfunc->get_pseudocode();
  int total = static_cast<int>(lines.size());
  out["totalLines"] = Json::integer(total);

  std::vector<std::string> plain_lines;
  plain_lines.reserve(static_cast<size_t>(total));
  for (int i = 0; i < total; ++i) {
    qstring plain;
    tag_remove(&plain, lines[static_cast<size_t>(i)].line);
    plain_lines.emplace_back(plain.c_str());
  }

  std::string code;
  bool truncated = false;
  int actual_start = 1;
  int actual_end = total;

  if (!grep_filter.empty()) {
    std::string needle = lower_copy(grep_filter);
    std::vector<bool> keep(static_cast<size_t>(total), false);
    for (int i = 0; i < total; ++i) {
      if (lower_copy(plain_lines[static_cast<size_t>(i)]).find(needle) != std::string::npos) {
        int lo = std::max(0, i - 2);
        int hi = std::min(total - 1, i + 2);
        for (int k = lo; k <= hi; ++k) keep[static_cast<size_t>(k)] = true;
      }
    }
    int emitted = 0;
    int prev = -2;
    for (int i = 0; i < total; ++i) {
      if (!keep[static_cast<size_t>(i)]) continue;
      if (max_lines > 0 && emitted >= max_lines) {
        truncated = true;
        break;
      }
      if (prev >= 0 && i > prev + 1) code += "...\n";
      code += std::to_string(i + 1) + ": " + plain_lines[static_cast<size_t>(i)] + "\n";
      prev = i;
      ++emitted;
    }
    if (!code.empty() && code.back() == '\n') code.pop_back();
    out["grep"] = Json::str(grep_filter);
    out["matchedLines"] = Json::integer(emitted);
  } else {
    int s = std::max(1, start_line);
    int e = (end_line > 0) ? std::min(total, end_line) : total;
    if (max_lines > 0 && e - s + 1 > max_lines) {
      e = s + max_lines - 1;
      truncated = true;
    }
    if (e < total) truncated = true;
    actual_start = (total == 0) ? 0 : std::min(s, total);
    actual_end = (total == 0) ? 0 : std::min(e, total);
    for (int i = actual_start - 1; i >= 0 && i < actual_end; ++i) {
      if (i > actual_start - 1) code.push_back('\n');
      code += plain_lines[static_cast<size_t>(i)];
    }
  }

  out["startLine"] = Json::integer(actual_start);
  out["endLine"] = Json::integer(actual_end);
  out["truncated"] = Json::boolean(truncated);
  out["code"] = Json::str(code);
  if (include_lvars) {
    Json lvars = Json::arr();
    lvars_t *vars = cfunc->get_lvars();
    if (vars != nullptr) {
      for (size_t i = 0; i < vars->size(); ++i) lvars.push(lvar_row((*vars)[i]));
    }
    out["lvars"] = std::move(lvars);
  }
  return out;
}

Json decompile_function(const Json &args) {
  ea_t start = parse_function_start(args);
  bool include_lvars = args.bool_or("includeLvars", false);
  int start_line = clamp_arg(args, "startLine", "start_line", 1, 1, 1000000);
  int end_line = clamp_arg(args, "endLine", "end_line", 0, 0, 1000000);
  int max_lines = clamp_arg(args, "maxLines", "max_lines", 0, 0, 10000);
  std::string grep_filter = args.str_or("grep");
  return decompile_one(start, include_lvars, start_line, end_line, max_lines, grep_filter);
}

Json decompile_batch(const Json &args) {
  const Json *addrs = args.find("addresses");
  if (addrs == nullptr || addrs->type != Json::ARR || addrs->a.empty()) {
    throw std::runtime_error("addresses must be a non-empty array");
  }
  bool include_lvars = args.bool_or("includeLvars", false);
  int max_lines = clamp_arg(args, "maxLinesPerFunc", "maxLines", 250, 10, 5000);
  bool create = args.bool_or("create", false);
  Json results = Json::arr();
  size_t limit = std::min<size_t>(addrs->a.size(), 8);
  for (size_t i = 0; i < limit; ++i) {
    Json single_args = Json::obj();
    single_args["address"] = addrs->a[i];
    single_args["create"] = Json::boolean(create);
    try {
      ea_t start = parse_function_start(single_args);
      results.push(decompile_one(start, include_lvars, 1, 0, max_lines, ""));
    } catch (const std::exception &exc) {
      Json err = Json::obj();
      err["query"] = addrs->a[i];
      err["error"] = Json::str(exc.what());
      results.push(std::move(err));
    }
  }
  Json out = Json::obj();
  out["results"] = std::move(results);
  out["truncated"] = Json::boolean(addrs->a.size() > limit);
  return out;
}

Json disassemble(const Json &args) {
  ea_t raw_ea = parse_address(addr_arg(args));
  func_t *func = get_func(raw_ea);
  std::string mode = lower_copy(args.str_or("mode"));
  bool has_window_args = args.find("before") != nullptr || args.find("after") != nullptr;
  bool use_window = (mode == "window") || has_window_args || (mode.empty() && (func == nullptr || raw_ea != func->start_ea));
  bool compact = args.bool_or("compact", true);

  std::vector<std::pair<ea_t, std::string>> rows;
  bool truncated = false;
  ea_t report_addr = raw_ea;

  if (use_window) {
    int before = clamp_arg(args, "before", nullptr, 8, 0, 500);
    int after = clamp_arg(args, "after", nullptr, 40, 1, 2000);
    segment_t *seg = getseg(raw_ea);
    ea_t min_ea = seg != nullptr ? seg->start_ea : inf_get_min_ea();
    ea_t max_ea = seg != nullptr ? seg->end_ea : inf_get_max_ea();
    ea_t anchor = get_item_head(raw_ea);
    if (anchor == BADADDR) anchor = raw_ea;
    ea_t start = anchor;
    for (int i = 0; i < before; ++i) {
      ea_t prev = prev_head(start, min_ea);
      if (prev == BADADDR || prev >= start) break;
      start = prev;
    }
    ea_t ea = start;
    int total_wanted = before + after;
    while (ea < max_ea && static_cast<int>(rows.size()) < total_wanted) {
      qstring text;
      generate_disasm_line(&text, ea, GENDSM_REMOVE_TAGS);
      rows.emplace_back(ea, text.c_str());
      ea_t next = next_head(ea, max_ea);
      if (next == BADADDR || next <= ea) break;
      ea = next;
    }
    truncated = (ea < max_ea);
    report_addr = anchor;
  } else {
    ea_t start = parse_function_start(args);
    func = get_func(start);
    if (func == nullptr) throw std::runtime_error("no function at " + hex_ea(start));
    int max_lines = clamp_arg(args, "maxLines", "count", 200, 1, 5000);
    ea_t ea = func->start_ea;
    while (ea < func->end_ea && static_cast<int>(rows.size()) < max_lines) {
      qstring text;
      generate_disasm_line(&text, ea, GENDSM_REMOVE_TAGS);
      rows.emplace_back(ea, text.c_str());
      ea_t next = next_head(ea, func->end_ea);
      if (next == BADADDR || next <= ea) break;
      ea = next;
    }
    truncated = (ea < func->end_ea);
    report_addr = func->start_ea;
  }

  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(report_addr));
  out["mode"] = Json::str(use_window ? "window" : "function");
  if (func != nullptr) out["function"] = Json::str(func_name(func->start_ea));
  out["count"] = Json::integer(static_cast<long long>(rows.size()));
  out["truncated"] = Json::boolean(truncated);
  if (compact) {
    std::string text;
    for (size_t i = 0; i < rows.size(); ++i) {
      if (i) text.push_back('\n');
      text += hex_ea(rows[i].first) + ": " + rows[i].second;
    }
    out["text"] = Json::str(std::move(text));
  } else {
    Json lines = Json::arr();
    for (const auto &r : rows) {
      Json row = Json::obj();
      row["addr"] = Json::str(hex_ea(r.first));
      row["text"] = Json::str(r.second);
      lines.push(std::move(row));
    }
    out["lines"] = std::move(lines);
  }
  return out;
}


Json xref_row(const char *direction, const char *kind, ea_t source, ea_t target) {
  Json row = Json::obj();
  row["direction"] = Json::str(direction);
  row["kind"] = Json::str(kind);
  row["from"] = Json::str(hex_ea(source));
  row["to"] = Json::str(hex_ea(target));
  qstring from_name = get_name(source);
  qstring to_name = get_name(target);
  row["fromName"] = from_name.empty() ? Json::nul() : Json::str(from_name.c_str());
  row["toName"] = to_name.empty() ? Json::nul() : Json::str(to_name.c_str());
  func_t *func = get_func(source);
  row["function"] = func == nullptr ? Json::nul() : Json::str(func_name(func->start_ea));
  row["funcAddr"] = func == nullptr ? Json::nul() : Json::str(hex_ea(func->start_ea));
  return row;
}

Json xrefs(const Json &args) {
  ea_t ea = parse_address(addr_arg(args));
  std::string direction = lower_copy(args.str_or("direction", "both"));
  std::string kind = lower_copy(args.str_or("kind", "both"));
  int max_items = clamp_arg(args, "max", nullptr, 200, 1, 5000);
  bool unique_by_func = args.bool_or("uniqueByFunc", false);
  std::string filter_func = lower_copy(args.str_or("filterFunc"));
  std::unordered_set<ea_t> seen_funcs;
  Json rows = Json::arr();
  auto try_push = [&](const char *dir, const char *k, ea_t src, ea_t dst) {
    func_t *func = get_func(src);
    if (!filter_func.empty()) {
      if (func == nullptr) return;
      if (lower_copy(func_name(func->start_ea)).find(filter_func) == std::string::npos) return;
    }
    if (unique_by_func && func != nullptr) {
      if (!seen_funcs.insert(func->start_ea).second) return;
    }
    rows.push(xref_row(dir, k, src, dst));
  };
  auto push_code_to = [&]() {
    ea_t ref = get_first_cref_to(ea);
    while (ref != BADADDR && static_cast<int>(rows.a.size()) < max_items) {
      try_push("to", "code", ref, ea);
      ref = get_next_cref_to(ea, ref);
    }
  };
  auto push_data_to = [&]() {
    ea_t ref = get_first_dref_to(ea);
    while (ref != BADADDR && static_cast<int>(rows.a.size()) < max_items) {
      try_push("to", "data", ref, ea);
      ref = get_next_dref_to(ea, ref);
    }
  };
  auto push_code_from = [&]() {
    ea_t ref = get_first_cref_from(ea);
    while (ref != BADADDR && static_cast<int>(rows.a.size()) < max_items) {
      try_push("from", "code", ea, ref);
      ref = get_next_cref_from(ea, ref);
    }
  };
  auto push_data_from = [&]() {
    ea_t ref = get_first_dref_from(ea);
    while (ref != BADADDR && static_cast<int>(rows.a.size()) < max_items) {
      try_push("from", "data", ea, ref);
      ref = get_next_dref_from(ea, ref);
    }
  };
  bool want_code = kind == "code" || kind == "both";
  bool want_data = kind == "data" || kind == "both";
  if (direction == "to" || direction == "both") {
    if (want_code) push_code_to();
    if (want_data) push_data_to();
  }
  if (direction == "from" || direction == "both") {
    if (want_code) push_code_from();
    if (want_data) push_data_from();
  }
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(ea));
  out["direction"] = Json::str(direction);
  out["kind"] = Json::str(kind);
  out["data"] = std::move(rows);
  out["truncated"] = Json::boolean(static_cast<int>(out.find("data")->a.size()) >= max_items);
  return out;
}

Json xrefs_batch_tool(const Json &args) {
  const Json *addrs = args.find("addresses");
  if (addrs == nullptr || addrs->type != Json::ARR || addrs->a.empty()) {
    throw std::runtime_error("addresses must be a non-empty array");
  }
  size_t limit = std::min<size_t>(addrs->a.size(), 16);
  int max_per = clamp_arg(args, "maxPerAddr", "max", 50, 1, 200);
  std::string kind = lower_copy(args.str_or("kind", "both"));
  std::string direction = lower_copy(args.str_or("direction", "to"));
  bool unique_by_func = args.bool_or("uniqueByFunc", true);
  std::string filter_func = args.str_or("filterFunc");

  Json results = Json::arr();
  for (size_t i = 0; i < limit; ++i) {
    check_cancelled();
    Json sub = Json::obj();
    sub["address"] = addrs->a[i];
    sub["kind"] = Json::str(kind);
    sub["direction"] = Json::str(direction);
    sub["max"] = Json::integer(max_per);
    sub["uniqueByFunc"] = Json::boolean(unique_by_func);
    if (!filter_func.empty()) sub["filterFunc"] = Json::str(filter_func);
    try {
      Json item = xrefs(sub);
      item["query"] = addrs->a[i];
      item["ok"] = Json::boolean(true);
      results.push(std::move(item));
    } catch (const std::exception &exc) {
      Json item = Json::obj();
      item["query"] = addrs->a[i];
      item["ok"] = Json::boolean(false);
      item["error"] = Json::str(exc.what());
      results.push(std::move(item));
    }
  }
  Json out = Json::obj();
  out["count"] = Json::integer(static_cast<long long>(results.a.size()));
  out["truncated"] = Json::boolean(addrs->a.size() > 16);
  out["results"] = std::move(results);
  return out;
}

Json callgraph_tool(const Json &args) {
  ea_t root = parse_function_start(args);
  std::string direction = lower_copy(args.str_or("direction", "callers"));
  if (direction != "callers" && direction != "callees" && direction != "both") {
    throw std::runtime_error("direction must be callers, callees, or both");
  }
  int max_depth = clamp_arg(args, "depth", nullptr, 2, 1, 4);
  int max_nodes = clamp_arg(args, "maxNodes", nullptr, 60, 1, 200);
  int max_edges = clamp_arg(args, "maxEdges", nullptr, 120, 1, 400);
  std::string filter_func = lower_copy(trim_copy(args.str_or("filterFunc")));

  bool want_callers = direction == "callers" || direction == "both";
  bool want_callees = direction == "callees" || direction == "both";

  struct NodeInfo {
    ea_t ea;
    std::string name;
    int depth;
  };
  struct EdgeKey {
    ea_t from;
    ea_t to;
    bool operator<(const EdgeKey &o) const {
      return from < o.from || (from == o.from && to < o.to);
    }
  };

  std::vector<NodeInfo> nodes;
  std::unordered_set<ea_t> visited;
  std::set<EdgeKey> seen_edges;
  Json edges = Json::arr();
  bool truncated = false;

  std::queue<std::pair<ea_t, int>> q;
  visited.insert(root);
  nodes.push_back({root, func_name(root), 0});
  q.push({root, 0});

  auto add_edge_and_node = [&](ea_t from_fn, ea_t to_fn, ea_t call_site, ea_t neighbor, int next_depth) {
    if (static_cast<int>(edges.a.size()) >= max_edges) {
      truncated = true;
      return;
    }
    std::string neighbor_name = func_name(neighbor);
    if (!filter_func.empty() && lower_copy(neighbor_name).find(filter_func) == std::string::npos) {
      return;
    }
    EdgeKey ek{from_fn, to_fn};
    if (!seen_edges.insert(ek).second) return;

    bool is_new = visited.find(neighbor) == visited.end();
    if (is_new && static_cast<int>(nodes.size()) >= max_nodes) {
      truncated = true;
      return;
    }
    if (is_new) {
      visited.insert(neighbor);
      nodes.push_back({neighbor, neighbor_name, next_depth});
      if (next_depth < max_depth) {
        q.push({neighbor, next_depth});
      }
    }
    Json edge = Json::obj();
    edge["from"] = Json::str(hex_ea(from_fn));
    edge["fromName"] = Json::str(func_name(from_fn));
    edge["to"] = Json::str(hex_ea(to_fn));
    edge["toName"] = Json::str(func_name(to_fn));
    edge["callSite"] = Json::str(hex_ea(call_site));
    edges.push(std::move(edge));
  };

  while (!q.empty() && !truncated) {
    check_cancelled();
    auto [cur, depth] = q.front();
    q.pop();
    if (depth >= max_depth) continue;

    if (want_callers) {
      ea_t ref = get_first_cref_to(cur);
      while (ref != BADADDR && !truncated) {
        check_cancelled();
        func_t *caller = get_func(ref);
        if (caller != nullptr && caller->start_ea != cur) {
          add_edge_and_node(caller->start_ea, cur, ref, caller->start_ea, depth + 1);
        }
        ref = get_next_cref_to(cur, ref);
      }
    }

    if (want_callees) {
      func_t *fn = get_func(cur);
      if (fn != nullptr) {
        func_item_iterator_t fii;
        for (bool ok = fii.set(fn); ok && !truncated; ok = fii.next_code()) {
          check_cancelled();
          ea_t head = fii.current();
          ea_t ref = get_first_fcref_from(head);
          while (ref != BADADDR && !truncated) {
            func_t *callee = get_func(ref);
            if (callee != nullptr && callee->start_ea == ref && callee->start_ea != cur) {
              add_edge_and_node(cur, callee->start_ea, head, callee->start_ea, depth + 1);
            }
            ref = get_next_fcref_from(head, ref);
          }
        }
      }
    }
  }

  Json node_arr = Json::arr();
  for (const auto &n : nodes) {
    Json row = Json::obj();
    row["addr"] = Json::str(hex_ea(n.ea));
    row["name"] = Json::str(n.name);
    row["depth"] = Json::integer(n.depth);
    node_arr.push(std::move(row));
  }
  Json out = Json::obj();
  out["root"] = Json::str(hex_ea(root));
  out["rootName"] = Json::str(func_name(root));
  out["direction"] = Json::str(direction);
  out["depth"] = Json::integer(max_depth);
  out["nodeCount"] = Json::integer(static_cast<long long>(nodes.size()));
  out["edgeCount"] = Json::integer(static_cast<long long>(edges.a.size()));
  out["nodes"] = std::move(node_arr);
  out["edges"] = std::move(edges);
  out["truncated"] = Json::boolean(truncated);
  return out;
}

cfuncptr_t decompile_ready(ea_t start) {
  if (!ensure_hexrays()) throw std::runtime_error("Hex-Rays plugin is not available for this processor");
  func_t *func = get_func(start);
  if (func == nullptr) throw std::runtime_error("no function at " + hex_ea(start));
  hexrays_failure_t hf;
  cfuncptr_t cfunc = decompile(func, &hf, 0);
  if (cfunc == nullptr) {
    qstring why = hf.desc();
    throw std::runtime_error(why.empty() ? "Hex-Rays returned no decompilation" : why.c_str());
  }
  return cfunc;
}

struct call_collector : public ctree_parentee_t {
  cfunc_t *fn;
  Json rows = Json::arr();
  int max_items = 200;
  explicit call_collector(cfunc_t *f) : ctree_parentee_t(false), fn(f) {}
  int idaapi visit_expr(cexpr_t *e) override {
    if (e == nullptr || e->op != cot_call) return 0;
    if (static_cast<int>(rows.a.size()) >= max_items) return 1;
    Json row = Json::obj();
    row["callSite"] = Json::str(hex_ea(e->ea));
    ea_t callee = BADADDR;
    std::string callee_name;
    if (e->x != nullptr) {
      if (e->x->op == cot_obj) {
        callee = e->x->obj_ea;
        callee_name = func_name(callee);
      } else if (e->x->op == cot_helper && e->x->helper != nullptr) {
        callee_name = e->x->helper;
      } else {
        qstring pretty;
        e->x->print1(&pretty, fn);
        tag_remove(&pretty);
        callee_name = pretty.c_str();
      }
    }
    row["callee"] = callee == BADADDR ? Json::nul() : Json::str(hex_ea(callee));
    row["calleeName"] = Json::str(callee_name);
    cexpr_t *p = parent_expr();
    bool has_assigned = false;
    if (p != nullptr && is_assignment(p->op) && p->y == e && p->x != nullptr) {
      if (p->x->op == cot_var) {
        lvars_t *lvars = fn->get_lvars();
        int idx = p->x->v.idx;
        if (lvars != nullptr && idx >= 0 && idx < static_cast<int>(lvars->size())) {
          const lvar_t &lv = (*lvars)[static_cast<size_t>(idx)];
          row["assignedTo"] = Json::str(lv.name.c_str());
          row["assignedNice"] = Json::boolean(lv.has_user_name() || lv.has_nice_name());
          has_assigned = true;
        }
      } else {
        qstring lhs;
        p->x->print1(&lhs, fn);
        tag_remove(&lhs);
        if (!lhs.empty()) {
          row["assignedTo"] = Json::str(lhs.c_str());
          row["assignedNice"] = Json::boolean(false);
          has_assigned = true;
        }
      }
    }
    Json args = Json::arr();
    if (e->a != nullptr) {
      lvars_t *lvars = fn->get_lvars();
      for (size_t i = 0; i < e->a->size(); ++i) {
        const carg_t &arg = (*e->a)[i];
        qstring pretty;
        arg.print1(&pretty, fn);
        tag_remove(&pretty);
        args.push(Json::str(pretty.c_str()));
        // Also inspect out-pointer arguments (&lvar) when direct return assignment is absent.
        if (!has_assigned && arg.op == cot_ref && arg.x != nullptr && arg.x->op == cot_var && lvars != nullptr) {
          int idx = arg.x->v.idx;
          if (idx >= 0 && idx < static_cast<int>(lvars->size())) {
            const lvar_t &lv = (*lvars)[static_cast<size_t>(idx)];
            if (lv.has_user_name() || lv.has_nice_name()) {
              row["assignedTo"] = Json::str(lv.name.c_str());
              row["assignedNice"] = Json::boolean(true);
              has_assigned = true;
            }
          }
        }
      }
    }
    row["args"] = std::move(args);
    rows.push(std::move(row));
    return 0;
  }
};

Json collect_calls(const Json &args) {
  ea_t start = parse_function_start(args);
  cfuncptr_t cfunc = decompile_ready(start);
  call_collector walk(cfunc);
  walk.max_items = clamp_arg(args, "max", nullptr, 200, 1, 2000);
  walk.apply_to(&cfunc->body, nullptr);
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(start));
  out["name"] = Json::str(func_name(start));
  out["calls"] = std::move(walk.rows);
  out["truncated"] = Json::boolean(static_cast<int>(out.find("calls")->a.size()) >= walk.max_items);
  return out;
}

Json collect_callees(const Json &args) {
  Json calls = collect_calls(args);
  std::map<std::string, Json> unique;
  const Json *rows = calls.find("calls");
  if (rows != nullptr) {
    for (const Json &row : rows->a) {
      const Json *name = row.find("calleeName");
      const Json *ea = row.find("callee");
      std::string key = ea != nullptr && ea->type == Json::STR ? ea->s : (name != nullptr ? name->s : "");
      if (key.empty() || unique.count(key)) continue;
      Json one = Json::obj();
      one["callee"] = ea != nullptr && ea->type == Json::STR ? Json::str(ea->s) : Json::nul();
      one["calleeName"] = name != nullptr ? Json::str(name->s) : Json::str("");
      unique.emplace(key, std::move(one));
    }
  }
  Json data = Json::arr();
  for (auto &kv : unique) data.push(std::move(kv.second));
  Json out = Json::obj();
  const Json *addr = calls.find("addr");
  if (addr != nullptr) out["addr"] = Json::str(addr->s);
  out["callees"] = std::move(data);
  return out;
}

Json list_lvars(const Json &args) {
  ea_t start = parse_function_start(args);
  cfuncptr_t cfunc = decompile_ready(start);
  Json lvars = Json::arr();
  lvars_t *vars = cfunc->get_lvars();
  if (vars != nullptr) {
    for (size_t i = 0; i < vars->size(); ++i) lvars.push(lvar_row((*vars)[i]));
  }
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(start));
  out["lvars"] = std::move(lvars);
  return out;
}

Json list_strings(const Json &args) {
  int offset = clamp_arg(args, "offset", nullptr, 0, 0, 1000000);
  int count = clamp_arg(args, "count", nullptr, 100, 1, 1000);
  std::string raw_filter = args.str_or("filter");
  std::string filter = lower_copy(raw_filter);
  bool regex_mode = args.bool_or("regex", false);
  bool with_xrefs = args.bool_or("withXrefs", false);
  std::unique_ptr<std::regex> compiled;
  if (regex_mode && !raw_filter.empty()) {
    compiled = std::make_unique<std::regex>(raw_filter, std::regex::ECMAScript | std::regex::icase);
  }
  ensure_strings_cache();
  std::vector<size_t> matched;
  for (size_t i = 0; i < g_strings_cache.size(); ++i) {
    const auto &item = g_strings_cache[i];
    if (compiled) {
      if (!std::regex_search(item.text, *compiled)) continue;
    } else if (!filter.empty()) {
      if (item.folded.find(filter) == std::string::npos) continue;
    }
    matched.push_back(i);
  }
  Json page = Json::arr();
  for (int i = offset; i < static_cast<int>(matched.size()) && i < offset + count; ++i) {
    const auto &item = g_strings_cache[matched[static_cast<size_t>(i)]];
    Json row = Json::obj();
    row["addr"] = Json::str(hex_ea(item.ea));
    row["text"] = Json::str(item.text);
    if (with_xrefs) {
      Json refs = Json::arr();
      ea_t ref = get_first_dref_to(item.ea);
      while (ref != BADADDR && refs.a.size() < 8) {
        Json r = Json::obj();
        r["from"] = Json::str(hex_ea(ref));
        func_t *f = get_func(ref);
        r["function"] = f == nullptr ? Json::nul() : Json::str(func_name(f->start_ea));
        r["funcAddr"] = f == nullptr ? Json::nul() : Json::str(hex_ea(f->start_ea));
        refs.push(std::move(r));
        ref = get_next_dref_to(item.ea, ref);
      }
      row["xrefs"] = std::move(refs);
    }
    page.push(std::move(row));
  }
  Json out = Json::obj();
  out["data"] = std::move(page);
  out["nextOffset"] = (offset + count < static_cast<int>(matched.size())) ? Json::integer(offset + count) : Json::nul();
  out["total"] = Json::integer(static_cast<long long>(matched.size()));
  return out;
}

uval_t parse_uval_arg(const Json *v, const char *name) {
  if (v == nullptr) throw std::runtime_error(std::string(name) + " is required");
  if (v->type == Json::NUM) return static_cast<uval_t>(static_cast<unsigned long long>(v->n));
  if (v->type == Json::STR) {
    std::string s = trim_copy(v->s);
    if (s.empty()) throw std::runtime_error(std::string(name) + " is required");
    char *end = nullptr;
    unsigned long long parsed = std::strtoull(s.c_str(), &end, 0);
    if (end != s.c_str() && *end == 0) return static_cast<uval_t>(parsed);
  }
  throw std::runtime_error(std::string("invalid integer for ") + name);
}

bool select_x86_imm_needle(uval_t value, uint8_t needle[8], size_t *needle_len) {
  processor_t *ph = get_ph();
  if (ph == nullptr || ph->id != PLFM_386 || inf_is_be()) return false;
  if (!inf_is_64bit()) {
    if (value > 0xFFFFFFFFULL) return false;
    uint32_t v32 = static_cast<uint32_t>(value);
    // 1-byte sign-extended imm8 range (-128..127) cannot be prefiltered cleanly with >=2 bytes.
    if (v32 <= 0x7FU || v32 >= 0xFFFFFF80U) return false;
    if (v32 <= 0xFFFFU) {
      // Matches both imm16 (b0,b1) and imm32 (b0,b1,0,0).
      needle[0] = static_cast<uint8_t>(v32 & 0xFFU);
      needle[1] = static_cast<uint8_t>((v32 >> 8) & 0xFFU);
      *needle_len = 2;
      return true;
    }
    // 0x10000..0xFFFFFF7F must appear verbatim as 4-byte LE imm32.
    needle[0] = static_cast<uint8_t>(v32 & 0xFFU);
    needle[1] = static_cast<uint8_t>((v32 >> 8) & 0xFFU);
    needle[2] = static_cast<uint8_t>((v32 >> 16) & 0xFFU);
    needle[3] = static_cast<uint8_t>((v32 >> 24) & 0xFFU);
    *needle_len = 4;
    return true;
  }
  // x86-64:
  if (value <= 0x7FULL || value >= 0xFFFFFFFFFFFFFF80ULL) return false;
  if (value <= 0xFFFFULL) {
    needle[0] = static_cast<uint8_t>(value & 0xFFULL);
    needle[1] = static_cast<uint8_t>((value >> 8) & 0xFFULL);
    *needle_len = 2;
    return true;
  }
  if (value <= 0xFFFFFF7FULL || value >= 0xFFFFFFFF80000000ULL) {
    uint32_t v32 = static_cast<uint32_t>(value & 0xFFFFFFFFULL);
    needle[0] = static_cast<uint8_t>(v32 & 0xFFU);
    needle[1] = static_cast<uint8_t>((v32 >> 8) & 0xFFU);
    needle[2] = static_cast<uint8_t>((v32 >> 16) & 0xFFU);
    needle[3] = static_cast<uint8_t>((v32 >> 24) & 0xFFU);
    *needle_len = 4;
    return true;
  }
  for (int i = 0; i < 8; ++i) {
    needle[i] = static_cast<uint8_t>((value >> (i * 8)) & 0xFFULL);
  }
  *needle_len = 8;
  return true;
}

Json search_imm_tool(const Json &args) {
  uval_t value = parse_uval_arg(args.find("value"), "value");
  int limit = clamp_arg(args, "limit", "max", 50, 1, 500);
  bool unique_by_func = args.bool_or("uniqueByFunc", false);
  bool code_only = args.bool_or("codeOnly", true);
  ea_t start_ea = inf_get_min_ea();
  if (const Json *start = args.find("start"); start != nullptr && start->type == Json::STR && !start->s.empty()) {
    start_ea = parse_address(start);
  }
  Json hits = Json::arr();
  std::unordered_set<ea_t> seen_funcs;
  bool truncated = false;
  ea_t next_ea = BADADDR;
  // Returns false if hit was skipped due to uniqueByFunc, or sets truncated if limit already reached.
  auto try_record_hit = [&](ea_t hit_ea, int opnum) -> bool {
    func_t *func = get_func(hit_ea);
    if (unique_by_func && func != nullptr) {
      if (seen_funcs.count(func->start_ea)) return true;
    }
    if (static_cast<int>(hits.a.size()) >= limit) {
      truncated = true;
      next_ea = hit_ea;
      return false;
    }
    if (unique_by_func && func != nullptr) {
      seen_funcs.insert(func->start_ea);
    }
    qstring dis;
    generate_disasm_line(&dis, hit_ea, GENDSM_REMOVE_TAGS);
    Json row = Json::obj();
    row["addr"] = Json::str(hex_ea(hit_ea));
    row["opnum"] = Json::integer(opnum);
    row["function"] = func == nullptr ? Json::nul() : Json::str(func_name(func->start_ea));
    row["funcAddr"] = func == nullptr ? Json::nul() : Json::str(hex_ea(func->start_ea));
    row["text"] = Json::str(dis.c_str());
    hits.push(std::move(row));
    return true;
  };
  auto check_ea_direct = [&](ea_t ea) -> bool {
    if (!is_code(get_flags(ea))) return true;
    insn_t insn;
    if (decode_insn(&insn, ea) > 0) {
      for (int i = 0; i < UA_MAXOP; ++i) {
        if (insn.ops[i].type == o_void) break;
        if (insn.ops[i].type == o_imm && insn.ops[i].value == value) {
          return try_record_hit(ea, i);
        }
      }
    }
    return true;
  };

  uint8_t needle[8] = {};
  size_t needle_len = 0;
  std::string engine = "find_imm";

  if (code_only && select_x86_imm_needle(value, needle, &needle_len)) {
    engine = "exec-byte-prefilter";
    ensure_exec_segs_cache();
    bool is64 = inf_is_64bit();
    uint32_t v32 = static_cast<uint32_t>(value);
    for (const auto &seg : g_exec_segs) {
      if (truncated) break;
      if (seg.end <= start_ea || seg.bytes.size() < needle_len) continue;
      size_t pos = (start_ea > seg.start) ? static_cast<size_t>(start_ea - seg.start) : 0;
      const uint8_t *base = seg.bytes.data();
      size_t max_pos = seg.bytes.size() - needle_len;
      ea_t last_head = BADADDR;
      while (pos <= max_pos) {
        if ((pos & 0xFFFFU) == 0) check_cancelled();
        const void *found = std::memchr(base + pos, needle[0], (max_pos - pos) + 1);
        if (found == nullptr) break;
        size_t idx = static_cast<size_t>(static_cast<const uint8_t *>(found) - base);
        pos = idx + 1;
        if (std::memcmp(base + idx, needle, needle_len) != 0) continue;

        ea_t match_ea = seg.start + static_cast<ea_t>(idx);
        ea_t head = get_item_head(match_ea);
        if (head == BADADDR || head < start_ea || head == last_head) continue;
        last_head = head;
        if (!is_code(get_flags(head))) continue;

        insn_t insn;
        if (decode_insn(&insn, head) <= 0) continue;
        int matched_op = -1;
        for (int i = 0; i < UA_MAXOP; ++i) {
          if (insn.ops[i].type == o_void) break;
          if (insn.ops[i].type == o_imm) {
            uval_t opv = insn.ops[i].value;
            if (opv == value || (!is64 && static_cast<uint32_t>(opv) == v32)) {
              matched_op = i;
              break;
            }
          }
        }
        if (matched_op >= 0) {
          if (!try_record_hit(head, matched_op)) break;
        }
      }
    }
  } else {
    int flags = SEARCH_DOWN | SEARCH_NOSHOW;
    if (code_only) {
      for (int si = 0; si < get_segm_qty() && !truncated; ++si) {
        segment_t *seg = getnseg(si);
        if (seg == nullptr || seg->end_ea <= start_ea) continue;
        if ((seg->perm & SEGPERM_EXEC) == 0) continue;
        ea_t cur = std::max(seg->start_ea, start_ea);
        if (!check_ea_direct(cur)) break;
        while (cur < seg->end_ea) {
          check_cancelled();
          int opnum = -1;
          ea_t found = find_imm(cur, flags, value, &opnum);
          if (found == BADADDR || found >= seg->end_ea) break;
          cur = found;
          if (!is_code(get_flags(found))) continue;
          if (!try_record_hit(found, opnum)) break;
        }
      }
    } else {
      if (check_ea_direct(start_ea)) {
        ea_t cur = start_ea;
        while (true) {
          check_cancelled();
          int opnum = -1;
          ea_t found = find_imm(cur, flags, value, &opnum);
          if (found == BADADDR) break;
          if (!try_record_hit(found, opnum)) break;
          cur = found;
        }
      }
    }
  }
  Json out = Json::obj();
  out["value"] = Json::integer(static_cast<long long>(value));
  out["hex"] = Json::str(hex_ea(value));
  out["codeOnly"] = Json::boolean(code_only);
  out["engine"] = Json::str(engine);
  out["n"] = Json::integer(static_cast<long long>(hits.a.size()));
  out["hits"] = std::move(hits);
  out["truncated"] = Json::boolean(truncated);
  if (truncated && next_ea != BADADDR) out["nextStart"] = Json::str(hex_ea(next_ea));
  return out;
}

Json search_bytes_tool(const Json &args) {
  std::string pattern = trim_copy(args.str_or("pattern"));
  if (pattern.empty()) throw std::runtime_error("pattern is required");
  int limit = clamp_arg(args, "limit", "max", 50, 1, 500);
  bool code_only = args.bool_or("codeOnly", false);
  ea_t start_ea = inf_get_min_ea();
  if (const Json *start = args.find("start"); start != nullptr && start->type == Json::STR && !start->s.empty()) {
    start_ea = parse_address(start);
  }
  compiled_binpat_vec_t bbv;
  qstring errbuf;
  if (!parse_binpat_str(&bbv, start_ea, pattern.c_str(), 16, PBSENC_DEF1BPU, &errbuf)) {
    throw std::runtime_error(std::string("invalid byte pattern: ") + (errbuf.empty() ? pattern : std::string(errbuf.c_str())));
  }
  Json hits = Json::arr();
  bool truncated = false;
  ea_t next_ea = BADADDR;
  int flags = BIN_SEARCH_FORWARD | BIN_SEARCH_NOSHOW;
  for (int i = 0; i < get_segm_qty(); ++i) {
    check_cancelled();
    segment_t *seg = getnseg(i);
    if (seg == nullptr || seg->end_ea <= start_ea) continue;
    if (code_only && (seg->perm & SEGPERM_EXEC) == 0) continue;
    ea_t cur = std::max(seg->start_ea, start_ea);
    while (cur < seg->end_ea) {
      check_cancelled();
      ea_t found = bin_search(cur, seg->end_ea, bbv, flags);
      if (found == BADADDR) break;
      if (static_cast<int>(hits.a.size()) >= limit) {
        truncated = true;
        next_ea = found;
        break;
      }
      Json row = Json::obj();
      row["addr"] = Json::str(hex_ea(found));
      func_t *func = get_func(found);
      row["function"] = func == nullptr ? Json::nul() : Json::str(func_name(func->start_ea));
      row["funcAddr"] = func == nullptr ? Json::nul() : Json::str(hex_ea(func->start_ea));
      qstring seg_name;
      get_segm_name(&seg_name, seg);
      if (!seg_name.empty()) row["segment"] = Json::str(seg_name.c_str());
      qstring dis;
      generate_disasm_line(&dis, found, GENDSM_REMOVE_TAGS);
      row["text"] = Json::str(dis.c_str());
      hits.push(std::move(row));
      cur = found + 1;
    }
    if (truncated) break;
  }
  Json out = Json::obj();
  out["pattern"] = Json::str(pattern);
  out["n"] = Json::integer(static_cast<long long>(hits.a.size()));
  out["hits"] = std::move(hits);
  out["truncated"] = Json::boolean(truncated);
  if (truncated && next_ea != BADADDR) out["nextStart"] = Json::str(hex_ea(next_ea));
  return out;
}

void append_utf8(std::string &out, uint32_t cp) {
  if (cp < 0x80) {
    out.push_back(static_cast<char>(cp));
  } else if (cp < 0x800) {
    out.push_back(static_cast<char>(0xC0 | (cp >> 6)));
    out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
  } else if (cp < 0x10000) {
    out.push_back(static_cast<char>(0xE0 | (cp >> 12)));
    out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
    out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
  } else {
    out.push_back(static_cast<char>(0xF0 | (cp >> 18)));
    out.push_back(static_cast<char>(0x80 | ((cp >> 12) & 0x3F)));
    out.push_back(static_cast<char>(0x80 | ((cp >> 6) & 0x3F)));
    out.push_back(static_cast<char>(0x80 | (cp & 0x3F)));
  }
}

Json read_string_tool(const Json &args) {
  ea_t ea = parse_address(addr_arg(args));
  std::string enc = lower_copy(args.str_or("encoding", "auto"));
  int max_len = clamp_arg(args, "maxLen", "size", 512, 1, 8192);
  std::vector<unsigned char> buf(static_cast<size_t>(max_len * 2));
  ssize_t got = get_bytes(buf.data(), static_cast<ssize_t>(buf.size()), ea);
  if (got <= 0) throw std::runtime_error("unable to read bytes at " + hex_ea(ea));
  buf.resize(static_cast<size_t>(got));

  std::string actual_enc = enc;
  if (actual_enc == "auto") {
    if (buf.size() >= 4 && buf[0] >= 0x20 && buf[0] < 0x7F && buf[1] == 0 && (buf[2] == 0 || (buf[2] >= 0x20 && buf[3] == 0))) {
      actual_enc = "utf16";
    } else {
      actual_enc = "ascii";
    }
  }

  std::string text;
  if (actual_enc == "utf16" || actual_enc == "utf16le") {
    actual_enc = "utf16le";
    for (size_t i = 0; i + 1 < buf.size() && static_cast<int>(i / 2) < max_len; i += 2) {
      uint16_t ch = static_cast<uint16_t>(buf[i]) | (static_cast<uint16_t>(buf[i + 1]) << 8);
      if (ch == 0) break;
      append_utf8(text, ch);
    }
  } else {
    for (size_t i = 0; i < buf.size() && static_cast<int>(i) < max_len; ++i) {
      if (buf[i] == 0) break;
      if (actual_enc == "utf8" || (buf[i] >= 0x20 && buf[i] < 0x7F) || buf[i] == '\n' || buf[i] == '\r' || buf[i] == '\t') {
        text.push_back(static_cast<char>(buf[i]));
      } else {
        static const char *hexd = "0123456789abcdef";
        text += "\\x";
        text.push_back(hexd[buf[i] >> 4]);
        text.push_back(hexd[buf[i] & 0xF]);
      }
    }
  }
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(ea));
  out["encoding"] = Json::str(actual_enc);
  out["length"] = Json::integer(static_cast<long long>(text.size()));
  out["text"] = Json::str(std::move(text));
  return out;
}

Json read_table_tool(const Json &args) {
  ea_t ea = parse_address(addr_arg(args));
  int count = clamp_arg(args, "count", nullptr, 32, 1, 2000);
  int entry_size = clamp_arg(args, "entrySize", "width", inf_is_64bit() ? 8 : 4, 1, 8);
  if (entry_size != 1 && entry_size != 2 && entry_size != 4 && entry_size != 8) {
    throw std::runtime_error("entrySize must be 1, 2, 4, or 8");
  }
  bool resolve = args.bool_or("resolveNames", true);
  std::vector<unsigned char> buf(static_cast<size_t>(count) * static_cast<size_t>(entry_size));
  ssize_t got = get_bytes(buf.data(), static_cast<ssize_t>(buf.size()), ea);
  if (got < entry_size) throw std::runtime_error("unable to read table at " + hex_ea(ea));
  int actual = static_cast<int>(got / entry_size);
  Json rows = Json::arr();
  for (int i = 0; i < actual; ++i) {
    uint64_t val = 0;
    for (int b = 0; b < entry_size; ++b) {
      val |= static_cast<uint64_t>(buf[static_cast<size_t>(i * entry_size + b)]) << (b * 8);
    }
    Json row = Json::obj();
    row["index"] = Json::integer(i);
    row["entryAddr"] = Json::str(hex_ea(ea + static_cast<ea_t>(i * entry_size)));
    row["value"] = Json::integer(static_cast<long long>(val));
    row["hex"] = Json::str(hex_ea(static_cast<ea_t>(val)));
    if (resolve && (entry_size == 4 || entry_size == 8) && val != 0) {
      ea_t ptr = static_cast<ea_t>(val);
      qstring nm = get_name(ptr);
      if (!nm.empty()) row["name"] = Json::str(nm.c_str());
      func_t *f = get_func(ptr);
      if (f != nullptr && f->start_ea == ptr) row["function"] = Json::str(func_name(f->start_ea));
    }
    rows.push(std::move(row));
  }
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(ea));
  out["entrySize"] = Json::integer(entry_size);
  out["count"] = Json::integer(actual);
  out["entries"] = std::move(rows);
  return out;
}

Json get_type_tool(const Json &args) {
  std::string name = trim_copy(args.str_or("name"));
  std::string filter = lower_copy(args.str_or("filter"));
  if (!name.empty()) {
    tinfo_t tif;
    if (!tif.get_named_type(get_idati(), name.c_str())) {
      throw std::runtime_error("type not found: " + name);
    }
    Json out = Json::obj();
    out["name"] = Json::str(name);
    size_t sz = tif.get_size();
    out["size"] = (sz == BADSIZE) ? Json::nul() : Json::integer(static_cast<long long>(sz));
    qstring decl;
    tif.print(&decl, name.c_str(), PRTYPE_DEF | PRTYPE_TYPE | PRTYPE_1LINE);
    if (!decl.empty()) out["decl"] = Json::str(decl.c_str());
    if (tif.is_forward_decl()) {
      out["kind"] = Json::str("forward_decl");
      return out;
    }

    udt_type_data_t udt;
    if (tif.get_udt_details(&udt)) {
      out["kind"] = Json::str(udt.is_union ? "union" : "struct");
      Json members = Json::arr();
      for (size_t i = 0; i < udt.size(); ++i) {
        const udm_t &m = udt[i];
        Json row = Json::obj();
        row["name"] = Json::str(m.name.c_str());
        row["offset"] = Json::integer(static_cast<long long>(m.offset / 8));
        row["offsetHex"] = Json::str(hex_ea(static_cast<ea_t>(m.offset / 8)));
        row["size"] = Json::integer(static_cast<long long>(m.size / 8));
        qstring mtype;
        m.type.print(&mtype);
        row["type"] = Json::str(mtype.c_str());
        members.push(std::move(row));
      }
      out["members"] = std::move(members);
      return out;
    }
    enum_type_data_t ei;
    if (tif.get_enum_details(&ei)) {
      out["kind"] = Json::str("enum");
      Json members = Json::arr();
      for (size_t i = 0; i < ei.size(); ++i) {
        Json row = Json::obj();
        row["name"] = Json::str(ei[i].name.c_str());
        row["value"] = Json::integer(static_cast<long long>(ei[i].value));
        members.push(std::move(row));
      }
      out["members"] = std::move(members);
      return out;
    }
    out["kind"] = Json::str("typedef");
    return out;
  }

  int offset = clamp_arg(args, "offset", nullptr, 0, 0, 1000000);
  int count = clamp_arg(args, "count", nullptr, 100, 1, 1000);
  uint32 max_ord = get_ordinal_limit(get_idati());
  std::vector<std::string> matched;
  for (uint32 ord = 1; ord < max_ord; ++ord) {
    const char *tn = get_numbered_type_name(get_idati(), ord);
    if (tn == nullptr || tn[0] == 0) continue;
    std::string s(tn);
    if (!filter.empty() && lower_copy(s).find(filter) == std::string::npos) continue;
    matched.push_back(std::move(s));
  }
  Json page = Json::arr();
  for (int i = offset; i < static_cast<int>(matched.size()) && i < offset + count; ++i) {
    page.push(Json::str(matched[static_cast<size_t>(i)]));
  }
  Json out = Json::obj();
  out["data"] = std::move(page);
  out["nextOffset"] = (offset + count < static_cast<int>(matched.size())) ? Json::integer(offset + count) : Json::nul();
  out["total"] = Json::integer(static_cast<long long>(matched.size()));
  return out;
}

static std::string g_decl_printer_buf;
static int idaapi collect_decl_printer(const char *format, ...) {
  char buf[2048];
  va_list va;
  va_start(va, format);
  int n = std::vsnprintf(buf, sizeof(buf), format, va);
  va_end(va);
  if (n > 0) g_decl_printer_buf.append(buf);
  return n;
}

Json set_type_tool(const Json &args) {
  require_writable("set_type");
  std::string decl = trim_copy(args.str_or("decl"));
  if (decl.empty()) throw std::runtime_error("decl is required");
  std::string kind = lower_copy(args.str_or("kind", "auto"));

  Json out = Json::obj();
  out["kind"] = Json::str(kind);
  out["decl"] = Json::str(decl);

  if (kind == "lvar") {
    ea_t start = parse_function_start(args);
    std::string lvar_name = trim_copy(args.str_or("lvarName"));
    if (lvar_name.empty()) throw std::runtime_error("lvarName is required when kind is lvar");
    if (!ensure_hexrays()) throw std::runtime_error("Hex-Rays plugin is not available for this processor");

    tinfo_t tif;
    bool parsed = parse_decl(&tif, nullptr, get_idati(), decl.c_str(), PT_TYP | PT_SIL | PT_SEMICOLON);
    if (!parsed) {
      parsed = parse_decl(&tif, nullptr, get_idati(), decl.c_str(), PT_VAR | PT_SIL | PT_SEMICOLON);
    }
    if (!parsed || tif.empty()) {
      throw std::runtime_error("unable to parse C type declaration: " + decl);
    }
    lvar_saved_info_t info;
    if (!locate_lvar(&info.ll, start, lvar_name.c_str())) {
      throw std::runtime_error("lvar not found: " + lvar_name);
    }
    info.type = tif;
    bool ok = modify_user_lvar_info(start, MLI_TYPE, info);
    if (!ok) throw std::runtime_error("modify_user_lvar_info failed for " + lvar_name);
    flush_after_mutation();
    qstring printed;
    tif.print(&printed);
    out["addr"] = Json::str(hex_ea(start));
    out["lvarName"] = Json::str(lvar_name);
    out["applied"] = Json::str(printed.c_str());
    out["ok"] = Json::boolean(true);
    return out;
  }

  ea_t ea = parse_address(addr_arg(args));
  bool is_func = (kind == "function") || (kind == "auto" && get_func(ea) != nullptr && get_func(ea)->start_ea == ea);
  bool ok = false;
  if (is_func) {
    ok = apply_cdecl(get_idati(), ea, decl.c_str(), TINFO_DEFINITE);
    if (!ok) {
      tinfo_t tif;
      if (parse_decl(&tif, nullptr, get_idati(), decl.c_str(), PT_SIL | PT_SEMICOLON) && !tif.empty()) {
        ok = apply_tinfo(ea, tif, TINFO_DEFINITE);
      }
    }
    out["kind"] = Json::str("function");
  } else {
    tinfo_t tif;
    bool parsed = parse_decl(&tif, nullptr, get_idati(), decl.c_str(), PT_TYP | PT_SIL | PT_SEMICOLON);
    if (!parsed) {
      parsed = parse_decl(&tif, nullptr, get_idati(), decl.c_str(), PT_VAR | PT_SIL | PT_SEMICOLON);
    }
    if (!parsed || tif.empty()) {
      throw std::runtime_error("unable to parse C type declaration: " + decl);
    }
    ok = apply_tinfo(ea, tif, TINFO_DEFINITE);
    out["kind"] = Json::str("data");
  }
  if (!ok) {
    throw std::runtime_error("failed to apply type at " + hex_ea(ea) + ": " + decl);
  }
  flush_after_mutation();
  qstring printed;
  print_type(&printed, ea, PRTYPE_1LINE);
  out["addr"] = Json::str(hex_ea(ea));
  out["applied"] = printed.empty() ? Json::str(decl) : Json::str(printed.c_str());
  out["ok"] = Json::boolean(true);
  return out;
}

Json define_type_tool(const Json &args) {
  require_writable("define_type");
  std::string decl = trim_copy(args.str_or("decl"));
  if (decl.empty()) throw std::runtime_error("decl is required");
  if (decl.back() != ';') decl.push_back(';');

  g_decl_printer_buf.clear();
  int flags = HTI_DCL | HTI_NWR;
  int errors = parse_decls(get_idati(), decl.c_str(), collect_decl_printer, flags);
  std::string messages = trim_copy(g_decl_printer_buf);
  g_decl_printer_buf.clear();

  if (errors != 0) {
    std::string msg = "parse_decls failed (" + std::to_string(errors) + " error(s))";
    if (!messages.empty()) msg += ": " + messages;
    throw std::runtime_error(msg);
  }
  flush_after_mutation();
  Json out = Json::obj();
  out["ok"] = Json::boolean(true);
  out["errors"] = Json::integer(0);
  if (!messages.empty()) out["messages"] = Json::str(messages);
  return out;
}

struct ImportAcc {
  std::string filter;
  std::string module;
  std::vector<Json> *rows;
};

int idaapi import_cb(ea_t ea, const char *name, uval_t ordinal, void *param) {
  auto *acc = static_cast<ImportAcc *>(param);
  std::string import_name = name != nullptr && name[0] != 0 ? name : ("#" + std::to_string(static_cast<unsigned long long>(ordinal)));
  std::string folded = lower_copy(import_name);
  std::string module_folded = lower_copy(acc->module);
  if (acc->filter.empty() || folded.find(acc->filter) != std::string::npos || module_folded.find(acc->filter) != std::string::npos) {
    Json row = Json::obj();
    row["addr"] = Json::str(hex_ea(ea));
    row["name"] = Json::str(import_name);
    row["module"] = Json::str(acc->module);
    acc->rows->push_back(std::move(row));
  }
  return 1;
}

Json list_imports(const Json &args) {
  int offset = clamp_arg(args, "offset", nullptr, 0, 0, 1000000);
  int count = clamp_arg(args, "count", nullptr, 100, 1, 1000);
  std::vector<Json> rows;
  ImportAcc acc{lower_copy(args.str_or("filter")), "", &rows};
  uint modules = get_import_module_qty();
  for (uint i = 0; i < modules; ++i) {
    qstring module;
    if (!get_import_module_name(&module, static_cast<int>(i)) || module.empty()) module = "<unnamed>";
    acc.module = module.c_str();
    enum_import_names(static_cast<int>(i), import_cb, &acc);
  }
  Json page = Json::arr();
  for (int i = offset; i < static_cast<int>(rows.size()) && i < offset + count; ++i) page.push(rows[static_cast<size_t>(i)]);
  Json out = Json::obj();
  out["data"] = std::move(page);
  out["nextOffset"] = (offset + count < static_cast<int>(rows.size())) ? Json::integer(offset + count) : Json::nul();
  out["total"] = Json::integer(static_cast<long long>(rows.size()));
  return out;
}

Json get_bytes_tool(const Json &args) {
  ea_t ea = parse_address(addr_arg(args));
  int size = clamp_arg(args, "size", nullptr, 16, 1, 1048576);
  std::vector<unsigned char> buf(static_cast<size_t>(size));
  ssize_t got = get_bytes(buf.data(), size, ea);
  if (got < 0) throw std::runtime_error("unable to read bytes at " + hex_ea(ea));
  buf.resize(static_cast<size_t>(got));
  static const char *hexd = "0123456789abcdef";
  std::string hex;
  std::string ascii;
  hex.reserve(buf.size() * 2);
  for (unsigned char b : buf) {
    hex.push_back(hexd[b >> 4]);
    hex.push_back(hexd[b & 0xF]);
    ascii.push_back(b >= 32 && b < 127 ? static_cast<char>(b) : '.');
  }
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(ea));
  out["size"] = Json::integer(static_cast<long long>(buf.size()));
  out["hex"] = Json::str(hex);
  out["ascii"] = Json::str(ascii);
  return out;
}

Json rename_tool(const Json &args) {
  require_writable("rename");
  std::string kind = lower_copy(args.str_or("kind", "function"));
  std::string name = args.str_or("newName");
  while (!name.empty() && std::isspace(static_cast<unsigned char>(name.front()))) name.erase(name.begin());
  while (!name.empty() && std::isspace(static_cast<unsigned char>(name.back()))) name.pop_back();
  if (name.empty()) throw std::runtime_error("newName is required");
  Json out = Json::obj();
  out["kind"] = Json::str(kind);
  out["newName"] = Json::str(name);
  if (kind == "lvar") {
    ea_t start = parse_function_start(args);
    std::string old_name = args.str_or("oldName");
    if (old_name.empty()) throw std::runtime_error("oldName is required for kind=lvar");
    if (!ensure_hexrays()) throw std::runtime_error("Hex-Rays plugin is not available for this processor");
    bool ok = rename_lvar(start, old_name.c_str(), name.c_str());
    if (ok) flush_after_mutation();
    out["addr"] = Json::str(hex_ea(start));
    out["oldName"] = Json::str(old_name);
    out["ok"] = Json::boolean(ok);
    return out;
  }
  ea_t ea = parse_address(addr_arg(args));
  bool ok = set_name(ea, name.c_str(), SN_CHECK);
  if (ok) flush_after_mutation();
  out["addr"] = Json::str(hex_ea(ea));
  out["ok"] = Json::boolean(ok);
  return out;
}

Json set_comment_tool(const Json &args) {
  require_writable("set_comment");
  ea_t ea = parse_address(addr_arg(args));
  std::string text = args.str_or("text");
  bool repeatable = args.bool_or("repeatable", false);
  bool ok = set_cmt(ea, text.c_str(), repeatable);
  if (ok) flush_after_mutation();
  Json out = Json::obj();
  out["addr"] = Json::str(hex_ea(ea));
  out["repeatable"] = Json::boolean(repeatable);
  out["ok"] = Json::boolean(ok);
  return out;
}

void strip_tags(const std::string &tagged, std::string &text, std::vector<char> &comment) {
  text.clear();
  comment.clear();
  bool in_comment = false;
  const char codes[] = {SCOLOR_REGCMT[0], SCOLOR_RPTCMT[0], SCOLOR_AUTOCMT[0], SCOLOR_COLLAPSED[0]};
  for (size_t i = 0; i < tagged.size();) {
    char ch = tagged[i];
    if (ch == COLOR_ON && i + 1 < tagged.size()) {
      char code = tagged[i + 1];
      in_comment = code == codes[0] || code == codes[1] || code == codes[2] || code == codes[3];
      i += 2;
      continue;
    }
    if (ch == COLOR_OFF) {
      in_comment = false;
      i += (i + 1 < tagged.size()) ? 2 : 1;
      continue;
    }
    text.push_back(ch);
    comment.push_back(in_comment ? 1 : 0);
    ++i;
  }
}

struct Span { size_t start; size_t end; };

std::vector<Span> literal_spans(const std::string &text, const std::string &needle) {
  std::vector<Span> spans;
  if (needle.empty()) return spans;
  size_t offset = 0;
  while (offset <= text.size()) {
    size_t index = text.find(needle, offset);
    if (index == std::string::npos) break;
    spans.push_back({index, index + needle.size()});
    offset = index + needle.size();
  }
  return spans;
}

Json search_text(const Json &args) {
  std::string pattern = args.str_or("pattern");
  auto empty = [&](const std::string &error, bool with_scan) {
    Json out = Json::obj();
    out["pattern"] = Json::str(pattern);
    out["n"] = Json::integer(0);
    out["hits"] = Json::arr();
    Json cursor = Json::obj();
    cursor["done"] = Json::boolean(true);
    out["cursor"] = std::move(cursor);
    if (!error.empty()) out["error"] = Json::str(error);
    if (with_scan) {
      out["scanned"] = Json::integer(0);
      out["partial"] = Json::boolean(false);
    }
    return out;
  };
  if (pattern.empty()) return empty("pattern is required", false);
  int limit = clamp_arg(args, "limit", "max", 30, 1, 500);
  int scan_limit = clamp_arg(args, "scanLimit", "scan_limit", 25000, 100, 250000);
  int time_limit_ms = clamp_arg(args, "timeLimitMs", "time_limit_ms", 10000, 250, 60000);
  bool regex_mode = args.bool_or("regex", false);
  bool case_sensitive = args.bool_or("caseSensitive", args.bool_or("case_sensitive", false));
  std::string include = lower_copy(args.str_or("include", "all"));
  bool code_only = args.bool_or("codeOnly", args.bool_or("code_only", true));
  if (include != "disasm" && include != "comments" && include != "all") return empty("invalid include: '" + include + "'", false);
  bool want_disasm = include == "disasm" || include == "all";
  bool want_comments = include == "comments" || include == "all";

  std::unique_ptr<std::regex> compiled;
  std::string needle = case_sensitive ? pattern : lower_copy(pattern);
  if (regex_mode) {
    try {
      auto flags = std::regex::ECMAScript | (case_sensitive ? std::regex::flag_type{} : std::regex::icase);
      compiled = std::make_unique<std::regex>(pattern, flags);
    } catch (const std::regex_error &exc) {
      return empty(std::string("invalid regex: ") + exc.what(), false);
    }
  }

  struct Range { ea_t start; ea_t end; };
  std::vector<Range> segments;
  for (int i = 0; i < get_segm_qty(); ++i) {
    segment_t *seg = getnseg(i);
    if (seg == nullptr) continue;
    if (code_only && (seg->perm & SEGPERM_EXEC) == 0) continue;
    segments.push_back({seg->start_ea, seg->end_ea});
  }
  if (segments.empty()) return empty("", true);

  ea_t cursor = segments[0].start;
  if (const Json *start = args.find("start"); start != nullptr && start->type == Json::STR && !start->s.empty()) {
    try {
      cursor = parse_address(start);
    } catch (const std::exception &exc) {
      return empty(std::string("invalid start: ") + exc.what(), false);
    }
  }
  size_t segment_index = 0;
  while (segment_index < segments.size() && segments[segment_index].end <= cursor) ++segment_index;
  if (segment_index < segments.size() && cursor < segments[segment_index].start) cursor = segments[segment_index].start;

  Json hits = Json::arr();
  int scanned = 0;
  bool partial = false;
  std::string stop_reason;
  ea_t next_cursor = BADADDR;
  auto deadline = std::chrono::steady_clock::now() + std::chrono::milliseconds(time_limit_ms);

  while (segment_index < segments.size() && static_cast<int>(hits.a.size()) < limit) {
    Range seg = segments[segment_index];
    ea_t head = std::max(seg.start, cursor);
    while (head < seg.end && static_cast<int>(hits.a.size()) < limit) {
      if ((scanned & 255) == 0) check_cancelled();
      if (scanned >= scan_limit) {
        next_cursor = head;
        stop_reason = "scanLimit";
        partial = true;
        break;
      }
      if (std::chrono::steady_clock::now() >= deadline) {
        next_cursor = head;
        stop_reason = "timeLimit";
        partial = true;
        break;
      }
      ++scanned;
      qstrvec_t generated;
      int lnnum = 0;
      generate_disassembly(&generated, &lnnum, head, 1, 0);
      Json matches = Json::arr();
      for (size_t i = 0; i < generated.size(); ++i) {
        std::string text;
        std::vector<char> mask;
        strip_tags(generated[i].c_str(), text, mask);
        std::vector<Span> spans;
        if (compiled) {
          for (std::sregex_iterator it(text.begin(), text.end(), *compiled), end; it != end; ++it) {
            spans.push_back({static_cast<size_t>(it->position()), static_cast<size_t>(it->position() + it->length())});
          }
        } else {
          spans = literal_spans(case_sensitive ? text : lower_copy(text), needle);
        }
        if (text.empty() || spans.empty()) continue;
        bool disasm_hit = false;
        bool comment_hit = false;
        for (const Span &span : spans) {
          size_t from = std::min(span.start, mask.size());
          size_t to = std::max(from, std::min(span.end, mask.size()));
          if (from == to) {
            if (from < mask.size()) to = from + 1;
            else if (!mask.empty()) from = mask.size() - 1;
          }
          for (size_t k = from; k < to && k < mask.size(); ++k) {
            if (mask[k]) comment_hit = true;
            else disasm_hit = true;
          }
        }
        if (disasm_hit && want_disasm) {
          Json line = Json::obj();
          line["kind"] = Json::str("disasm");
          line["text"] = Json::str(text);
          matches.push(std::move(line));
        }
        if (comment_hit && want_comments) {
          Json line = Json::obj();
          line["kind"] = Json::str("comment");
          line["text"] = Json::str(text);
          matches.push(std::move(line));
        }
      }
      asize_t step = std::max<asize_t>(1, get_item_size(head));
      if (!matches.a.empty()) {
        Json hit = Json::obj();
        hit["addr"] = Json::str(hex_ea(head));
        hit["matches"] = matches;
        std::string joined;
        for (size_t i = 0; i < matches.a.size(); ++i) {
          if (i) joined.push_back('\n');
          joined += matches.a[i].str_or("text");
        }
        hit["text"] = Json::str(joined);
        func_t *func = get_func(head);
        if (func != nullptr) hit["function"] = Json::str(func_name(func->start_ea));
        segment_t *segm = getseg(head);
        if (segm != nullptr) {
          qstring seg_name;
          get_segm_name(&seg_name, segm);
          if (!seg_name.empty()) hit["segment"] = Json::str(seg_name.c_str());
        }
        hits.push(std::move(hit));
        if (static_cast<int>(hits.a.size()) >= limit) {
          next_cursor = head + step;
          partial = true;
        }
      }
      head += step;
    }
    if (partial) break;
    ++segment_index;
    if (segment_index < segments.size()) cursor = segments[segment_index].start;
  }

  Json out = Json::obj();
  out["pattern"] = Json::str(pattern);
  out["n"] = Json::integer(static_cast<long long>(hits.a.size()));
  out["hits"] = std::move(hits);
  Json cursor_obj = Json::obj();
  if (partial) cursor_obj["next"] = Json::str(hex_ea(next_cursor));
  else cursor_obj["done"] = Json::boolean(true);
  out["cursor"] = std::move(cursor_obj);
  out["truncated"] = Json::boolean(partial);
  out["partial"] = Json::boolean(partial);
  out["stopReason"] = stop_reason.empty() ? Json::nul() : Json::str(stop_reason);
  out["scanned"] = Json::integer(scanned);
  out["scanLimit"] = Json::integer(scan_limit);
  out["timeLimitMs"] = Json::integer(time_limit_ms);
  out["engine"] = Json::str("bounded-scan");
  return out;
}

Json metadata(const std::string &instance_id, const std::string &input_path) {
  char root[1024] = {};
  get_root_filename(root, sizeof(root));
  std::string binary = root[0] ? root : ("idalib-" + std::to_string(getpid()));
  char input[4096] = {};
  get_input_file_path(input, sizeof(input));
  char version[128] = {};
  get_kernel_version(version, sizeof(version));
  const char *idb = get_path(PATH_TYPE_IDB);
  atype_t state = get_auto_state();
  std::string state_name = auto_state_name(state);
  bool complete = auto_is_ok();
  Json out = Json::obj();
  out["instanceId"] = Json::str(instance_id);
  out["alias"] = Json::str(alias_from_name(binary));
  out["processId"] = Json::integer(getpid());
  out["binaryName"] = Json::str(binary);
  out["inputPath"] = input[0] ? Json::str(input) : Json::str(input_path);
  out["databasePath"] = idb != nullptr && idb[0] ? Json::str(idb) : Json::nul();
  out["idaVersion"] = version[0] ? Json::str(version) : Json::nul();
  out["platform"] = Json::str("darwin");
  out["backend"] = Json::str("idalib");
  out["sessionState"] = Json::str("ready");
  out["databaseDirty"] = Json::boolean(g_dirty);
  out["readOnly"] = Json::boolean(g_read_only);
  out["workerId"] = Json::nul();
  out["autoAnalysisEnabled"] = Json::boolean(g_pump);
  out["autoAnalysisComplete"] = Json::boolean(complete);
  out["autoAnalysisState"] = Json::str(state_name);
  out["autoAnalysisRunning"] = Json::boolean((g_pump && !complete) || state_name != "AU_NONE");
  char file_type[256] = {};
  get_file_type_name(file_type, sizeof(file_type));
  out["fileType"] = file_type[0] ? Json::str(file_type) : Json::nul();
  qstring proc = inf_get_procname();
  out["processor"] = proc.empty() ? Json::nul() : Json::str(proc.c_str());
  out["bitness"] = Json::integer(inf_is_64bit() ? 64 : inf_is_32bit_exactly() ? 32 : 16);
  out["imageBase"] = Json::str(hex_ea(get_imagebase()));
  Json caps = Json::obj();
  caps["decompiler"] = Json::boolean(ensure_hexrays());
  caps["write"] = Json::boolean(!g_read_only);
  caps["save"] = Json::boolean(!g_read_only);
  out["capabilities"] = std::move(caps);
  return out;
}

Json save_tool() {
  if (!g_open) throw std::runtime_error("no database is open");
  require_writable("save");
  const char *path = get_path(PATH_TYPE_IDB);
  if (!save_database(path, 0)) throw std::runtime_error("save_database failed");
  g_dirty = false;
  Json out = Json::obj();
  out["ok"] = Json::boolean(true);
  out["databasePath"] = path != nullptr && path[0] ? Json::str(path) : Json::nul();
  return out;
}

Json set_pump(bool enabled, const std::string &instance_id, const std::string &input_path) {
  if (!g_open) throw std::runtime_error("no database is open");
  bool complete = auto_is_ok();
  if (enabled && !complete) {
    enable_auto(true);
    g_pump = true;
  } else {
    g_pump = false;
    enable_auto(false);
    complete = auto_is_ok();
  }
  Json out = Json::obj();
  out["ok"] = Json::boolean(true);
  out["pumping"] = Json::boolean(g_pump);
  out["complete"] = Json::boolean(complete);
  out["metadata"] = metadata(instance_id, input_path);
  return out;
}

}  // namespace

bool open_database(const std::string &path, const OpenOptions &opts, std::string &error) {
  char arg0[] = "jig-idalib";
  char *argv[] = {arg0, nullptr};
  if (init_library(1, argv) != 0) {
    error = "init_library failed";
    return false;
  }
  enable_console_messages(false);
  msg_clear();
  msg_sink sink;
  hook_event_listener(HT_UI, &sink, nullptr, HKCB_GLOBAL);

  bool is_db = false;
  {
    std::string ext = std::filesystem::path(path).extension().string();
    if (!ext.empty() && ext[0] == '.') ext.erase(0, 1);
    is_db = !ext.empty() && is_database_ext(ext.c_str());
  }
  if (!is_db && opts.processor.empty() && opts.file_type.empty()) {
    std::string rejected = loaders_or_error(path);
    if (!rejected.empty()) {
      unhook_event_listener(HT_UI, &sink);
      error = rejected;
      return false;
    }
  }

  std::string switches = "-A";
  if (!is_db) {
    if (!opts.processor.empty()) {
      switches += " -p" + opts.processor;
    }
    if (!opts.file_type.empty()) {
      switches += " -T" + opts.file_type;
    }
    if (!opts.image_base.empty()) {
      char *end = nullptr;
      unsigned long long base = std::strtoull(opts.image_base.c_str(), &end, 0);
      if (end != opts.image_base.c_str() && *end == 0 && (base % 16ULL) == 0) {
        std::ostringstream bs;
        bs << " -b" << std::hex << (base >> 4);
        switches += bs.str();
      }
    }
  }

  int code = ::open_database(path.c_str(), false, switches.c_str());
  std::string why = trim_copy(sink.text);
  if (why.empty()) why = output_lines();
  unhook_event_listener(HT_UI, &sink);
  if (code != 0) {
    if (why.empty()) why = "open_database 失败 (code=" + std::to_string(code) + ")";
    else why += " (code=" + std::to_string(code) + ")";
    error = why;
    return false;
  }
  if (!is_db && !opts.entry_point.empty() && !opts.read_only) {
    char *end = nullptr;
    unsigned long long ep = std::strtoull(opts.entry_point.c_str(), &end, 0);
    if (end != opts.entry_point.c_str() && *end == 0) {
      add_entry(static_cast<uval_t>(ep), static_cast<ea_t>(ep), "start", true);
    }
  }
  g_open = true;
  g_dirty = false;
  g_read_only = opts.read_only;
  reset_caches();
  ensure_hexrays();
  return true;
}

void close_database() {
  if (!g_open) return;
  reset_caches();
  if (g_hexrays) {
    term_hexrays_plugin();
    g_hexrays = false;
  }
  const char *path = get_path(PATH_TYPE_IDB);
  if (g_read_only) {
    // Discard changes without touching the packed .i64; only delete temporary unpacked
    // components if a packed .i64/.idb exists on disk.
    bool has_packed = path != nullptr && path[0] != 0 && std::filesystem::exists(path);
    set_database_flag(DBFL_KILL, has_packed);
    ::close_database(false);
  } else {
    // Open leaves .id0/.id1/.id2/.nam/.til beside the .i64. Pack them back
    // and delete the spread files. IDA's default PACK_DATABASE is store.
    if (inf_get_pack_mode() == IDB_UNPACKED) inf_set_pack_mode(IDB_PACKED);
    set_database_flag(DBFL_KILL, true);
    if (!save_database(path != nullptr && path[0] ? path : nullptr, DBFL_KILL)) {
      std::cerr << "[jig-idalib] save_database failed; unpacked components may remain\n";
    }
    ::close_database(false);
  }
  g_open = false;
  g_pump = false;
  g_read_only = false;
}

void request_cancel() {
  set_cancelled();
}

void clear_cancel() {
  clr_cancelled();
}

int pump_auto_steps(int max_steps) {
  if (!g_open || !g_pump) return 0;
  if (auto_is_ok()) {
    g_pump = false;
    enable_auto(false);
    return 0;
  }
  ea_t min_ea = inf_get_min_ea();
  ea_t max_ea = inf_get_max_ea();
  int processed = 0;
  for (int i = 0; i < max_steps; ++i) {
    if (!auto_make_step(min_ea, max_ea)) break;
    ++processed;
    if (auto_is_ok()) {
      g_pump = false;
      enable_auto(false);
      break;
    }
  }
  return processed;
}

Json execute_tool(const std::string &name, const Json &args, const std::string &instance_id, const std::string &input_path) {
  if (name == "target.ping") {
    Json out = Json::obj();
    out["status"] = Json::str("ok");
    out["instanceId"] = Json::str(instance_id);
    out["backend"] = Json::str("idalib");
    return out;
  }
  if (name == "target.get_metadata") return metadata(instance_id, input_path);
  if (name == "session.start_auto_analysis") return set_pump(true, instance_id, input_path);
  if (name == "session.stop_auto_analysis") return set_pump(false, instance_id, input_path);
  if (name == "session.save") return save_tool();
  if (name == "session.close") {
    bool save = args.bool_or("save", false);
    Json out = Json::obj();
    if (save) save_tool();
    close_database();
    out["ok"] = Json::boolean(true);
    out["saved"] = Json::boolean(save);
    out["exit"] = Json::boolean(true);
    return out;
  }
  if (name == "analysis.list_functions") return list_functions(args);
  if (name == "analysis.get_function") return get_function(args);
  if (name == "analysis.decompile") return decompile_function(args);
  if (name == "analysis.decompile_batch") return decompile_batch(args);
  if (name == "analysis.disassemble") return disassemble(args);
  if (name == "analysis.xrefs") return xrefs(args);
  if (name == "analysis.xrefs_batch") return xrefs_batch_tool(args);
  if (name == "analysis.callgraph") return callgraph_tool(args);
  if (name == "analysis.calls") return collect_calls(args);
  if (name == "analysis.callees") return collect_callees(args);
  if (name == "analysis.lvars") return list_lvars(args);
  if (name == "analysis.list_strings") return list_strings(args);
  if (name == "analysis.list_imports") return list_imports(args);
  if (name == "analysis.get_bytes") return get_bytes_tool(args);
  if (name == "analysis.read_string") return read_string_tool(args);
  if (name == "analysis.read_table") return read_table_tool(args);
  if (name == "analysis.get_type") return get_type_tool(args);
  if (name == "analysis.set_type") return set_type_tool(args);
  if (name == "analysis.define_type") return define_type_tool(args);
  if (name == "analysis.search_imm") return search_imm_tool(args);
  if (name == "analysis.search_bytes") return search_bytes_tool(args);
  if (name == "analysis.rename") return rename_tool(args);
  if (name == "analysis.set_comment") return set_comment_tool(args);
  if (name == "analysis.search_text") return search_text(args);
  throw std::runtime_error("unknown plugin tool: " + name);
}

}  // namespace jig
