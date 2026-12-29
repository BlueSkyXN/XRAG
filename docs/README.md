# XRAG 文档中心

[项目首页](../README.md) · [快速开始](../README.md#快速开始) · [工作台图解](PRODUCT_OPERATIONS.md#工作台检索) · [常见问题](FAQ.md) · [功能索引](FEATURE_MATRIX.md) · [版本与限制](STATUS.md)

第一次接触 XRAG，可以从下面任意一个任务开始。三个例子都能在没有模型和外部数据库的环境中完成。已发布的 `0.12.3` 与当前源码的差异见[版本说明](STATUS.md)。

## 试用检索与取证

| 从一个问题开始 | 跟着做 | 完成后可以核对 |
|---|---|---|
| 哪些手册提到了 `E203`？ | [启动演示库](../README.md#从源码运行) → [统计文件](PRODUCT_OPERATIONS.md#统计提到-e203-的文件) → [查看原文](RETRIEVAL.md#阅读原文) | 2 个文件、3 个命中块，以及错误码的具体含义 |
| 设备A通过哪个组件记录日志？ | [工作台查看路径](PRODUCT_OPERATIONS.md#核对设备到日志事件的路径)或[用 Agent 逐跳取证](AGENT_WORKFLOWS.md#逐跳核对关系) | “设备A 使用 组件B”和“组件B 记录 日志事件”的两段出处 |
| 怎么让团队查到同一版项目手册？ | [先查本地文档](PROJECT_DOCS.md#在提交前搜索本地文档) → [接入 Git](PROJECT_DOCS.md#把已提交的项目文档建成知识库) → [检查后续更新](OPERATIONS.md#持续更新) | Git 提交、已发布文件树，以及指南在库内的实际路径 |

## 按任务找文档

### 查资料和接入 Agent

| 任务 | 阅读入口 |
|---|---|
| 选择关键词、自然语言或语义查询 | [按问题选择动作](RETRIEVAL.md#按问题选择动作) · [让 ask 自动补查一次](RETRIEVAL.md#让-ask-自动补查一次) |
| 查 Obsidian、反向链接或重复工单 | [查笔记和统计业务编号](NOTES_AND_COUNTS.md) · [查本地数据表并导出](LOCAL_DATA.md) |
| 已有其他知识库或索引，决定是否还要建库 | [选择接入方式](BACKENDS.md) · [WeKnora 原生查询](WEKNORA.md) · [Microsoft GraphRAG](GRAPHRAG.md) · [pgvector](PGVECTOR.md) |
| 筛选范围、统计、翻页、批量回读和引用 | [检索指南](RETRIEVAL.md) · [Agent 检索实战](AGENT_WORKFLOWS.md) |
| 把资料交给脚本或 Agent | [三种 Client 模式](CONNECTIONS.md#serverlocaldirect) · [HTTP、CLI 与 MCP](API_MCP.md) · [Agent 检索技能](../skills/xrag-retrieval/SKILL.md) |
| 重复执行固定步骤或让模型调查 | [工作台运行配方](PRODUCT_OPERATIONS.md#用固定配方重复检索和阅读) · [Research、Recipe 与检查点](RESEARCH.md) |
| 让视觉模型描述一张或多张图片 | [图片描述的输入、限制与用量](IMAGE_DESCRIBE.md) |

### 建库、发布与评测

| 任务 | 阅读入口 |
|---|---|
| 把笔记、项目 README 和 docs 变成检索资料 | [项目文档接入教程](PROJECT_DOCS.md) · [上传、目录和 Git 来源](OPERATIONS.md) |
| 接入其他资料系统或调整解析 | [S3 兼容来源](LIFECYCLE_AND_SOURCES.md#s3-兼容来源) · [WeKnora](LIFECYCLE_AND_SOURCES.md#weknora-解析文本来源) · [文档处理与图抽取](LIFECYCLE_AND_SOURCES.md#文档处理与图抽取) |
| 把检索依据整理成团队知识 | [手工保存案例](PRODUCT_OPERATIONS.md#把排查步骤保存为草稿) · [生成 Wiki 草稿](LIFECYCLE_AND_SOURCES.md#wiki-生成与再生成) · [审核、发布和写回](LIFECYCLE_AND_SOURCES.md) |
| 判断调整后的结果有没有变好 | [工作台比较策略](PRODUCT_OPERATIONS.md#用同一组问题比较检索效果) · [处理反馈](PRODUCT_OPERATIONS.md#反馈处理) · [整理成评测题集](OPERATIONS.md#同题比较与反馈) |

### 部署、运行和开发

| 任务 | 阅读入口 |
|---|---|
| 管理用户能访问的库和操作 | [页面与角色](PRODUCT_OPERATIONS.md#页面与角色) · [登录与 Key](PRODUCT_OPERATIONS.md#登录与-key) |
| 配置模型、调用预算、Qdrant 或 Neo4j | [连接与配置](CONNECTIONS.md) · [配置与预算](PRODUCT_OPERATIONS.md#配置与预算) · [真实后端联调](LIVE_INTEGRATION.md) |
| 运行 Server、Worker 或容器 | [日常管理](PRODUCT_OPERATIONS.md) · [Hugging Face Space](../deploy/hf/README.md) · [预发布验证与回退](../deploy/hf/STAGING.md) |
| 保护资料、恢复数据或控制存储占用 | [备份与恢复](DATA_RECOVERY.md) · [缓存、历史版本与集合维护](HISTORY_MAINTENANCE.md) |
| 理解组件，编译、测试和打包 | [架构图解](ARCHITECTURE.md) · [开发与发布](DEVELOPMENT.md) · [Agent 工具开销与任务对照](DEVELOPMENT.md#agent-工具开销与任务对照) |
| 查询能力、升级变化与已知限制 | [功能索引](FEATURE_MATRIX.md) · [当前状态](STATUS.md) · [更新记录](CHANGELOG.md) · [兼容旧服务](API_MCP.md#兼容旧服务) |

### 按工作台角色开始

- **Reader**　[查手册](PRODUCT_OPERATIONS.md#工作台检索)、[核对引用版本](AGENT_WORKFLOWS.md#核对引用版本)，或在可见库[提交调查](RESEARCH.md#提交与查看)。
- **Contributor**　[收集依据并提交草稿](PRODUCT_OPERATIONS.md#把排查步骤保存为草稿)，遇到错误或过时内容时提交反馈。
- **Maintainer**　[更新资料](OPERATIONS.md#构建模式)、[审核发布](LIFECYCLE_AND_SOURCES.md#从依据到发布)，用题集跟踪检索效果。
- **Admin**　[管理访问凭据](PRODUCT_OPERATIONS.md#登录与-key)、配置模型，制定[备份](DATA_RECOVERY.md#选择备份范围)与[维护计划](HISTORY_MAINTENANCE.md#自动计划与记录轮转)。

## 示例和契约

- [默认演示库](../examples/docs/) 包含错误码、设备、组件和日志事件。`demo.sh` 导入后，Server 的文件路径带 `manual/` 前缀。Local 使用相对于读取目录的路径。
- [检索评测语料](../examples/route-eval/docs/) 单独存放原因与处理分段、编号变体和统计等样本。复现实验时按示例指定目录。
- [动作注册表](../contracts/registry.json) 对应 CLI 命令、HTTP 路径与 MCP 工具名。请求结构见[动作 Schema](../contracts/actions/)，其他管理操作见[管理契约说明](../contracts/management/README.md)。

使用 JSON 模板时，按实际环境替换修订号、ID、路径和服务地址。模型等服务的凭据使用执行端可解析的 `env:` 或 `file:` 引用。参数约束以请求 Schema 和 Go 处理器为准。

## 图解阅读

[五个工作台操作示例](PRODUCT_OPERATIONS.md#工作台检索)配有截图。要了解操作背后的流程，可查看[构建发布](ARCHITECTURE.md#从来源到已发布版本)、[查询与证据](ARCHITECTURE.md#查询与证据)、[调查任务](RESEARCH.md#任务状态流)或[恢复到新目录](DATA_RECOVERY.md#恢复到新目录)。流程图采用 Markdown 的 Mermaid 代码块，图旁保留文字说明。

## 历史材料

[实现阶段索引](COMPLETION.md)保留 M1–M6 与当前模块的对应关系。以下记录按当时版本阅读，现行操作请使用上面的专题指南。

| 材料 | 历史主题 |
|---|---|
| [Demo.5](DEMO5_OPERATIONS.md) | 按库配置、字段、图、知识依据与写回 |
| [Demo.6](DEMO6_OPERATIONS.md) | 索引读取、维护、反馈形成题集 |
| [Demo.7](DEMO7_OPERATIONS.md) | 元数据查询、退休集合、原生 Git Hook |
| [Demo.8](DEMO8_OPERATIONS.md) | direct、在线内容清理、投影恢复、调查 |
| [Demo.9](DEMO9_OPERATIONS.md) | MCP 传输、OAuth、检查点与任务状态 |
| [Demo.6 资源实验](RESOURCE_PROBE.md) · [Demo.7 资源实验](RESOURCE_PROBE7.md) | 特定合成样本的资源观测 |
| [早期历史目录](history/README.md) | Demo.1–Demo.3 的说明和报告 |

`checks/` 和 `local/` 为忽略目录，历史文字中的这些路径指原执行环境产物，下载源码后通常不可用。可复查的当前验证入口与公开 CI 链接见 [STATUS.md](STATUS.md)。
