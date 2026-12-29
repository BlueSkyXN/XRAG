# 检索、范围与引用

目标库、字段或可用能力尚未确定时，先用 `kb discover` 核对。带 `--profile team` 的命令假定已按 [README](../README.md#第一次查询) 连接默认演示库 `demo`。带 `--local` 的命令直接读取指定目录。要串起多个动作，见 [Agent 检索实战](AGENT_WORKFLOWS.md)。

从 `0.12.3` 开始，Server 严格统计会区分 `count_by` 和 `--count-by` 等不同写法。使用较早版本的 Server 时，建议用 `files.grep` 核对原文。

## 按问题选择动作

| 目的 | 动作 | 返回含义 |
|---|---|---|
| 找编号、关键词并统计 | `search.keyword` | 严格匹配。Server/local 默认统计块数，也可按文件计数 |
| 查笔记别名、标签、标题或反向链接 | [`search.notes`](NOTES_AND_COUNTS.md) | 当前源码按文件列出，并返回命中的位置或属性 |
| 统计不同编号的数量 | [`data.aggregate`](NOTES_AND_COUNTS.md#区分文件数业务记录数和分组数) | 当前源码按选中文件的字段分组、去重；原始数据表用[本地命令](LOCAL_DATA.md) |
| 用自然语言找资料 | `+ask` | 宽松词法候选，可组合语义、图、重排与外部检索 |
| 按含义找相近内容 | `search.semantic` | 需要 Embedding；Top K 候选 |
| 核对原文或正则匹配 | `files.read` / `files.grep` | 固定版本阅读 / RE2 文本匹配 |
| 查实体的邻居或路径 | `graph.entity` / `graph.neighbors` / `graph.path` | 带来源支撑的实体与有向关系 |
| 汇集实体上下文 | `+context` | 实体、关系、出处及相关已发布 Wiki |
| 多步取证并形成结论 | [Research](RESEARCH.md) | 有界任务、依据和未解决项 |

```bash
./bin/xrag kb discover --profile team
./bin/xrag search keyword E203 --profile team --trace
./bin/xrag +ask "日志丢失怎么排查" --profile team --trace
./bin/xrag graph neighbors --name 设备A --profile team
./bin/xrag graph path --from 设备A --to 日志事件 --profile team
```

`+ask` 返回检索候选。传 `semantic=false` 可跳过本次查询向量生成。关系、重排和外部检索由各自的选项控制。只有在 `kb discover` 确认已配置 Embedding 后，才使用独立的 `search semantic`。实际采用的路线、候选数与回退原因见 `strategy`、`notes` 和 `trace`。

组合检索会在生成查询向量前检查明确不可用的重排和外部服务、所选服务跨库同名的配置冲突，以及 `external=true` 与 `within` 的冲突。要同时查本地和指定服务，用 `--data '{"external":true,"external_providers":["wk"]}'`。只想在原范围内继续检索时，请省略这两个字段。详见[选择服务与回读](BACKENDS.md)。

## 查询选项

本节使用 `0.12.3`。MCP 客户端先检查 `tools/list` 中对应工具的 `inputSchema`。使用 Server profile 时，Client 与 Server 都需支持这些参数。旧版的文件统计方法见[兼容旧服务](API_MCP.md#兼容旧服务)。

新版源码还支持 [Markdown 笔记与分组统计](NOTES_AND_COUNTS.md)。Server 和 local 的 `search.keyword`、`files.tree`、`files.grep`、`+ask`、`search.notes` 和 `data.aggregate` 可用 `gt/gte/lt/lte` 对数值和日期属性筛选。交给旧服务前请先检查对应的参数清单。

### 数文件并保留匹配原文

```bash
./bin/xrag search keyword E203 --profile team \
  --count-by files --limit 1 --compact --data '{"require_complete":true}'
```

默认演示库中，`manual/01-overview.md` 有 1 个命中块，`manual/02-errors.md` 有 2 个。后者的 E2030 段落也明确写出了 E203，因此计入匹配。翻页始终按块进行。

| 字段 | 上例 | 再加 `per_file=1` |
|---|---|---|
| `total.value` / `total.unit` | 2 个文件 | 2 个文件 |
| `matched_chunks` | 3 个块 | 3 个块 |
| `returned` | 本页 1 块 | 本页 1 块 |
| `saved_scope.members` / `unit` | 3 个块 | 2 个块 |
| `saved_scope.basis` | `corpus` | `candidate`，原因是 `per_file` |

将上例中 `--data` 后的 JSON 换成 `'{"require_complete":true,"per_file":1}'` 可复现右列。`total` 和 `matched_chunks` 在裁剪和分页前计算。Server 和 Local 默认按块计数，`count_by=files` 按匹配的文件版本去重，跨库同名文件分别计算。Direct 请求按文件计数会返回 `CAPABILITY_UNAVAILABLE`。

签发 `handle` 时，`saved_scope` 描述下次传给 `within` 的范围。只在实际裁掉成员时标记 `reason=per_file`。如果输入范围本来就是候选集合，精确统计也只适用于该集合。

### 缩短工具响应

查询传 `compact=true` 或 CLI 加 `--compact`，可省略重复的块标识、哈希、原始分数和常规诊断。仍保留正文、固定引用、位置、统计、范围、截断与失败信息。支持 `trace` 的动作以 `trace=true` 优先。翻页可以重新选择是否精简，缓存中的顺序和引用保持不变。

### 一次读取多份原文

```bash
./bin/xrag files read REF_A REF_B --profile team --max-chars 4000 --data '{"context_lines":2}'
```

把 `REF_A`、`REF_B` 换成同一资料域内的原文引用，或直接运行[筛选与批量回读示例](AGENT_WORKFLOWS.md#筛选后批量读原文)。HTTP/MCP 使用 `refs` 数组，和单个 `ref`、`path` 三选一。每批 1–32 个原文引用，支持文档、块和匹配区间。统计摘要、临时结果和外部服务引用请用单个 `ref` 回读。

**先看 `data.reads[].status`。** 批量回读把原文放在 `data.reads`，`items` 为空，所以两条都成功时 `returned` 仍为 0。`total.value` 统计请求的引用数，单位为 `references`。每项的 `index` 按输入顺序从 0 开始，`data` 沿用单条原文结构。

正文和行窗口按输入顺序共享 `max_chars`，默认 8,000 个 Unicode 字符，最多 200,000 个。`data.chars_used` 包含两者的实际字符数。每条引用各自应用相同的 `offset`、`length` 和 `context_lines`。单条 `length` 默认 8,000，最多 100,000。

| 每项 status | 后续操作 |
|---|---|
| `ok` | 使用返回的原文和版本 |
| `truncated` | 有 `data.next_offset` 时用原引用续读。`context_omitted=true` 表示完整行窗口超出剩余预算，可单独请求 |
| `budget_exhausted` | 这一项尚未读取，可用原引用另起一批 |
| `error` | 根据这一项的 `error.code` 处理，保留其他成功项 |

单条引用失败时，其他项仍可返回。Server 在读取期间检测到来源撤回时，整批以 `VIEW_INVALIDATED` 失败，需要重新检索。

### 按关系核对出处

```bash
./bin/xrag graph path --profile team --from 设备A --to 日志事件 \
  --direction out --hops 2 --include-evidence --max-chars 4000
```

在演示库里，这条路径有两跳。它们来自同一个块，因此两个 `edges[].evidence_index` 都是 `0`，共享 `data.evidence.reads[0]` 的原文。用各条边的 `evidence` 核对其中不同的摘录。

`graph.neighbors` 按有向关系去重，自环和指回已访问实体的关系各有出处，都会保留。每个实体最多展开一次。`graph.path` 仍只返回不重复经过同一实体的路径。

`graph_neighbors` 和 `graph_path` 可传 `include_evidence=true`。每页最多回读 32 个不同的范围内支撑块，超出数量见 `data.evidence.omitted`。缺少索引或读取不完整时，检查逐项状态，用 `support_refs` 分批补读。翻页继承原查询的取证选择，每页重新分配索引和字符预算。

工作台的“关系”页选择“附上逐跳原文”后，每条关系会显示对应摘录。点击摘录可在原版本中核对上下文。图中只包含已登记关系，任务需要覆盖未标注的现场记录时，还应在原范围内查正文。

## 让 ask 自动补查一次

`+ask` 默认关闭补查。传 `--schedule`（HTTP/MCP 为 `schedule=true`）后，系统根据问题和首轮候选最多执行一步追加操作。追加步骤不调用模型。首轮语义、重排和外部检索仍按各自的配置执行。

**查编号变体。** 在默认演示库中查询 `E-203`，可核对原文实际写法 `E203`。单个编号优先触发 `code_variant_supplement`。如果业务上连字符会区分不同编号，设置 `schedule_budget.allow_hyphen_variants=false`。需要精确统计时，按确认后的写法重新执行 `search keyword`。

```bash
./bin/xrag +ask E-203 --profile team --schedule --data '{"semantic":false}'
```

**补读相邻的原因或处理措施。** 下面直接读取[分段案例](../examples/route-eval/docs/cases/log-gap.md)所在的本地目录。系统会分别检查问题要求的原因和措施。首条候选落在“现象”段且缺少所需依据时，尝试从同一文件版本的邻近窗口补入一个块。

```bash
./bin/xrag +ask "为什么设备本身工作正常，但后台看不到新的运行记录？如何处理？" \
  --local ./examples/route-eval/docs/cases --kb demo --limit 5 --schedule \
  --data '{"semantic":false,"schedule_budget":{"max_chars":1200,"context_lines":4}}'
```

查看 `strategy.schedule`。上例的 `follow_up_action` 是 `context_readback`，`stop_reason` 为 `completed`，`added_candidates` 为 1。核对 `log-gap.md` 的“原因”和“处理”两段，避免把其他文件的原因套在本案例上。

将上例的 `schedule_budget.max_chars` 改为 `8`，补读会因 `budget_exhausted` 停止，`fallback_to_baseline=true`。补读同时检查窗口新增字符和待加入的整块长度，任一超过上限都保留首轮候选。顶层 `max_chars` 只控制本页展示。

| `schedule_budget` 字段 | 默认值 | 可选范围与作用 |
|---|---|---|
| `max_steps` | 1 | 0 或 1，允许追加的步骤数 |
| `max_calls` | 1 | 0–4，编号补查或相邻原文回读各计一次，当前最多追加一步 |
| `max_chars` | 1,200 | 0–20,000，额外字符上限 |
| `context_lines` | 4 | 1–20，在命中块上下各查多少行 |
| `max_model_calls` | 0 | 只能为 0 |
| `allow_hyphen_variants` | 自动 | 省略时仅在检查的首轮候选中未找到原写法才放宽连字符匹配 |

用 `calls_used`、`extra_chars_used` 和 `model_calls_used` 核对实际用量。需要排查时先读 `stop_reason`，再看 `stop_detail` 和可用的 `next_step`。

`max_steps`、`max_calls` 或 `max_chars` 设为 0 时，调度器跳过额外的正文加载、检索和回读。`calls_used` 统计补查动作，单次动作内部可能分批加载候选。编号补查只对最终保留的新增块计算字符数。首轮已找到的原因或措施即使排在下一页，也会参与补查判断；没有名额同时保留已有依据和新增段落时，沿用首轮结果。

| 停止原因 | 下一步 |
|---|---|
| `completed` | 核对补入或提升的候选，确认原文支持所需结论 |
| `not_triggered`、`no_new_evidence` | 本次未触发补查或没有新增依据，检查首轮候选 |
| `budget_exhausted` | 核对触及的预算项，按需单独读取固定引用 |
| `ambiguous` | 拆分多个编号，或先确认要核对的文件 |
| `out_of_scope` | 检查 `within` 和可用后端。只含部分块的范围不能向外自动补读 |
| `model_disabled`、`loop_guard` | 核对禁用的路线或重复操作，避免原样重试 |

## keyword 与 ask 的词法差异

| 模式 | `search.keyword` | `+ask` 词法路线 |
|---|---|---|
| Server | SQLite FTS5 严格匹配与 BM25 排序；支持中文回退规则 | 剥离问句词，以 OR 召回并按 BM25 排序 |
| local | 本机 MD/TXT 的严格文本扫描与启发式排序 | 共用问句词处理，OR 召回、BM25，中文双字词拆出的单字只给已有候选补分，最多 500 个词法候选 |
| direct | Qdrant payload 文本过滤，排序及总数能力有限 | 新集合的 `xrag_terms` 稀疏向量与 Qdrant IDF 提供 BM25 词法排序 |

Server 和 Local 的严格查询按标题和正文中的词元核对编号及带连接符的标识符，忽略大小写和句末点号。例如 `API_KEY` 可以命中 `_API_KEY_`，不会计入 `API-KEY`、`API KEY` 或 `API_KEY_BACKUP`；`E203` 也不会计入 `PRE_E203`、`E203.1` 或 `E203-1`。要区分大小写、核对不同写法或逐处统计出现次数，用 `files.grep`。

`+ask` 清理英文问句词时保留 `A-203`、`in-cluster` 和 `is.valid` 等完整写法，后续仍按宽松规则召回。

问句词处理最多使用 48 个查询词元。Server/direct 的组合路线保留有界候选；重排前最多装配 200 个候选正文。direct 稀疏词法使用固定平均块长度常数，效果需用自己的语料评估。旧集合回退到文本过滤，并返回“集合缺少稀疏词法索引，需要重建”，升级步骤见 [连接说明](CONNECTIONS.md)。

Server `+ask`保留问句中的孤立单字词，如“泵的噪声如何排查”中的“泵”，与 local/direct 一致。连续中文仍使用双字词元；问句中的有效词按 OR 召回，未知编号与常见内容词组合时可能返回匹配内容词的资料。需要严格匹配与精确计数时使用 `search.keyword`。

```mermaid
flowchart TB
    Q["问题与知识库范围"] --> Scope["固定发布版 / within / 字段过滤"]
    Scope --> Lex["问句词处理与词法候选"]
    Scope -.-> Sem["可选语义候选"]
    Scope -.-> Graph["可选图候选"]
    Lex --> Fuse["RRF 按排名融合，k 为 60"]
    Sem --> Fuse
    Graph --> Fuse
    Fuse --> Nav["按需补回名称、编号或标题命中"]
    Nav --> Rank["可选重排"]
    Rank --> Limit["应用每文件上限"]
    Limit --> Schedule["按需补查，最多一步"]
    Schedule --> Page["按页读取候选正文"]
    Page --> Result["结果、引用、范围、trace"]
```

各路线按排名融合，请按返回次序展示结果。当前源码的 Local 和 Server 在未选图补充或外部查询时，还会检查已选范围内的完整文件名、标题、别名和文本型 `record_id`。若某个末级标题匹配但不在候选窗口，也可以补回。每份文件只补一个入口，最多 100 个。命中方式见 `routes`，补入和提升的数量见 `trace` 的 `exact_name`。显式重排在这之后执行。

单个编号或简短查义问题（如 `E203 是什么错误`）优先展示末级标题恰好匹配该编号的段落。此时可见 `ranking=rrf_exact_heading`，已有的融合分数保留。含有其他限定词、图补充、外部查询或显式重排时，不做这一步编号提升。

Local 的中文辅助分按已有单字的 BM25 分数乘 0.2，原查询已含的单字不重复加权。只匹配拆出的单字不会进入候选。Server 保留 SQLite FTS5 排序，严格关键词匹配和计数独立于这些候选优化。

## 阅读原文

```bash
# path 指当前发布文件，需明确 KB
./bin/xrag files read --path manual/02-errors.md --kb demo --profile team
# REF 换成检索返回的完整 ref
./bin/xrag files read --ref REF --profile team
# 读取指定字符段
./bin/xrag files read --ref REF --profile team \
  --data '{"offset":0,"length":3000}'
```

Server 上的原文 `ref` 固定文件版本。普通更新后可继续读仍保留的旧版，明确撤回会使对应引用失效。已清理的版本可能返回 `REF_GONE`。Local 文件发生变化后，旧引用可能返回 `SCOPE_CHANGED`，需要重新检索。

字符区间按规范化文本的 Unicode 码点计算。列表条目带 `content_truncated=true` 时，用该条目的 `ref` 读原文。单条回读如有 `data.next_offset`，继续用同一 `ref` 并把它传给 `offset`，直到返回空值。

外部结果请在原连接上用单条 `ref` 回读。`offset` 和 `length` 按字符计。XRAG peer 支持行上下文，WeKnora 分块和 GraphRAG 文本块请省略 `context_lines`。返回的 `data.ref` 仍可在本机续读，依赖原结果缓存和外部服务可用。

`files.grep` 在整文件范围内读取完整原文，包括文件头。传入块范围时只扫描入选块，可跨相邻块匹配，跳过文件头等未分块内容，也不拼接有间隔的区段。

```bash
./bin/xrag files grep --profile team --data '{"pattern":"E20[0-9]"}'
```

### 按匹配、行或文件查看原文

Local 和 Server 的源码版支持 `--grep-unit`。例如，在演示资料里核对 `E203` 时，先确定要数的是出现次数、行数还是文件数。Direct 只读块，不提供 `files.grep`。使用旧版 Server 时，省略新参数可保留原来的逐处匹配。

```bash
./bin/xrag files grep '\bE203\b' --local examples/docs --kb demo --grep-unit lines --compact
```

| `--grep-unit` | 示例总数 | 每条结果的 `ref` 指向 |
|---|---|---|
| `matches`（默认） | 6 处 | 每处匹配的区间，表达式可跨行 |
| `lines` | 4 行 | 命中行的可见原文，同一行只列一次 |
| `files` | 2 份文件 | 每个命中文件版本的首个命中行，跨库同名文件分开计数 |

`lines` 和 `files` 在每个可见行内单独匹配，行末换行符不计入引用。各模式都忽略零宽匹配。同一行有多个不连续的可见区段时，分别匹配，按行展示首个命中区段。要按编号词元而非 RE2 边界数文件，用 `search.keyword` 加 `count_by=files`。

`matches` 和 `lines` 的续查句柄保存命中区间所在的块。命中未分块的文件头时，默认返回结果和说明，省略句柄。`save_scope=required` 会返回 `CAPABILITY_UNAVAILABLE`。此时可直接读命中引用。

`files` 的句柄保留命中文件在输入范围内的内容。输入是整文件时可继续查该文件的其他段落；输入限于部分块时，只保留这些文件原本入选的块。统计时检查 `total.unit`、`total.scope` 和 `calculation_complete`，续查时检查 `saved_scope`。即使数量精确，`candidate` 范围内的零命中也只能说明候选中没找到。

## 范围与分页

先列文件并申请范围，随后把返回的 handle 作为 `within`：

```bash
./bin/xrag files tree --profile team --data '{"save_scope":"required"}'
./bin/xrag search keyword E203 --profile team --within HANDLE
./bin/xrag handle show HANDLE --profile team
```

`within` 绑定文件版本/片段范围，后续过滤继续缩小它。`scope.expand` 才会显式扩大到相关实体提及块，并继续应用请求 filters。`files.tree` 的 handle 是否完整取决于整个结果是否能装入缓存窗口。

Local 续查和按引用回读时仍检查目录及文件大小、数量上限，只加载范围或引用涉及的文件正文。其他文件的内容改动、编码错误不影响这次读取。入选文件发生变化时需要重新检索。整文件范围可以包含空文件和只有文件头的文件。

```mermaid
sequenceDiagram
    participant U as 调用方
    participant E as 检索引擎
    participant C as 结果缓存
    participant S as 原版本正文
    U->>E: 首次查询与范围
    E->>C: 保存有序结果身份
    E->>S: 读取第一页正文
    E-->>U: items、result_id、next_cursor
    U->>E: results.page
    E->>C: 读取原结果身份与游标
    E->>S: 读取对应文件版正文
    E-->>U: 后续页与下一游标
```

```bash
./bin/xrag results page --profile team \
  --data '{"result_id":"RESULT_ID","cursor":"NEXT_CURSOR","limit":20}'
```

结果缓存有效期为 10 分钟，`handle` 有效期为 24 小时。翻页沿用原查询的身份和知识库范围，不重新搜索或调用重排模型。保存窗口默认最多 20,000 项。超出窗口时 `cache_complete=false`，要求完整保存范围会报 `HANDLE_TOO_LARGE`，应收窄查询。零命中或 `save_scope=none` 时没有句柄。需要限定范围却没有句柄时，先解决范围保存问题，避免退回全库查询。

## 怎样理解数量与完整性

| 字段 | 需要检查什么 |
|---|---|
| `returned` | 当前页 `items` 的长度。原文回读另看 `data` 或 `data.reads` |
| `total.value / unit / scope` | 数量、计数单位及适用范围。候选范围内的统计只能用于该范围 |
| `matched_chunks` | 按文件计数时，裁剪和分页前的命中块数 |
| `saved_scope` | 签发 `handle` 时，后续可查的成员数、单位和范围属性 |
| `total.accuracy / calculation_complete` | 是否精确、计算是否完成；Top K 通常没有全集总数 |
| `coverage.execution_partial` | 是否存在执行失败或未完成路线 |
| `coverage.display_truncated` | 当前展示是否被条数/字符上限截断 |
| `coverage.approximate` | 是否涉及近似召回 |
| `cache_complete` | 可翻页的缓存窗口是否保存了完整结果 |

`keyword` 的 `total` 默认单位是 chunks，`grep` 是 matches，图邻居是 relations；`support_count` 单独表示支撑数量。业务上的客户数、事件数需要业务字段与统计定义。`per_file` 限制选出成员，原查询总量保持不变。

## 性能与定位问题

Server 的无 `within` keyword/tree 使用索引和元数据，复杂检索使用 compact 元数据视图，正文按页补取。SQLite 语义路线逐向量做精确余弦扫描，仍为 O(N)；图遍历上限为 5 层、5,000 个前沿实体、20,000 个支撑。完整 View、grep 与复杂 direct 仍有装载上限。

```bash
./bin/xrag trace list --profile team
./bin/xrag trace show QUERY_ID --profile team
./bin/xrag trace diagnose QUERY_ID --profile team \
  --data @examples/query-diagnose.json
```

诊断读取已保存 trace 和指定文件的当前状态，不重新检索。历史未保存的候选会显示 unknown。效果比较和大语料基线见 [来源与构建](OPERATIONS.md) 与 [开发指南](DEVELOPMENT.md)。
