# 常见问题

[启动与版本](#启动与版本) · [资料与更新](#资料与更新) · [检索与原文](#检索与原文) · [模型与接入](#模型与接入) · [文档中心](README.md)

## 启动与版本

### 首页返回 503，为什么命令行还能查询？

先看 `/healthz` 返回的版本和构建提交。如果服务在线，但首页提示缺少工作台资源，在源码根目录运行 `make web`，再用 `bash demo.sh` 重新编译并启动。已运行的演示进程先用 Ctrl+C 停止。自行拆分部署时，还要检查是否设置了 `--web=false`。见[环境与构建](DEVELOPMENT.md#环境与构建)。

### 找不到“统计文件数”或“附上逐跳原文”

先确认当前使用的是“关键词”检索或关系“路径”查询。对照工作台显示的版本、`/healthz` 和 `./bin/xrag version`。使用 `0.12.0` 起支持的参数时同步更新 Client、Server 和内嵌工作台，随后重新打开页面或重连 MCP。暂时只能使用旧版服务时，按[兼容说明](API_MCP.md#兼容旧服务)先保存命中范围，再统计文件。

### 构建或调查一直在排队

在“任务”中查看任务 ID、状态和同库的在途任务。`--workers off` 只让 Server 受理任务，需要另外运行指向同一数据目录的 Worker。`--wait` 超时后先查看原任务，避免重复提交。见[分开运行组件](PRODUCT_OPERATIONS.md#分开运行组件)和[任务状态](RESEARCH.md#任务状态流)。

## 资料与更新

### 文件已经改了，为什么还看到旧内容？

| 你使用的入口 | 先核对 | 下一步 |
|---|---|---|
| `--local` | 命令里的目录、当前文件内容和筛选条件 | 保存文件后重新搜索，使用新结果里的引用 |
| `demo.sh` 默认示例库 | 首次导入的副本 `.xrag/sources/demo/` | 修改这份副本后重新构建，或直接用 Local 查 `examples/docs/` |
| Server 的目录来源 | Worker 能否看到修改后的文件 | 检查来源是否停用、文件是否被排除，再看增量构建的文件结果 |
| Server 的 Git 来源 | 目标分支、标签或 SHA，以及构建返回的 `result.source_revisions` | 确认服务端副本已有目标提交，再运行增量构建 |
| 先前保存的 `ref` | `data.freshness` 和 `edition_id` | 要看当前发布版，改用同一知识库下的 `--path` 读取 |

在“资料与来源”中先确认文件是否已经发布。构建出错时可能仍可查询旧版。具体步骤见[项目文档接入](PROJECT_DOCS.md)和[构建模式](OPERATIONS.md#构建模式)。

### 本机能读到文件，服务端却提示路径不存在

登记来源的 `root` 由 Server 和 Worker 读取。容器运行时请挂载资料目录，并使用容器内可见的路径。只想传几份文件，可在“资料与来源”直接上传。检索已发布的文件时，按 `files tree` 返回的库内路径读取，包含来源的挂载前缀。见[准备资料](OPERATIONS.md#准备资料)。

### 能直接导入 PDF、Word 或图片吗？

普通目录和 Git 来源读取 `.md`、`.markdown` 和 `.txt`。先把其他文件转换为这些文本格式，或接入已有的 [WeKnora 解析文本](LIFECYCLE_AND_SOURCES.md#weknora-解析文本来源)。[图片描述](IMAGE_DESCRIBE.md)会把指定图片发给支持视觉的 Chat 模型，返回的描述需要另行整理入库。

## 检索与原文

### 两个文件、三个块、本页一条，到底看哪个数字？

用 `--count-by files` 查询时，`total.value` 是去重后的命中文件版本数，`matched_chunks` 是匹配的文本块数，`returned` 是本页条目数。继续查询前看 `saved_scope.unit`、`members` 和 `basis`。示例与裁剪前后的对照见[数文件并保留匹配原文](RETRIEVAL.md#数文件并保留匹配原文)。

### 为什么批量回读显示 returned 为 0？

批量回读把正文放在 `data.reads`。逐项看 `status`，`ok` 可直接使用，`truncated` 可按 `next_offset` 续读，`budget_exhausted` 可拆到下一批，`error` 则检查该项错误码。见[一次读取多份原文](RETRIEVAL.md#一次读取多份原文)。

### 搜不到资料，或者原来的引用打不开

1. 用 `kb discover` 核对身份可见的库，用 `files tree` 检查文件和挂载路径。工作台里确认当前范围和筛选条件。若要扩大范围，先确认这次问题允许跨出原范围。
2. 查编号时使用资料中的实际写法。只拿到近似候选时，回读原文再做统计。见[关键词与问句的差异](RETRIEVAL.md#keyword-与-ask-的词法差异)。
3. Local 文件变化后如果返回 `SCOPE_CHANGED`，重新检索。Server 返回 `REF_GONE` 时，检查原版本是否已被清理。新版本可作为新证据，引用时标明变化。见[核对引用版本](AGENT_WORKFLOWS.md#核对引用版本)。

## 模型与接入

### 没有配置模型，哪些操作可以先试？

可以先[搜索手册和核对关系](PRODUCT_OPERATIONS.md#工作台检索)、[运行固定配方](PRODUCT_OPERATIONS.md#用固定配方重复检索和阅读)、手工保存草稿。`+ask` 可以返回候选段落。需要语义查询时配置 Embedding 并构建向量，需要自动生成 Wiki 或委托调查时配置 Chat。见[模型服务](CONNECTIONS.md#模型服务)。

### 工作台能登录，为什么 MCP 没权限或缺少工具？

HTTP MCP 使用 Bearer 身份。stdio 使用启动命令指定的 profile 或本地目录。先核对启动参数、Key 的角色和 KB 范围，再查看 `tools/list`。调查需启用 `research` 工具组，提交草稿和反馈需启用 `write` 并拥有对应权限。语义工具还取决于默认库的配置。见 [MCP 连接](API_MCP.md#mcp-连接)。

[返回文档中心](README.md) · [当前版本与已知问题](STATUS.md)
