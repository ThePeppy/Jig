# Jig

本机逆向工作台。MyGo 画窗口；分析在独立进程 `jig-idalib` 里，链接用户已安装的 IDA 9.3 `libidalib`。Agent 只走本进程 MCP：`http://127.0.0.1:9401/mcp`。

## 不许破的边界

- 窗口进程不 `init_library`、不加载 `libidalib`、不链 IDA、不启动 Python、不读旧仓库 `supper-ida-mcp-tools`，也不写 `ida-pro-mcp`。
- IDA 许可和库不打进应用。SDK 头只在 gitignore 的 `third_party/ida-sdk`（`v9.3.0-release` 的 `src/include`）。worker 二进制 `native/idalib-worker/jig-idalib` 同样不提交。
- 一个 worker 进程一份数据库。
- 扩展名不是接纳白名单，也不做 `fileAssociations`。选择器无类型过滤，含隐藏文件；另一条路径是拖入窗口。
- 不装 IDA 插件，不做插件重装、代理修复、IDA 窗口页。界面文案不得出现「重新安装」「IDA 窗口」。
- 深色玻璃固定，简体中文。不加工具还没接上的主题开关。侧栏是外框，透明度高，磨砂露出来；内容区是同一材质上更实的半透明板。
- 一个能力一个包。`main.go` 只有窗口、文件选择器、拖入。业务不进 `main`。

## 地图

| 路径 | 职责 |
| --- | --- |
| `main.go` | 窗口、`Take`、选 IDA 目录。关窗不退出。对话框在 goroutine，结果经 `Window.Update` 回主线程。 |
| `internal/product` | 名称 `Jig`，数据目录 `~/.jig`，路径缩写成 `~`。棱柱标在 `DrawMark`。 |
| `internal/intake` | 路径能不能入库。无 UI，无磁盘。 |
| `internal/catalog` | 内存库。`Path` 是 idalib 要打开的路径，`Source` 是用户选的文件，`Name` 永远是用户看到的文件名。 |
| `internal/desk` | 窗口状态。把库条目（含 `readOnly`）、`idaDir` 和关闭主窗口后是否留在程序坞写入 `~/.jig/state.json`；配置 worker stderr 日志目录 `~/.jig/logs` 与惰性 trace 归档目录 `~/.jig/traces`。 |
| `internal/idalib` | 探测安装目录和 `libidalib` 是否存在。不加载。 |
| `internal/session` | worker 生命周期、启动前 `.id0` 锁与崩溃残留探测/备份（`dbstate.go`）、协作式取消帧（`cancel`）与 TCP hub `127.0.0.1:9399`。 |
| `internal/mcp` | MCP HTTP `127.0.0.1:9401`，`/mcp` 与 `/health`（校验 loopback `Host` 并拒绝带浏览器 `Origin` 的跨站请求）。POST JSON-RPC；GET SSE 推 `notifications/tools/list_changed` 与崩溃 `notifications/message`；DELETE 结束客户端会话。`tools.go` 是核心清单唯一来源（含 `title`/`annotations` 与黄金快照单测）。 |
| `internal/pack` | 读 `pack.json`。不谈 IDA、不谈窗口、不谈 worker。相对路径相对 pack.json 所在目录。 |
| `internal/trace` | 内存环形记录，默认 200 条，新的在前，并支持首次调用后惰性追加 schema-1 JSONL 到磁盘。记录 `callId`/`source`/`meta`（原生解析 Antigravity `antigravity.google/artifacts_dir`）及截断到 64KiB 的入参和结果，ID 清空后不复用。 |
| `internal/ui/theme` | 颜色和度量。改表面先改这里。 |
| `internal/ui/chrome` | 侧栏、标题条、按键、状态点/胶囊、卡片、事实表、空态卡、故障卡。页面复用，不另画一套。 |
| `internal/ui/{library,trace,settings}` | 三个标签页。打开的 worker 画在数据库页，不另开会话页。 |
| `internal/ui/appview` | 三页组合。 |
| `internal/menubar` | 菜单栏图标 + 点击弹出的面板（`mygo.NewFlyout`，无箭头）。列出会话、打开库里的文件、关闭单个/全部会话、打开窗口、退出。面板内容是 `Panel`，可单独用 `ui.NewTester` 测。 |
| `native/idalib-worker` | C++17 worker。工具实现在 `tools.cpp`。 |

关闭主窗口不退出。菜单栏能把窗口再打开。程序坞默认不留；设置里可以改成关闭后仍显示，点图标也能打开。窗口开着时程序坞总会显示。退出才结束进程，并先让还开着的 worker 收拢数据库。

## 接纳

`intake.Accept` 只判断路径是不是已存在的普通文件。空路径、不存在、目录、非常规文件拒绝。扩展名不是白名单，也不是黑名单：`.id0`、零字节、无扩展名都入库。不把旁边的 `.i64` / `.idb` 改写成打开路径。

能不能装载不在窗口进程里问。worker 在 `init_library` 之后：

- 扩展名不带点交给 `is_database_ext`。为真就直接 `open_database`，不要先当普通文件探装载器。9.3 里 `.id0` 也会返回真。
- 否则 `open_linput` + `build_loaders_list`。列表空就报「没有装载器接受这个文件」，不创建数据库。
- `open_database` 返回 0 才算打开。非 0 时把 `ui_msg` 收进错误串。`msg_get_lines` 在 idalib 里是空的，不要靠它。头文件不列举错误码。
- `open_database` 的契约是：数据库不存在就新建并装载输入。不要在 Go 里再猜伴随库。

窗口文案：入库失败走 `intake.Message`；打开失败用 worker 带回的句子。重复添加只选中已有条目。

## 进程与协议

`Desk.StartServers` 拉起两个回环监听。端口写死，不是设置项。`Listening` 为两者都成功。

Worker 查找：`JIG_IDALIB_WORKER` 优先。安装后的应用用 `Contents/Resources/jig-idalib`（`mygo.json` 的 `resources` 打进包，签名跟着应用走）。否则从可执行文件目录和 cwd 各自起，含自身最多 5 层找 `native/idalib-worker/jig-idalib`，再在这两处旁边找 `jig-idalib`。启动参数：`--center-host` `--center-port` `--path` `--instance-id` `--ida-dir`。`IDADIR` 设为解析后的安装目录（`.app` 落到 `Contents/MacOS`）。

帧：4 字节大端长度 + JSON，上限 64MiB。类型：`hello`、`tool_call`、`cancel`、`tool_result`、`shutdown`。worker 启动即忽略 `SIGPIPE` 并对 socket 设 `SO_NOSIGPIPE`，独立读线程接收 `cancel`/`shutdown` 并调用线程安全的 `set_cancelled()`（全部 IDA 操作仍在主线程执行）；先打开数据库再连 hub，`hello` 带 `target.get_metadata`（含 `fileType`、`processor`、`bitness`、`imageBase`、`readOnly`）。启动前 `PrepareDatabaseForOpen` 探测 `.id0` 非阻塞 `flock` 与 B-tree 偏移 18 的 `isTreeOpen` 脏字节：外部占用直接拒绝，存在 `.i64` 基线的脏残留先备份到 `<idb>.crash-*` 再还原。写操作（`rename`/`set_comment`/`set_type`/`define_type`/`create=true`）后调 `flush_buffers()`。`shutdown` 或连接断开后可写会话必须 `save_database(..., DBFL_KILL)` 收回 `.i64` 再退出；只读会话（`--read-only`）直接丢弃改动且不覆写 `.i64`。不要 `Kill`：SIGKILL 会把库留在摊开状态。

MCP 名到 worker 名：

- 中心自己处理：`ida_list_targets`、`ida_open`（支持 `pack`、`readOnly`、`loadOptions`）、`ida_close_target`（UI 打开的受保护会话需 `force=true`）、`ida_attach_pack`、`ida_detach_pack`。`ida_open` 必须先过 `intake.Accept`。
- `ida_ping_target` → `target.ping`
- `ida_get_metadata` → `target.get_metadata`
- `ida_save_target` → `session.save`；另有 `session.start_auto_analysis` / `session.stop_auto_analysis` / `session.close`
- `ida_list_functions` 等 → `analysis.*`（`list_functions` `get_function` `decompile` `decompile_batch` `disassemble` `xrefs` `xrefs_batch` `callgraph` `calls` `callees` `lvars` `list_strings` `list_imports` `get_bytes` `read_string` `read_table` `get_type` `set_type` `define_type` `search_imm` `search_bytes` `search_text` `rename` `set_comment`）

对外清单是 `toolDefinitionsFor`。地址类工具的入参是 `address`，`query` 仍是别名；会话目标支持 `instanceId` 或可读别名 `target`（按 session ID → `packId`/`targetName`/去扩展名/metadata `alias` → 唯一子串解析）；传入未声明的未知参数会被 MCP 层立即拒绝并返回合法参数清单。`create` 默认 false，不在地址上发明函数。`ida_decompile` 默认等 Hex-Rays（不再 `DECOMP_NO_WAIT`）、默认不附带 `lvars`（按需传 `includeLvars=true`），支持 `startLine`/`endLine`/`maxLines`/`grep` 分片过滤；`ida_disassemble` 对函数内部地址或传 `before`/`after` 时自动切换窗口模式且默认输出紧凑文本（`compact=true`）；`ida_list_strings` 按库缓存并支持 `regex`/`withXrefs`。`ida_rename` 的 `kind=lvar` 需要 `oldName`。worker 调用超时 90s。同一 `OpenPath` 已有会话则复用。

## 分析包

项目旁一份 `pack.json`，挂到当前会话，不换 Jig、不换 IDA。`tools/list` 在挂上后多出包里的工具，卸下后消失；挂/卸/关会话后推 `notifications/tools/list_changed`，客户端必须重拉清单。包不能对核心工具改名，也不能打开 IDA、写窗口或扫目录。TSV（catalog/codec/strings）按 `(path, modTime, size)` 在 `internal/pack` 内缓存。多会话下调用包工具省略 `instanceId`/`target` 时自动匹配唯一挂载该工具的会话。

支持 5 种通用 `kind`（全部靠 `pack.json` 参数化，Jig 核心不硬编码项目细节）：
- `fields_from_calls`：用 codec TSV（depth 默认 0）排字段，支持 `packetName` / `category`+`packetId` / `address`，对 **call_va 所在函数** 跑 `analysis.calls` 取 lvar 名。命名写回仍走 `ida_rename`。
- `packet_dossier`：一包全息档案——整合静态 handler 与字段、带字符串表内联注释的 handler 反编译与错误码表、基于立即数检索的 C2S 发包点/动态注册与栈前缀告警、以及可选参考会话（`refTarget`）历史对照检索。
- `error_table`：提取处理函数错误分支并关联字符串表原文，或按 `dstrIds` 批量翻译。
- `c2s_senders`：通过 `search_imm` + 局部反汇编窗口匹配发包封装/动态注册函数，输出 1-hop callers、栈前缀告警与可选反编译。
- `string_lookup`：按 `id`/`ids`/`query` 检索外部字符串表（`id\ttext`），可选 `findXrefs=true` 查二进制立即数引用。

失败是工具错误，不是 worker 退出。

探测只看文件在不在：已存目录优先，否则只扫平台应用目录里名称含 `IDA` 的安装（macOS 为 `/Applications/*.app`）。不是全盘搜索。

## 界面

MyGo `v0.5.2`。内容区 1280×800，最小 1080×680。`TitleBarHidden`，高 `theme.TitleBarH`（42）。系统画交通灯，不画假的。窗口圆角由系统裁切；内容不留第二套外圆角，不留分栏间隙。

左侧导航宽 `theme.NavW`（200），是窗口外框：低透明度罩层，系统磨砂从这里透出。内容区是同一材质、透明度更低的半透明板（`DeskGlass`）。卡片是白 4% 罩层、8% 描边、圆角 16。不要把外框铺成和内容差不多的实底。没有材质才用实色回退。状态是圆点和胶囊，字保持浅色。

三个目的地：数据库、记录、设置。数据库页是列表列（`theme.ListW` 340，搜索、行、拖入提示）+ 详情；记录页是表格 + 右侧详情列（`theme.DetailW` 380，入参/结果）；设置页是四张卡（IDA 安装、本地服务、程序坞、数据），没有分节导航。打开的 worker 就在对应文件的详情里，不另开一页。打开失败留在该条目上（`Desk.Failure`），详情给「重试」和原因卡，不走全局提示。「数据库」是库，不是扩展名过滤。

颜色只来自 `theme`：底 `#10151C`，强调蓝 `Accent`，运行绿 `Live`，故障氧化红 `Fault`，空闲灰 `Idle`，唯一的亮键是白色 `PrimaryButton`。字体 Inter / JetBrains Mono。深色固定。不用橙色，不用米色。不加工具还没接上的主题开关。

UI 字符串中文，短。空态、按钮、错误句保持现有语气。时钟用 `d.Now()`，测试会冻住它。

MyGo 寿命：不把 `ui.Element` 或 parts 存进状态；稳定身份用 `c.Key` / `Bind`。构建函数会多次执行，副作用只放在点击和显式动作里，不放在无条件绘制路径。慢 I/O 离开 UI 线程，用 `Window.Update` 回写。改 API 前先看本仓库锁定的 mygo 源码，不要凭记忆。

## 改代码

- 包注释用英文，写清边界（做什么、明确不做什么）。给用户看的错误用中文。
- `Desk` 是主线程状态。hub、MCP、worker 退出经 `OnChange` → `NotifyUI` 刷新，不直接改 UI。
- 库的磁盘只在 `desk.Save`。catalog 不自己写文件。
- 新页面复用 `chrome` 的 `Card` / `Facts` / `Pill` / `Button` / `EmptyCard` / `FaultCard`，不新造视觉语言。
- 从界面挂/卸分析包、关会话后调 `mcp.Server.ToolsChanged`（`Desk` 已封装）。
- 不给选择器加扩展名过滤器，也不在 Go 里按扩展名拒绝附属文件或改写伴随库。不把零字节、无扩展名、固件、dex、apk 挡在库外。
- 注释与实现不一致时改注释。

## 验证

```text
go test ./...
go tool mygo vet .
```

改共享状态加 `-race`。UI 回归用 `ui.NewTester`：元素消失再出现再多走几帧，并覆盖焦点、点击、快捷键。截图测试只在设置了 `JIG_RENDER_DIR` 时写 PNG。

worker 不在 `go test` 里。改 `native/idalib-worker` 后：

```text
make -C native/idalib-worker
```

需要本机 IDA 9.3 和 `third_party/ida-sdk`。没有这两者就说明没跑到 idalib，不要把 Go 测试通过写成打开/反编译验收。
