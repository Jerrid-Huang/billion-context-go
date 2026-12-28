# 新流水线实现规格（已确认）

状态：已按用户确认补齐全部实现细节；实现必须严格遵循本文件。用户已批准在实现期间压缩上下文。

## 0. 约束
- 仓库：`/home/uker/my/software/billion-context-go`。
- 不得替换、重启正在运行的 `bili` 服务（当前 PID 458316，`127.0.0.1:8787`，二进制 `build/bili`）。
- 先完成本规格文件，再开始改代码；用户已批准压缩上下文。
- 旧数据库数据不迁移、不删除：重建新表，旧表改名保留。
- 所有 hash 为完整 32 字节原始 SHA-256；外部结构不保存 hash，计算在 parse / 建 unit 阶段临时完成并向下传递；数据库存 raw bytes，不用 hex、不加前缀。

## 1. 基础数据模型

### 1.1 ContentPart
- `ContentPart { raw []byte; kind ContentKind }`。
- `raw` 必须是原 HTTP 请求体中对应 JSON 片段的只读引用/切片，不拷贝。
- `kind` 是渲染最小元信息：`string`（裸 JSON 字符串 token）、`field`（含 key 的完整字段片段）、`object`（完整 JSON 对象/数组片段）、`thought_signature`（Google thoughtSignature 字段片段）。renderer 只依据 kind 选择固定外壳并追加整块 raw，不解析 raw、不按 raw 首字节判断 shape。
- `raw` 的粒度是“可直接整体放进最终协议外壳的完整片段”：OpenAI/Responses message 为完整 `"content":<value>` 字段，OpenAI reasoning 为完整 `"reasoning_content":<任意值>` 字段，Anthropic 为完整 JSON string token 或完整 content block 对象，Google 为去掉外层花括号的 part 内部字段片段或裸字符串 token，Responses reasoning/tool 为完整 item 对象。
- 不保存解析后的 text/url/base64/hash/宽度/高度/长度等字段。
- 外部不提供 hash 字段；hash 只在 parse 阶段按需临时算。
- 推理内容也保存在 ContentPart raw 中；推理 raw 从不被 JSON 解码或读取（不参与 hash、不做 LF/CR 归一化，也不参与 LF/CR-only 丢弃判断），渲染时原样输出。
- ACP tag 是独立的 synthetic part/message，永不插入 raw。

### 1.2 CoreMessage
- `ToolCall` 结构：
  - `raw []byte`：原协议完整 tool-call 片段，引用原请求体字节。
  - `kind string`：协议调用种类（如 `tool_calls` / `function_call` / `tool_use` / `functionCall` / `function_call` / `custom_tool_call`）。
  - `id string`、`name string`：parse 阶段一次性提取的渲染元信息。
  - parse 之外（render / hash / view / 其他层）不得再解析 `ToolCall.raw`。
- 字段：
  - `role string`：协议原始角色（system / developer / user / assistant / tool 等）；不做 hash ID、不做 cluster。
  - `type string`：已知类型固定为 `message`、`reasoning`、`toolcall`；协议计划外类型保留其协议 type 字符串，不伪造枚举。
  - `parts []ContentPart`。
  - `tool_call *ToolCall`：仅 toolcall 类型使用，保存完整原始 tool-call 片段与渲染元信息。
- 不保存消息 ID、cluster 序号、parsed 字段、hash、token 统计等。
- 连续同 role、同 type 的 `message` 或 `reasoning` 可以合并：按顺序 append `parts`；但后一条 message 带 reasoning 时不与前面的 message 合并。同一角色的 reasoning 合并（Anthropic thinking/redacted_thinking 一视同仁）；不同角色的 reasoning 不合并。合并信息只在 hash 流里按规则拼接文本，不额外拷贝出拼接字符串。
- `toolcall` 类型永不参与合并。
- Unit 形态：`reasoning` 始终是 `[]CoreMessage`（非裸 raw 数组），`body` 是 `CoreMessage{role, type, parts, tool_call}`。

### 1.3 Toolcall CoreMessage 语义
- 一个 toolcall CoreMessage = 一个 tool call + 与它匹配的**一个** tool result。
- `tool_call.raw` 保存原协议中可直接整体嵌入外壳的完整 call 片段：OpenAI modern 为单个 call 对象、legacy 为含 key 的 `"function_call":{...}` 字段；Anthropic 为完整 tool_use block；Google 为去掉外层花括号的 `"functionCall":{...}`/alias 字段；Responses 为完整 function_call/custom_tool_call/web_search_call item。renderer 不再解析该 raw。
- tool 的 `body.parts` 保存完整结果 raw 片段：OpenAI 为整条 tool/function 结果消息；Anthropic 为完整 tool_result block；Google 为完整 functionResponse/function_response part 对象；Responses 为完整 output item。一个 call 只匹配一个 result item；结果内部多个 text/image part 仍属于同一 result，hash 流按内容值分别计算。
- Anthropic/Google/Responses 的 tool `body.role` 不具协议含义，可为空；OpenAI 仍用 assistant 作为外壳角色。
- 非法情况均按非法请求报错退出：
  - 单独的 orphan tool result（没有对应 call）；
  - 同一 tool_call_id 出现重复 result；
  - tool call 没有对应 result / result 缺失；
  - call 与 result 的 tool_call_id 不匹配。
- Tool call 与 result 的 id 匹配/回退按各协议自身规则：
  - 双方都提供 id：严格相等，不匹配按非法请求报错；
  - 双方都无 id：按协议回退配对（Google 按同一 function name 的源顺序 FIFO 队列）；
  - 只有一方提供 id：按协议回退；Google 接受单边 id（result 有 id 而 call 无 id：若队列中没有不同非空 id 则按 name/顺序配对；call 有 id 而 result 无 id：按同 name 队列顺序配对）；result 的非空 id 与同队列 call 的非空 id 冲突必须报错，不得接受真正的 id mismatch；
  - OpenAI Chat（tool_calls[].id / tool_call_id）、Anthropic（tool_use.id / tool_result.tool_use_id）、Responses（call_id）的 id 字段为必需，缺失/类型错误报错。

### 1.4 Unit 与 hunit
- `Unit { reasonings []CoreMessage（引用，不拷贝）, body *CoreMessage }`。
- `hunit { unit *Unit, hash [32]byte }`。
- parse 直接产出 hunit 列表。
- 外部 CoreMessage/part 不携带 hash；hash 在 parse 内部临时算出后进入 hunit，不暴露为外部结构字段。
- 推理消息不参与 unit hash、不参与匹配；它们以引用形式挂在后续非 reasoning unit 的 `reasonings` 中。
- 尾部没有后续非 reasoning unit 可挂的 reasoning，单独记录为 tail，渲染时放在所有 unit 之后。

## 2. 解析流程

### 2.1 协议主循环与 bounding box
- 四个协议（OpenAI Chat / Anthropic / Google / Responses）分别实现字段定位，但统一按以下原则：
  - 协议 JSON 主循环扫描原请求体，把每个 raw 切成能直接整体放进最终协议外壳的完整片段，renderer 只做固定外壳 + 整块 raw 追加，不再拆解或重拼 raw。
  - OpenAI message part = 完整 `"content":<value>` 字段 raw；reasoning part = 完整 `"reasoning_content":<任意值>` 字段 raw；`content:null`/`[]`/`""` 均保留。reasoning 归属：有 content 字段（含 null）时挂到该 content 消息/第一个 part；否则挂第一个 tool call；只有 reasoning 的消息挂到下一个 unit，末尾则作为 tail reasoning。tool body 保存完整结果消息 raw。
  - Anthropic message part = 完整 JSON string token（Kind string）或完整 content block 对象（Kind object）；单个 string token 且无其它 part/reasoning 时渲染为标量 content，否则按数组并把 string token 包成 `{"type":"text","text":<raw>}`。reasoning part = 完整 thinking/redacted_thinking block；tool_call.raw = 完整 tool_use block；tool body = 完整 tool_result block；空 content array 不产生 unit。
  - Google message part = 去掉外层花括号的 part 内部字段片段（`"text":...`、`"inline_data":{...}`、`"file_data":{...}`，Kind field）或裸字符串 token（Kind string）；渲染分别包成 `{<raw>}` / `{"text":<raw>}`。thought 不写入 raw：reasoning 的 `"text":...` 字段渲染时补 `"thought":true`；thoughtSignature 作为 Kind thought_signature 字段片段放在 reasoning 末尾，渲染时合并到紧随其后的正文 part/tool_call 字段，不独立输出。tool_call.raw = `"functionCall":{...}` 或 alias `"function_call":{...}` 字段（不含外层花括号）；tool body = 完整 functionResponse part 对象。
  - Responses message part = 完整 `"content":<value>` 字段 raw，每个 part 渲染为独立 message item；reasoning part = 完整 reasoning item 对象；tool_call.raw = 完整 function_call/custom_tool_call/web_search_call item；tool body = 完整 function_call_output/custom_tool_call_output item；计划外 item 保留整 item raw。reasoning/tool 的 body.role 为空。
  - 所有 raw 都引用原请求体字节，不拷贝。
- 每个协议独立实现四段流式 parse，代码按 lane 分开：
  1. JSON 定位流：只定位完整 raw 段，不计算 hash；协议外层字段（role/type）在这一层取，内部字段留给下一层。
  2. part/hash 流：状态只保存 role、type、hasher（以及尚未提交的 raw 引用）；处理 LF/CR、丢弃仅换行文本、合并连续文本、计算图片/URL/工具 hash。
  3. 消息/工具配对：合并相邻同 role/type 的 message/reasoning，配对 tool call 与 result，提取 `ToolCall` 元信息。
  4. unit/hunit：组合 Unit、计算 hunit hash、提升首个 system/developer unit、记录尾部 reasoning。
  - 删除共享 `BuildHunits` 的合并/hash/unit 语义，不再由通用解析器替代各 lane 的实现。

### 2.2 子流程顺序
1. 逐个 part 分类（text / image / reasoning / tool_call / tool_result 等）。
2. 仅对 message 类型的 text part：丢弃解码后仅由真实 `LF(0x0A)` / `CR(0x0D)` 组成的 part；空格（0x20）、tab（0x09）等普通空白保留。tool result 文本不丢弃、不删换行；reasoning raw 从不解码/读取，豁免此丢弃规则。
3. 相邻同 role、同 type 的 message/reasoning 合并（append parts；hash 流中拼接文本；不合并 toolcall）。
4. 分类并计算 image / URL / tool hashes（临时计算）。
5. tool call 与 tool result 一一配对；错误按 1.3 报错退出。
6. 将 CoreMessage 组合成 Unit，挂载前置 reasoning，生成 hunit。

### 2.3 第一条 system/developer 处理
- 顶层全局 system/instructions/systemInstruction 字段保持不变，不参与匹配/压缩，不解析/改写（静态 systemText 注入仍独立处理）。
- messages/contents/input 内首个 system/developer unit 单独取出，不参与 unit 匹配/压缩，但 render 时仍渲染回 messages/contents/input 内，不和外层全局 system 合并。OpenAI/Responses 的 developer 按 system 角色处理；Anthropic/Google 不把 developer 当作 system；只提升 `body.Type == message` 的首个 unit。
- 如果第一条 system unit 带 reasoning，则不拆，作为普通 unit 保留。

## 3. 文本规则

### 3.1 透传与渲染
- 文本渲染时按原协议结构输出；不额外保存解析文本。
- 文本 hash 必须从 raw JSON 字符串 token 定位并 JSON 解码（因此不带 JSON 双引号、解析转义为真实 UTF-8 文本、包含真实换行等）。

### 3.2 文本 hash
- 对原始 JSON 字符串 token 做 JSON 解码得到 UTF-8 字节。
- **不带** JSON 字符串两侧的双引号；**不加** `s` 前缀。
- 仅对 message 类型的文本 part：删除解码文本中真实的 `LF(0x0A)` 和 `CR(0x0D)` 字符；其他字符（包括空格、tab、其他 Unicode 空白和不可见字符）全部保留。推理 raw 从不解码/读取，既不删 LF/CR 也不套用 LF/CR-only 丢弃规则。
- tool result 文本保持精确的 JSON 解码后 UTF-8 字节，不删除 LF/CR；Google functionResponse 的参数按 5.3 递归 args hash，不做换行归一化。
- 相邻同 role、同 type 的文本 part（跨可合并的 message/reasoning 消息）连续写入同一个 hasher，得到一个合并文本段 hash；遇到图片、URL、工具参数等非文本段时结束当前文本段。示例：连续 `"a"`、`"b"` 得到 `SHA256("ab")`，不是 `SHA256("a") || SHA256("b")`。
- reasoning 文本不参与 hash（透明），也不得把两侧文本跨 reasoning 合并。
- 仅 message 类型的 text part 若解码后只包含 LF/CR（或为空），才按 2.2 丢弃；tool result 与 reasoning 的 text part 不因空白被丢弃（reasoning 不读取 raw）。

## 4. URL 与图像规则

### 4.1 URL hash
- 定位 raw JSON 字符串 token，先做 JSON 解码得到 UTF-8 文本。
- **不**额外删除换行，不做其他归一化。
- 先判断是否为 `data:` URL：
  - 如果是 data URL：它是图像数据，按 4.2 图像数据处理，不能按普通 URL 算 hash。
- 如果不是 data URL：对 JSON 解码后的 UTF-8 字节直接 SHA-256；不带引号、不加前缀。
- 普通图片 URL 使用同一 URL 规则。

### 4.2 图像 hash
1. 裸 base64 数据（例如内联 base64 字段）：
   - base64 解码；失败 => 非法请求报错退出。
   - 对解码后的原始图像字节做 SHA-256。
2. `data:...;base64,<data>`：
   - 取逗号后的 `<data>` 部分；base64 解码；失败 => 报错退出。
   - 对解码后的字节做 SHA-256。
3. 非 base64 的 `data:` URL：
   - 取逗号后的数据部分；做 URL / percent-decode；无效 data URL => 报错退出。
   - 对解码后的字节做 SHA-256。
4. 普通 http(s) 图片 URL：走 4.1 的 URL 规则。
- 禁止无效 base64、无效 data URL 静默回退成文本或 raw hash；必须按非法请求报错退出。

## 5. Toolcall / Tool result

### 5.1 toolcall 原始片段
- `tool_call` 保存整个原始 call 片段；`kind` / `id` / `name` 等元信息由 parse 一次性提取，render 直接拷贝 `raw`，不得重新解析。
- 哈希只覆盖 args 的值和 tool name；不包含 call id、type/wrapper 字段、is_error 或其他包装字段。
- OpenAI Chat `arguments` 通常是 JSON 字符串：先 JSON 解码字符串，再解析成 JSON；无效 JSON => 报错退出。
- Anthropic / Google / Responses 的 args/input 直接按对象解析并强制对象类型；无效 JSON、非对象值 => 报错退出。
- Responses `custom_tool_call.input` 按协议定义：必须是 JSON 字符串 token，JSON 解码后的 UTF-8 字节作为一个 JSON string 值按 5.3 string 规则计算 args_hash；缺失或非字符串 => 报错退出。
- `tool_name` 必须从协议原始字段定位；缺失或类型错误 => 报错退出。
- OpenAI Chat 旧版 `function_call` / `role:"function"` 按协议支持：assistant 的 `function_call` 对象（`name` 非空字符串、`arguments` JSON 字符串，JSON 解码后按 5.3 解析；无 id）视为一个 toolcall，每个 assistant 消息最多一个，不能与 `tool_calls` 共存；后续必须紧接一个 `role:"function"` 结果（`name` 必填且与调用名一致、`content` 字符串必填、按 5.4 精确文本 hash，不删 LF/CR）。配对按顺序/名称一一对应；孤立/重复/缺失/名称不匹配/空名称/类型错误/无效参数 JSON => 报错退出；tool_call 保存 `function_call` 原始片段；渲染必须输出 assistant 的 `function_call`（若同一消息有 content 则保留 content）与 `role:"function"` 结果，不得改写成现代 `tool_calls`/`role:"tool"`。

### 5.2 tool name 与 arg hash
- `tool_name` 从协议原始字段定位并做 JSON 解码得到 UTF-8 字节。
- `args_hash` 按 5.3 递归计算。
- `toolcall_hash = SHA256(tool_name_bytes || args_hash_32_raw_bytes)`；不加分隔符、长度前缀、十六进制。

### 5.3 args 解析值的递归身份（每个值最终 32 raw bytes）
- number：
  - 按精确十进制数值解析（任意精度）；输出普通十进制字符串（无指数），去掉小数末尾多余的 `0` 和末尾小数点；`-0` 归一化为 `0`。
  - 合法的大指数/大数必须得到精确结果且不得 panic/OOM；普通十进制规范形式的物化长度上限为 64MiB（`maxNumberCanonicalBytes = 64 << 20`），超过上限（包括荒谬指数）按非法请求报错，不得 OOM；对 ASCII 十进制字节做 SHA-256。
- string / object key：
  - JSON 解码得到 UTF-8 字节；无效 UTF-8 按 JSON 解码语义替换为 U+FFFD。
  - `SHA256("s" || utf8_bytes)`（前缀单字节 `0x73`）；不同 JSON 转义形式只要解码相同则 hash 相同。
- false：32 字节全 0。
- true：31 字节 0 + 最后一字节 1。
- null：31 字节 0 + 最后一字节 2（大端语义，即 32 字节大端整数 2）。
- array：
  - 按顺序对每个元素递归求 32 字节 hash；
  - 直接拼接（无分隔符/长度前缀）；对拼接字节做 SHA-256。
- object：
  - 对每个 entry：`SHA256(decoded_key_utf8_bytes || value_hash_32_raw_bytes)`；
  - 把所有 entry 的 32 字节 hash 按字节序（bytewise）排序；
  - 拼接排序后的 32 字节 hash（无分隔符/长度前缀）；对拼接字节做 SHA-256。
- 重复 key 沿用 JSON 解析结果：后值覆盖前值。

### 5.4 tool result 内容
- tool result 的 `parts` 保存结果 raw 片段（整条结果消息/block/part/item，见 2.1），不是拆开的 text/image 内容；renderer 整体原样追加。
- parse 时仍按结果内部内容值计算 hash：连续文本 part 合并进同一个 hasher 得到一个段 hash（tool result 文本保持精确，不删 LF/CR）；图片 part 按第 4 节 image hash，各自作为独立段 hash 并结束当前文本段。

## 6. Unit hash（hunit.hash）
- 只 hash body（不含 `reasonings`）。
- 输入字节顺序（全部直接拼接，**无分隔符、无长度前缀**）：
  1. `type`：CoreMessage.Type 字符串的 UTF-8 bytes（已知值固定为 `message`/`reasoning`/`toolcall`；计划外类型即其协议 type 字符串）；
  2. `role`：decoded UTF-8 bytes；
  3. 如果 `tool_call != nil`：`tool_call_hash` 的 32 原始字节；
  4. 依次拼接每个段的 32 原始字节 hash：连续文本合并后的段 hash、或图片/URL/工具参数等独立段 hash。
- 对以上拼接字节做 SHA-256，结果即 hunit.hash。
- 无前缀、无 domain separator、不输出 hex；所有 hash 直接以 32 字节原始值参与后续拼接并入库。
- 注意：类型已从 enum 改为 string；不得改变上述拼接顺序/无分隔符/字节宽度规则。
- 推理不进入 unit hash；reasoning part 不参与 hash 计算，也不从 raw 解码/读取。

## 7. 主循环 / Render / 工具处理

- 流程：`parse -> hunits -> check_emergency -> match -> render`；内层循环 `request -> handle_tool`。emergency 拒绝时不得 Match、不得注册 rematch 映射、不得 render、不得进入 retention。
- 每次真正发往上游前，对**最终编码后的出站请求体**按字节检查：长度超过 `8 MiB`（`8 << 20`）时禁止发送，直接进入紧急压缩。异步模式先 Mark 当前会话并返回 `being_compressed`；同步模式在当前本地 results 上执行压缩，重新 render 后继续发送。
- `render` 使用新结构（role / type / parts / tool_call）；只输出渲染结果，不计算/存储消息 hash（除 match 阶段需要的临时 hash 流程）。
- `render` 直接把 raw content 与 toolcall raw 追加到最终请求体 buffer；不为每条消息生成中间 `[]byte`，不收集 `[][]byte`/消息数组后再整体复制。renderer 只读 `ContentPart.Kind`、`ToolCall` 元信息与 CoreMessage role/type，不解析 raw、不按 raw 首字节判断 shape。
- 工具渲染合并规则：当前 tool unit 没有 reasoning，且前一条渲染结果是同角色 message 或 tool 时合并到前一条 assistant 调用消息（先输出全部 calls，再按顺序输出完整结果 raw）；中间被 summary block/合成片段/其它 unit 打断则不合并。OpenAI content 消息后紧跟的 tool units 也合并为一条 assistant 消息（content 在前，tool_calls/function_call 在后，结果 raw 随后）；legacy function_call 保持字段形态。
- ACP tag 一律作为独立 synthetic 消息/block 输出，不写入任何 raw。
- Responses 顶层 `input` 是单个 JSON string 时，入口直接判断后原样转发（socket-to-socket 透传）：不 parse、不压缩、不匹配、不写 ledger/驻留、不走 8MiB 紧急压缩、不改写请求和响应（流式/非流式均按原字节透传）。
- 每轮真正发往上游前只编码一次：handler 的初始 `pipelineRender` 不再做完整 `Session.Render`，只刷新 view 计数；渲染在构造出站 body 时执行一次。出站 body 仍按 8 MiB 检查。
- 每一轮发给上游的 body 组装：
  - render 结果；
  - request 级别的 appendix：ACP 工具结果文本、当前 request 中 `decompress` 展开的内容。
- `decompress` 不修改 ledger、不触发 rematch，也不需要重新 render；其展开内容作为当前 request appendix 附加。
  - `search` 同样不修改 ledger、不触发 rematch。
  - `compress` / `delete` 修改 ledger 并触发 rematch。
- `compress` / `delete` 成功后需要跳出内层循环，回到外层 `match -> render`。
- 同一轮多个 compress：按顺序基于当前 view 快照处理，整轮结束后统一 rematch/re-render；不能每个 compress 立即重编号导致后续 ref 失效。重叠 compress 范围报错。
- 这里的“同一轮”仅指代理内层循环处理的一次上游响应中携带的多个 ACP tool call。plugin 模式（agent mode）下宿主每次调用 `/__bili/plugin/tool` 都是独立的工具轮次，逐次按当前 view 顺序处理并各自触发 rematch/re-render，属于当前预期行为；不要求跨 HTTP 调用共享同一快照或批量合并。
- 同一轮多个混合 ACP 工具调用（compress/delete/decompress/search_context）按上游 tool-call 顺序依次应用到同一 view 快照；compress/delete 的 ledger 写入按调用顺序立即完成，rematch 通知延后到整轮结束统一触发一次，随后只做一次 rematch -> render；不能在每个调用后立即重编号或触发 rematch。decompress/search 不修改 ledger、不触发 rematch。
- 紧急压缩例外：模型返回的范围只解释为当前 results 的元素位置区间；同一批多个范围基于同一份 results 快照解析，在 ledger 创建新 block。**不得原地修改或替换本地 results**：每轮并发压缩结束后重新执行一次 Match，从 ledger 重建本地 view。新 block 保留在原位置，可参与后续 probe 与嵌套；紧急压缩期间不向其它请求通知 rematch。
- compress 只能操作当前 render results 中可见的 unit/block 范围，不能压缩 appendix；delete 只能删除当前请求 appendix 中已 decompress 过的 block，并报错拒绝其他 block。
- `handle_tool`：
  - 只有 ACP 工具由代理自己处理。
  - 如果响应中没有 toolcall，或存在任何非 ACP / 非代理处理（例如下游 MCP 或其他工具）的 toolcall：不执行任何 ACP 工具；
    - 清理此请求的 rematch 映射；
    - 完成下游响应；
    - agent 模式下把该下游请求放入 retention pool，否则直接释放资源并 return。
  - 下游 MCP 工具不由代理执行，按上述规则结束本次内循环。
  - 如果有 ACP 工具调用，逐个处理并追加对应的 request appendix 文本，继续内循环 `request -> handle_tool`。
- 每个 request 都会追加当前 request 的 ACP 工具结果文本 + decompress 内容，不跨请求保留在 render 中。
- 系统提示词必须告知模型：mN / bN 编号只属于当前视图，总是不稳定，不应跨轮依赖。

## 8. Rematch 协议

### 8.1 数据结构
- 每个活跃的下游 request 有一个全局 boolean/atomic 标记 `rematch`。
- 所有活跃 request 共享全局映射关系：
  - `block id -> request`（一个 block 映射到所有需要看它的活跃 request 的集合/引用）；
  - `unit hash -> request`（hash_unit 阶段建立）。
- 映射准备和清理必须在整个请求生命周期内正确处理异常退出。
- 不设嵌套深度上限；深层 block 必须安全处理，不能静默截断。

### 8.2 外层 match 开始
- 每次进入 match 时：
  1. 先清空本 request 在 block id 映射中的所有条目；
  2. 再将本 request 的 `rematch = 0`。
- 然后走 hash_unit：把本请求所有 unit hash 映射到本 request。
- match 过程中一旦成功匹配到一个 block，必须立即（不能等整个 view 构建结束）建立映射：
  - 立即建立该 top-level block id 到本 request 的映射；
  - 同时要建立其内部**嵌套的所有 block id**（以及覆盖的 unit hash，unit hash 已在 hash_unit 建立）到本 request 的映射；rematch 映射覆盖内部 block。
- 如果一个请求匹配到包含另一个 block 的父 block，它也会映射该内部 block，因此内部 block 的变动会通知到该请求。

### 8.3 变更触发
- `compress` 成功：
  - 对本次压缩范围内**直接覆盖**的可见 unit hash 设置 `rematch = 1`（通过 unit hash 找到所有映射到该 hash 的 request）；
  - 对范围内**直接覆盖**的可见 block id（如果范围包含已有 block）设置 `rematch = 1`；
  - **不**设置新创建 block 自身的 id（新 block 尚未出现在任何旧视图/映射中）。
  - 内部映射不需要另外设置，因为父/子 block 的 id 都已映射到相关 request，compress 范围直接覆盖的 id 和 hash 足够覆盖相关方。
- `delete` 成功：只对删除的 block id 设置 `rematch = 1`（所有映射该 block 的 request；包括匹配父 block 而映射了内部 block 的请求）。
- 一个 request 监听本 match 涉及的全部 unit hash 与所有成功匹配的 block（含内层嵌套 block）；映射清理必须覆盖请求正常返回、异常退出、plugin retained session 过期/替换、早退、stream stop、client disconnect 等全部路径。

### 8.4 检查时机
- 只检查两个位置：
  1. 每次 ledger / DB 查询之前检查 `rematch`；
  2. 内层循环 `handle_tool` 之后检查 `rematch`。
- 不得在 `handle_tool` 执行期间检查；不得在最后一次 DB 查询与 render 之间检查。
- 发现 rematch=1 时，走既有处理逻辑：跳到外层重新 match -> render -> request。
- 当前 session 的 Compress/Delete/Decompress 和 store 查询前也遵循 guarded pre-query 检查；只读工具（decompress/search）不得无条件重新 Match 或触碰 ledger。
- 请求返回/异常退出时必须清理：删除本 request 的所有 block id 映射与 unit hash 映射。

## 9. Decompress
- 只接受一个参数：当前可见 view 的 bNN block 编号；拒绝 toFile/full/imageRef 等旧参数。
- 从该 block 取回其引用的原始内容，按正常 render results 格式展开（不是简单 header+字符串拼接）；不修改 ledger、不触发 rematch、不要求重新 render。
- 展开内容作为当前 request appendix 追加到后续发给上游的请求末尾；同一 request 内多次 decompress 累积，下一次下游 request 重新开始；记录本请求已 decompress 的 block，rematch 后仍能按身份/编号判断 delete 合法性。
- proxy 拦截路径保留真实图片块 raw；下游/plugin 文本返回采用简单可用表示，不得静默丢图：按协议渲染结果拼接，图片等非文本 part 以显式标记输出——URL 图片为 `[image: <url>]`，内联/裸 base64 等非 URL 内容为 `[image content: <前 120 字符>...]`（不超长则 `[image content: <内容>]`），短 data URL 为 `[image: <data URL>]`，超过 120 字符的 data URL 为 `[image data URL: <前 120 字符>...]`。

## 10. Delete 语义
- 在**单表锁**下完成整个过程。
- 对被删除 block 的每个出现位置，在所有 parent block 中展开一层：
  - 普通序列位置（block 在 parent 的 unit/block 序列中）：用被删 block 的 `Sequence()` 展开替换；
  - 包括该 block id 出现在 parent 的 `LastID` / 尾部（tail）位置的情况：按 `Sequence()` 的尾部语义正确替换展开；
  - parent 的 summary 文本不变；
  - 同一 parent block 中该被删 block 出现多次时，所有出现位置全部展开。
- 展开完成后物理删除被删 block 的数据库行；不存在 dead/alive 标记模型。
- 已知假设：一个 block 不能作为多个 parent 的 tail；实现需在该假设下工作（若出现异常，应保证安全/报错，不能静默破坏结构）。
- 删除必须在单个数据库事务/表锁下读取 DB 当前 parents 并展开、更新、物理删除，不能使用进程内预先计算状态覆盖并发修改。
- `last_id` 必须有唯一约束；Store.Add / Session.Compress / LoadPipelineBlocks / Ledger 对重复 tail 明确报错；units 必须校验每个元素为 32 字节。

## 11. Emergency 紧急压缩标记
- 标记保存在全局内存（runtime markers），不持久化。
- 触发逻辑：上游非 2xx 且检测到 context overflow / 过长关键词时进入；429 等普通限流不触发。除此之外，最终出站请求体字节数超过 `8 MiB` 时在上游发送前直接进入紧急压缩（不发送上游）。异步任务第一步先 Mark 当前会话，结束后（成功/失败/panic/取消）必须 Clear；压缩中后续请求返回 being_compressed 503。
- 初始预算使用触发请求体字符数的上限 `8 MiB`，即 `l = min(failed_body_chars, 8<<20) / 2`；超限请求对应 `initial_l = 4 MiB`。`l` 本身即每窗口字符预算，直接用于切分 probe 窗口，不再额外乘系数或扣减。
- 紧急压缩期间每轮并发压缩只按当前 results 的元素位置区间解释范围并基于同一快照在 ledger 创建新 block；提交后重新 Match 从 ledger 重建本地 view，不原地替换 results，不返回 ErrRematchRequired。同一 block 序列已存在时按已应用处理，不得尝试产生重复 tail；新 block 保留原位置，可参与后续 probe 与嵌套。
- 每个 Unit 在建立时记录 `Images` 字段（该 unit 携带的图片张数），由 parse 阶段累加得到；matched block 在 view 中只渲染 summary，因此 block 元素不计图片。紧急压缩窗口切分同时受字符预算 `l` 与当前图片上限约束。
- 紧急压缩的图片上限从初始可见图片数开始：遇到 image-limit 拒绝时按 2 倍指数下降；成功后逐 1 递增探测最大值，找到最大值（下一次递增失败或窗口无法再达到该上限）后固定不再变化。图片上限与字符预算 `l` 分开自适应。
- 紧急压缩 probe 不改思考强度/推理配置（保留 reasoning_effort、reasoning、thinking、thinkingConfig 等原始字段），且不设置输出 token 预算上限：OpenAI/Responses/Google 移除输出上限字段，Anthropic 保留原请求必需的 max_tokens。
- 进入紧急压缩时，对当前 cunit 数量的 unit 前缀长度 `1, 2, 4, ..., 2^n` 中满足 `2^n <= cunit` 的所有前缀：
  - 计算 `prefix_hash = SHA256(concat(prefix 个 hunit.hash 原始 32 字节))`；
  - 把这 `n+1` 个 hash 全部标记为“本会话正在紧急压缩”。
  - 注意包含长度 1（n=0）的标记。
- `check_emergency`：
  - 取最大的 `2^n < (2/3) * cunit`；当 `cunit = 1` 时 `n = 0`，即检查长度 1 的前缀；
  - 用同样方法计算该前缀 hash；
  - 如果该 hash 被标记，说明当前会话正在被紧急压缩；按已有处理方式返回 `being_compressed`。
- 紧急压缩结束时清除它打上的标记。
- 管理端 emergencyJobs 返回真实运行中的新 pipeline emergency 任务；AsyncEmergencyCompression 选项恢复真实语义。

## 12. 数据库重建
- 完全按新结构重建表：hunit / unit block 存 raw 32-byte hash，不再使用旧 ID 格式。
- `block_id` 是 32 字节随机不透明串，不是内容 hash，不参与 hash 计算。
- 旧表不迁移、不删除：改名保留（例如加 `_old` / `_legacy_*` 后缀），新代码读新表。
- 渲染器按新结构重写；旧 renderer / 旧字段全部清理。
- ACP 工具的对外结构保持原有协议形态，不破坏现有工具调用方式。

## 13. 已知需要实现时明确的细节
- CoreMessage `type` 已改为 string；按 UTF-8 bytes 参与 unit hash，不能改变顺序/无分隔符规则。
- 各协议 system/developer 是否算首条 system 按各自 lane 原有语义处理：OpenAI / Responses 将 developer 视为 system；Anthropic / Google 不将 developer 视为 system；且只提升 body.Type == message 的首个 unit。
- OpenAI arguments 是字符串时先 JSON decode 再 parse；其他协议 args 直接 parse。
- 文本仅 LF/CR 才丢弃；空格、tab 保留。
- URL 不额外去换行；data URL 优先判为图像数据。
- 所有无效 base64 / 无效 data URL 必须报非法请求错误，不得 fallback。
- 协议严格性：必要字段缺失/null/类型错误或未知 shape 按非法请求报错，不静默忽略；通用 data 字段是否允许 data URL 取决于协议；Responses function_call.arguments 直接按对象解析，custom_tool_call.input 按字符串值规则，其他协议 args 直接对象解析。
- Responses file part：三个来源 `file_data` / `file_id` / `file_url` 必须恰有一个（缺失、多个或缺少来源报错）；`file_data` 为裸 base64 或 data URL，解码其内容字节（无效 base64/data URL 报错）；`file_url` 先判断 data URL，是则解码 payload 字节（无效 data URL 报错），否则用解码后的 URL UTF-8 字节；`file_id` 用解码后的 id UTF-8 字节；存在 `filename` 字段时把解码后的 filename UTF-8 字节无分隔符直接拼接在内容字节之后再 SHA-256，缺省不拼。OpenAI Chat 的 `file` block 同样支持 `file_data`（裸 base64 或 data URL）或 `file_id` 二选一、可选 `filename`，规则相同。
- OpenAI Chat shape 仅适用于 Chat Completions：`text` 的 `text` 为字符串；`image_url` 的 `image_url` 为字符串或含字符串 `url` 的对象；`input_audio` 对象必须有非 null 的 base64 字符串 `data` 与非空字符串 `format`，hash 解码后的音频字节且不包含 format；`file` 对象如上述。拒绝 harness 方言：`input_image`/`image`、无 `type` 直接 `image_url`、通用 `data` 字段、未知或缺失 `type`。Responses 的 `input_text`/`input_image`/`input_file`/`output_text` 等 shape 仅适用于 Responses。
- Responses 必要字段：message item 的 `content` 必需且非 null（字符串或数组）；`function_call_output`/`custom_tool_call_output` 的 `output` 必需且非 null（字符串、数组或内容 part 对象）；缺失/null 报错。
- OpenAI Chat 必要字段：user/system/developer/tool 消息的 `content` 必需且非 null；assistant 仅当存在非 null 的 `tool_calls` 或 legacy `function_call` 时允许 `content` 缺失或 null，否则报错；tool 消息 `tool_call_id` 与 tool call `id` 必需。
- Google 必要字段：content 的 `parts` 必需为数组；`role`/`text`/`inlineData.data`/`fileData.fileUri` 等字段 null 报错；`functionCall.name` 非空且 `args` 必需为对象；`functionResponse.name` 与非 null 对象 `response` 必需，response 原始 raw 保留并按 args 递归规则 hash（不做换行归一化），可选 `parts[]` 按源顺序保留并排在 response 之后（renderer 同样先 response 后 parts，不派生投影文本）。
- Google functionResponse.response 的各参数互相独立，按与 toolcall args 相同的递归 JSON hash 处理；response 内图片/文本 part 保留协议顺序与原始 raw，不得派生投影文本或打乱。Google 有 id 时严格一致，双方都无 id 时按协议 name/顺序配对；不得接受真正 id mismatch。
- Responses 计划外 tool 类 item（computer_call/web_search_call/mcp_call 等）作为 tool 类处理（不是 reasoning），CoreMessage.Type 保留其字符串；按完整 JSON 结构递归值 hash；渲染原样输出 item raw；解析时打 warn 日志（含协议名、item type、位置）。
- Generation boundary 不实现、不恢复；清理相关 notes/字段/注释。

## 14. 参考的已确认补充（用户最后补充）
- 文本要解码，自然不带 JSON 双引号。
- URL hash 先 JSON 解码，不额外去换行；先检查是否 data URL，如果是当作数据处理而不是 URL。
- 非 base64 的 `data:` 图像要对数据部分做 URL 解码。
- 无效 base64 / 无效 data URL：按非法请求报错退出。

## 15. Match / View / 编号 / Stats / 其他定稿
- bNN 来自 match 过程中成功匹配 block 的自然出现顺序；同一 block 在 result 不同位置分别匹配成功时得到各自独立的 bN；所有命中（包括内层隐藏 block）同样按出现顺序编号。
- mNNNNN 使用原始 source unit index，不做紧凑重编号；折叠后允许编号空洞；ref 解析严格拒绝尾随垃圾、负数、错误格式。
- 最新 user 自身不参与匹配，其之前 units 与之后 units 分成两段独立 match；block 不得跨最新 user；最新 user 始终单独可见；不恢复旧 rescue 特殊逻辑。
- 不实现 generation boundary；不恢复旧检测；系统提示词说明 mN/bN 不稳定。
- Stats 只记录协议上游实际能提供的输入 cached/uncached、输出总量与由二者计算的缓存命中率；移除旧本地估算、旧 stats 列/dead cache 工具；stats shutdown 需 drain dirty 并在失败时保留重试。
- 同一轮多 compress / 混合 ACP 工具调用共享同一 view 快照的语义仅适用于代理内层循环处理的单个上游响应；plugin HTTP 的每次工具调用是独立轮次，保持逐次顺序处理行为。
- OpenAI reasoning raw 必须原样输出，即使多 part/带 tag 合并也不得 JSON 重新编码改变转义；OpenAI missing function.name 报错。
- Responses bounding box 为 whole item raw；Responses message/tool_result 也按整 item raw 提取 parts 与渲染。
- Decompress 下游图片表示采用简单可用实现；proxy 路径保留真实图片块；ACP schema 只保留 block 编号参数，prompt 同步新语义。
- 旧 renderer/旧字段/旧 dead code 清理；旧文档更新或标记 superseded/删除；旧数据库表改名保留不迁移不删除。
