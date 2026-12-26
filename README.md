# XRAG

XRAG 帮助人和 Agent 查询自己的文件、数据表和知识库。可以直接搜目录、查表或调用已有的检索服务。需要共享检索范围和固定版本的原文时，再为团队构建轻量索引。查询面向指定的资料和已配置的服务，默认不搜索互联网。

[快速开始](#快速开始) · [接入项目文档](docs/PROJECT_DOCS.md) · [工作台图解](docs/PRODUCT_OPERATIONS.md#工作台检索) · [接入 Agent](docs/API_MCP.md#mcp-连接) · [文档中心](docs/README.md) · [下载 v0.12.3](https://github.com/BlueSkyXN/XRAG/releases/tag/v0.12.3)

**哪些文件提到了 `E203`，应该先查什么？** 演示库里有 2 个文件、3 个命中块。打开[错误码手册第 8–10 行](examples/docs/02-errors.md#e203)，可以看到应先检查日志目录的剩余空间和写入频率。相邻的 `E2030` 则是远程采集服务握手失败。

![工作台搜索 E203，左侧列出两个文件的三个命中块，右侧高亮错误码手册原文](docs/assets/workbench/search.png)

| 你想做什么 | 从哪里开始 |
|---|---|
| 在提交前查自己的笔记或项目文档 | [直接搜索本地目录](#直接查本地目录)，无需启动服务或配置模型 |
| 找 Obsidian 笔记、标签和反向链接 | [用别名定位，用反链追到引用处](docs/NOTES_AND_COUNTS.md#找笔记和反向链接)，需当前源码 |
| 统计有多少张工单，排除归档副本 | [直接筛选本地表](docs/LOCAL_DATA.md)或[按知识库属性分组、按编号去重](docs/NOTES_AND_COUNTS.md#区分文件数业务记录数和分组数)，需当前源码 |
| 让团队查同一版手册 | [接入 Git 仓库](docs/PROJECT_DOCS.md#把已提交的项目文档建成知识库)，筛选文件、构建并核对提交版本 |
| 已有知识库，想直接提问 | [选择外部检索服务](docs/BACKENDS.md)，可在没有本地文档的库中使用。WeKnora 原生检索和 Microsoft GraphRAG 参考服务需使用当前源码 |
| 想把其他系统的资料保存为本地版本 | 添加 [S3 来源](docs/LIFECYCLE_AND_SOURCES.md#s3-兼容来源)或导入 [WeKnora 解析文本](docs/LIFECYCLE_AND_SOURCES.md#weknora-解析文本来源) |
| 查设备通过哪个组件记录日志 | [查关系路径](docs/PRODUCT_OPERATIONS.md#核对设备到日志事件的路径)，逐条核对关系和出处 |
| 让 Agent 找资料、统计和引用 | [按任务选择工具](docs/AGENT_WORKFLOWS.md)，通过 CLI、HTTP 或 MCP 取回证据 |
| 把排查经验留给下一位读者 | [保存有依据的草稿](docs/PRODUCT_OPERATIONS.md#把排查步骤保存为草稿)，复核后发布，再用[同一组问题比较检索效果](docs/PRODUCT_OPERATIONS.md#用同一组问题比较检索效果) |

## 快速开始

### 直接查本地目录

在源码根目录用 Go 1.23+ 编译 Client。已有[发行包](#使用发行包)中的 Client 时，可跳过编译，把下文的 `./bin/xrag` 换成可执行文件路径。

```bash
CGO_ENABLED=0 go build -o ./bin/xrag ./cmd/xrag
```

下面查询仓库自带的示例。查自己的文件时，把 `./examples/docs` 换成本机的资料目录，把 `E203` 换成想找的词。

```bash
./bin/xrag search keyword E203 --local ./examples/docs --kb demo \
  --count-by files --limit 1 --compact --data '{"require_complete":true}'
```

对仓库中的[原始示例](examples/docs/)，预期 `total.value=2`、`matched_chunks=3`、`returned=1`。`--limit 1` 只控制这一页展示几个块。也可以[用自然语言提问](#第一次查询)。

用当前源码还可以试查下面两种资料。第一条命中两份引用网关手册的笔记。第二条按编号统计，三份文件对应两条业务记录。第三条直接查 CSV，需要本机已有 Python 3.11+。

```bash
./bin/xrag search notes --linked-to 'gateway#切换步骤' --local examples/notes
./bin/xrag data aggregate --local examples/notes --group-by fields.team --distinct-by fields.record_id
./bin/xrag data query examples/data-query/issues.csv --group-by team --distinct-by id
```

### 从源码运行

要使用截图里的工作台，还需要 C 编译器、带 FTS5 的 SQLite 开发库、make、Node.js 22 和 npm。在项目根目录执行以下命令。

```bash
make web
bash demo.sh
```

打开[本地工作台](http://127.0.0.1:8765)，用终端显示的 API Key 登录。等 `demo` 库构建完成，在“检索”里选“关键词”，打开“统计文件数”，搜索 `E203`。按 Ctrl+C 停止服务，资料保留。

`make web` 依据锁文件安装前端依赖并生成工作台资源。`demo.sh` 编译两个 Go 程序，首次初始化时将 `examples/docs/` 复制到 `.xrag/sources/demo/`，以后构建读取这份副本。前端改动后要重新运行 `make web` 再编译 Server。遇到首页 503 或示例内容不同，见[常见问题](docs/FAQ.md)。

### 使用发行包

从 [Releases](https://github.com/BlueSkyXN/XRAG/releases) 下载 Linux amd64 完整包，解压后执行 `bash run-linux.sh`。需要带 FTS5 的 libsqlite3，Git 来源还需要 git。GLIBC 要求见[开发与发布](docs/DEVELOPMENT.md)。

纯 Client 包提供 macOS arm64/amd64、Windows amd64、Linux arm64，适合搜索本地目录或连接现有 Server，无需 C 或 SQLite。附件可用同一 Release 的 `SHA256SUMS` 校验。

### 使用 Docker

```bash
docker run -d --name xrag -p 127.0.0.1:8765:8765 \
  -v xrag-data:/data ghcr.io/blueskyxn/xrag:0.12.3
docker exec xrag cat /data/xrag/admin.key
```

上例只向本机开放端口。打开[本地工作台](http://127.0.0.1:8765)，用取得的 Key 登录。首次初始化会导入并构建示例，数据保存在卷的 `/data/xrag`。使用宿主目录挂载时，目录须对容器 UID 1000 可写。

镜像提供版本、`sha-<短SHA>` 与 `main` 标签，没有 `latest`。部署时固定版本或 digest。另见[容器配置](docs/PRODUCT_OPERATIONS.md#启动参数与容器变量)和 [Hugging Face Space 部署](deploy/hf/README.md)。

## 第一次查询

**本地目录**可以直接用自然语言找候选段落。Local 每次检索都会检查目录，能看到已保存但还没提交的修改。通过 MCP 连续查询时，保持同一个 Client 进程可以复用未变化文件的[解析和分词结果](docs/CONNECTIONS.md#serverlocaldirect)。

```bash
./bin/xrag +ask "日志丢失怎么排查" --local ./examples/docs --kb demo
```

**连接工作台使用的 Server** 时，在源码演示服务运行期间另开终端，从项目根目录执行。下例把本机演示库的管理员连接保存为 `team`，供后续教程使用。接入团队或 Agent 时，按[角色与知识库范围](docs/PRODUCT_OPERATIONS.md#页面与角色)单独创建 Key。

```bash
./bin/xrag profile add team --server http://127.0.0.1:8765 \
  --key-file "$PWD/.xrag/admin.key" --kb demo
./bin/xrag search keyword E203 --profile team --count-by files --compact
./bin/xrag +ask "日志丢失怎么排查" --profile team --trace
./bin/xrag files read --path manual/02-errors.md --kb demo --profile team
```

`search keyword` 适合查编号和统计，`+ask` 返回候选资料，`files read` 按路径读取当前发布版。要引用检索时看到的版本，保存结果里的 `ref` 并[按引用回读](docs/RETRIEVAL.md#阅读原文)。

## 选择接入方式

手上只有文件，先用 `local`。需要多人查询、固定版本、权限或增量更新时再启动 Server。已有检索系统时，可以让 Server 只负责选服务、转发问题和回读依据。选择向量数据库、图数据库或外部检索服务前，参考[各自负责哪一步](docs/BACKENDS.md)。

| 入口 | 读取什么 | 适用场景 |
|---|---|---|
| 工作台 | Server 里有权访问的知识库 | 检索、管理来源、审核草稿、评测与运维 |
| Client `local` | 本机 Markdown/TXT 目录 | 只读查阅、检查未提交的改动 |
| Client `data inspect/query/export` | 本机 CSV、JSONL、SQLite、DuckDB 或 Parquet | 查列、筛选、分组去重，按需导出到新目录 |
| Client `server` / HTTP | API Key 有权访问的已发布资料 | 脚本集成、共享知识库与后台任务 |
| Client `direct` | XRAG 写入的 Qdrant/Neo4j 集合 | 已有后端身份，能直接管理[连接与集合权限](docs/CONNECTIONS.md#设置-direct) |
| MCP | stdio 使用 Client，HTTP 连接 Server | [配置 Agent 工具](docs/API_MCP.md#mcp-连接)，按需开放调查或提交草稿 |

**默认无需模型或外部数据库。** Server 可以做关键词检索、原文回读、显式关系查询、固定配方和手工草稿。需要按含义查找时配置 Embedding，调整候选排序时配置 Rerank。生成 Wiki 草稿或委托 Research 调查需要 Chat，[图片描述](docs/IMAGE_DESCRIBE.md)还需要视觉能力。详见[连接与配置](docs/CONNECTIONS.md)。

## 阅读文档

[文档中心](docs/README.md) 按任务、角色和运行方式组织指南。下面是资料进入共享知识库后，读者和维护者最常走的两条路径。

```mermaid
flowchart LR
    A["目录或 Git"] --> B["构建并发布文件版本"]
    B --> C["检索与原文核对"]
    C --> D["草稿或 Wiki"]
    D --> E["审核发布"]
    E --> C
    C --> F["提交反馈"]
    F --> G["同题评测"]
    G --> H["调整资料或配置"]
    H --> B
```

- **资料维护**　[来源与构建](docs/OPERATIONS.md) · [知识生命周期与写回](docs/LIFECYCLE_AND_SOURCES.md) · [调查与配方](docs/RESEARCH.md)
- **部署运维**　[日常管理](docs/PRODUCT_OPERATIONS.md) · [备份恢复](docs/DATA_RECOVERY.md) · [历史维护](docs/HISTORY_MAINTENANCE.md)
- **开发与升级**　[架构图解](docs/ARCHITECTURE.md) · [开发指南](docs/DEVELOPMENT.md) · [功能索引](docs/FEATURE_MATRIX.md) · [更新记录](docs/CHANGELOG.md)

项目处于实验阶段。[当前状态](docs/STATUS.md)列出了验证范围和已知限制。使用 `0.12.0` 起支持的按文件计数、精简响应、批量回读和逐跳取证时，建议同步升级 Client、Server 与工作台。旧服务接入见[兼容说明](docs/API_MCP.md#兼容旧服务)。

## 许可

项目按 [GPL-3.0](LICENSE) 发布，说明见 [LICENSE_NOTICE.md](LICENSE_NOTICE.md)。
