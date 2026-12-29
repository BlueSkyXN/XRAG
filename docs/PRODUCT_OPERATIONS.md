# 工作台与日常管理

工作台位于 Server 的 `/`，导航按角色和知识库范围显示。按[快速开始](../README.md#快速开始)启动 `demo` 演示库后，可以跟着下面五个例子操作。截图来自 `0.12.1` 工作台，使用[合成资料](../examples/docs/)，无需配置模型。

[统计文件](#统计提到-e203-的文件) · [核对关系](#核对设备到日志事件的路径) · [运行配方](#用固定配方重复检索和阅读) · [保存草稿](#把排查步骤保存为草稿) · [比较效果](#用同一组问题比较检索效果)

## 页面与角色

| 分组 | 页面 | 用途 |
|---|---|---|
| 查找 | 检索、关系、调查 | 候选资料、原文、图与多步任务 |
| 建设 | 资料与来源、任务 | 来源、构建、发布文件和后台任务 |
| 沉淀 | 知识与 Wiki、反馈 | 草稿、发布、写回和反馈处理 |
| 评估 | 评测 | 题集、策略比较与查询诊断 |
| 系统 | 概览、接入、设置 | 当前规模、Key/CLI/MCP、模型和维护 |

`⌘K` / Ctrl+K 打开命令面板。检索结果可展开执行过程、路线、完整性和等价调用；原文按引用的文件版展示。页面可见性之外，Server 还会检查每个操作的权限。

| 角色 | 主要权限 |
|---|---|
| Reader | 可见 KB 的检索、阅读与调查任务 |
| Contributor | Reader，加草稿与反馈提交 |
| Maintainer | Contributor，加来源、构建、知识发布、评测与资料导出 |
| Admin | 全工作空间管理，包括 Key、服务配置、备份和维护 |

普通角色绑定非空 KB 集合，Admin 为全局身份。API Key 是应用身份；容器密码入口提供管理员登录，不包含多用户密码目录、邀请或组织树。

## 工作台检索

用能读取 `demo` 的身份登录。若结果与示例不同，先确认构建已完成，并检查当前知识库、范围和筛选条件。

### 统计提到 E203 的文件

1. 在“检索”页打开输入框左侧的动作菜单，选择“关键词”。
2. 打开“统计文件数”，输入 `E203` 并检索。默认资料显示“2 个文件，命中 3 块”。列表按原文块展示，同一文件可以出现多次。
3. 选择一条结果，在检查器查看原文。切换到“调用”可以复制这次检索的 CLI、HTTP 或 MCP 写法。CLI 中包含 `--count-by files`。
4. 需要在本次命中里继续找资料时，点击“在此范围内继续查”。先看范围旁的单位和数量。本例只在 3 个块里继续查。若标成“候选范围”，统计结论也应注明这一限制。

![检索页显示 E203 的文件数和命中块数，右侧检查器高亮手册第 8–10 行](assets/workbench/search.png)

为什么第二条标题是 `E2030`？打开[原文](../examples/docs/02-errors.md)就能看到，这一段特意写出了 `E203` 来区分两种错误。统计“提到 E203 的文件”和整理“E203 的处理办法”时，应分别看文件数和具体段落。

### 查询已经建好的外部服务

如果管理员已[登记外部检索服务](CONNECTIONS.md#插件与外部检索)，即使当前知识库还没有本地文件，也能在检索页选择“查询外部服务”。有多个服务时，可以选一个目标或查询全部。先核对输入框下方将接收问题的服务名称，再提交检索。要一起查本库和外部服务，选择组合检索并打开“同时查外部”。保留本库范围时请关闭外部检索。

结果旁会显示外部服务名称。点击结果按原连接回读。标有“模型综述”的内容可用来找线索，引用前请核对候选原文。外部结果的有效期取决于上游及本次查询缓存。需要长期保存时，请在有权限的前提下将原文作为资料来源发布到本库。

### 核对设备到日志事件的路径

1. 进入“关系”页。若沿用了上一步的 `E203` 范围，先点击“清除范围”，让这次查询覆盖整个演示库。
2. 选择“路径”，起点填“设备A”，终点填“日志事件”，方向选“沿实际方向”，最多跳数填 `2`。
3. 勾选“附上逐跳原文”并查询。两条关系分别为“设备A 使用 组件B”和“组件B 记录 日志事件”。
4. 点击任意一条关系下的摘录，在原文抽屉中核对高亮位置。两段摘录都出自 `manual/04-F2.md`。若显示“部分内容”或未附原文，可点击相应的“读取出处”。

![关系图显示设备A通过组件B记录日志事件，下方按两段关系分别列出原文](assets/workbench/graph.png)

若只有检索结果而没有这些选项，请核对工作台资源和 Server 是否都已升级到 `0.12.0` 或更高版本。仅重新编译 Go 程序不会更新已生成的前端资源。逐项读取状态和字符预算见[检索指南](RETRIEVAL.md#按关系核对出处)。

### 用固定配方重复检索和阅读

Reader 可以把经常重复的查找步骤交给 Server 执行。这个例子使用[随仓库提供的配方](../examples/recipe-run.json)，先查关键词，再读第一条命中的原文。

1. 在“调查”中选“固定配方”，输入 `E203`，保留默认的 `keyword-then-read` 配方，点击“提交任务”。
2. 任务成功后，展开“实际步骤与原始结果”，核对 `search.keyword` 和 `files.read` 两步。停止原因应为 `recipe_completed`。
3. 在“类型化依据”里，`e1` 是统计结果 `3 chunks`，`e2` 是读到的文本块。点击“读取依据”核实内容。

![固定配方的输入、执行状态、停止原因，以及一条聚合依据和一条原文依据](assets/workbench/recipe.png)

固定配方返回执行结果和依据。要让模型根据证据决定下一步并撰写结论，配置 Chat 后使用[委托调查](RESEARCH.md)。

### 把排查步骤保存为草稿

Contributor 可以把检索结果整理成案例。下面的操作会在 `demo` 中保存一条草稿。

1. 回到“检索”，打开 `manual/02-errors.md` 中的 `E203` 段，点击“用作草稿依据”。
2. 进入“知识与 Wiki”，选择“新建草稿”。检查“检索时收集的依据”中只有需要引用的段落，再点“全部填入”。
3. 类型选“案例”，标题填“E203 日志写入队列已满的排查方法”。正文按顺序写出检查剩余空间、核对写入频率两步。把适用情境写为“Alpha 1.2，日志出现 E203”，在不适用条件中注明“E2030 远程采集服务握手失败”。
4. 点击“保存草稿”，在条目列表核对“草稿”标记和依据版本。需要供其他人检索时，交由 Maintainer [复核并发布指定修订](LIFECYCLE_AND_SOURCES.md#从依据到发布)。

![案例草稿记录了排查步骤、适用和不适用条件，以及错误码手册的原文引用](assets/workbench/knowledge.png)

### 用同一组问题比较检索效果

Maintainer 可以用同一份题集比较策略。先在演示库中熟悉报告，再换成团队实际遇到的问题。

1. 进入“评测”里的“对比”，点“载入合成样例”，确认题集为“Demo 合成资料回归”，共 5 题。
2. 选择“关键词”“组合检索”“组合＋图”，将“比较前 K 项”设为 `5`，点击“运行对比”。
3. 任务成功后点“查看报告”。先看“错误 / 题数”和“命中差异”，再展开具体题目，检查目标文件排在第几位，以及预期无结果的题是否返回了无关资料。

![合成题集与三种检索策略的同题比较报告，包含命中率、召回率、排名和逐题结果](assets/workbench/evaluation.png)

图中三种策略在这 5 道合成题上都命中预期结果。演示库未配置 Embedding，组合检索使用关键词。评估自己的资料时，先把[实际反馈整理成题集](OPERATIONS.md#同题比较与反馈)，再比较相同文件版本和前 K 项下的结果。

## 登录与 Key

默认用初始化产生的 `admin.key` 登录。容器同时设置 `ADMIN_USERNAME`、`ADMIN_PASSWORD` 后启用密码模式：用户名为 1–64 个字母、数字或 `_.@-`，密码至少 16 字符、单行。CLI/API 继续使用 API Key，不能将网页登录密码当 Bearer token。

```bash
./bin/xrag keys list --profile team
./bin/xrag keys create --profile team --data @examples/key-reader.json
./bin/xrag keys rename KEY_ID --name 新名称 --profile team
./bin/xrag keys remove KEY_ID --confirm --profile team
```

新 token 只在创建时显示；列表只返回元数据。Key 支持名称、角色、KB、可选 `expires_at`；期限为 Unix 秒，0 表示不过期。现有 Key 不能原地更改角色/范围/期限，需要创建替代 Key 并验证，再停用旧 Key。最后一个永久 Admin 不能停用。

退出工作台会清除当前会话；停用或过期 Key 才会阻止该身份继续请求。下载快照等管理产物可能包含敏感资料，应按资料权限保存。

## 配置与预算

```bash
./bin/xrag settings show --profile team
./bin/xrag kb settings demo --profile team
./bin/xrag usage show --profile team
```

服务级设置返回保存修订 `revision`、保存的 `config`、当前运行的 `active`、配置来源与 `restart_required`。保存时使用 `expected_revision`。服务级配置需重启 Server 和全部 Worker；外部 `--config` 优先。完整步骤见 [连接配置](CONNECTIONS.md)。

KB 设置包含 providers、字段、词典、解析/图配置和 budget。Maintainer 可修改允许的处理配置；变更模型地址和凭据需 Admin。字段支持 string/number/boolean/date，date 使用 YYYY-MM-DD；分块大小为 100–20000 字符。无效字段值会阻止该文件的新版本发布。

预算可限制每逻辑请求/任务的调用数、Token 与金额，并按 UTC 日期汇总。发出前预留，收到 usage 后结算；结果或费用未知保留预留。金额限制需提供对应 rates。真实 usage 超过预留时记录实际值并阻止后续调用，已经发生的远端费用不能撤销。

构建、常规模型检索、Wiki、评测、Research 与主线的 `image.describe` 使用此机制。图片请求的预留包含发送给模型的 base64 数据，详见 [图片描述](IMAGE_DESCRIBE.md)。外部 peer 的内部费用与 direct 模式调用也不由本地 Server 账本覆盖。

## 反馈处理

结果卡片可提交“有用、不相关、内容有误、已过时”及说明。Contributor 查看自己的记录，Maintainer 可在 KB 范围内处理：

```bash
./bin/xrag feedback list --profile team --limit 20 --offset 0
./bin/xrag feedback resolve FEEDBACK_ID --profile team \
  --data @examples/feedback-resolution.json
```

处理采用 `expected_revision`，状态为 open/resolved/dismissed，可重新打开。分页 limit 为 1–100、offset 为 0–100000；“导出本页”仅含当前页。明确撤回的依据会使相关引用和内容停止返回。整理成题集的流程见 [效果比较](OPERATIONS.md)。

## 分开运行组件

```bash
./bin/xrag-server serve --data .xrag --workers off --web=false --mcp=false
./bin/xrag-server worker --data .xrag
```

以上两个进程需分别在终端或服务管理器中运行。API-only 可入队，已有发布资料可查询；Worker 负责构建、知识、评测、调查与维护。Web/MCP 开关独立。每个数据目录只能有一个 API Server。

## 启动参数与容器变量

| 场景 | 参数/变量 | 默认与含义 |
|---|---|---|
| Server | `--data` / `--listen` | `.xrag` / `127.0.0.1:8765` |
| Server | `--workers` | embedded；设 off 后由独立 Worker 执行 |
| Server | `--build KB` | 启动时显式排队构建该库 |
| 演示/发行脚本 | `XRAG_DEMO_DATA`、`XRAG_DEMO_LISTEN`、`XRAG_DEMO_CONFIG` | 数据目录、监听与可选 providers 文件 |
| 通用容器 | `XRAG_DATA_DIR`、`XRAG_LISTEN` | `/data/xrag`、`0.0.0.0:8765` |
| 通用容器 | `XRAG_BUILD_ON_START` | 每次启动排队的 KB；未设置时只在首次初始化构建 demo |
| 通用容器 | `ADMIN_USERNAME`、`ADMIN_PASSWORD` | 同时设置才启用密码登录 |
| HF 包装入口 | `PORT` | 默认 8765，转换成 XRAG_LISTEN；默认每次构建 demo |
| 可信反向代理 | `XRAG_TRUST_FORWARDED_PROTO` | 仅在受控代理入口启用，使用转发协议设置 Secure cookie；HF 包装层已启用 |

恢复目录含 `RESTORE_INFO.json` 时，脚本和容器跳过自动构建。`/healthz` 为公开存活检查，返回程序版本与构建提交；它不检查模型、外部数据库或业务效果。

## 客户端与输出文件

```bash
./bin/xrag profile list
./bin/xrag profile rename team company
./bin/xrag profile use company
./bin/xrag profile remove company --confirm
```

profile 改名保留内部 ID，删除只移除客户端连接。明确指定不存在的 profile 会报错。`--out` 目标须尚不存在、父目录已存在；HTTP 失败不写成功产物。

备份、恢复、自动计划与清理分别见 [DATA_RECOVERY.md](DATA_RECOVERY.md) 和 [HISTORY_MAINTENANCE.md](HISTORY_MAINTENANCE.md)。
