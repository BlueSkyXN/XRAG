# 来源、构建与效果比较

本指南使用当前 Server 与 `team` profile。首次启动见 [README](../README.md)，模型和后端见 [连接配置](CONNECTIONS.md)。操作来源、构建、评测需 Maintainer 或 Admin。

要先跑一个完整例子，可按[项目文档接入教程](PROJECT_DOCS.md)把根 README 和 `docs/` 收进独立知识库，筛除归档并核对发布的提交。

## 准备资料

工作台“资料与来源”可上传 MD/Markdown/TXT、登记来源并查看已发布文件。远程上传传文件内容；登记 `root` 则指 Server/Worker 所在机器能读取的位置。

```bash
./bin/xrag source upload ./examples/docs/02-errors.md --profile team
./bin/xrag source add --profile team --id handbook \
  --kind path --root /absolute/path/to/notes --mount handbook
./bin/xrag source add --profile team --id project \
  --kind git --root /absolute/path/to/repository --git-ref main --mount project
./bin/xrag source list --profile team
./bin/xrag build run demo --profile team --mode incremental --wait
```

示例默认操作 `demo`。Admin 可用 `./bin/xrag kb create handbook --name 使用手册 --profile team` 创建独立库。随后为来源命令加 `--kb handbook`，构建使用 `build run handbook`，或另建默认库为 handbook 的 profile。

来源的 kind/root/mount 是固定绑定；编辑可调整 include/exclude/disabled，改变地址或挂载需新 ID。停用停止扫描和 Hook，保留已发布内容；移除来源退出当前查询视图，允许保留的旧引用仍可阅读。

## 目录与 Git 的读取方式

| 来源 | 读取语义 |
|---|---|
| path / builtin | 完整枚举支持的文件并读取；普通目录没有瞬时快照 |
| 本机 Git | 将 branch/tag/SHA 固定为 commit，读取该提交的树与 blob |
| 公共 HTTPS Git | 使用独立 mirror cache，禁用交互登录；URL 不携带用户、密码或 query |
| S3 / WeKnora | 受限接口的完整分页与一致性检查，见 [外部来源](LIFECYCLE_AND_SOURCES.md) |

Git 不 checkout，不读取未提交修改，不执行仓库 hooks，不展开子模块或符号链接；Git LFS 和私有 SSH/凭据助手未集成。私有仓可由管理员在 Server 机器准备本机副本，再登记路径。

每个 Server 来源最多 5,000 个支持文件、单文件 5 MiB、合计正文 64 MiB。超限、读取失败或 Git ref 不存在时保留该来源旧发布内容。较大语料可拆为多个来源在同一 KB 构建。local Client 的扫描限额另见 [连接说明](CONNECTIONS.md)。

## 构建模式

| 模式 | 读取对象 | 适用场景 |
|---|---|---|
| `incremental` | 当前来源、内容与配置差异 | 日常更新、补齐失败的 optional 投影 |
| `full` | 当前全部来源 | 重新解析并物化所有支持文件；有效模型缓存可复用 |
| `vectors_only` | 已发布原文与块 | 更换向量配置或生成新的词法/向量集合；不扫描来源 |
| `graph_only` | 已发布内容 | 更新图范围/抽取器；复用已有向量 |

从 `0.12.2` 开始，使用 SQLite 进行语义检索的知识库会在构建新文件版时，为每个向量额外保存一份二进制数据。每个维度占 8 字节，另有索引和数据库页开销。规划磁盘和备份空间时也要计入仍保留的历史版本。

升级后可以继续查询旧向量。增量构建跳过的旧文件版仍使用原来的 JSON 向量。需要刷新全部已发布向量时，可按下面的 `vectors_only` 示例执行。请先检查模型配置和预算，模型缓存未命中时会调用 Embedding 服务。

```bash
./bin/xrag build run demo --profile team --mode vectors_only --wait
./bin/xrag build run demo --profile team --mode graph_only --wait
./bin/xrag jobs list --profile team
./bin/xrag jobs details JOB_ID --profile team
./bin/xrag jobs cancel JOB_ID --profile team
```

构建按 KB 互斥；触发来源通知后构建的是整个 KB。配置模型后，这些操作可能产生外部调用。`--wait` 超时只结束客户端等待，需另行取消后台任务。详情包含文件结果、edition、Git commit、触发原因与用量；最多 1,000 项文件详情和 100 条触发记录。

## 检查重复查询和任务等待

在源码根目录用 Python 3.11+ 运行[只读诊断脚本](../scripts/backend_diagnostics.py)。将 `team` 换成已配置的 Server profile。脚本执行 `trace list` 和 `jobs list`，只输出汇总，不重跑查询或任务。

```bash
python3 scripts/backend_diagnostics.py --client ./bin/xrag --profile team --window-seconds 300
```

先看 `queries.comparable`。脚本只比较关键词、语义和 `+ask` 返回的非空第一页，要求该页的每条记录都能定位文件版和块。外部路线、失败或执行不完整的请求不参与。Server 先取最多 100 条有效查询记录和最近 200 个任务，再按权限筛选，因此这两组样本的时间范围可能不同。

翻到第二页后，Server 可能用翻页请求覆盖同一查询 ID 的原始记录。此时可比较的查询数可能减少，请勿用这些样本统计全部访问量。

| 指标 | 读法 |
|---|---|
| `repeated_request` | 在可比较记录中，同一身份、库范围、撤回版本、动作和请求参数再次出现，且与上一次间隔不超过指定秒数 |
| `same_page`、`changed_page`、`ambiguous_order` | 比较两次返回的文件版和块 ID 顺序。同一秒内出现不同页面时，受影响的比较单列为顺序不明。这三项之和等于 `repeated_request` |
| `semantic_on_same_page` | 页面相同且可以确认再次执行了语义路线的次数。结合模型用量判断重复计算成本 |
| `jobs.states`、`oldest_queued_seconds` | 各状态的任务数，以及按本机时间估算的最长首次排队秒数。恢复任务没有重新入队时间，不参与当前等待时长计算 |
| `start_wait_p95_seconds`、`retried` | 已启动任务从创建到首次执行的等待时间 P95，以及执行尝试超过一次的任务数 |

缺少等待样本时，对应时间为 `null`。判断是否值得引入 Redis 前，还需要核对跨实例复用量、版本失效和高峰排队情况。重复页只能说明两次返回的成员一致，`cache_hit_rate` 和 `cross_instance_reuse` 在现有记录里无法测量，均返回 `null`。

## 持续更新

```mermaid
flowchart LR
    Policy["定时 / cron / watch / Hook"] --> Check["检查已登记来源"]
    Check --> Changed{"指纹变化或待修复？"}
    Changed -->|否| Wait["等待下次检查"]
    Changed -->|是| Merge["去抖与待执行任务合并"]
    Merge --> Queue["KB 构建队列"]
    Queue --> Worker["Worker 执行"]
    Worker --> Publish["发布结果与任务详情"]
```

来源策略默认关闭。保存策略后，Server 负责检查与入队，Worker 负责执行；只有 Worker 的进程不运行来源检查器。API-only Server 也可继续排队。

```bash
./bin/xrag source policy --profile team --id handbook \
  --data '{"every_seconds":0,"watch_seconds":5,"debounce_seconds":10}'
./bin/xrag source policy --profile team --id project \
  --data '{"every_seconds":60,"watch_seconds":0,"debounce_seconds":10}'
```

`every_seconds` 为 0 或 10–604800；`watch_seconds` 为 0 或 2–3600，只用于 path/builtin；debounce 为 1–300，0/省略采用 10 秒。文件指纹轮询会读取内容，频率越高 I/O 越多。

还可配置五字段 cron 与 IANA 时区、原生 watch。cron 接受数字列表、范围和步长；Linux watch 使用 inotify，其他平台与网络挂载依赖周期兜底。完整字段见 [source-policy.schema.json](../contracts/management/source-policy.schema.json)。旧 `--scan-every` 会定期直接排库构建，避免与来源策略重复使用。

关闭策略需把定时/watch/cron 等实际启用项关闭；清空 `hook_secret_ref` 关闭 Hook。已有任务须单独取消。

### Git 推送与自定义 Hook

入口为 `POST /v1/hooks/{kb}/{source}`。GitHub/GitLab/Gitea 仅对 Git 来源使用，显式设置 provider、精确仓库名、ref 和 Server 可解析的密钥引用：

```bash
./bin/xrag source policy --profile team --id project \
  --data @examples/source-policy-github.json
```

| provider | 验证方式 |
|---|---|
| github | 原始 body HMAC-SHA256；`X-Hub-Signature-256`；delivery ID 去重 |
| gitlab | `X-Gitlab-Token`；事件类型一致性；Idempotency-Key 或 Webhook UUID 去重 |
| gitea | 原始 body HMAC-SHA256；无前缀 hex 签名；delivery ID 去重 |
| custom | XRAG 时间戳、事件 ID、HMAC-SHA256 协议 |

通知只安排重新读取已登记来源，消息中的 URL/文件列表不能替换来源配置。相同交付 ID 与相同 body 返回原任务；复用 ID 改内容会冲突。202 表示已接受通知，随后检查任务结果。

自定义 Hook 以 `timestamp + "\n" + event + "\n" + body` 签名，允许前后 300 秒，body 最大 64 KiB，密钥至少 32 字符。发送示例见 [send_hook.py](../scripts/send_hook.py)，原生通知细节保留在 [Demo.7 历史记录](DEMO7_OPERATIONS.md)。

## 同题比较与反馈

```bash
./bin/xrag eval import --profile team --data @examples/eval-demo.json
./bin/xrag eval list --profile team
./bin/xrag eval run SET_ID --profile team --wait --timeout 10m \
  --data '{"strategies":["keyword","ask","ask_graph"],"k":5}'
./bin/xrag eval report JOB_ID --profile team
```

题集最多 100 题、5 个策略，k 为 1–50，默认 5。支持 keyword、semantic、ask、ask_lexical、ask_graph、ask_rerank；模型策略需对应配置。ask_lexical 是关闭语义的 ask，与 ask 对比可看出语义对组合检索的影响。正例有 expected 路径及可选 anchor，负例显式 `expected_empty=true`。运行前检查路径和锚点，失效返回 `EVAL_DATASET_INVALID`。

一次任务使用固定文件版视图，阻止同 KB 构建/知识发布并行。其他库的 FTS 词频和外部模型仍可能变化，精细比较应控制这些变量。Hit@K、Recall@K、MRR 按正例计算，负例单独统计；错误计入分母并使任务 partial。p50/p95 是本次题集耗时。评测模型调用纳入任务预算记录。

```mermaid
flowchart LR
    F["用户反馈"] --> D["维护者整理问题草稿"]
    D --> A["确认问题与预期结果"]
    A --> S["发布不可变题集"]
    S --> E["同题运行多个策略"]
    E --> R["逐题结果与诊断"]
    R --> C["修改资料或检索配置"]
```

反馈不会自动成为真值。可用 `feedback test-case`、`eval drafts`、`eval approve`、`eval from-drafts`，对应模板见 [examples/](../examples/)。同 family 的 development/holdout 集合检查规范化问题的字面重复；当前没有语义去重或强制盲评。
