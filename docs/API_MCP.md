# HTTP、CLI 与 MCP 接入

多数读取动作共享 [contracts/registry.json](../contracts/registry.json) 的名称、路径和输入 Schema。管理、草稿与持久任务有独立处理器。当前版本（`0.12.3`）同时提供图片描述专用 HTTP、CLI 与 MCP 入口，使用方式见 [IMAGE_DESCRIBE.md](IMAGE_DESCRIBE.md)。

## 身份与请求

HTTP API 使用 `Authorization: Bearer API_KEY` 与 `Content-Type: application/json`；工作台通过登录建立会话。MCP HTTP 只接受 Bearer，不能复用工作台 Cookie。API Key 的角色和 KB 范围由 Server 检查，见 [访问管理](PRODUCT_OPERATIONS.md)。

常规读取动作用 POST。以下请求体发送到 `/v1/search/keyword`，使用[默认演示库](../README.md#第一次查询)：

```json
{"kbs":["demo"],"q":"E203","limit":10,"trace":true}
```

第一条 CLI 命令执行相同查询，第二条只预览请求：

```bash
./bin/xrag search keyword E203 --profile team --limit 10 --trace
./bin/xrag search keyword --profile team --data '{"kbs":["demo"],"q":"E203","limit":10,"trace":true}' --dry-run
```

源码版的 `POST /v1/files/grep` 和 MCP `files_grep` 可用同一组参数逐行检索。下例按文件版本去重，每份只列首个命中行。把 `grep_unit` 改为 `lines` 可列出命中行；省略它时逐处匹配，可跨行。CLI 对应 `--grep-unit`。旧版客户端或服务请先核对工具输入 Schema。

```json
{"kbs":["demo"],"pattern":"\\bE203\\b","grep_unit":"files","require_complete":true,"compact":true}
```

常规检索响应包含 `items`、`total`、`coverage`、`result_id`、`next_cursor` 等字段，定义见 [响应 Schema](../contracts/response.schema.json) 和 [检索指南](RETRIEVAL.md)。管理路由、任务、图片描述各返回自己的对象，不能统一按检索响应解码。失败读取 `error.code/message/retryable`；检索也应检查 `failure` 与 `coverage.execution_partial`。

CLI 加 `--format table` 时，有下一页就同时显示 `result_id` 和 `next_cursor`。单条原文还有后续内容时，表格列出续读所需的 `ref` 和 `next_offset`。传入 `context_lines` 后可在正文下方查看上下文及行号。

## 读取动作映射

下表中的 HTTP 路径均为 POST。图和语义是否可用取决于所选模式与配置。

| 动作 / CLI | HTTP | MCP 工具 | 工具组 |
|---|---|---|---|
| `kb discover` | `/v1/discover` | `kb_discover` | core |
| `search keyword` | `/v1/search/keyword` | `search_keyword` | core |
| `search notes` | `/v1/search/notes` | `search_notes` | core |
| `data aggregate` | `/v1/data/aggregate` | `data_aggregate` | core |
| `search semantic` | `/v1/search/semantic` | `search_semantic` | core |
| `files tree` | `/v1/files/tree` | `files_tree` | files |
| `files grep` | `/v1/files/grep` | `files_grep` | files |
| `files read` | `/v1/files/read` | `files_read` | core |
| `graph entity` | `/v1/graph/entity` | `graph_entity` | graph |
| `graph neighbors` | `/v1/graph/neighbors` | `graph_neighbors` | core |
| `graph path` | `/v1/graph/path` | `graph_path` | graph |
| `graph chunks` | `/v1/graph/chunks` | `graph_chunks` | graph |
| `+ask` | `/v1/ask` | `ask` | core |
| `+context` | `/v1/context` | `context` | graph |
| `handle show` | `/v1/handles/describe` | `handle_describe` | utility |
| `results page` | `/v1/results/page` | `results_page` | core |
| `scope expand` | `/v1/scopes/expand` | `scope_expand` | utility |
| `search external` | `/v1/search/external` | `search_external` | external |

`image_describe` 属于 core 组，仅在 Server 接入时提供。HTTP MCP 和 Server profile 的 stdio 均使用单一 `kb` 与专用图片请求，返回 `{kb,description,images,usage}`，详见 [图片描述](IMAGE_DESCRIBE.md)。注册表有 19 项公共动作，可调用范围取决于模式、工具组、配置和权限。

当前源码的 Server 和 local 支持[笔记检索与字段统计](NOTES_AND_COUNTS.md)。`kb_discover` 返回 `data.document_queries=true` 时，新版 stdio Client 会公布这两个工具和相应的区间运算符。Direct 不提供整文件查询。本地表的 `data inspect/query/export` 只在 CLI 运行。通过 HTTP 和 MCP 只能查询有权访问的知识库。

```json
{"name":"search_notes","arguments":{"kbs":["demo"],"tag":"交接","linked_to":"gateway#切换步骤"}}
```

```json
{"name":"data_aggregate","arguments":{"kbs":["demo"],"group_by":["fields.team"],"distinct_by":"fields.record_id","filters":[{"field":"fields.minutes","op":"gte","value":45}]}}
```

## MCP 连接

### 让 Agent 直接查本地文档

在 XRAG 源码根目录[准备 Client](../README.md#直接查本地目录)，再按所用客户端选一条命令。命令会把 `xrag-docs` 写入相应客户端的 MCP 配置。`"$PWD"` 展开为当前仓库的绝对路径。示例仅开放 `core,files`，读取整个 `docs/` 目录，包括未提交的修改和历史文档。

**[Codex CLI](https://learn.chatgpt.com/docs/extend/mcp?surface=cli)**

```bash
codex mcp add xrag-docs -- "$PWD/bin/xrag" mcp \
  --local "$PWD/docs" --kb project-docs --toolsets core,files --compact
```

**[Claude Code](https://code.claude.com/docs/en/mcp)**　`--scope local` 将这条连接限定在当前项目，供添加它的用户使用。

```bash
claude mcp add --transport stdio --scope local xrag-docs -- "$PWD/bin/xrag" mcp \
  --local "$PWD/docs" --kb project-docs --toolsets core,files --compact
```

重新连接后，先在 `tools/list` 找到 `kb_discover`、`search_keyword` 和 `files_read`，再让 Agent 完成一次核对。

> 用 xrag-docs 查 project-docs 库，在 RETRIEVAL.md 里找 saved_scope，读原文后说明文件数和后续查询范围的区别。列出引用的文件和行号。

预期能定位到[数文件并保留匹配原文](RETRIEVAL.md#数文件并保留匹配原文)，并说明按文件计数时，下一次查询的范围仍可按块保存。需要只读已发布版本时，改用下面的 Server 连接。

### 连接 Server 知识库

stdio 使用已有 Server profile。以下 `team` 是[本机演示连接](../README.md#第一次查询)。长期使用时给 Agent 创建独立的 Reader Key 和 profile，并限定可访问的知识库。

```bash
./bin/xrag mcp --profile team --toolsets core,graph,files,utility,research
```

在 Agent 客户端中把 `command` 设为 xrag 可执行文件的绝对路径，`args` 从 `mcp` 开始逐项填写。用上面的客户端命令注册时，保留 `-- "$PWD/bin/xrag" mcp`，把后面的 Local 参数整体替换为 `--profile`、连接名和所需工具组。无稳定工作目录时，给 `--config` 传绝对路径。

HTTP 地址与请求头：

```text
http://127.0.0.1:8765/mcp?toolsets=core,graph,files,utility,research
Authorization: Bearer <your-key>
Accept: application/json, text/event-stream
MCP-Protocol-Version: 2025-11-25
```

HTTP 默认工具组为 `core,graph,files,utility,external`，stdio 默认为 `core,graph,files,utility`。增加 `write` 才公开 `knowledge_submit`、`feedback_submit`，需要 Contributor 或更高角色；增加 `research` 才公开 `research_submit`、`recipe_run`、`research_status`、`research_cancel`、`research_resume`。工具组选择不扩大调用者权限。

工具列表还按模式和配置筛选。默认知识库可做语义检索时才列出 `search_semantic`。启用 `external` 组后，HTTP 按当前身份可见的库、Server stdio 按连接默认库检查外部服务。未配置或全部停用时隐藏 `search_external`。旧 Server 没有报告该能力或能力查询失败时，stdio 保留显式选择的外部工具。Local 和 Direct 不列出 `search_external`，Direct 也不列出 `files_tree`、`files_grep`。

成功结果的 `structuredContent` 符合该工具声明的 `outputSchema`，`content` 中是同一份 JSON 文本。工具调用失败时 `isError` 为 `true`，`content` 文本是带 `error.code`、`error.message`、`error.retryable` 的 JSON，不附带 `structuredContent`。

```mermaid
sequenceDiagram
    participant A as Agent
    participant T as MCP 传输
    participant I as 身份与范围
    participant X as 应用操作
    A->>T: initialize / tools/list
    T-->>A: 协商版本与可见工具
    A->>T: tools/call 与 Bearer 身份
    T->>I: 检查角色、scope、KB
    I->>X: 执行读取或提交任务
    X-->>T: 结果或 job
    T-->>A: JSON-RPC JSON / SSE 响应
```

### 查询参数与示例

下面两个 JSON 对象分别作为 MCP `tools/call` 的 `params`。直接调用 HTTP 时，按[动作映射](#读取动作映射)选择 POST 路径，仅发送 `arguments` 中的对象。示例使用默认的 `demo` 库。

**按文件统计**　发送至 `/v1/search/keyword`。

```json
{
  "name": "search_keyword",
  "arguments": {
    "kbs": ["demo"], "q": "E203", "count_by": "files",
    "require_complete": true, "limit": 1, "compact": true
  }
}
```

结果的 `total` 为 2 个文件，`matched_chunks` 为 3，`returned` 为 1。核对 `total.scope` 和 `coverage` 后再引用统计。下一页用 `result_id` 和 `next_cursor`，限定新查询用 `handle`。保存的成员和计量单位见 `saved_scope`。

**逐跳回读**　发送至 `/v1/graph/path`。MCP 需要启用 `graph` 工具组。

```json
{
  "name": "graph_path",
  "arguments": {
    "kbs": ["demo"], "from_id": "设备A", "to_id": "日志事件",
    "direction": "out", "max_hops": 2, "include_evidence": true, "max_chars": 4000
  }
}
```

| 操作 | 请求字段 | 结果读取方式 |
|---|---|---|
| 在当前页取证 | `graph_neighbors` 或 `graph_path` 传 `include_evidence=true` | 用 `items[].edges[].evidence_index` 查 `data.evidence.reads`。索引从 0 开始，多条边可能共用一项 |
| 另行批量读原文 | `files_read` 的 `refs` 传入 1–32 个原文引用，可取自 `support_refs` | 按 `data.reads[].index` 对应输入，逐项检查 `status`。即使全部读成功，`returned` 也为 0 |
| 续读截断的原文 | `files_read` 传单个 `ref` 和上次的 `next_offset` 作为 `offset` | 读取 `data.text`，直到 `data.next_offset` 为空 |
| 有界补查 | `ask` 传 `schedule=true`，按需设置 `schedule_budget` | 检查 `strategy.schedule.stop_reason`、用量及补入的依据 |

`./bin/xrag mcp --profile team --compact` 让本次 stdio 会话默认精简查询响应。单次请求传 `compact=false` 可取完整字段。HTTP 和 MCP 也可逐次传 `compact=true`。支持 `trace` 的动作以 `trace=true` 优先。图片、写入与任务工具沿用各自的契约。完整流程见 [Agent 检索实战](AGENT_WORKFLOWS.md)。

### 兼容旧服务

先用 `tools/list` 核对工具和 `inputSchema.properties`。stdio 连接远端 Server 时，工具定义由本机 Client 提供，还需确认服务端支持相同参数。使用本节的新参数时，建议 Client 与 Server 均使用 `0.12.0` 或更高版本。混用版本时，可先用上面的只读统计请求检查实际响应。

- **没有 `count_by`**。在 Server 或 Local 上执行 `search_keyword`，设置 `require_complete=true` 和 `save_scope=required`，省略 `per_file`。精确零命中时直接结束。有命中且保存完整范围后，调用 `files_tree(within=handle)` 读取文件数。Direct 不支持这条统计流程。
- **没有 `saved_scope`**。已有句柄时调用 `handle_describe(id=handle)` 核对成员数和单位。缺少句柄或句柄失效时，重新建立指定范围。
- **没有 `refs` 或 `include_evidence`**。保留图查询的 `support_refs`，按可用能力批量读取或对每个原文引用单独调用 `files_read`。根据文件版本和支撑块核对每条边。
- **没有 `compact`**。省略该参数并使用完整响应。若 stdio 启动参数带 `--compact`，请同时移除。

### 协议范围

| 项目 | 当前行为 |
|---|---|
| 版本 | 2025-11-25、2025-06-18、2025-03-26 |
| HTTP | POST `/mcp`；按 Accept 返回 JSON 或请求内 SSE |
| SSE | 心跳及最终 JSON-RPC 响应，非逐 Token 生成 |
| GET / DELETE | 405；无独立服务端推送流或协议会话删除 |
| 通知 | 202 空响应；支持匹配在途调用的取消通知 |
| stdio | 每行一个 JSON-RPC 对象，有限并发 |
| 输入与并发 | 单对象、最多 2 MiB；HTTP 128 个在途、stdio 8 个并发调用；单次最多 10 分钟 |
| 未实现 | MCP Tasks、sampling、subscriptions、会话事件重放及 2026 新线全部行为 |

相同身份的并发 request ID 必须唯一。断开请求流不会取消已接受的持久任务；使用 `research_cancel` 或 CLI `jobs cancel`。任务自身的 SSE 是另一个接口，见 [Research](RESEARCH.md)。

### resources 与 prompts

- `xrag://guide/retrieval`：静态检索指南。
- `xrag://catalog`：当前身份可见的 Discover。
- `xrag://refs/{ref}`：已返回引用的阅读模板，遵守原引用范围。
- `xrag_retrieve` prompt：接收 `question` 和可选 `kb`，给出工具选择说明。

本项目的协议探针可在已有本机服务上运行：

```bash
python3 scripts/mcp_probe.py --url http://127.0.0.1:8765/mcp \
  --key-file .xrag/admin.key --report /tmp/xrag-mcp-probe.json
```

## 可选外部 OAuth 资源服务

Server 可接受外部授权服务器签发的 access token。复制 [mcp-auth.json](../examples/mcp-auth.json)，配置后启动：

```bash
./bin/xrag-server serve --data .xrag --mcp-auth /absolute/path/mcp-auth.json
```

| 配置 | 含义 |
|---|---|
| `resource` | 客户端看到的完整 MCP URL，用于 audience 匹配 |
| `issuer` | 外部授权服务器标识 |
| `introspection_endpoint` | RFC 7662 端点；POST form 与 Client Basic 身份 |
| `client_secret_ref` | Server 可读的 env/file 引用 |
| `subjects` | `sub` 到 reader/contributor/maintainer 及 KB 的映射 |

每次 OAuth 请求执行 introspection，校验 active、sub、iss、aud、exp、scope 以及可选 nbf。端点需 HTTPS；本机测试仅可显式开启数值环回 HTTP。元数据位于 `/.well-known/oauth-protected-resource/mcp` 与根元数据路径，challenge 提供发现信息。

`xrag:read` 为基础 scope，`xrag:write` 与 `xrag:research` 分别允许对应工具组，并继续与本地角色/KB 取交集。OAuth 只用于 `/mcp`；`/v1/*` 与普通 CLI 继续用 XRAG Key。XRAG 不提供授权页面、签发、登录换码或刷新令牌客户端，须由外部身份系统完成。

## 管理和任务接口

管理结构与入口索引见 [contracts/management/README.md](../contracts/management/README.md)。常用任务入口：

| HTTP | 用途 |
|---|---|
| POST `/v1/research` | 提交 Research |
| POST `/v1/recipes/run` | 提交 Recipe |
| POST `/v1/tasks/status` | 按 ID 读取调用者范围内任务 |
| POST `/v1/tasks/cancel` | 请求取消 |
| POST `/v1/tasks/resume` | 明确续跑检查点 |
| GET `/v1/tasks/events?id=...` | 当前任务快照 SSE |

提交使用 `Idempotency-Key` 时，相同请求沿用同一任务；修改 payload 后重用同键会冲突。入队成功与任务成功需分别检查。
