# 0.12.3（2026-12-26）

本次更新修正了编号和字段名的检索统计，减少了 Local 续查与原文回读的开销。现有知识库可以直接使用，无需重建索引。

## 关键词与补查

- Server 在计数和分页前核对标识符。查 `API_KEY` 时会排除 `API-KEY`、`API KEY` 和 `API_KEY_BACKUP`，查 `E203` 时会排除 `E203-1` 等更长编号。问句中的 `A-203`、`in-cluster` 等写法会完整保留。
- `+ask` 在生成查询向量前检查明确不可用的重排和外部检索配置。补查仍默认关闭。开启后，编号补查只对保留的新增块计算字符数，补读相邻段落时会保留首轮已找到的原因或措施。

## 范围与原文

- Local 块句柄只保存入选文件。续查和回读只加载涉及的文件正文，其他文件的内容变动或编码错误不再干扰本次读取。
- `files.grep` 按入选范围匹配，修正跨块、换行和多字节字符的定位，并减少密集匹配时的重复扫描。遇到无法保存为块范围的文件头匹配时，默认保留原文引用并省略句柄。要求 `save_scope=required` 时会返回 `CAPABILITY_UNAVAILABLE`。
- `graph.neighbors` 保留自环和指回已访问实体的有向关系及其出处。外部 XRAG 的结果可以用原连接签发的引用按偏移续读，并查看行上下文。

## 升级提示

建议同时更新 Server 和 Client，并重启已有的 stdio MCP 进程。工具列表会按可见知识库的配置筛选外部检索工具。CLI 表格会显示翻页或续读所需的参数。旧结果和引用仍受原有有效期及撤回规则约束，需要按新匹配规则重新统计时请重新发起查询。

详见[检索、范围与引用](https://github.com/BlueSkyXN/XRAG/blob/v0.12.3/docs/RETRIEVAL.md)。

# 0.12.2（2026-12-24）

本次更新加快了本地目录的重复检索和 Server 的 SQLite 语义检索。已有知识库可以直接使用，CLI、HTTP 和 MCP 的调用方式保持不变。

## 本地目录检索

- 同一个 Local MCP 进程可以复用未变化文件的解析结果和词频。每次查询仍会检查目录，文件内容变化后需重新检索才能取得新的原文引用。
- 首次扫描和单独运行 CLI 时，并行读取文件。长文档分块时复用行号信息，减少重复扫描。

## SQLite 语义检索

- Server 为新构建的 SQLite 向量保存双精度二进制副本，查询时减少 JSON 解码。同一知识库和模型版本在一次查询中共享配置读取结果。
- 旧向量仍可直接查询，也可以等文件下次构建时再生成副本。副本会增加数据库和备份大小。若要一次性刷新已有向量，请先查看[构建模式与模型调用说明](https://github.com/BlueSkyXN/XRAG/blob/v0.12.2/docs/OPERATIONS.md#构建模式)。

# 0.12.1（2026-12-20）

本次补丁更新了项目首页和使用指南。第一次使用 XRAG，可以从[本地目录检索](https://github.com/BlueSkyXN/XRAG/blob/v0.12.1/README.md#直接查本地目录)开始，也可以打开[文档中心](https://github.com/BlueSkyXN/XRAG/blob/v0.12.1/docs/README.md)按任务和角色查找操作步骤。

## 新增教程与图解

- [项目文档接入](https://github.com/BlueSkyXN/XRAG/blob/v0.12.1/docs/PROJECT_DOCS.md)演示如何在提交前搜索本地文档，再把根 README 和 docs 目录按 Git 提交建成团队知识库，排除归档并核对更新。
- [工作台图解](https://github.com/BlueSkyXN/XRAG/blob/v0.12.1/docs/PRODUCT_OPERATIONS.md#工作台检索)用 5 张实机截图演示文件统计、逐跳核对关系、运行固定配方、保存知识草稿和比较检索策略。
- [MCP 接入](https://github.com/BlueSkyXN/XRAG/blob/v0.12.1/docs/API_MCP.md#mcp-连接)补充 Codex CLI 与 Claude Code 的本地目录配置和原文核对示例。
- [常见问题](https://github.com/BlueSkyXN/XRAG/blob/v0.12.1/docs/FAQ.md)涵盖工作台启动、资料更新、统计口径、引用失效和工具权限。

## 升级说明

与 `0.12.0` 相比，运行时仅更新版本号。检索行为、HTTP 与 MCP 接口、存储格式和配置保持不变。已有用户可直接阅读新版文档，无需迁移数据。

# 0.12.0（2026-12-20）

## 查询与原文

- Server 和 Local 的关键词检索新增 `count_by=files`（CLI `--count-by files`），一次返回去重文件数和匹配块数。翻页仍按块进行。`saved_scope` 给出后续可检索的成员数、单位和范围属性。
- 新增可选的精简输出 `compact=true`（CLI `--compact`），保留原文引用、位置、计数和异常信息。支持 `trace` 的查询可用 `trace=true` 查看完整诊断。
- `files_read` 支持批量读取 1–32 个原文引用，共享字符预算。请逐项检查 `data.reads[].status`。图邻居和路径查询可用 `include_evidence=true` 一并核对每一跳的原文。
- 工作台新增“统计文件数”和“附上逐跳原文”。点击关系摘录可定位到固定版本的原文。

## 补查与 Agent 接入

- 修复同时询问原因和处理措施时可能漏读其中一类依据的问题。补读同时校验邻近窗口和新增整块的字符预算，超限时保留首轮结果。
- MCP 工具调用复用工具发现的可用性判断，省去每次重建工具清单的开销。离线评测分开记录正文、工具响应与工具定义的大小。

## 升级说明

建议同时升级 Client 和 Server。沿用原有存储标记和引用编码，关键词默认按块计数，精简输出、逐跳取证和自动补查均需显式开启。Direct 不提供精确文件计数。旧服务的调用方式见[兼容说明](https://github.com/BlueSkyXN/XRAG/blob/v0.12.0/docs/API_MCP.md#兼容旧服务)。

[检索指南](https://github.com/BlueSkyXN/XRAG/blob/v0.12.0/docs/RETRIEVAL.md) · [Agent 检索实战](https://github.com/BlueSkyXN/XRAG/blob/v0.12.0/docs/AGENT_WORKFLOWS.md) · [验证范围](https://github.com/BlueSkyXN/XRAG/blob/v0.12.0/docs/STATUS.md)

# 0.11.0（2026-12-16）

## 查询内核与范围语义

- **范围内词法召回**：`+ask` 在 `within` 或 `filters` 生效时先应用受限视图再执行 500 候选窗口截断，修复高干扰文档下的漏检；未过滤路径与 `search.keyword` 严格语义保持不变。
- **范围、单位与证据链统一**：`indexed` 与通用路径共用范围分类规则，`limit` 翻页不降级范围，仅 `per_file` 实际裁剪成员时将保存句柄标为 `candidate`；区分整文件（`files`）与部分块（`chunks`）句柄，缺完整范围证明的旧句柄不放宽为整文件；`files.read` 补齐 `coverage`，草稿归档与 Research 结论仅引用准确、完整、非部分失败且口径一致的统计依据；CLI、HTTP/stdio MCP 与工作台统一区分精确总数、候选集合、零匹配、未知总数与部分执行失败。
- **`+ask` 语义开关与提前拒绝**：`+ask` 新增 `semantic=false` 参数按次跳过语义分支（Server 与 direct 均支持）；`search.semantic`、`+ask`、`search.external` 带 `require_complete=true` 时在执行模型或外部请求前即返回 `INCOMPLETE_RESULT`；direct 索引路径同步强制检查 `require_complete`。
- **跨库重排预检**：跨库重排按实际候选分组并先预检全部参与库配置与凭据，任一参与库缺少重排配置时在 0 次重排调用前返回 `CAPABILITY_UNAVAILABLE`。
- **规划解耦、按库执行解释与过滤下推**：抽离基线查询规划与只读查询装配，缺失构建插件不再阻断只读检索、Research、Recipe 与图片描述；复用 `strategy.by_kb`、`trace`、`notes` 说明每库各路线的实际执行、跳过或失败状态；SQLite 紧凑存储实现固定版本、精确 `path`、目录边界 `prefix`、`title` 与 `fields.*` 过滤下推及 FTS5 查询计划优化，单文件直查不再物化全库块元数据。
- **opt-in 有界调度**：`+ask` 新增默认关闭的 `schedule` 参数（CLI `--schedule`），显式开启时最多执行 1 步有界追加动作并记录选择与停止原因；默认关闭时与基线行为完全一致。

## Agent 与 MCP 契约

- 补齐 22 个动作（查询、写入与调查/配方/任务）共 164 个顶层参数的 Schema 说明，同步更新 MCP `initialize` 指引、`xrag://guide/retrieval` 与随附检索 skill。
- 修复 `xrag-server --help` 或未知子命令提前创建数据目录的问题；修复 `graph_neighbors` 二跳关系 `support_refs` 混入上层出处的问题；对齐 HTTP/stdio/direct 模式的 MCP 工具发现列表。
- **兼容性变更**：MCP 工具调用失败时不再返回与 `outputSchema` 冲突的 `structuredContent`，改为仅在文本内容中返回同一份错误 JSON（成功结果结构不变）。直接读取失败结果 `structuredContent.error` 的客户端需改为从文本内容解析错误 JSON。

## 评测与实验框架

- 内置评测新增 `ask_lexical` 策略与贴近日常请求装配的 `RunDailyEval` 入口，工作台评测页同步更新。
- 新增分题型合成检索题集与路线对照脚本（`examples/route-eval/`、`scripts/route_eval.py`，含 opt-in 编号变体与上下文补读实验开关）、C3 有界调度对照脚本（`scripts/c3_scheduler_eval.py`）以及 `public`/`rubric` 信息隔离的独立 Agent A–F 评测脚本（`scripts/agent_eval.py`）。

## 已知限制

- 路线对照、策略实验与 Agent 评测使用合成语料与确定性本机模拟器；真实商业模型语义质量与真实 Neo4j 联调需在目标环境另行验收。
- `+ask` 的 `schedule` 及评测实验开关均默认关闭，以保持原有默认检索与严格原词行为。

# 0.10.5（2026-11-13）

## 工作台可用性

- 命令面板与检索页 `/` 快捷键忽略输入法组词期间的 Enter、方向键和 `/`（`isComposing`），中文输入法确认候选词不再误执行命令或抢走焦点。
- 通知（toast）增加显式关闭按钮；错误与普通通知分别使用 assertive/polite 两个常驻 live region；悬停或聚焦暂停自动消失计时；键盘关闭聚焦的通知时焦点移交给剩余通知。
- 工作台 Chromium 检查改为在具名通知区域内断言错误通知文本。

# 0.10.4（2026-10-24）

## 检索与工程检查

- Server 的 `+ask` 保留混合问句中的孤立单字词元，修复“泵的噪声如何排查”等问句丢失关键字的问题，与 local/direct 的现有词法行为一致；严格关键词匹配保持原语义。
- 增加合成检索边界题集，覆盖单字词、编号边界、未知词、版本过滤及原文条件回读。
- 真实后端联调脚本按资料域、KB、模型身份读取 Qdrant descriptor 中的实际集合名，支持带稀疏索引后缀的集合，并拒绝缺失或歧义绑定。
- CI 显式安装检查依赖，执行 Go race/vet、工作台 Chromium 流程和 Schema 示例检查，保存工作台日志与截图。

## 文档

- 按当前主线整理入门、架构、检索、API/MCP、调查、知识生命周期、运维与开发指南，补充 Markdown 内的 Mermaid 图。
- 修正源码启动的前端构建前提、默认数据/Client 路径、direct 稀疏词法、维护和部署说明；历史批次保留原文并标注适用范围。
- 图片描述的调用方式、输入限制与预算用量集中见 [IMAGE_DESCRIBE.md](IMAGE_DESCRIBE.md)。

## Qdrant 升级兼容

- Server 语义查询按文件版本保存的物理集合读取向量，兼容稀疏词法升级前的旧集合，以及同库中新旧集合并存的资料，避免按新版命名查找旧数据时失败或漏检。

## 图片描述接入修复

- CLI 正确处理显式 `--kb`、`--data` 请求与单库默认值，多库配置需明确选择目标库；本地文件按服务端单图 700,000 base64 字符上限预检查，`--dry-run` 同样校验输入。
- HTTP 和 stdio MCP 可执行 `image_describe`，使用专用响应 Schema；local/direct 不列出该工具。
- 图片描述调用接入知识库预算，发送前预留，完成后记录 usage；超限或缺少所需价格配置时不发送模型请求。

## 图像识别

- 新增 `image.describe`：HTTP `POST /v1/describe`，CLI `xrag image describe --images 文件[,文件…] "提问"`。用该知识库已配置的 Chat 模型识别图片并返回文本描述；不写入知识库、不入索引。
- 适配层 `ChatImage` 按 OpenAI `chat/completions` content parts 发送图片，`image_url` 只用 `data:` URI base64，不转发调用方 URL；纯文本调用保持原有两条字符串消息格式。
- 限制：单图 base64 ≤ 700000 字符，一次最多 4 张，解码后合计 ≤ 8 MiB；支持 png/jpeg/webp/gif。知识库未配置 Chat 时返回 `CAPABILITY_UNAVAILABLE`。

# 0.10.3（2026-10-16）

## 检索与发布

- direct 的 `+ask` 支持问句宽松召回，使用 XRAG 分词和 Qdrant 稀疏 BM25 排序；配置 embedding 时用 RRF 融合词法与语义结果。`search.keyword` 保持严格匹配。
- 旧 Qdrant 集合继续可读，问句检索会提示重建。通过 `xrag build run <kb> --mode vectors_only --wait` 或全量构建生成带稀疏词法索引的新集合，再更新 direct profile 的物理集合名；旧集合保留。
- local 目录扫描上限提高到 20000 个文件，单文件和总字节限制保持原值。
- 新增可复现的大语料生成与 Server/local 基线评测脚本，输出构建耗时、索引大小、命中情况、延迟及精确计数。
- 修正 Release 标题格式和 README 的失效报告链接。

## 已知限制

- Server 单个来源仍限 5000 个文件；较大语料可拆为多个来源在同一知识库构建。
- 稀疏词法索引使用固定平均块长度；不同语料规模下的排序效果以实际评测为准。

# 0.10.2（2026-10-16）

## 修复与发布

- 运行镜像安装 git，支持 Git 来源读取与写回；镜像 CI 增加 Git 仓库构建及关键词检索冒烟。
- 容器首次初始化后构建 demo 库；新增 `XRAG_BUILD_ON_START=<kb>`，设置后每次启动排队构建该库。HF 默认构建 demo；恢复副本跳过自动构建。HF demo 仍需登录使用。
- local 的 `+ask` 共用 Server 问句词剥离，采用 OR 召回和 BM25 排序；最多 48 个查询词元、500 个候选，`search.keyword` 保持严格匹配。固定 20 题的文件 hit@5 达到问句 14/14、短词 4/4、空结果 2/2。
- 打包要求干净工作区，拒绝遗漏已跟踪文件，并核对 Linux 二进制的程序路径和编译提交。版本 tag 自动发布源码包、Linux amd64 完整包、4 个 Client 包及 `SHA256SUMS`，共 7 个附件。补齐 GPL-3.0 许可说明及 Client 许可证文件；修正镜像摘要中的 HF 部署说明。

## 已知限制

- OR 召回可能返回包含常见词的无关结果；大语料相关性、候选量和耗时仍需实测。

# 0.10.1（2026-10-16）

## 发布工具

- 源码包改为按 Git 跟踪清单收集文件，排除本地材料、依赖缓存、运行数据和符号链接；新增 `--source-only`，可在非 Linux 平台生成源码 ZIP。
- 完整 Linux 包校验两个二进制的 ELF 架构与 Go 目标平台，避免把本机 macOS 等平台的构建标成 Linux amd64。源码、Linux 和 Client 包名使用当前版本号。
- 解包验收改为读取本次源码版本和 Go 测试结果，移除对旧测试摘要的依赖，并检查工作台页面。Linux CI 增加打包、解包及实际运行验证。
- 修正 HF 更新说明：Actions 部署会固定镜像 digest，Rebuild 重建该版本；更新 main 镜像需重新运行部署 workflow。

# 0.10.0（2026-10-16）

## 工作台

- 空知识库的检索页给出“去资料与来源”引导，不再显示示例词和“没有命中”；设置页按服务级与知识库级分组，“数据”页签只对管理员可见，并统一了操作按钮的层级。
- 检索、关系和反馈页的空状态按当前查询范围提供可用操作，Reader 的空库提示与概览快捷入口按权限显示。
- 为 12 个含义固定的错误码增加中文说明并保留错误码；通用错误继续展示服务端的具体原因。

## 检索

- Server 的 `+ask` 词法路线增加问句词剥离，使用 OR 召回并按 BM25 排序；`search.keyword` 仍使用严格 AND 匹配，保留精确计数。
- 内置评测的 `ask`、`ask_graph`、`ask_rerank` 策略及 Wiki 取材同步使用宽松词法召回。新旧版本评测报告中的 ask 系列指标不能直接比较；升级后应在相同题集、语料和配置下重跑评测，建立新基线。

## 已知限制

- 问句同时包含多字词元时，单个汉字词元不参与词法召回，可能遗漏“锁”“阀”“泵”等单字名词；全部为单字时保留。
- 未知编号搭配常见内容词时，OR 召回仍可能返回无关结果。
- `local`、`direct` profile 的 `+ask` 词法路线仍使用原有严格匹配，尚未应用问句词剥离和 OR 召回，自然语言问句可能零命中。Direct 配置 embedding 且后端有可用向量时，可通过语义路线补充召回。
- 大语料下 OR 查询的候选量与耗时，以及接入真实模型后的 Wiki 质量，尚未实测。

# 0.9.0（2026-10-15）

## 构建
- 前端产物不再提交：`make web` 写入 `internal/server/web/dist/`（已忽略），Docker 镜像内加 Node 阶段构建。裸 `go build` 的二进制没有界面（`/` 返回 503 并提示 `make web`），API/CLI/MCP 不受影响；`go test` 用注入的假产物，不依赖 Node。

## HF 部署
- Space 改为运行 GHCR 镜像：`deploy/hf/`（README、Dockerfile、HF 入口、`render.sh` 渲染脚本）是 Space 文件的唯一来源；Space 的 `FROM` 默认跟随 `:main` 浮动标签，HF 页面 Rebuild 即拉最新镜像（`main` 标签仅在 CI 冒烟全部通过后推送）；`publish-space` workflow 手动触发，`image_digest` 留空部署 `:main` 当前指向（先解析钉死）、填 `sha256:...` 用于回退（输入经 env 传入并校验格式，先等 Space 提交变化再等待重建，线上地址取自 `hf spaces info` 的 `host`），以线上 `/healthz` 的 `commit` 与镜像一致作为成功标准；每次 `main` 推送镜像后 CI 用 `image-revision.sh` 读回 revision 并断言与提交一致。HF 入口检查 UID 与 `/data` 挂载、按 `PORT` 监听。
- 新增 `XRAG_TRUST_FORWARDED_PROTO=1`：信任前置代理的 `X-Forwarded-Proto`，HF 边缘终止 TLS 时会话 cookie 正确带 `Secure`；默认关闭。

## 部署与镜像
- 镜像通用化：不再内置 nginx，`xrag-server` 直接监听 `0.0.0.0:8765`（`XRAG_LISTEN` 可覆盖），上传上限与超时报错回归应用自身；通用入口见 `docker/entrypoint.sh`，数据目录 `XRAG_DATA_DIR`（默认 `/data/xrag`）。
- 新增 `image` workflow：push `main`/tag 自动构建并推送 `ghcr.io/blueskyxn/xrag`（`sha-<短SHA>`、`main`、版本标签，无 `latest`），推送前跑两轮镜像冒烟（挂载+密码、不挂载+API Key）。`ci` workflow 只保留测试。
- `/healthz` 增加 `commit` 字段（构建时注入的提交 SHA）；镜像带 `org.opencontainers.image.revision` label。
- HF front matter 与部署说明移至 `deploy/hf/README.md`；主 README 改为项目说明与 Docker 运行指南。

## 工作台
- 表单控件统一样式：下拉框使用主题化箭头，文件选择改为按钮和文件名展示，日期选择图标弱化；页标题加大；同一行按钮统一层级（次要操作用 ghost 加图标），“刷新”类操作统一为同一样式；接入页 profile 保存按钮与输入框对齐。
- 新工作台取代经典界面，挂在 `/`；页面路径（如 `/search`、`/settings/keys`）由 Server 回落到 `index.html`，缺失的静态文件仍返回 404，带哈希的资源长期缓存。
- 覆盖经典界面的全部功能：检索、关系、调查、资料与来源、任务、知识与 Wiki、反馈、评测、概览、接入、设置。
- 新增深色、浅色与浅色多彩三套工作台主题，默认跟随系统并记住手动选择；浅色多彩只在导航（含当前项淡底）、页标题、空状态和概览统计卡使用页面色，结果、徽标和执行流水线不使用。桌面侧栏支持 208px 展开、60px 收起、按宽度给出默认值，并可用底部按钮、命令面板或 `⌘B` 切换与记忆。

## 接口
- `files.read` 新增 `context_lines`（0–500）。对文本块和 grep 匹配引用，返回 `data.window`：引用所在文件版本中的整行上下文，以及引用行区间 `cite_start/cite_end`；行号含 front matter。不改变原有 `text` 字段。
- `+ask` 的结果项新增 `routes`，列出找到该结果的检索路线（`keyword`、`semantic`、`graph`、`external`）；RRF 融合时取并集，翻页读取保存结果时保留。单一路线动作不加这个字段。
- `GET /v1/jobs` 支持 `kb` 与 `kind`（逗号分隔）筛选。

## 检查
- 新增 `scripts/smoke_workbench.py`（HTTP 契约；`--browser` 驱动工作台页面）与共用的 `scripts/workbench_browser.py`；`smoke_demo9.py --browser` 改为检查新工作台。demo.8 及更早批次脚本的 `--browser` 针对已移除的经典界面，不再维护。

# 0.7.0-demo.7（全新安装）

新增 compact 查询用元数据、流式本地精确向量Top-K、图邻接与总量限制、引用式结果延迟正文装配；离线退休向量集合登记与清理；GitHub/GitLab/Gitea Push 接收；修复 PruneExternal 重复拼接 Qdrant 集合名。真实后端仍未运行；没有迁移旧软件数据。

以下是历史版本记录，不代表本轮所有历史结论重新进行了对应现场验证。

# 0.7.0-demo.4

- Wiki同主题再生成、两阶段固定生成、修订列表和archive。
- 本机目录/Git专用分支写回、幂等冲突和精确副本识别。
- S3 SigV4完整分页/条件读取；WeKnora文档分块文本导入。
- 离线本地历史prune和运行锁。
- 修复direct物理集合检查；增加真实后端联调脚本（本轮未运行真实服务）。
- 保留原两个程序及M6边界，不改变许可证。

# 0.7.0-demo.3

日期：2026-10-12（会话日期）。

## 新增
- 使用概览与任务式上手。
- 持久模型/后端配置，重启生效、外部文件优先。
- Key列表、命名、到期、停用、退出会话；仍是Key级身份。
- 反馈表单、处理状态、分页、原引用阅读。
- 已发布资料导出、数据库快照管理、新目录离线restore、过期缓存清理。
- CLI对应操作、profile管理、只写新文件输出；实际帮助页。

## 修正
- 手机侧栏产品样式覆盖移动端关闭状态，已调整并实测开关。
- Key创建JSON显式空范围不再被Client默认KB覆盖。
- 旧明文profile字段在列表中遮蔽，明确未知profile不自动回退。
- 原MCP/检索/来源逻辑不被管理页面复制。

## 边界
- 没有完整账号目录、全部历史GC、自动备份、模型热切/真实后端联调。
- 新旧数据库升级与离线恢复是不同操作。
- 原Demo.2历史说明保存在docs/history/demo.2；本轮结果见checks/REPORT。

---

# 0.7.0-demo.2

日期：2026-10-12（会话日期）；不是完整V0.7完成声明。

## 新增
- `internal/source` 全量来源快照；本机Git固定commit/tree/blob读取，公共HTTPS mirror分支。
- 每来源定时强指纹检查、目录轮询和去抖；自定义签名Hook v1；触发统一入KB构建队列。
- 来源最近检查/成功状态、构建逐文件细节和触发原因。
- 人工题集导入、显式策略对比、Hit/Recall/MRR、负例指标、配对遗漏和逐题实际过程。
- 查询过程持久化、CLI查看；界面新增检索评测、来源与自动检查、任务详情。
- 编辑已有知识草稿的界面；原发布语义不改变。
- additive数据升级检查、Hook发送脚本、操作和升级文档。

## 修正
- 来源变更列表不再与全目录缺席删除混用；失败扫描不移除旧资料。
- 已撤回的源路径不会重新导入，也不使健康来源永远反复重试。
- 排队full构建不被后来的incremental覆盖。
- CLI实际支持 `--direction`；管理命令的KB选项不再成为非法JSON字段。
- 新界面长任务ID在窄屏换行，表格保持局部滚动。
- 查询过程与评测结果在相关撤回版本变化后不再返回旧派生内容。

## 不在本轮
- OSS/WeKnora来源、私有HTTPS/SSH Git凭据、Git LFS/子模块、系统事件监听、cron表达式、云平台原生Hook。
- Research/Recipe、全文档解析升级、完整GC、完整token/货币预算、多机器运行。
- 真实Qdrant/Neo4j/商业模型联调或效果结论；Mac/Windows实机测试；独立子代理评审。

旧版状态和测试在 `docs/history/`，不与本轮结果混用。软件仍两个Go程序，`+ask`仍为检索组合。
