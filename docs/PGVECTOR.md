# 用 pgvector 做语义检索

已有 PostgreSQL 和 pgvector 的团队可以让 XRAG Server 在指定知识库上用数据库计算余弦相似度。SQLite 继续管理原文、发布版本、访问范围和引用，pgvector 只保存向量和定位它们的标识。未绑定的库沿用原有查询方式。使用本分支的[源码构建 Server](DEVELOPMENT.md#环境与构建)，v0.12.3 发行包没有这些命令。

## 准备向量表

1. 给目标知识库[配置 Embedding](CONNECTIONS.md)，完成构建，先用 `search semantic` 确认能检索到已发布的资料。
2. 在专用 PostgreSQL 数据库中，确认已在 `public` 下安装 vector 扩展。由数据库管理员执行一次[建表脚本](../examples/pgvector.sql)。脚本使用新的 `xrag` schema，已有同名对象时先核对用途。
3. 给检索角色授予 `xrag` 的 `USAGE` 和 `xrag.vector_chunk` 的 `SELECT`。同步角色还需表上的 `INSERT`、`DELETE` 以及完整目标范围的读取权限。两者都需要使用 `public` 下的向量类型和运算符。
4. 在运行相应命令的机器上提供 `psql`。用 [libpq service](https://www.postgresql.org/docs/current/libpq-pgservice.html) 分别配置只读的 `vector_reader` 和可写的 `vector_writer`，指向同一数据库。使用本机凭据文件等非交互方式认证。启动参数只接受 service 名称，不接受连接串。按原文的敏感级别管理向量及其备份。

## 同步已发布的向量

以下命令使用已有的 `demo` 库。先预览，核对 `origin_id`（资料域）、`kb`、`documents` 和 `vectors`。预览检查本地发布视图中的向量与容量，不连接 PostgreSQL。

```bash
./bin/xrag-server pgvector-sync --data .xrag --pgvector demo=vector_writer
```

**确认后会替换该资料域和知识库的全部向量。** 如果预览中 `vectors=0`，确认后会清空该绑定。确认命令会重新读取当时的发布视图，在一个数据库事务内删除旧行、导入新行并校验行数。单次传输上限为 128 MiB。

```bash
./bin/xrag-server pgvector-sync --data .xrag --pgvector demo=vector_writer --confirm
```

同步可在 Server 运行期间执行。重新构建、更换模型或撤回文件后要再次同步。同步期间若又有发布，按最新视图重跑。连接中断或未收到确认结果时，先核对数据库中的实际行数和版本。SQLite 备份、离线清理和向量代际回收均不管理这张表，停用前需另行安排清理。

## 启用并核对查询路线

在启动 Server 和独立 Worker 时加 `--pgvector KB=SERVICE`。多个库可重复传入，每个库一项。示例使用只读身份。

```bash
./bin/xrag-server serve --data .xrag --pgvector demo=vector_reader
```

另开终端，使用指向该 Server 的 [profile](CONNECTIONS.md) 查询。

```bash
./bin/xrag search semantic '日志写入失败' --profile team --kb demo --trace
```

在 `strategy.by_kb.demo.routes` 中找到 `route=semantic`。先读 `status`，成功时再看 `vector_backends`。每个库按模型代际分组查询，因此一个库可以出现多条实际使用的路径。历史记录可用 `./bin/xrag trace show QUERY_ID --profile team` 回看。

| `vector_backends` 中的值 | 实际执行方式 |
|---|---|
| `pgvector_exact` | 在已授权的文件版和块范围内做精确余弦排序，每个模型分组最多保留 200 个候选 |
| `pgvector_stale_sqlite_exact` | 镜像未覆盖该组的完整候选范围，复用同一个查询向量，在 SQLite 重算整组。刚发布的文件和固定的历史版本都可能触发 |
| `sqlite_exact` | 直接在 SQLite 存储的向量上做精确扫描 |
| `snapshot_exact` | 在已经加载的完整视图中做内存精确计算 |
| `qdrant` | 按发布时保存的集合绑定查询 Qdrant |

启用 pgvector 后，成功路线的 `reason` 也会显示 `pgvector_exact` 或 `pgvector_stale_sqlite_exact`。只要有一组回退，就显示后者。缺行以外的连接、权限或响应格式错误，以及重复、越界的候选 ID，都会使语义路线失败。直接语义检索会报错，`+ask` 仍可返回其他路线的结果，并通过 `coverage.execution_partial` 和失败路线的 `code` 说明缺口。

每次查询按分组启动 `psql` 并建立连接，不使用 HNSW 或 IVFFlat。pgvector 的单精度存储可能改变近似同分候选的顺序。开关只影响语义读取，已有 Qdrant 投影仍按原配置发布。移除开关并重启即可恢复原查询方式。

[返回文档中心](README.md) · [检索与引用](RETRIEVAL.md)
