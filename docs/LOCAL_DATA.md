# 查询本地表，导出可检索的 Markdown

使用[当前源码构建的 Client](../README.md#直接查本地目录)和 Python 3.11+。Client 已内嵌[查询脚本](../scripts/xrag_data.py)，可在任何目录使用 `xrag data`。在源码目录也可把下方的 `./bin/xrag data` 换成 `python3 scripts/xrag_data.py`。CSV、JSONL 和 SQLite 使用标准库，DuckDB 数据文件和 Parquet 需要同一 Python 环境已装有 `duckdb` 包。

检查、查询与导出均在本机运行，不调用模型或 XRAG Server。只需要计数或筛选时直接用 `query`。需要全文检索和原文引用时再用 `export`。已有 Markdown 资料则用 [`data aggregate`](NOTES_AND_COUNTS.md#区分文件数业务记录数和分组数)。

## 先查示例工单

[issues.csv](../examples/data-query/issues.csv) 有三条合成记录。先查看列，再找优先级至少为 2 的未关闭工单。

```bash
./bin/xrag data inspect examples/data-query/issues.csv
./bin/xrag data query examples/data-query/issues.csv \
  --select id,title,team \
  --filters '[{"field":"priority","op":"gte","type":"number","value":2},{"field":"closed","op":"eq","value":false}]'
```

预期命中 `E203`、`W418`。多个过滤条件同时满足才算命中。CSV 的原始列保留文本格式，过滤时按指定类型转换。下面统计各组工单数，再单独统计不同小组的数量。

```bash
./bin/xrag data query examples/data-query/issues.csv --group-by team --limit 1
./bin/xrag data query examples/data-query/issues.csv --select team --distinct --limit 0
```

两条命令都会读完三条记录，得到 `scanned=3`、`matched=3`、`total=2`。第一条只展示第一个组，`rows` 为 `[{"group":{"team":"平台"},"count":2}]`。第二条只返回汇总，`returned=0`。两者的 `truncated=true` 都只指输出行数受限。

| 选项 | 统计口径 |
|---|---|
| `--select id,title` | 返回所列字段，不指定时返回全部列。默认每条输入记录计一次 |
| `--distinct` | 对选出的整组列值去重。两条同标题记录按 `title` 去重会合并，按 `id,title` 去重会保留不同主键 |
| `--group-by team,closed` | 按列值组合分组，每组 `count` 为匹配的行数。不能同时使用 `--select` 或 `--distinct` |
| `--group-by team --distinct-by id` | 每组 `records` 数原始匹配行，`count` 数组内唯一 ID。全局 `distinct_count` 另算，跨组重复只计一次。也可单独指定 `--distinct-by id`，编号须非空 |
| `--limit N` | 0–500，默认 50。按读取顺序展示，数据库无固定顺序保证。该参数不缩小扫描范围 |
| `--filters` | 最多 32 个 JSON 条件。每项需 `field`、`op`、`value`，可选 `type`。字段名区分大小写 |

过滤支持 `string`、`number`、`boolean`、`date`。不写 `type` 时按 JSON 条件值类型解释；日期需显式指定 `date` 并写为有效的 `YYYY-MM-DD`。所有类型支持 `eq` 和 `ne`，数字和日期另支持 `lt`、`lte`、`gt`、`gte`，字符串另支持区分大小写的 `contains`。用 `eq` 或 `ne` 配 `null` 检查空值，其他条件跳过空值。CSV 空单元格是空字符串。布尔值接受 true、false、0、1。数字转换采用双精度，绝对值不能超过 2^53−1，主键或高精度编号请保留为文本。

分组和去重以投影值为准，条件中的类型转换只用于比较。JSON 数字 1 和 1.0 算同一个值，字符串 "1"、布尔值 true 与数字 1 分开计。DuckDB 的 DECIMAL 原值以字符串返回，日期和时间采用 ISO 文本。超出限制或任一记录校验失败时，命令以非零状态退出，错误 JSON 写入标准错误，不返回部分计数。

所有条件放入一个 `--filters` 数组，每个选项只传一次。JSON 小数和从 CSV 转换的数字如超出安全范围、下溢或转成浮点数后无法还原原十进制值，命令会报错。需要保留前导零或超长精确编号时，按文本保存和比较。

## 读取数据库和 Parquet

只提供静态、本地、来源可信的普通文件。路径不接受 URL、连接串、网络共享写法或指向文件的符号链接。请自行确认挂载目录在本机。数据库只读 `main` 中的普通表，`inspect` 省略表名时列出可识别的表，指定表名可查看列。查询和导出数据库时必须指定 `--table`。列名和表名限 1–64 个文字、数字或下划线，不能以数字开头。命令不接受 SQL 表达式、任意 SQL、视图、虚拟表、隐藏列或生成列。

```bash
./bin/xrag data inspect ./issues.sqlite
./bin/xrag data query ./issues.sqlite --table issues --select id,title --limit 10
./bin/xrag data inspect ./issues.duckdb --trust-database
./bin/xrag data query ./issues.duckdb --trust-database --table issues --group-by team
./bin/xrag data query ./issues.parquet --select id,title --limit 10
```

- SQLite 支持 `.db`、`.sqlite`、`.sqlite3`，需要 Python 链接 SQLite 3.37+。用已关闭且无 WAL、共享内存或事务日志旁文件的一致快照。工具以 `mode=ro&immutable=1` 打开，关闭可信 schema 并开启 `query_only`。不要对正在写入的数据库使用此工具，也不要为了通过检查而删除旁文件。
- DuckDB 和 Parquet 需要运行脚本的 Python 环境已有 `duckdb` 包。已用 2.0.1 验证。只对可信的 `.duckdb` 文件加 `--trust-database`，使用无 WAL 的离线库。数据库以只读模式打开；Parquet 使用空内存库，只放行指定文件，拒绝通配符和嵌套列。读取前关闭外部访问、扩展自动安装和加载、Python 变量替换与临时溢写，锁定配置。环境缺少所需设置或内置 Parquet 支持时命令报错，不下载扩展。上述限制不能替代对输入文件来源的判断。
- CSV 和 JSONL 使用 UTF-8。CSV 必须有不重名的表头，支持带引号的逗号和换行。JSONL 每行一个对象，所有行的字段集相同。只读取标量和空值。`inspect` 读取表头、首条 JSONL 或表结构；需要验证完整输入时执行查询。

## 导出并用 XRAG 回读

按 [mapping.json](../examples/data-query/mapping.json) 将主键、标题、正文和筛选字段映射到独立文档。示例需要在当前目录下创建一个尚不存在的 `issues-snapshot` 目录。下次导出换一个新路径。 建议先用 `--dry-run` 读取并验证完整输入，检查预计的文件数和字节数。

```bash
./bin/xrag data export examples/data-query/issues.csv \
  --mapping examples/data-query/mapping.json --out ./issues-snapshot --dry-run

./bin/xrag data export examples/data-query/issues.csv \
  --mapping examples/data-query/mapping.json --out ./issues-snapshot

./bin/xrag search keyword E203 --local ./issues-snapshot --kb issues \
  --data '{"filters":[{"field":"fields.priority","op":"eq","value":2},{"field":"fields.closed","op":"eq","value":false}]}'
```

预期生成三个文件，检索返回一条结果。结果字段中有 `source_type=csv`、`source_id=sample-issues` 和 `record_id=E203`。需要共享时，把目录放到 Server 可读的位置，按[目录来源](OPERATIONS.md)注册并构建。构建可能按目标库的配置调用模型。

- `source_id` 是为这份来源指定的稳定标识，限 1–64 个 ASCII 字母、数字、点、短横线或下划线，以字母或数字开头。不同来源使用不同标识。数据库文档还会保存 `source_table`。
- `id`、`title`、`body` 分别填写源列名。主键使用整数或 1–128 位文字、数字、下划线、点、斜杠、冒号、短横线组成的文本。主键统一按字符串检查重复。文件名由来源标识和主键计算，同一条记录即使换行序、改标题或正文也保持原文件名。标题为最多 1024 字符的单行文本，正文不能为空并保留 Markdown。
- 可选 `fields` 最多 64 项，逐项指定 `column` 和 `type`。名称以小写字母开头，限 63 个小写字母、数字或下划线，避开 `id`、`title`、`body`、`record_id`、`source_id`、`source_type`、`source_table`、`path`、`kb`。每个源列只映射一次。空值省略，其他值按指定类型校验并写入文档头。
- 导出始终读取全表，不能传入过滤、分组或行数限制。先写入同一父目录的临时目录，全部校验通过后再排他改名。空表、重复主键、目标已存在或系统不支持排他改名都会报错。旧目录保持不变。

## 容量与性能

查询按行扫描，时间随行数和条件数增长。分组和去重还需保存唯一键。数据库尽量只取所需列，文本文件逐条解析。单个输入文件最多 128 MiB，最多 128 列、10 万行，读取的记录按 JSON 编码后单行最多 1 MiB、合计 64 MiB。分组或去重最多 2 万个键、25 万个键值，键数据合计不超过 8 MiB。返回行数据最多 4 MiB。DuckDB 使用单线程并设置 128 MB 引擎内存预算，该值不包含 Python 进程和解码开销。

导出映射最多 64 KiB，每个筛选文本最多 4096 字符。每次最多导出 5000 份 Markdown，单文件不超过 5 MiB，合计不超过 50 MiB。超限时先按业务范围拆分原表，每批使用独立的输出目录。
