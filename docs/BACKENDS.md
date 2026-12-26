# 已有资料时，选择哪种接入方式

想查一份手册，先看它现在放在哪里，以及结果要跟随哪个版本。下面的 WeKnora 原生查询、GraphRAG 参考服务、指定服务和 pgvector 绑定需要[从当前源码构建](DEVELOPMENT.md#环境与构建)。已有 `v0.12.3` 发行包可以直接用本地目录、来源导入和 XRAG peer。

| 现状 | 怎么接 | 谁负责更新 | 能回读什么 |
|---|---|---|---|
| 手上有 MD 或 TXT | Client 用 `--local` 查目录 | 文件作者 | 本地文件或块 |
| 团队要查同一版资料 | Server 添加[来源](LIFECYCLE_AND_SOURCES.md)，构建后发布 | XRAG 维护者控制构建和撤回 | 固定的文件版和块 |
| WeKnora 已经解析完附件，希望在 XRAG 保留一版 | [导入解析文本](LIFECYCLE_AND_SOURCES.md#weknora-解析文本来源) | WeKnora 负责解析，XRAG 重新构建时刷新 | XRAG 发布的文本，原附件留在上游 |
| 希望直接使用 WeKnora 自己的排序 | [WeKnora 原生混合检索](WEKNORA.md) | WeKnora 管理文档、解析与索引 | 核对上游文档和分块修订后返回内容 |
| 已有 Microsoft GraphRAG 索引，要归纳多份资料 | [连接 Global Search 参考服务](GRAPHRAG.md) | 上游建图、生成社区报告，换版后重启参考服务 | 生成综述和候选原文分列，按报告关联核实 |
| 另一个团队运行了 XRAG | 登记 [XRAG peer 配置](../examples/kb-external.json)，省略 `kind` | 对方的 XRAG Server | 上游返回的原始引用 |

## 什么时候才需要数据库

单机检索可以直接使用内置 SQLite。配置 Embedding 后，XRAG 可以在本地做余弦排序。以下后端改变的是某一步怎样检索，资料仍由原来的维护者发布。

- [Qdrant](CONNECTIONS.md#qdrant-与-neo4j) 保存 XRAG 构建的向量和词法投影。Server 按文件版选择物理集合。Client 的 `direct` 模式也可以读取符合 XRAG 布局的集合。
- [pgvector](PGVECTOR.md) 用于 Server 的精确向量查询。先预览并同步指定库已发布的向量，再通过本地 libpq service 查询。镜像缺少候选时，对相应模型分组在 SQLite 重算。不会自动扫描其他业务表。
- [Neo4j](CONNECTIONS.md#qdrant-与-neo4j) 保存显式关系及出处，适合查“设备通过哪个组件记录日志”。要问“这些项目反复出现什么故障”，可以另接 GraphRAG 的社区报告和 Global Search。

## 发现和选择外部服务

示例中的 `team` 是 [Server 连接](../README.md#第一次查询)。先确认自己有权把问题发到目标服务。Server 用管理员配置的上游身份执行请求，配置时要核对两个系统的可见范围。没有本地文件的库也能作为外部查询入口。

```bash
./bin/xrag kb discover --profile team --kb demo
```

查看 `data.by_kb.demo`。其中 `documents`、`chunks` 和 `published_sources` 统计已发布的本地资料，`external_providers` 只列启用的服务 ID 和类型。发现操作不联系上游。查到 `wk` 后，任选一种方式执行。

```bash
# 只查 wk
./bin/xrag search external K721 --profile team --kb demo --data '{"external_providers":["wk"]}'

# 同时查本库与 wk
./bin/xrag +ask 'K721 是什么错误？' --profile team --kb demo --data '{"external":true,"external_providers":["wk"]}'

# 将 REF 换成检索结果的单条 ref
./bin/xrag files read --profile team --kb demo --ref REF
```

普通 `+ask` 默认不调用登记的外部检索服务。已配置的 Embedding 等模型仍按各自的开关执行。启用外部检索后，省略 `external_providers` 会查询所选库下的所有启用服务。指定时传 1–32 个不同的 ID；未知、已停用或跨库绑定冲突会中止本次请求。WeKnora 和 GraphRAG 参考服务不接受 XRAG 字段筛选。本地范围句柄不能发给外部服务。

工作台可选择“查询外部服务”，也可在组合检索时打开“同时查外部”。HTTP 的 `/v1/search/external`、`/v1/ask` 和 MCP 的 `search_external`、`ask` 使用同一组请求字段。MCP 工具范围见[接入说明](API_MCP.md)。

## 用三份小文件做对照

[合成样例](../examples/retrieval-lab/)包含两条近似编号和一张复盘单。在项目根目录运行以下命令，无需启动服务或下载模型。

```bash
./bin/xrag search keyword K721 --local ./examples/retrieval-lab --kb demo --count-by files
./bin/xrag +ask 'K721 是什么错误？' --local ./examples/retrieval-lab --kb demo --trace
```

第一条应计入 `01-queue.md` 和 `03-review.md`，排除只出现 `K7210` 的文件。第二条应优先找到 `K721` 的定义。还可以查“复盘 K721 和 K7210 时要保留哪些数据”，核对复盘单中的首次告警时间、队列峰值和时钟偏差。

对照其他引擎时，请向各自的建库入口提供同样的三份正文，等每条路线发布完成再发相同的问题。先核对文档覆盖及版本，再记录首条是否命中、原文能否打开和查询耗时。用 `strategy.by_kb.<库>.routes[].vector_backends` 确认实际向量后端，`pgvector_stale_sqlite_exact` 表示本次用了 SQLite 补查。不要直接比较不同引擎的分数，也不要把生成综述计作原文命中。
