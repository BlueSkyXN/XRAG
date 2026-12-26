# 实时检索 WeKnora

需要用 WeKnora 当前的索引查资料、按命中回读分块时，在 XRAG Server 登记外部服务。需要把解析好的文本发布为 XRAG 本地版本、离线检索或按本地文件精确计数时，使用[解析文本导入](LIFECYCLE_AND_SOURCES.md#weknora-解析文本来源)。两种方式可以独立配置。

## 为一个本地库登记服务

以下示例假设已配置 `team` 连接，且本地库 `demo` 刚创建。用管理员连接执行 `./bin/xrag kb settings demo --profile team` 读取当前设置。把下面的请求保存为 `wk-settings.json`，替换服务地址、上游知识库 ID 和 `expected_revision`。对已有库，请把示例中的条目合并到完整设置里。按库指定 `providers` 会整体覆盖服务级默认配置，需保留原有模型和其他服务。

```json
{
  "expected_revision": 0,
  "settings": {
    "providers": {
      "external": [
        {
          "id": "wk",
          "kind": "weknora",
          "url": "https://weknora.example",
          "kbs": ["kb-1"],
          "key": "env:WEKNORA_API_KEY",
          "auth_header": "X-API-Key"
        }
      ]
    }
  }
}
```

- `url` 填 WeKnora 服务根地址，不附加 `/api/v1`、凭据、查询参数或片段。一个服务只绑定一个上游库。多个库分别登记不同的 `id`，跨本地库同时查询时，同名服务必须指向同一绑定。
- 默认用 `X-API-Key`。在 Server 运行环境配置 `WEKNORA_API_KEY`，建议使用只对目标库开放检索权限的密钥。也可改用 `"auth_header": "Authorization"` 和 `"key": "file:/run/secrets/weknora-token"`，文件仅放令牌，Server 自动加上 `Bearer ` 前缀。保存配置时不读取凭据。
- 上游看到的是 Server 的身份。请只给获准查看这批上游资料的读者开放本地库。若写入[服务级配置](CONNECTIONS.md)，所有继承该配置的库都会使用同一绑定。查询可能触发 WeKnora 配置的向量模型，费用和日志由上游管理。

```bash
./bin/xrag kb settings demo --profile team --data @wk-settings.json
./bin/xrag search external E203 --profile team --kb demo --limit 5 --data '{"external_providers":["wk"]}'
```

上面的请求只查询 `wk`。普通 `+ask` 默认不外发到这些服务，需要联合检索时显式传 `--data '{"external":true,"external_providers":["wk"]}'`。省略 `external_providers` 将查询所选库中全部启用的服务。配置后无需为实时检索构建本地索引。

## 核对一次命中

在结果里找 `items[].fields.knowledge_id`，它对应 WeKnora 文档 ID，也对应解析导入时的 `<knowledge_id>.md`。核对同一份资料时还要确认服务和 `knowledge_base_id` 相同。`chunk_id` 和 `content_revision` 标识命中分块及修订号，`knowledge_updated_at` 和 `content_sha256` 分别记录文档更新时间和分块正文摘要。

`chunk_type` 标明来源。譬如 `text` 是文本块，`summary` 是摘要，`image_ocr` 是图片识别文字。回读返回该类型分块的当前内容，不下载原始附件。结果中的 `weknora/<服务 ID>/<文档 ID>` 是展示路径。请使用同一连接和原结果的单条 `ref` 回读，不要按展示路径读本地文件。

```bash
./bin/xrag files read --profile team --kb demo --ref REF --data '{"offset":0,"length":500}'
```

将 `REF` 换成搜索结果的完整 `ref`。如有 `data.next_offset`，下一次沿用该引用并把 `offset` 改为此值。偏移和长度按 Unicode 码点计算。外部引用依赖 XRAG 的查询结果缓存，通常有效 10 分钟，不支持批量回读或按整篇文档提供 `context_lines`。

## 检索范围和失败处理

适配器按 WeKnora v0.9.1 的[混合检索参数和命中结构](https://github.com/Tencent/WeKnora/blob/v0.9.1/internal/types/search.go)及[读取路由](https://github.com/Tencent/WeKnora/blob/v0.9.1/internal/router/routes_knowledge.go)工作。

1. 向 `POST /api/v1/knowledge-bases/{kb}/hybrid-search` 发送 `query_text`、`match_count` 和 `skip_context_enrichment=true`。只取本次指定的前 `limit` 个候选，默认 10，最多 100。WeKnora 不提供全库命中总数，`results.page` 只能浏览 XRAG 已缓存的候选。缓存页保留检索时的片段，引用前请再回读。
2. 对每份命中文档调用一次 `GET /api/v1/knowledge/{knowledge_id}`，对每个命中调用 `GET /api/v1/chunks/by-id/{chunk_id}`。核对文档及块的归属、启用状态和正文，并从块详情取得修订号。一次检索的所有上游调用共用 45 秒超时，也受调用方更短的截止时间限制。
3. 按引用回读时重新读取文档和分块。只要文档更新时间、分块类型、修订号或正文摘要改变，就需要重新检索。服务绑定、认证头或凭据引用改变后也需要重新检索。上游的多个读取请求没有跨接口事务，无法保证同一时刻的全库快照。

| 遇到的情况 | 处理方式 |
|---|---|
| `FILTER_UNSUPPORTED` 或 `INCOMPLETE_RESULT` | 实时检索不支持本地 `filters`、`within` 或保证全量的查询。收到上游部分结果、重复命中、文档未就绪等情况也会中止，避免给出误导性的空结果或半份结果。 |
| `REF_GONE`、`REF_WITHDRAWN` 或 `SOURCE_CHANGED` | 资料已变化、不可用或停用。重新检查上游资料，再发起新查询。 |
| `REF_ORIGIN_MISMATCH` 或 `VERSION_CONFLICT` | 核对绑定、同名服务配置、文档与块归属，避免从其他库取回同名资料。 |
| `PERMISSION_DENIED`、`CREDENTIAL_UNAVAILABLE` 或 `BACKEND_UNAVAILABLE` | 检查本地库范围、Server 对凭据的读取权限、上游权限、接口版本与可用性。 |
