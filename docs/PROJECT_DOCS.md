# 把项目 README 和 docs 接入 XRAG

**关键词搜索命中了两个文件，为什么还能在三个块里继续查？** 这篇教程用 XRAG 自己的文档找出 `saved_scope` 的定义，再把同一份指南交给团队查询。

| 你手里的资料 | 选哪条路 | 何时看到更新 |
|---|---|---|
| 正在修改的文档或个人笔记 | [Local 直接读目录](#在提交前搜索本地文档) | 保存文件后重新查询 |
| 团队约定使用某个分支、标签或提交 | [Server 接入 Git](#把已提交的项目文档建成知识库) | 目标提交可见且构建成功后 |
| 共享目录中的手册，没有 Git | [登记目录来源](OPERATIONS.md#准备资料) | Worker 扫描并发布新文件版本后 |

以下命令都在 XRAG 源码根目录运行。先按[快速开始](../README.md#快速开始)准备 Client。两个例子可以独立操作，都无需模型。

## 在提交前搜索本地文档

`--local ./docs` 把当前工作区的 `docs/` 作为根目录。`--kb project-docs` 是这次本地查询使用的库名，无需先创建 Server 知识库。

```bash
./bin/xrag search keyword saved_scope --local ./docs --kb project-docs \
  --count-by files --limit 3 --compact
```

返回列表按块展示，可能有多条来自同一文件。要核对[检索指南](RETRIEVAL.md#数文件并保留匹配原文)里的定义，可把搜索限制到这一个文件。

```bash
./bin/xrag search keyword saved_scope --local ./docs --kb project-docs \
  --count-by files --compact \
  --data '{"filters":[{"field":"path","op":"eq","value":"RETRIEVAL.md"}]}'
./bin/xrag files read --local ./docs --kb project-docs --path RETRIEVAL.md
```

第一条命令应返回 `total.unit=files`、`total.value=1`。在第二条命令的 `data.text` 中找到“数文件并保留匹配原文”，对照其中的 `E203` 示例就能看出两种统计单位的区别。

- `total` 按指定单位统计。例子里两份不同的文件提到了 `E203`。
- `saved_scope` 描述下一次查询可以使用的范围。默认示例保留了这两个文件中的三个命中块，单位是 `chunks`。
- 如果设置 `per_file=1`，只保留每份文件中的一个候选块。此时应按 `saved_scope.members` 和 `basis` 解释后续查询范围。

Local 会读到 `docs/` 下的历史文档，根目录的 `README.md` 在这个范围之外。查个人笔记时，可以把 `./docs` 换成自己的笔记目录，把查询词换成项目名、错误码或会议主题。可读取的文件类型与容量见[连接说明](CONNECTIONS.md#serverlocaldirect)。

## 把已提交的项目文档建成知识库

下面将根 `README.md` 和 `docs/` 中的现行 Markdown 文档放到独立的 `project-docs` 库，排除历次 Demo、资源实验和归档目录。示例使用[本机演示连接 `team`](../README.md#第一次查询)。创建知识库需要 Admin，管理来源和构建需要该库的 Maintainer 或 Admin。

### 1. 选择仓库和版本

在 **Server 和 Worker 都能读取当前仓库** 的环境中运行。`"$PWD"` 传递的是路径，远程服务或容器需要填写服务端可访问的仓库路径。`main` 可以换成实际分支、标签或提交 SHA。

```bash
./bin/xrag kb create project-docs --name 项目手册 --profile team
./bin/xrag source add --profile team --kb project-docs --id handbook \
  --kind git --root "$PWD" --git-ref main --mount project
./bin/xrag source show handbook --kb project-docs --profile team
```

创建和登记各做一次。已有同名库或来源时，先用 `source show` 核对 `root`、`git_ref`、`mount` 和 `options`。如果是另一个项目，请改用独立的库名或来源 ID。

### 2. 先限定文件，再构建

新来源的 `options.revision` 为 `0`。下次编辑前重新读取该值，检查已有规则，并把 `expected_revision` 改成实际修订号。

```bash
./bin/xrag source edit handbook --kb project-docs --profile team \
  --data '{
    "expected_revision": 0,
    "include": ["README.md", "docs/**/*.md"],
    "exclude": ["docs/history/**", "docs/DEMO*_OPERATIONS.md", "docs/RESOURCE_PROBE*.md"]
  }'
./bin/xrag build run project-docs --profile team --mode incremental --wait
```

筛选规则按仓库相对路径匹配，`docs/**/*.md` 同时包含 `docs/` 直属文件和子目录文档。`--mount project` 在发布时才给文件路径加上 `project/`。使用自己的仓库时，按实际目录调整规则。[来源扫描上限](OPERATIONS.md#目录与-git-的读取方式)在筛选前就可能触发。

### 3. 核对提交、文件和原文

先看构建结果中的 `state`、`result.failed` 和 `result.source_revisions.handbook`。预期状态为 `succeeded`、失败数为 `0`，记录的提交应与服务端仓库中的目标版本一致。

```bash
./bin/xrag files tree --kb project-docs --profile team --limit 100
./bin/xrag search keyword saved_scope --kb project-docs --profile team \
  --count-by files --compact --limit 3 \
  --data '{
    "require_complete": true,
    "filters": [{"field":"path","op":"prefix","value":"project/docs/"}]
  }'
./bin/xrag files read --kb project-docs --profile team \
  --path project/docs/RETRIEVAL.md
```

在文件树中找 `project/README.md` 和 `project/docs/RETRIEVAL.md`，确认已排除历史目录和 `DEMO*_OPERATIONS.md` 等文件。第二条命令只搜索 `project/docs/`，所以根 README 在文件树里可见，却不会计入这次搜索。列表有下一页时，按[分页说明](RETRIEVAL.md#范围与分页)继续查看。

| 同一份指南 | 使用的路径 |
|---|---|
| 本地查询根目录设为 `./docs` | `RETRIEVAL.md` |
| Git 来源登记和筛选 | `docs/RETRIEVAL.md` |
| 发布到挂载点 `project` 后检索、回读 | `project/docs/RETRIEVAL.md` |

### 4. 更新后再查

1. 新修改还在工作区时，用 Local 核对。Git 来源只读取选定提交的内容。
2. 提交进入目标分支后，确认 Worker 能看到这个提交。本机 Git 来源要先更新服务端副本。若固定了标签或 SHA，分支的新提交不会改变已选版本。
3. 重新执行上面的 `build run`，核对提交和失败数。按路径读到当前发布版，按上次搜索返回的 `ref` 可核对仍在保留期内的旧版。引用状态见[阅读原文](RETRIEVAL.md#阅读原文)。

需要定期检查更新时，按[持续更新](OPERATIONS.md#持续更新)配置定时检查或 Git Hook。让 Agent 查询这份手册时，给它绑定 `project-docs` 的 Reader Key，按 [MCP 接入](API_MCP.md#mcp-连接)配置工具，并要求它列出引用的文件、版本和行号。

[返回文档中心](README.md) · [常见问题](FAQ.md) · [来源与构建](OPERATIONS.md)
