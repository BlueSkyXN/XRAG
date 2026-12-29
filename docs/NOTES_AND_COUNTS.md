# 查 Markdown 笔记，按业务编号统计

只想找到一篇笔记，把本地 Obsidian 库或 Markdown 目录交给 `--local` 即可。团队要查同一版资料时，再用 Server 把目录建成共享索引。已有 WeKnora 或 GraphRAG 的资料也可以[调用原系统检索](BACKENDS.md)。下文的笔记查询与字段统计针对 XRAG 能逐份核对的文件。

使用[当前源码构建的客户端](../README.md#直接查本地目录)。示例位于 [examples/notes](../examples/notes/)，其中有一份手册、一份值班记录和一份归档副本。无需模型、数据库服务或 Obsidian 客户端。

## 找笔记和反向链接

在工作台的检索页选择“笔记检索”。查询词、标签和链接目标至少填一项，同时填写时需全部满足。CLI 可按下面的顺序核对。

| 想找什么 | 命令 | 应当看到 |
|---|---|---|
| 用别名打开手册 | `./bin/xrag search notes 潮汐入口 --local examples/notes` | [海风网关](../examples/notes/gateway.md)，来源为 `alias` |
| 查子标签 | `./bin/xrag search notes --tag 交接 --local examples/notes` | [值班交接](../examples/notes/duty.md) 中的 `#交接/夜班` |
| 跳到被引章节 | `./bin/xrag search notes '[[gateway#切换步骤]]' --local examples/notes` | 手册中的切换步骤 |
| 查哪些笔记引用该章节 | `./bin/xrag search notes --linked-to 'gateway#切换步骤' --local examples/notes` | 值班记录和[归档副本](../examples/notes/archive/duty-copy.md)，共两份 |
| 只看交接中的反链 | `./bin/xrag search notes --tag 交接 --linked-to 'gateway#切换步骤' --local examples/notes` | 值班记录第 9 行 |
| 定位块 ID | `./bin/xrag search notes '^restore' --local examples/notes` | 手册中标有回退条件的段落 |

普通查询词匹配文件标题、别名、相对路径、文件名和一至六级 Markdown 标题。完整匹配优先。每篇只列一次，返回路径、命中方式、可用的行号和原文引用。查到结果后可把 `ref` 交给 `files read`，也可用 `handle` 继续查正文。问句和精确计数分别使用 [`+ask` 和 `search keyword`](RETRIEVAL.md)。

命中反链、正文标签等标记时，行号指向标记所在行。`ref` 可回读原文件或选中的块，`support_refs[0]` 可单独回读标记，配合 `context_lines` 查看附近文字。如果标记跨越多个连续的已选块，`ref` 直接指向命中区间。

```bash
./bin/xrag +ask 'TidalFox 是什么？' --local examples/notes --trace
./bin/xrag search notes --tag 交接 --local examples/notes --format table
```

### 识别哪些笔记写法

- 默认解析器支持顶层属性、标量、单行列表和多行标量列表。可写 `aliases: [潮汐入口, TidalFox]`，也可像手册那样逐行列出。标签来自 `tags` 或正文。标签名忽略大小写，以 `/` 区分层级，查询父标签会包含子标签。复杂 YAML 需选择适合的解析器。
- 内部链接支持 `[[目标#标题|显示名]]`、`![[目标#^块ID]]` 和相对路径的 Markdown 链接。反链按源笔记写明的目标匹配，裸名可以匹配多个目录下的同名笔记。要区分目录，传入完整相对路径。显示名不作为目标，未写明的目录不做推断。反链可以指向尚未创建的笔记。
- 例如，`log/` 下的两篇笔记分别写着 `[[ops/gate#Reset]]` 和 `[入口](../ops/gate.md#Reset)`。用 `--linked-to 'ops/gate#Reset'` 可以找到两篇。若 Server 把该来源挂载为 `manual`，也可用 `--linked-to 'manual/ops/gate#Reset'` 按发布路径查找。多个来源有同名目录时，可再用 `path` 筛选引用笔记的范围。
- `--linked-to` 不访问 URL，不打开附件。代码中的链接示例和标签不当成正文标记。反链说明“这里引用了它”，要查询明确写出的实体关系，使用 [图查询](RETRIEVAL.md#按问题选择动作)。
- 文件范围可回读整份笔记。传入块范围时，正文标记必须落在已选块内，可跨连续的已选区间。结果的引用指向可见块或命中区间。文件标题和属性仍作为文件级信息使用。
- Server 在构建时保存笔记元数据。旧文件版按需从原文补读，文件版和块坐标保持不变。旧版属性过滤或已建图关系需随下一次重建更新。

可对照 Obsidian 的[别名](https://help.obsidian.md/aliases)、[标签](https://help.obsidian.md/tags)和[内部链接](https://help.obsidian.md/links)写法。XRAG 读取文件，不运行 Obsidian 插件或执行笔记中的查询脚本。

### 同名目录和挂载会怎样影响统计

假设来源挂载在 `archive`，其中的 `log/day.md` 写了 `[[manual/p#H]]`。如果另一个来源挂载在 `manual`，这个链接可能指向 `archive/manual/p`，也可能指向 `manual/p`。如果笔记本身就在 `manual` 挂载下，同样的写法也可能指向 `manual/manual/p`。登记空目录也会产生这种歧义，目标笔记是否已经创建不影响判断。

用完整路径查询时，如果有笔记只能凭这样的链接入选，普通检索会保留候选并提示核对原文。此时 `total.accuracy` 为 `unknown`，保存的 `handle` 属于 `candidate` 范围。要求 `require_complete=true` 的反链查询和基于该候选范围的严格聚合都会返回 `INCOMPLETE_RESULT`。裸名 `p#H` 仍可统计引用同名笔记的文件数，但不能区分这两个目标。

请按 `support_refs` 回读链接。上例中，若目标在归档内，可写成 `[入口](../manual/p.md#H)` 或 `[[../manual/p#H]]`。同篇笔记在本次可见范围内还有明确指向所查目标的链接时，优先引用这条证据，该文件只计一次。用 `path` 筛选可以排除无关的引用笔记，但不能确定某条链接的意图。

保存的结果和句柄保留当时的成员。旧版签发的句柄可能没有记录这类歧义。新增挂载、重新构建笔记或升级版本后，若要按当前状态统计，请从所选知识库重新运行 `search notes`，再用新句柄聚合。翻阅旧结果或给候选句柄追加筛选，都不会重新判定原来的链接。

## 区分文件数、业务记录数和分组数

工作台选择“字段统计”。先用字段筛选限定要统计的资料，再选择分组字段和去重字段。以下命令按负责组分组，用同一个 `record_id` 合并归档副本。

```bash
./bin/xrag data aggregate --local examples/notes \
  --group-by fields.team --distinct-by fields.record_id --format table

./bin/xrag data aggregate --local examples/notes \
  --group-by fields.team --distinct-by fields.record_id \
  --data '{"filters":[{"field":"fields.minutes","op":"gte","value":45}],"require_complete":true}'
```

| 范围 | 文件数 `data.matched_files` | 全局唯一编号 `data.distinct_count` | 分组数 `total.value` |
|---|---:|---:|---:|
| 全部示例 | 3 | 2 | 2 |
| 处理时长至少 45 分钟 | 2 | 1 | 1 |

每组的 `fields.files` 统计文件数。未启用去重时 `fields.count` 也按文件计数，启用后按组内不同编号计数。同一编号跨组时，不能相加得到全局唯一数。跨库查同一字段也按值去重，若各库的编号不是同一套，分别统计或预先给编号加上来源标识。

分组可省略，最多选三个不同字段。可用 `kb`、`path`、`title` 或 `fields.<属性>`。分组和去重字段在每个命中文件中都须是有效的非空标量。遇到列表、缺失值或不适合比较的编号时，先筛选同类资料或统一属性类型。编号中的前导零有意义时请用引号把它保存成字符串。

过滤条件的 `eq`、`in` 和路径 `prefix` 延用原有规则。`gt`、`gte`、`lt`、`lte` 适用于 `fields.*` 中的数字或有效的 `YYYY-MM-DD` 日期。数字绝对值需小于 2⁵³。文本 `"45"` 不参与数字比较，缺少该属性的文件也不命中。

每组最多给出三份 `support_refs` 供抽查。`summary_ref` 保存总数及去重口径，组的 `ref` 对应统计项。分组在分页前算完。`within` 可以限定到先前的文件或块集合；若来源为候选范围，统计只能说明候选内的情况，要求 `require_complete=true` 会返回 `INCOMPLETE_RESULT`。

如果还没有 Markdown 文件，直接[查本地 CSV、JSONL、SQLite、DuckDB 或 Parquet 表](LOCAL_DATA.md)。只有需要全文检索、共享或按版本回读时才需要导出。
