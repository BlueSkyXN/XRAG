# 当前版本、验证范围与已知问题

## 当前源码与发行版的差异

当前源码可[按标题、别名、标签和反向链接查笔记，按属性统计文件或去重编号](NOTES_AND_COUNTS.md)。[本地表查询和导出](LOCAL_DATA.md)由 Client 调用本机 Python 3.11+。DuckDB 包只在查询 DuckDB 和 Parquet 时需要。以上功能需要从源码构建。Server 可直接查询旧版笔记，已有的筛选属性和图关系按原发布版保留。

当前源码新增[外部服务选择、WeKnora 原生检索、GraphRAG 参考服务和 pgvector 精确查询](BACKENDS.md)。这些能力尚未包含在 `v0.12.3` 发行包中。使用时请从同一提交构建 Client、Server 和工作台，并重启旧的 MCP 进程。旧版 XRAG peer 可继续省略 `kind`。

外部协议、pgvector 命令和原文回读有可离线运行的受控测试。实际使用前还要在目标服务上核对权限、模型、索引版和耗时。GraphRAG 的 SDK 与模型依赖留在参考服务所在的环境中。默认的本地检索和 Server 建库无需安装这些依赖。

## 从 0.12.2 升级

`0.12.3` 修正了编号和字段名的严格统计、范围内检索和原文续读。存储格式、引用编码和调度默认值保持不变，无需重建索引。升级 Server 和 Client 后重启已有的 stdio MCP 进程。要按新规则统计标识符，请重新查询，旧结果的翻页仍沿用原来的结果集。

使用 `files.grep` 匹配文件头等未分块内容时，命中引用仍可读取。若需要后续范围，请先用 `files.tree` 建立文件范围。具体行为见[检索与取证](RETRIEVAL.md#阅读原文)。

## 从 0.12.1 升级

`0.12.2` 优化了[本地目录连续查询](CONNECTIONS.md#serverlocaldirect)和 [SQLite 向量读取](OPERATIONS.md#构建模式)。升级 Client 后，重启对应的 MCP 进程即可使用新的本地检索逻辑。升级 Server 后，旧库可以直接查询，新构建的 SQLite 向量会多占用一份二进制存储空间。无需修改配置或手工迁移数据。

## 从 0.11.0 升级

以下功能从 `0.12.0` 开始提供。默认查询仍按块计数，有界调度仍需显式开启。

| 任务 | 0.11.0 | 0.12.0 新增或调整 |
|---|---|---|
| 数出命中文件 | 保存完整的关键词命中范围，再用 `files_tree` 统计 | Server 和 Local 可用 `count_by=files` 一次取得文件数和匹配块数 |
| 核对后续检索范围 | 用 `handle_describe` 查看句柄 | 返回句柄时同时给出 `saved_scope` |
| 核对多份原文 | 按引用逐条读取，图关系另取 `support_refs` | `refs` 批量读取，图邻居和路径可附逐跳原文 |
| 控制响应大小 | 用 `limit` 和 `max_chars` 控制本页内容 | 可用 `compact` 省略冗余字段，默认仍返回完整字段 |
| 自动补查 | `schedule` 默认关闭，开启后最多追加一步 | 分别核对原因与处理措施，按邻近窗口和追加整块检查预算 |

`0.12.0` 沿用 `0.11.0` 的存储标记、响应格式标记和原文引用编码。判断新参数是否可用时，请核对实际构建和工具输入 Schema。接入旧服务见[兼容说明](API_MCP.md#兼容旧服务)，完整例子见 [Agent 检索实战](AGENT_WORKFLOWS.md)。

## 版本与兼容范围

| 项目 | 当前值 / 含义 |
|---|---|
| 发行版本 | [v0.12.3](https://github.com/BlueSkyXN/XRAG/releases/tag/v0.12.3)，发布日期与 7 个附件以 Release 为准 |
| 源码版本常量 | `core.Version=0.12.3`；构建提交另由 `core.Commit` 标识 |
| 图片描述 | HTTP/CLI/MCP 路径与预算用量，见 [IMAGE_DESCRIBE.md](IMAGE_DESCRIBE.md) |
| SQLite 存储标记 | `store_schema=demo9`；更早 Demo 存储无自动迁移 |
| 常规检索响应 | `schema_version=0.7-demo`，用于识别响应格式 |
| MCP 协议 | 2025-11-25 / 2025-06-18 / 2025-03-26 的已实现能力 |
| 工作台 | React 工作台；前端资源需在 Go 编译前构建 |

## 主要能力

- MD/TXT 上传、目录/Git/S3/WeKnora 来源，来源策略、原生 Git Hook 与四种构建模式。
- 文件级发布、固定引用、关键词/语义/关系检索、范围、分页、组合与外部 XRAG peer。
- server/local/direct 三种 Client，HTTP 与 MCP JSON/SSE/stdio、resources/prompts、可选外部 OAuth 资源验证。
- 知识草稿、修订、Wiki、发布、归档、目录/Git/S3 写回与显式自动同步。
- 反馈、题集、策略对比、诊断、模型预算，单 KB 有界 Research/Recipe 与明确检查点续跑。
- SQLite 快照、自动备份/记录轮转、在线内容批次清理、离线退休集合回收与已存投影恢复。

详细映射见 [FEATURE_MATRIX.md](FEATURE_MATRIX.md)，操作入口见 [文档总览](README.md)。

## 验证依据

以下记录按测试对象和环境区分。评估新部署时，请在目标环境复验对应流程。

| 对象 | 可核验依据 | 覆盖边界 |
|---|---|---|
| 0.12.3 检索与回读（2026-12-26） | 使用 0.12.2 创建的临时库验证了旧引用、游标和句柄。可复查[标识符](../tests/retrieval_boundaries_test.go)、[范围和原文](../tests/query_scope_regression_test.go)以及[补查预算](../tests/scheduler_regression_test.go) | 使用项目文档和合成语料，外部回读使用两个本机测试服务。未测生产并发和商业模型效果 |
| 0.12.0 查询与取证（2026-12-20） | 本地 Go 竞态测试通过 498 项，跳过 3 项。Python 通过 75 项。工作台通过 7 项 HTTP 与 55 项 Chromium 检查。可复查[范围与补查](../tests/agent_query_test.go)、[原文取证](../tests/source_reads_test.go)、[输出契约](../tests/agent_output_test.go)和[工作台检查](../scripts/smoke_workbench.py) | macOS arm64，基于 `c064a0a` 的本地候选构建。跳过 Linux 原生文件监听与两个可选资源实验。Direct 使用受控后端 |
| 0.12.0 检索对照（2026-12-20） | [路线评测](../scripts/route_eval.py)与 `0.11.0` 逐项比较，610 条记录的判分一致。[Agent 对照](DEVELOPMENT.md#agent-工具开销与任务对照)另外使用 20 道合成题，每题重复两次 | 使用固定策略和本机模拟模型。真实 Agent 自主选工具、商业模型效果与费用、生产语料表现及真实 Neo4j / Qdrant 联调仍需单独验证 |
| 查询内核与 Agent 契约合并前基线（2026-12-16） | [ci，45399bd](https://github.com/BlueSkyXN/XRAG/actions/runs/49778685141)、[image，45399bd](https://github.com/BlueSkyXN/XRAG/actions/runs/49778685104)、[direct-recall，45399bd](https://github.com/BlueSkyXN/XRAG/actions/runs/49778685084) 均核查为成功 | CI Linux（Go `-race`/vet、71 项 Python、Chromium 工作台、源码/Linux 打包解包、容器冒烟、Qdrant 1.13.6 + 固定 hash 向量基线）；未覆盖真实商业模型与真实 Neo4j |
| 工作台可用性修复基线（2026-11-13） | [ci，557bf3f](https://github.com/BlueSkyXN/XRAG/actions/runs/43382353873) 核查为成功；本机 Chromium 实测输入法组词按键被忽略、通知可关闭 | macOS arm64 本机 + CI Linux；合成 `isComposing` 事件与真实通知操作，未接物理输入法逐一测试 |
| 工程改进本地基线（2026-10-24） | `17e1530` 的 Go race/vet、20 项 Python、55 项工作台 HTTP/Chromium、48 份 Schema/39 份示例检查通过；可重跑入口见 [开发指南](DEVELOPMENT.md) | macOS arm64，Go 1.27.2；404 个顶层 Go 测试通过，Linux 原生监听和两个 opt-in 资源实验跳过；使用合成语料和受控端点 |
| 自动化发布检查 | [ci](https://github.com/BlueSkyXN/XRAG/actions/workflows/ci.yml)、[image](https://github.com/BlueSkyXN/XRAG/actions/workflows/image.yml)、[release](https://github.com/BlueSkyXN/XRAG/actions/workflows/release.yml) | 以所选提交/tag 的最终运行结果为准；分别覆盖 Linux 测试与打包、镜像、7 个发行附件 |
| Qdrant 专项基线 | [direct-recall，3bb4b4c](https://github.com/BlueSkyXN/XRAG/actions/runs/39051075098)，核查为成功 | Qdrant 1.13.6 与固定 hash 向量的 Server/direct 流程；商业模型语义质量未测 |
| 图片功能首次合入的 CI 基线 | [ci，79e74c2](https://github.com/BlueSkyXN/XRAG/actions/runs/38907271155)，2026-10-18 核查为成功 | Go 测试、前端构建、Python 检查、工作台 HTTP 契约、打包/解包等 workflow 内检查 |
| 图片功能首次合入的容器基线 | [image，79e74c2](https://github.com/BlueSkyXN/XRAG/actions/runs/38907270878)，核查为成功 | 容器启动、登录模式、示例/Git 检索、HF 包装入口与镜像提交检查 |
| 发行附件结构 | 源码、Linux amd64 完整包、4 个 Client 包、SHA256SUMS | 下载对应版本后校验 SHA256SUMS；Client 交叉构建与各平台实机验收分别记录 |
| 最近可见 HF 部署记录 | [publish-space，b42e6f3](https://github.com/BlueSkyXN/XRAG/actions/runs/38881263085)，核查为成功 | 该次部署的镜像提交核对；新主线图片功能未由这条记录覆盖 |
| 文档示例（2026-10-17） | 临时本机实例记录覆盖关键词、ask、文件树、原文、Recipe、local 与图片专用 HTTP/CLI | 合成语料；图片模型为受控端点，真实模型效果未测 |
| 大语料流程 | [corpus-eval，b42e6f3](https://github.com/BlueSkyXN/XRAG/actions/runs/38880277810)，核查为成功 | 可复现合成语料基线；不能推算业务召回率或容量 SLA |
| 单字词修复后的合成回归（2026-10-24） | 新增 20 个边界问题在 Server/local 上均通过；1,000/10,000 篇干扰资料下，原有 20 题各模式均保持 20/20 | 检查单字词、编号、空结果、字段过滤与引用；无商业模型调用 |
| 专业后端/商业模型 | 适配代码、协议测试、[联调脚本](LIVE_INTEGRATION.md) | 仍需记录目标版本、真实数据、凭据环境和联合运行结果 |

本机原始检查记录保存在忽略的 `local/`；公开源码附带可重跑脚本，历史 `checks/REPORT.md` 等路径不作为当前交付必需文件。

## 图片描述验证

[接入回归测试](../tests/image_describe_integration_test.go) 覆盖 CLI 显式 `--kb` 与 JSON 输入、HTTP/stdio MCP、响应 Schema、大小预检查、权限拒绝、预算发送前拦截及用量记录。使用受控 Chat 端点验证协议与控制行为；真实模型识别效果和供应商兼容性仍需验证。工作台暂无专用图片上传入口，调用方式与限制见 [图片描述](IMAGE_DESCRIBE.md)。

[旧集合回归测试](../tests/qdrant_collection_compat_test.go) 覆盖旧物理集合保留，以及同库新旧集合并存时的 Server 语义查询。测试使用受控 Qdrant 协议端点。

## 实际使用边界

| 领域 | 当前边界 |
|---|---|
| 格式 | 直接来源为 MD/Markdown/TXT；PDF/Office/OCR/任意业务数据库导入未提供 |
| 规模 | Server 每来源 5,000 文件/64 MiB；local 20,000 文件/50 MiB；单文件均 5 MiB；其余查询窗口见检索指南 |
| direct | 已知 XRAG 布局、相同资料域、指定物理集合；不继承 Server 发布、撤回和权限视图 |
| 语义与图 | SQLite 向量为精确扫描；图深度/前沿/支撑有界；模型语义、消歧与业务因果需核对 |
| 生命周期 | 本机锁/租约；无多机 direct 读租约、孤儿集合自动发现或跨后端原子快照 |
| 调查 | 单 KB、固定范围/预算/期限；未知收费调用拒绝重放；无通用 DAG/业务写工具 |
| MCP / OAuth | 无 sampling/Tasks/subscriptions/完整会话重放；OAuth 只验证外部 token，第三方 Agent/IdP 需实际联调 |
| 部署 | Linux 完整包与容器有 CI 路线；macOS arm64 有本地编译和受测流程记录；Windows Server、其他架构和生产并发需专门验收 |

## 后续验证入口

真实后端用 [LIVE_INTEGRATION.md](LIVE_INTEGRATION.md)，业务检索效果用自己的 development/holdout 题集，部署用 [staging](../deploy/hf/STAGING.md) 与固定 digest。验收分别记录版本、环境、数据、操作结果和未覆盖项。
