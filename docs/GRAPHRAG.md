# 用 Microsoft GraphRAG 归纳多份资料

已有 Microsoft GraphRAG 索引时，可以让 XRAG Server 把问题交给 [Global Search](https://microsoft.github.io/graphrag/query/global_search/)，再从综述引用的社区找到候选原文。适合问“多个项目反复出现哪些问题”。要沿一条明确关系查路径和出处，请用 [XRAG 关系检索](PRODUCT_OPERATIONS.md#核对设备到日志事件的路径)。

[参考服务](../scripts/graphrag_peer.py)独立运行，从启动时的索引提供查询和回读。它不负责给文档建索引，也不向 XRAG 导入资料。下文使用同一网络命名空间的两个进程、上游索引名 `reviews` 和本地库 `review-hub`。

## 检查索引

准备一个可信的 GraphRAG 项目，在有 PyArrow 的 Python 3.11 或 3.12 环境中，从 XRAG 源码根目录执行以下命令。将 `/path/to/reviews` 换成实际项目路径。

```bash
python3 scripts/graphrag_peer.py --root /path/to/reviews --kb reviews
```

默认从项目的 `output/` 读取同一次构建的四张 Parquet 表。可用 `--output /path/to/index` 指定其他目录。检查成功会打印索引修订号 `index_revision`、原文块数和报告数，随后退出。此时不会调用模型。

| 文件 | 用途 |
|---|---|
| `entities.parquet` | 提供实体及关联的原文块 |
| `communities.parquet` | 按社区、层级和实体关联报告与原文块 |
| `community_reports.parquet` | 向查询引擎提供社区报告 |
| `text_units.parquet` | 返回对应文本和原始 `document_id` |

参考服务在启动时把索引读入内存。每表最多 5,000 行，文件大小和选定列解压大小各不超过 128 MiB，每个原文块最多 100,000 字符。社区短 ID 必须唯一，社区关联的实体和原文都要存在。换版时请等上游完成构建，再重启服务加载新目录。

## 启动本机服务

在装有 `graphrag==3.3.0` 的独立环境中启动。脚本使用该版本的[查询引擎](https://github.com/microsoft/graphrag/blob/v3.3.0/packages/graphrag/graphrag/query/factory.py)、项目模型设置和提示词。先向适配进程和 XRAG Server 提供同一个环境变量 `XRAG_GRAPHRAG_KEY`，使用独立的随机密钥，要求 16–512 个可见 ASCII 字符且不含空格。只给适配进程提供模型凭据。

```bash
python3 scripts/graphrag_peer.py --root /path/to/reviews --kb reviews \
  --serve --port 8791 --level 2 --max-batches 8
```

服务只监听 `127.0.0.1`。每个实例绑定一个上游库。能查本地绑定的读者都能访问该索引中的资料，请按读者权限拆分索引和本地库。

**发起查询会把问题和社区报告内容发给 GraphRAG 项目配置的模型，可能产生费用。** `--level` 是社区层级上限。`--max-batches` 默认允许 8 批，超过时在首次 map 请求前终止。汇总、模型重试和计费由上游配置控制。一个实例同时只处理一次生成，等待上限为 38 秒。超时后需在模型侧核对实际执行和费用。

## 绑定、查询和回读

假设已配置名为 `team` 的管理员连接。创建新的本地库后，读取当前设置并核对 [JSON 模板](../examples/kb-graphrag.json)里的 `expected_revision`。模板按新库的修订号 0 编写。已有库请先合并完整设置并使用当前修订号，按库设置的 `providers` 会整体覆盖服务级默认配置。

```bash
./bin/xrag kb create review-hub --name 跨项目复盘 --profile team
./bin/xrag kb settings review-hub --profile team
./bin/xrag kb settings review-hub --profile team --data @examples/kb-graphrag.json
```

模板里 `kind` 为 `graphrag`，`kbs` 须与服务启动时的 `--kb` 一致。下例通过 `external_providers` 只选择 `graphrag-global`。普通 `+ask` 默认关闭外部查询，要联查本地资料需显式开启 `external`。

```bash
./bin/xrag search external '多个项目反复出现哪些故障？' --profile team --kb review-hub \
  --data '{"external_providers":["graphrag-global"]}'
./bin/xrag +ask '日志写入异常有哪些共同原因？' --profile team --kb review-hub \
  --data '{"external":true,"external_providers":["graphrag-global"]}'
```

先看结果的 `fields.evidence_kind`。

- `generated` 是模型综述。`cited_reports` 列出能与本次上下文对应的报告短 ID，`unresolved_citations` 统计未能对应的数字 ID，`usage` 记录引擎报告的调用次数和 token 估算。
- `text_unit` 是所引社区的候选原文。用 `document_id` 和 `text_unit_id` 定位，查看 `candidate_report_ids` 核对关联的报告 ID。每个块只列一次，最多附 10 个报告 ID。同属一个社区只说明值得核对，引用前请逐条检查结论、因果与条件。

用单条结果的完整 `ref` 替换下例中的 `REF`，在原连接和本地库上回读。

```bash
./bin/xrag files read --profile team --kb review-hub --ref REF --data '{"offset":0,"length":500}'
```

`offset` 从 0 开始，`length` 最多 100,000，均按该条文本的 Unicode 码点计算。返回 `data.next_offset` 时，在下一次请求中把它传给 `offset`，沿用原引用。原文块缺少整篇文档的行号，传入正数 `context_lines` 时仍按块回读，返回 `context_omitted=true`，不拼接相邻块。

## 结果不足或引用失效

- 仅识别类似 `[Data: Reports (0, 2)]` 的报告引用。所有 map 要点均为零分、最终答案缺少可识别引用或引用全部落在本轮报告范围之外时，返回 `GRAPHRAG_INSUFFICIENT_EVIDENCE`。请核对提问范围、索引覆盖和自定义提示词。
- 全局查询不支持本地 `filters`、`within` 或保证全量的统计。Server 最多向该服务请求 100 条、合计 200,000 字符的候选，翻页只遍历已取得的结果。模型、索引版本、批次上限或服务状态异常时，检查服务启动输出和 GraphRAG 项目配置。
- [外部结果引用](RETRIEVAL.md#阅读原文)依赖本地结果缓存。服务只在内存保留最近 64 条不同的生成综述，重启后需要重新查询。旧索引的原文引用不能读取新版本，服务绑定变化后也需重新检索。

## 离线检查

在源码根目录运行 `python3 -m unittest discover -s scripts -p 'test_graphrag_peer.py'`。默认使用标准库和合成数据测试本地 HTTP 协议、引用与续读。设置 `XRAG_TEST_GRAPHRAG_PARQUET=1` 可启用 PyArrow 合成表测试。

在已安装 `graphrag==3.3.0` 和 PyArrow 的环境中，无需准备索引即可验证查询引擎。下面的命令在临时目录创建四张表，运行 Global Search 的分组与归并，检查两个社区同时进入上下文时，只回读回答所引用社区的原文。

```bash
XRAG_TEST_GRAPHRAG_SDK=1 python3 -m unittest discover -s scripts -p 'test_graphrag_peer.py' -v
```

要另测自己的索引，可将 `XRAG_TEST_GRAPHRAG_INDEX` 指向可信的四表目录。两项 SDK 测试可以同时运行，均替换分词器和模型并禁止网络连接。
