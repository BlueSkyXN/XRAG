# 架构图解

XRAG 由 `xrag-server` 和 `xrag` 两个 Go 程序组成。Server 管理资料、权限与持久任务；Client 根据 profile 访问 Server、本地目录或外部数据库。工作台是内嵌在 Server 中的 React 前端。

## 组件与数据路径

```mermaid
flowchart TB
    Web["工作台"] --> API["HTTP /v1 与会话身份"]
    CLI["Client server 模式"] --> API
    Agent["Agent"] --> MCP["HTTP /mcp 或 Client stdio"]
    MCP --> App["应用操作与权限检查"]
    API --> App
    App --> Core["Core 检索与结果契约"]
    App --> Queue["SQLite 持久任务队列"]
    Queue --> Worker["内置或独立同机 Worker"]
    Worker --> Source["目录 / Git / S3 / WeKnora"]
    Worker --> Parse["解析、分块、字段与关系"]
    Parse --> DB["SQLite 正文、版本、索引与状态"]
    Parse -.-> Model["可选模型服务"]
    Parse -.-> Q["可选 Qdrant"]
    Parse -.-> N["可选 Neo4j"]
    Core --> DB
    Core -.-> Model
    Core -.-> Q
    Core -.-> N
    Local["Client local 模式"] --> Files["本机 MD/TXT 与本地缓存"]
    Direct["Client direct 模式"] --> Q
    Direct --> N
    Direct -.-> Model
```

实线表示主要调用或存取方向，虚线表示按配置启用的外部能力。`local`、`direct` 也复用 Core，但不经过 Server 的权限、发布状态与任务系统。

| 模块 | 职责 | 代码入口 |
|---|---|---|
| Core | 分词、检索组合、图遍历、范围、引用、结果与计数 | [core/](../core/) |
| 协议契约 | 动作名、HTTP/CLI/MCP 映射、输入输出结构 | [contracts/](../contracts/) |
| HTTP / MCP | 认证、授权、管理路由、会话、传输 | [internal/server/](../internal/server/)、[protocols/mcp/](../protocols/mcp/) |
| 构建与任务 | 扫描、解析、模型投影、发布、Wiki、调查 | [internal/build/](../internal/build/)、[research/](../research/) |
| 持久层 | SQLite、版本目录、索引、任务、预算与恢复状态 | [internal/store/](../internal/store/) |
| 适配器 | 模型、专业数据库、解析器、local/direct | [adapters/](../adapters/) |
| CLI / 工作台 | 用户交互与远程调用 | [internal/cli/](../internal/cli/)、[webapp/](../webapp/) |

## 从来源到已发布版本

```mermaid
flowchart LR
    Trigger["手动 / 策略 / Hook"] --> Job["按 KB 排队"]
    Job --> Scan["完整读取来源"]
    Scan --> Diff["对比内容与配置"]
    Diff --> Stage["解析与准备新 edition"]
    Stage --> Projection["准备向量与图产物"]
    Projection --> Ready{"投影就绪？"}
    Ready -->|是| Publish["切换文件 active 指针"]
    Ready -->|失败但允许 optional| Partial["记录缺失投影状态"]
    Partial --> Publish
    Ready -->|必需投影失败| Keep["保留旧发布版本"]
    Publish --> Query["查询新的发布视图"]
    Scan --> Fail["扫描失败：保留该来源旧发布内容"]
```

构建按 KB 互斥执行，来源读取完成后才根据缺席文件执行移除。普通增量与完整构建以文件为发布单位；`vectors_only` 从已发布内容准备新向量后统一提交选定库的结果。配置允许 optional 投影时，正文可在记录缺失投影状态的情况下发布。

外部投影写入先于 SQLite 发布。Server 用 active edition 和范围过滤结果；direct 直接观察后端数据，可能读到 staging 或 retired 内容。因此 direct 凭据与集合使用者需要自己协调访问和保留期。

## 哪些数据存在哪里

| 存储 | 主要内容 |
|---|---|
| SQLite | 原文、文件物化版、块、FTS 索引、向量及其二进制查询副本、关系支撑、知识、任务、配置引用、反馈、评测、预算记录 |
| Qdrant（可选） | XRAG 物理集合中的块正文、向量、词法稀疏向量与元数据；descriptor 标记资料域、模型和集合 |
| Neo4j（可选） | 实体、关系支撑、块标识与出处摘录；完整原文由 SQLite/Qdrant 提供 |
| Server 数据目录 | `xrag.sqlite`、初始 `admin.key`、来源副本/缓存、备份与锁文件等 |
| Client 配置目录 | `client.json` 与按 profile 隔离的查询缓存；默认 `~/.xrag/` |
| Local 进程内存 | 最近一次成功扫描的文档和按需计算的块词频。进程退出后释放 |
| 原来源与配置文件 | 目录、Git、对象存储、外部 JSON、环境变量或密钥文件；需自行保管 |

产品版本、响应 `schema_version` 和磁盘 `store_schema` 分别承担发行、响应格式和磁盘兼容判断。当前值与升级边界见 [状态](STATUS.md)。

## 查询与证据

一次检索会回答三个不同的问题。匹配了多少内容，看 `total`。后续查询可以用哪些成员，看 `handle` 和 `saved_scope`。本页实际交付了什么，看 `items` 和 `data`。三者分开计算，调用方才能在缩短页面或限制每文件条数后，继续引用原始统计。

```mermaid
flowchart TB
    Scope["知识库、范围与过滤条件"] --> Match["检索与排序"]
    Match --> Measure["裁剪前计数"]
    Match --> Select["选择保留的成员"]
    Select --> Handle["范围与成员信息"]
    Select --> Freeze["冻结顺序与版本"]
    Freeze --> Page["读取本页"]
    More["results.page"] --> Page
    Page --> Output["组装本次响应"]
    Page -.-> Evidence["回读关系出处"]
    Evidence --> Output
    Measure --> Output
    Handle --> Output
    Output --> Format["完整或精简输出"]
```

| 决策 | 行为与原因 | 实现入口 |
|---|---|---|
| 何时复核编号边界 | Server 严格关键词检索先核对候选所属的文件版本，`within` 续查先核对块是否在已选范围内。仅对范围内的候选复核完整词元，遇到可能是 Markdown 强调的尾下划线时再查块正文 | [索引查询](../internal/store/indexed.go) · [范围内查询](../internal/store/store.go) |
| 如何按文件计数 | Server 索引按匹配文件版去重。若候选窗口提前装满，另在相同条件下统计全部匹配。Local 和范围内查询在裁剪前按知识库及文件版去重。计数无需遍历客户端页面 | [索引查询](../internal/store/indexed.go) · [通用查询](../core/engine.go) |
| 如何保留可用范围 | `total.scope` 描述本次统计域。`saved_scope` 使用实际保存的成员和单位。每文件上限裁掉块后，续查范围降为候选集合，避免下一次查询把未保留的同文件内容算进去 | [范围分类](../core/scope.go) |
| 何时自动补查 | `+ask` 在首轮候选上判断是否补查编号或补读同版本邻近块，最多一步。部分块范围不向外补读。处理原因和措施时分别检查缺口，新增整块和所需行窗口均要满足额外字符预算 | [调度器](../core/scheduler.go) |
| 何时读取关系出处 | 查询先固定支撑引用，取页时再按知识库、版本和块去重。每条边通过页内索引指向共用的原文。批量回读按输入位置报告错误，Server 在交付前还会核对撤回记录 | [批量回读与图证据](../core/reads.go) |
| 何时精简输出 | 交付时才移除冗余字段。Server 先记录诊断摘要，缓存保留原结果以支持下次完整翻页。MCP 工具展示和调用复用可用性检查，单次调用无需组装整份工具清单 | [响应处理](../core/output.go) · [Server](../internal/server/server.go) · [MCP](../protocols/mcp/mcp.go) |

存储层的 `View.Compact` 控制何时加载正文。请求参数 `compact` 控制客户端看到哪些字段。前者减少查询时装入的正文，后者减少传入客户端的内容。详见[检索参数](RETRIEVAL.md#查询选项)和[评测口径](DEVELOPMENT.md#agent-工具开销与任务对照)。

## 固定引用与生命周期

```mermaid
flowchart LR
    Old["文件版 A"] --> Ref["已签发 ref 指向 A"]
    Old --> Update["普通更新"]
    Update --> New["文件版 B 成为 active"]
    Ref --> History["继续读取保留的 A"]
    Old --> Withdraw["明确撤回"]
    Withdraw --> Block["旧引用与相关派生内容停止返回"]
    History --> Retain["检查保留期与引用持有者"]
    Retain --> GC["满足条件后显式清理"]
    GC --> Gone["已清理引用返回 REF_GONE"]
```

Server 的原文 `ref` 固定资料域、KB、路径及物化版或块身份。`path` 阅读选择当前发布文件，`ref` 阅读选择签发时版本。结果分页缓存保存有序身份，后续页按原版本补取正文。统计、路径等结果引用指向结构化结果，图关系的原文依据另见 `support_refs`。

知识修订、反馈、题集、有效结果与任务等会持有引用，影响可清理版本。明确撤回优先于历史保留：数据仍在备份或历史存储里，也不能继续通过应用读取已撤回内容。详细操作见 [检索](RETRIEVAL.md)、[恢复](DATA_RECOVERY.md) 和 [维护](HISTORY_MAINTENANCE.md)。

## 运行边界

每个数据目录只运行一个 API Server，可以使用内置 Worker 或独立的同机 Worker。进程通过 SQLite 任务与本机锁/租约协调；当前没有多机共享 SQLite、分布式 direct 读租约或跨数据库原子事务。

模型、Qdrant、Neo4j 和外部来源均按配置接入。配置加载本身不下载服务或发起模型调用；构建、查询、Wiki、Research 等具体操作才使用相关能力。真实外部服务的验证范围集中在 [STATUS.md](STATUS.md)。
