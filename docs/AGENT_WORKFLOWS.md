# Agent 检索实战

用同一个演示库回答四类问题。先按 [README](../README.md#快速开始) 从 0.12.1 源码启动 Server，等 `demo` 构建完成，再[保存 `team` 连接](../README.md#第一次查询)。在仓库根目录运行下面的命令。每个示例可独立执行，涉及多次调用的示例用 Python 3 标准库传递引用，无需配置模型。

使用 MCP 时，先在 `tools/list` 核对可用参数。下文给出每一步的工具名，另见[动作映射](API_MCP.md#读取动作映射)和[旧版用法](API_MCP.md#兼容旧服务)。以下预期结果对应未经修改的 [7 份演示资料](../examples/docs/)。

## 有多少个文件提到 E203

调用 `search_keyword`，设置 `count_by=files` 和 `require_complete=true`。只需统计时，第一页取一个样本即可。

```bash
./bin/xrag search keyword E203 --profile team --count-by files --limit 1 \
  --compact --data '{"require_complete":true}'
```

先检查 `total.accuracy=exact`、`total.calculation_complete=true`，并确认 `coverage.execution_partial` 和 `coverage.approximate` 都为 `false`。再读 `total.scope`、`total.unit` 和 `total.value`。

**可回答**「在演示库的已发布资料中，有 2 个文件提到 E203，共命中 3 个文本块。」统计依据用 `summary_ref`。若要复核，单独调用 `files_read(ref=summary_ref)`，检查 `data.metric`。本页的 1 个样本不能单独证明文件总数。

| 接下来想做什么 | 传递什么 | 结果 |
|---|---|---|
| 看下一页 | `results_page(result_id, cursor=next_cursor)` | 按原有顺序继续读命中块 |
| 列出命中的文件 | `files_tree(within=handle)` | 得到去重后的文件列表 |
| 仅在此次命中中继续筛选 | 新查询传 `within=handle` | 范围由 `saved_scope` 给出，本例有 3 个块 |

## 筛选后批量读原文

**问题**　Alpha 1.2 的资料如何区分 E203 和 E2030？

先从 `kb_discover` 确认字段名。已知条件时可直接传给 `search_keyword`。如果用户要求在已有结果内继续查，还要保留原来的 `within`。以下例子先取得原查询范围，再限定产品和版本，最后把两个块的引用一起交给 `files_read`。

```bash
python3 - <<'PY'
import json
import subprocess

def query(*args):
    return json.loads(subprocess.check_output(["./bin/xrag", *args, "--profile", "team"]))

first = query("search", "keyword", "E203", "--limit", "1", "--save-scope", "required")
if not first.get("handle") or first.get("saved_scope", {}).get("basis") != "corpus":
    raise SystemExit("没有取得预期的完整命中范围，停止续查")

filters = [
    {"field": "fields.product", "op": "eq", "value": "Alpha"},
    {"field": "fields.version", "op": "eq", "value": "1.2"}
]
hits = query("search", "keyword", "E203", "--within", first["handle"],
             "--count-by", "files", "--data", json.dumps({"filters": filters}))
refs = [item["ref"] for item in hits["items"]]
if len(refs) != 2 or hits.get("next_cursor"):
    raise SystemExit("示例预期同一页返回两个命中块，请检查演示库和筛选条件")

batch = query("files", "read", *refs, "--max-chars", "4000",
              "--data", '{"context_lines":2}')
for entry in batch["data"]["reads"]:
    if entry["status"] != "ok":
        print(entry["index"], entry["status"], entry.get("error", {}).get("code", ""))
        continue
    source = entry["data"]
    print(source["path"], source["edition_id"], source["text"], source["ref"])
PY
```

两段都来自 `manual/02-errors.md`。E203 表示日志写入队列已满，E2030 表示远程采集服务握手失败。第二段明确提到了 E203，两个编号仍需分别解释。每条结论引用对应的 `data.ref`。

**试一次预算不足**　把上面的 `4000` 换成 `15`。第一项为 `truncated`，第二项为 `budget_exhausted`。按 `index` 找回原引用，第一项从 `data.next_offset` 续读，第二项从头读取。两次实验的 `returned` 都为 0，因为原文放在 `data.reads`。详见[批量状态表](RETRIEVAL.md#一次读取多份原文)。

## 逐跳核对关系

**问题**　设备A 与日志事件之间有什么已登记的关系？

用 `graph_path` 指定起点、终点、方向和最多跳数。请求 `include_evidence=true`，可以在同一次调用里核对各跳的支撑原文。

```bash
./bin/xrag graph path --profile team --from 设备A --to 日志事件 \
  --direction out --hops 2 --include-evidence --format table
```

| 跳数 | 登记关系 | 支撑文件 |
|---|---|---|
| 1 | 设备A 使用 组件B | `manual/04-F2.md` |
| 2 | 组件B 记录 日志事件 | `manual/04-F2.md` |

两条边共用一个支撑块。表格里都标作 `[1]`，JSON 中的 `evidence_index` 都为 `0`。按索引取 `data.evidence.reads` 中的项，确认状态、版本及摘录。引用整条路径时保留路径的 `ref`，引用原文时使用支撑块的 `ref`。

**再查一份只提及对象的资料**　把查询限定在 `manual/03-F1.md`。

```bash
./bin/xrag graph path --profile team --from 设备A --to 组件B --direction out \
  --data '{"filters":[{"field":"path","op":"eq","value":"manual/03-F1.md"}]}'
```

这次没有路径。F1 提到了两个对象，只有 F2 登记了使用关系。如果问题限定在 F1，应回答「该文件没有说明两者的使用关系」。要判断日志丢失的原因，还需要现场记录或故障分析。

## 核对引用版本

**问题**　之前引用的内容还是当前发布版吗？

用 `files_read(ref=...)` 回到签发时的版本，再用同一知识库和路径调用 `files_read(path=...)`。比较两次的 `edition_id`。以下示例现场取得一个引用，复核旧报告时将 `ref` 换成报告保留的原文引用。

```bash
python3 - <<'PY'
import json
import subprocess

def read(*args):
    cmd = ["./bin/xrag", "files", "read", *args, "--kb", "demo", "--profile", "team"]
    return json.loads(subprocess.check_output(cmd))["data"]

ref = read("--path", "manual/02-errors.md")["ref"]
pinned = read("--ref", ref)
current = read("--path", pinned["path"])
print(pinned["path"], pinned["freshness"])
print("同一文件版本" if pinned["edition_id"] == current["edition_id"] else "当前版本已变化")
PY
```

刚构建的演示库会显示 `current` 和“同一文件版本”。Server 普通更新后，旧版本仍保留时可读到 `historical`。如果返回 `REF_WITHDRAWN` 或 `REF_GONE`，说明原依据已撤回或无法取得。保留这一缺口，另行标注新找到的资料及其版本。
