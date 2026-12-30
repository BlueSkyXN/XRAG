# 开发、验证与发布

代码模块关系见 [ARCHITECTURE.md](ARCHITECTURE.md)。本指南从仓库根目录执行命令，构建输出和测试数据使用忽略目录或临时目录。

## 环境与构建

| 场景 | 依赖 |
|---|---|
| Server | Go 1.23+、C 编译器、系统 SQLite 开发库且启用 FTS5、make |
| Client | Go 1.23+，可 `CGO_ENABLED=0` |
| 工作台 | Node.js 22、npm；React/Tailwind/Radix/Vite |
| CommonMark 插件/部分测试 | Python3、`plugins/commonmark/requirements.txt` |
| Schema 检查 | Python jsonschema |
| 浏览器自动化检查 | Playwright/Chromium；`XRAG_CHROMIUM` 可指定浏览器 |

```bash
make web
make build
```

`make web` 执行 `npm ci` 与前端编译，产物在 `internal/server/web/dist/`；Go 编译时用 embed 打包。修改前端后，需先重建前端再重建 Server。`make build` 生成 `bin/xrag-server` 与 `bin/xrag`，并将当前 Git SHA 写入 `core.Commit`。

仅开发前端时：

```bash
make web-dev
```

Vite 在 5173 提供页面，`/v1` 代理到 8765；需另行运行 Server。只需 API 时可跳过前端构建；缺少产物的 `/` 返回 503。Go 测试注入测试资源，不要求 Node。

## 按改动选择检查

完整检查依赖安装到项目自己的虚拟环境，随后在该环境运行测试：

```bash
python3 -m venv local/checks-venv
source local/checks-venv/bin/activate
python3 -m pip install -r scripts/requirements-checks.txt
python3 -m playwright install chromium
```

Linux 浏览器缺少系统库时使用 `python3 -m playwright install --with-deps chromium`。CI 显式选用该 Playwright 版本安装的 Chromium；本机可用 `XRAG_CHROMIUM` 指定浏览器。

```bash
make test
make race
make vet
python3 scripts/check_management.py
python3 -m unittest discover -s scripts -p 'test_*.py'
```

前端/部署或打包改动再做：

```bash
make web
make build
python3 scripts/smoke_workbench.py
bash scripts/static-check.sh
```

浏览器验收入口为 `scripts/smoke_demo9.py --browser` 和 `scripts/smoke_workbench.py --browser`。更早批次脚本的非浏览器检查仍用于回归，Demo.8 及以前的 `--browser` 面向已移除的经典界面。脚本编号表示加入批次，运行的程序和数据是当前版本与新临时库。

`tests/testdata/retrieval-boundaries.json` 提供合成词法边界题集，Go 测试在 Server/local 上检查单字词、精确编号、未知词、字段过滤和固定引用阅读；direct 的单字查询词另有稀疏向量回归。这些检查不调用商业模型。`scripts/test_live_backends.py` 用本机受控 HTTP 端点检查 descriptor 选择与身份，不写真实 Qdrant。

文档改动重点核对路径/链接、命令参数、JSON 和 Mermaid，运行涉及的无外部副作用示例即可。模型、发布、部署、删除与外部写入示例需在明确选定的测试目标上执行。

## 可复现语料与检索基线

```bash
python3 scripts/gen_corpus.py --docs 1000 --seed 20261016 --out /tmp/xrag-corpus
python3 scripts/corpus_eval.py --docs 1000 10000 --seed 20261016 \
  --report /tmp/xrag-corpus-eval.json
```

生成器的输出目录须是新目录。评测使用 `bin/` 中程序，创建临时库，记录构建耗时、SQLite 大小、命中、延迟、精确计数和实际失败阶段。Server 大语料按来源上限拆分；`--server-only` 可跳过 local 并在报告中标记。

查询路线对照：

```bash
python3 scripts/route_eval.py --report /tmp/xrag-route-eval.json --summary /tmp/xrag-route-eval.md
```

题集与合成资料在 [examples/route-eval/](../examples/route-eval/)，覆盖精确编号、模糊描述、实体关系、组合条件、统计、无答案和版本。脚本构建当前源码，启动临时 Server 与本机模拟模型，通过 MCP 运行各条路线，记录命中、计数、出处、步数、延迟和模型调用次数。Server 使用同语料的两个知识库，分别启用和关闭语义检索，另跑 Local。Direct 需要单独的 Qdrant 环境。

要比较直接数文件的两种查法，加 `--compare-counts`。脚本为四道统计题追加 `keyword_files` 和 `grep_files`，分别用严格关键词和带 `\b` 边界的 RE2 表达式。两条路线都只取一条样例，按 `total` 核对完整文件数。`count-02` 问的是块数，返回 3 份文件不能算答对 5 个块。两种匹配规则只在这些样例上对照，含连接符的标识符等情况可能得到不同结果。

要覆盖自动补查，两次运行都加 `--enable-c3`。保持题集、评分规则、路线开关、随机种子和干扰文档数一致，把两次的 JSON 报告分别保存后比较。例如：

```bash
python3 -B scripts/route_eval.py --diff local/before-routes.json local/after-routes.json \
  --diff-out local/routes-diff.md
```

先检查报告能否直接比较，再看逐题差异。相同种子固定合成语料，分别建库时非关键候选的次序和正文长度仍可能变化。若要单独核对输出精简效果，复用同一份冻结结果，分别以 `compact=false` 和 `compact=true` 请求同一页。

`direct_recall_eval.py` 需要指定 Qdrant，会写独立测试集合；先检查其 `--help`、服务和清理范围。该基线使用确定性向量/协议 fixture 时，应按受控模型结果解释，真实模型联调另见 [LIVE_INTEGRATION.md](LIVE_INTEGRATION.md)。

对照 `0.10.2` 时，Server 的融合 `+ask` 对四道编号查义题（`q03`、`q04`、`q06`、`short01`）要求目标定义排第一。验证脚本用题集路径、原文锚点和完整标题定位唯一目标，再按原顺序核对其余候选。目标缺失、重复、候选集合或分数变化都视为失败。其他题目、纯词法路线和 Direct 关键词检索继续按旧版顺序逐项比对。

历史资源实验保留在 [RESOURCE_PROBE.md](RESOURCE_PROBE.md) 和 [RESOURCE_PROBE7.md](RESOURCE_PROBE7.md)，其数值只对应当时样本与环境。

### Agent 工具开销与任务对照

下列命令从当前工作区临时构建程序，使用[同一批合成题](../examples/route-eval/agent_cases.json)、本机 MCP、离线执行器和模拟模型。把输出放在不同文件中，以便区分响应格式和调用策略的影响。

```bash
python3 -B scripts/agent_eval.py --groups A,D,E,F --repeats 2 \
  --report local/standard.json --summary local/standard.md
python3 -B scripts/agent_eval.py --groups A,D,E,F --repeats 2 --compact \
  --report local/compact.json --summary local/compact.md
python3 -B scripts/agent_eval.py --groups A,D,E,F --repeats 2 --query-helpers \
  --report local/helpers.json --summary local/helpers.md
python3 -B scripts/agent_eval.py --groups A,D,E,F --repeats 2 --compact --query-helpers \
  --report local/combined.json --summary local/combined.md
```

| 想核对的变化 | 比较报告 | 重点检查 |
|---|---|---|
| 只精简响应 | `standard` 对 `compact`，或 `helpers` 对 `combined` | 逐题判分、调用顺序、引用路径、响应字符 |
| 只改调用策略 | `standard` 对 `helpers`，或 `compact` 对 `combined` | 调用次数、漏读、错误引用和计数错误 |
| 开启有界调度 | 同一报告的 E 与 F 组 | `strategy.schedule` 的停止原因、追加候选和实际用量 |

`--query-helpers` 只改变离线执行器的调用策略。已知单库且无需确认字段时跳过发现步骤，按工具 Schema 选择文件统计、批量回读或逐跳取证，按题意补查未入图的正文。A 组直接查文件，D 组执行预设的取证流程。重复运行用于检查稳定性，独立题量按题号统计。核对报告中的 `git_head` 与 `worktree_dirty`，带工作区改动的程序应和该提交的干净构建分开记录。

比较通过率前，先核对题集和评分器版本。评分按题目逐项核对引用的原文及版本。统计、确认无匹配和完整列举还要核对题目指定的库、关键词、筛选字段及 `within` 来源。精确总数可以来自第一页，列举全部文件需要读完同一结果的各页。目录筛选需要读到每份文件的完整文头。新增统计题时在评分侧的 `rubric.search_scope` 写明认可的检索词或字段条件，执行器只能看到公开题目和工具返回。

工具清单按紧凑 JSON 单独计量。MCP 响应字符只计一次 `content` 中的 JSON，不计协议外层、重复的 `structuredContent` 或客户端缓存。Token 和费用需要执行端提供 `usage`，支持 `input_tokens` / `output_tokens` 或 `prompt_tokens` / `completion_tokens`、`total_tokens`、`cost_usd`。缺项保留未知。真实模型对照需使用独立会话、未用于调参的题目和相同预算，显式配置外部执行器。离线策略只验证指定操作流程。

## 打包

```bash
# 非 Linux 平台可仅生成源码
python3 scripts/package.py --out /tmp/xrag-release --source-only
# Linux amd64 构建环境生成完整包
python3 scripts/package.py --out /tmp/xrag-release
python3 scripts/package_clients.py --out /tmp/xrag-release
```

`package.py` 要求工作区干净，包括未忽略的未跟踪文件；从 Git 跟踪清单生成源码，已跟踪文件被过滤规则遗漏会失败。完整 Linux 包核对 ELF/Go 平台、程序路径、编译提交与干净状态。Client 包为 macOS arm64/amd64、Windows amd64、Linux arm64；独立 Client 不含 Server。

`check_release.py --source SOURCE.zip --linux LINUX.tar.gz` 在临时目录解包并检查构建、测试、服务与工作台。源码、Linux 与 Client 包名含产品版本。发行共 6 个压缩包与 `SHA256SUMS`，合计 7 个附件。

### Linux GLIBC 要求

当前 [主线 CI](https://github.com/BlueSkyXN/XRAG/actions/runs/38907271155) 的 Linux amd64 二进制检查结果为 `Required GLIBC: 2.34`。release/ci 使用 Ubuntu 24.04 runner，并拒绝最大 GLIBC 符号要求高于 2.35 的构建。自定义构建或后续版本以目标二进制为准，可在 Linux 检查：

```bash
objdump -T bin/xrag-server | sed -n 's/.*(GLIBC_\([0-9.]*\)).*/\1/p' | sort -Vu | tail -1
```

不要把容器内部的 GLIBC 环境和下载包的宿主系统要求混用。

## CI、镜像和 HF 发布

```mermaid
flowchart LR
    Source["main / PR / 版本 tag"] --> CI["ci：测试、前端、打包解包"]
    Source --> Image["image：构建与容器冒烟"]
    Image --> Gate{"非 PR？"}
    Gate -->|是| GHCR["推送 GHCR 标签与 digest"]
    Tag["vX.Y.Z tag"] --> Release["release：版本检查、7 个附件、发布"]
    GHCR --> Manual["明确运行 publish-space"]
    Manual --> Pin["固定 digest，渲染并上传 Space 文件"]
    Pin --> Verify["等待重建并核对 healthz commit"]
```

- [ci.yml](../.github/workflows/ci.yml)：Go race/vet、Python、前端、工作台 HTTP/Chromium、Schema 示例、静态检查与包解压运行；工作台日志和截图上传为 `workbench-checks` artifact。
- [image.yml](../.github/workflows/image.yml)：镜像构建、容器登录/检索/Git、HF 包装层、digest 提交检查；PR 不推镜像。
- [release.yml](../.github/workflows/release.yml)：检查 tag 与版本一致、提交属于 main、Release 不存在；构建并上传 7 附件后发布。
- [publish-space.yml](../.github/workflows/publish-space.yml)：从 main 手动执行，指定目标 Space/digest，等待并核对线上 commit。
- [corpus-eval.yml](../.github/workflows/corpus-eval.yml)、[direct-recall.yml](../.github/workflows/direct-recall.yml)：可选语料和直连基线。

GHCR 使用 `sha-<短SHA>`、分支/版本标签，不发布 latest。HF Rebuild 重建已固定的 digest；更新必须重新部署。发版、推镜像、HF 部署与业务验收是独立步骤，具体操作见 [HF 部署](../deploy/hf/README.md)。

## 文档维护

当前使用说明放专题指南，版本差异写 CHANGELOG，证据范围写 STATUS，历史批次保留原记录并标注归档。`examples/docs/` 是测试语料，修改会影响检索基线；`skills/` 是 Agent 工作流，需按其自身指令用途审查。

新增图用 Markdown `mermaid` 围栏，节点采用简单 ID 与引号包围的中文标签；不嵌入 HTML，不导出 SVG。图旁保留操作含义，阅读器不支持 Mermaid 时仍可理解。文档路径采用仓库相对链接，运行配置和真实凭据留在忽略目录。
