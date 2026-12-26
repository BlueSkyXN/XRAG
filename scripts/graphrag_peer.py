#!/usr/bin/env python3
"""用 Microsoft GraphRAG Global Search 为一个上游 KB 提供 XRAG 外部查询和回读。"""
from __future__ import annotations

import argparse
import asyncio
from collections import OrderedDict, deque
from dataclasses import dataclass
import hashlib
import hmac
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from importlib.metadata import version
import json
import logging
import os
from pathlib import Path
import re
import sys
import threading


# 使用固定版本的非流式引擎，读取各阶段用量及实际进入上下文的报告标识。
SDK = "3.3.0"
COLUMNS = {
    "text_units": ("id", "document_id", "text"),
    "communities": ("community", "level", "text_unit_ids", "id", "title", "parent", "children", "entity_ids"),
    "community_reports": ("id", "community", "level", "title", "full_content", "summary", "rank"),
    "entities": ("id", "human_readable_id", "title", "type", "description", "text_unit_ids", "degree"),
}
MAX_READ = 100_000
MAX_BODY = 64 * 1024
MAX_QUERY = 4096
MAX_ROWS = 5_000
MAX_INPUT = 128 * 1024 * 1024
ID = re.compile(r"[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}")


class InvalidSnapshot(ValueError):
    """只包含定位信息和修复方法，不回显索引内容。"""


def identifier(value, field):
    if type(value) is int:
        value = str(value)
    if not isinstance(value, str) or not ID.fullmatch(value):
        raise InvalidSnapshot(f"{field} 需要稳定的数字、字母、点、短横线或下划线 ID，最多 128 个字符")
    return value


def check_text(value, field):
    if not isinstance(value, str) or not value.strip() or "\x00" in value:
        raise InvalidSnapshot(f"{field} 需要非空文本，且不能包含空字符")


def integer(value, field):
    if isinstance(value, str) and re.fullmatch(r"[0-9]{1,18}", value):
        value = int(value)
    if type(value) is not int or value < 0:
        raise InvalidSnapshot(f"{field} 需要非负整数")
    return value


def unique_fields(pairs):
    obj = {}
    for key, value in pairs:
        if key in obj:
            raise ValueError("请求字段不能重复")
        obj[key] = value
    return obj


def community_key(row):
    return integer(row["community"], "community"), integer(row["level"], "level")


def parquet_rows(path, fields):
    try:
        import pyarrow.parquet as pq
    except ImportError as exc:
        raise InvalidSnapshot("读取 Parquet 需要 PyArrow，请在已安装 PyArrow 的环境运行") from exc
    try:
        with pq.ParquetFile(path) as table:
            if table.metadata.num_rows > MAX_ROWS or not set(fields) <= set(table.schema_arrow.names):
                raise InvalidSnapshot(f"{path.name} 行数超限或缺少必需列，请核对 GraphRAG 输出版本")
            size = 0
            for i in range(table.num_row_groups):
                group = table.metadata.row_group(i)
                for j in range(group.num_columns):
                    col = group.column(j)
                    if col.path_in_schema.split(".")[0] in fields:
                        size += col.total_uncompressed_size
            if size > MAX_INPUT:
                raise InvalidSnapshot(f"{path.name} 选定列解压后超过 128 MiB，请拆分索引")
            for batch in table.iter_batches(batch_size=64, columns=list(fields)):
                yield from batch.to_pylist()
    except InvalidSnapshot:
        raise
    except (ValueError, OSError, TypeError) as exc:
        raise InvalidSnapshot(f"{path.name} 读取失败，请核对 Parquet 文件") from exc


def digest(value):
    return hashlib.sha256(json.dumps(value, ensure_ascii=False, separators=(",", ":"),
                                     sort_keys=True, allow_nan=False).encode()).hexdigest()


def load_tables(root):
    paths = {name: root / (name + ".parquet") for name in COLUMNS}

    def inventory():
        out = {}
        for name, path in paths.items():
            if path.is_symlink() or not path.is_file() or path.stat().st_size > MAX_INPUT:
                raise InvalidSnapshot(f"请提供不超过 128 MiB 的普通文件 {path.name}")
            info = path.stat()
            out[name] = (info.st_dev, info.st_ino, info.st_size, info.st_mtime_ns)
        return out

    before = inventory()
    tables = {name: list(parquet_rows(path, COLUMNS[name])) for name, path in paths.items()}
    if inventory() != before:
        raise InvalidSnapshot("读取期间索引已变动，请指向一次已完成的构建")
    return tables


class Index:
    """所有回读都来自启动时载入的同一份索引，查询过程中不再访问磁盘。"""

    def __init__(self, kb, tables):
        if not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}", kb):
            raise InvalidSnapshot("--kb 需要简单的 KB ID")
        if not all(tables.get(name) for name in COLUMNS):
            raise InvalidSnapshot("四张索引表都需要至少一条记录")
        self.kb = kb
        self.revision = digest([kb, {name: digest(rows) for name, rows in tables.items()}])
        self.units = {}
        self.by_ref = {}
        for row in tables["text_units"]:
            uid = identifier(row["id"], "text_units.id")
            doc = identifier(row["document_id"], "text_units.document_id")
            body = row["text"]
            check_text(body, "text_units.text")
            if uid in self.units or len(body) > MAX_READ:
                raise InvalidSnapshot("原文块 ID 重复或长度超过 100000 字符，请重新切分")
            ref = "gu_" + digest([self.revision, uid])
            unit = {"kind": "text_unit", "kb": kb, "path": f"text_units/{uid}", "ref": ref,
                    "title": f"候选原文 · {doc}", "text": body, "fields": {
                        "evidence_kind": "text_unit", "index_revision": self.revision,
                        "document_id": doc, "text_unit_id": uid}}
            self.units[uid] = unit
            self.by_ref[ref] = unit
        entities = set()
        for row in tables["entities"]:
            eid = identifier(row["id"], "entities.id")
            links = row["text_unit_ids"]
            if (eid in entities or not isinstance(links, list)
                    or any(identifier(uid, "entities.text_unit_ids") not in self.units for uid in links)):
                raise InvalidSnapshot("实体 ID 重复或关联原文缺失，请检查 entities 表")
            entities.add(eid)
        members = {}
        short_ids = set()
        for row in tables["communities"]:
            key = community_key(row)
            if key[0] in short_ids:
                raise InvalidSnapshot("社区短 ID 重复，请检查 communities 表")
            short_ids.add(key[0])
            eids = row["entity_ids"]
            if not isinstance(eids, list) or not eids or not all(
                    identifier(eid, "communities.entity_ids") in entities for eid in eids):
                raise InvalidSnapshot("社区关联的实体缺失，请使用同一版索引")
            ids = row["text_unit_ids"]
            if not isinstance(ids, list) or not ids or len(ids) > MAX_ROWS:
                raise InvalidSnapshot("每个社区都需要非空的 text_unit_ids 列表")
            ids = list(dict.fromkeys(identifier(x, "text_unit_ids") for x in ids))
            if not all(uid in self.units for uid in ids):
                raise InvalidSnapshot("社区关联的原文缺失，请使用同一版索引")
            members[key] = ids
        self.reports = {}
        seen = set()
        for row in tables["community_reports"]:
            key = community_key(row)
            rid = identifier(row["id"], "community_reports.id")
            check_text(row["full_content"], "community_reports.full_content")
            # GraphRAG 3.3 在 Reports 上下文中使用 community 作为短 ID，不能跨层歧义。
            if key not in members or str(key[0]) in self.reports or rid in seen:
                raise InvalidSnapshot("报告缺少对应社区，或报告 ID、社区短 ID 存在歧义")
            seen.add(rid)
            self.reports[str(key[0])] = (rid, members[key])


@dataclass(frozen=True)
class Result:
    answer: str
    reports: list[str]
    usage: dict


class PeerError(Exception):
    def __init__(self, status, code):
        super().__init__(code)
        self.status, self.code = status, code


def check_batches(parts):
    # SDK 在调用失败或无法解析响应时可能给出空回答和零分。
    if not parts or any(not part.output_tokens or not any(
            isinstance(point.get("answer"), str) and point["answer"].strip() for point in part.response)
            for part in parts):
        raise PeerError(502, "GRAPHRAG_MAP_FAILED")


def checked_result(raw):
    check_batches(raw.map_responses)
    # 全零分时 SDK 会给出默认答复，且不执行 reduce。
    if not any(point["score"] > 0 for batch in raw.map_responses for point in batch.response):
        raise PeerError(422, "GRAPHRAG_INSUFFICIENT_EVIDENCE")
    if not isinstance(raw.response, str) or not raw.response.strip() or len(raw.response) > MAX_READ:
        raise PeerError(502, "GRAPHRAG_ANSWER_INVALID")
    reports = [str(x) for x in raw.context_data["reports"]["id"].tolist()]
    if not set(cited_reports(raw.response)).intersection(reports):
        raise PeerError(422, "GRAPHRAG_INSUFFICIENT_EVIDENCE")
    return Result(raw.response, reports,
                  {"llm_calls": raw.llm_calls, "prompt_tokens": raw.prompt_tokens,
                   "output_tokens": raw.output_tokens})


def microsoft_search(root, tables, level, max_batches):
    if version("graphrag") != SDK:
        raise InvalidSnapshot(f"请在安装了 graphrag=={SDK} 的独立环境中运行")
    import pandas as pd
    from graphrag.callbacks.noop_query_callbacks import NoopQueryCallbacks
    from graphrag.config.load_config import load_config
    from graphrag.query.factory import get_global_search_engine
    from graphrag.query.indexer_adapters import (
        read_indexer_communities, read_indexer_entities, read_indexer_reports,
    )
    from graphrag.utils.api import load_search_prompt

    class BatchLimit(NoopQueryCallbacks):
        def on_map_response_start(self, map_response_contexts):
            if not 1 <= len(map_response_contexts) <= max_batches:
                raise PeerError(422, "GRAPHRAG_BATCH_LIMIT")

        def on_map_response_end(self, map_response_outputs):
            check_batches(map_response_outputs)

    config = load_config(root)
    gs = config.global_search
    communities = pd.DataFrame(tables["communities"])
    reports = pd.DataFrame(tables["community_reports"])
    selected = read_indexer_reports(reports, communities, community_level=level)
    if not selected:
        raise InvalidSnapshot("选定层级没有可用的社区报告，请核对 --level")
    engine = get_global_search_engine(
        config, reports=selected, entities=read_indexer_entities(pd.DataFrame(tables["entities"]), communities, level),
        communities=read_indexer_communities(communities, reports), response_type="multiple paragraphs",
        map_system_prompt=load_search_prompt(gs.map_prompt), reduce_system_prompt=load_search_prompt(gs.reduce_prompt),
        general_knowledge_inclusion_prompt=load_search_prompt(gs.knowledge_prompt), callbacks=[BatchLimit()],
    )

    async def search(query):
        return checked_result(await engine.search(query=query))

    return search


def cited_reports(answer):
    """只接受微软默认提示词的报告引用语法，不把正文中的数字当成出处。"""
    ids = {}
    for group in re.findall(r"\[Data:\s*Reports\s*\(([^)\]\n]{1,512})\)\s*\]", answer, re.I):
        for token in group.split(","):
            item = token.strip()
            if re.fullmatch(r"[0-9]{1,18}", item):
                ids[item] = None
    return list(ids)


def positive_int(value, maximum):
    if type(value) is not int or not 1 <= value <= maximum:
        raise PeerError(400, "INVALID_ARGUMENT")
    return value


class Peer:
    def __init__(self, index, search, timeout=38):
        self.index, self.search, self.timeout = index, search, timeout
        self.busy = threading.Lock()
        self.loop = asyncio.new_event_loop()
        self.answers = OrderedDict()
        self.lock = threading.Lock()

    def close(self):
        with self.busy:
            self.loop.run_until_complete(self.loop.shutdown_asyncgens())
            self.loop.close()

    def request(self, path, body):
        if not isinstance(body, dict) or body.get("kbs") != [self.index.kb]:
            raise PeerError(403, "KB_FORBIDDEN")
        if path == "/v1/files/read":
            ref = body.get("ref")
            if not isinstance(ref, str) or set(body) - {"kbs", "ref", "offset", "length", "context_lines"}:
                raise PeerError(400, "INVALID_ARGUMENT")
            with self.lock:
                row = self.index.by_ref.get(ref) or self.answers.get(ref)
            if row is None:
                raise PeerError(410, "REF_GONE")
            length = positive_int(body.get("length", MAX_READ), MAX_READ)
            offset = body.get("offset", 0)
            context = body.get("context_lines", 0)
            text = row["text"]
            if (type(offset) is not int or not 0 <= offset <= len(text)
                    or type(context) is not int or not 0 <= context <= 500):
                raise PeerError(400, "INVALID_ARGUMENT")
            end = min(offset + length, len(text))
            data = {**row, "text": text[offset:end], "offset": offset, "length": end - offset,
                    "total_chars": len(text), "next_offset": end if end < len(text) else None,
                    "content_truncated": end < len(text)}
            if context:
                # 四张表没有原文件的完整行号，不能把相邻文本块当作该行窗口。
                data["context_omitted"] = True
            return {"data": data}
        if path != "/v1/ask":
            raise PeerError(404, "NOT_FOUND")
        if (body.get("filters") or body.get("within") or body.get("require_complete")
                or body.get("save_scope", "none") != "none"
                or set(body) - {"kbs", "q", "limit", "max_chars", "compact", "save_scope", "snippet",
                                "filters", "within", "require_complete", "trace", "per_file", "count_by",
                                "graph", "semantic", "schedule", "schedule_budget", "rerank", "include_evidence"}):
            raise PeerError(422, "FILTER_UNSUPPORTED")
        query = body.get("q")
        if not isinstance(query, str) or not query.strip() or len(query) > MAX_QUERY:
            raise PeerError(400, "INVALID_QUERY")
        limit = positive_int(body.get("limit", 10), 100)
        budget = positive_int(body.get("max_chars", 200_000), 200_000)
        if not self.busy.acquire(blocking=False):
            raise PeerError(429, "GRAPHRAG_BUSY")
        try:
            result = self.loop.run_until_complete(asyncio.wait_for(self.search(query), timeout=self.timeout))
            return self.results(result, limit, budget)
        except asyncio.TimeoutError as exc:
            raise PeerError(504, "GRAPHRAG_TIMEOUT") from exc
        except PeerError:
            raise
        except Exception as exc:
            raise PeerError(502, "GRAPHRAG_QUERY_FAILED") from exc
        finally:
            self.busy.release()

    def results(self, result, limit, budget):
        context = set(result.reports)
        if not context or not context.issubset(self.index.reports):
            raise PeerError(502, "GRAPHRAG_CONTEXT_INVALID")
        cited = cited_reports(result.answer)
        resolved = [x for x in cited if x in context]
        # 引用只能缩小引擎给出的上下文。社区归属只是核对线索，不证明模型概括成立。
        candidates = {}
        # 轮流取各份报告的候选，避免大社区占满整页。重叠原文只交付一次。
        groups = deque((rid, iter(members)) for rid, members in
                       (self.index.reports[short] for short in resolved))
        while groups:
            rid, members = groups.popleft()
            for uid in members:
                reports = candidates.setdefault(uid, [])
                if len(reports) < 10:
                    reports.append(rid)
                if len(reports) == 1:
                    groups.append((rid, members))
                    break
        ref = "ga_" + digest([self.index.revision, result.answer, result.reports, result.usage])
        answer = {"kind": "generated", "kb": self.index.kb, "ref": ref, "path": f"global/{ref}",
                  "title": "GraphRAG 全局综述（模型生成）", "text": result.answer, "fields": {
                      "evidence_kind": "generated", "index_revision": self.index.revision,
                      "context_reports": len(context), "cited_reports": resolved,
                      "unresolved_citations": len(cited) - len(resolved), "candidate_units": len(candidates),
                      "usage": result.usage}}
        with self.lock:
            self.answers[ref] = answer
            self.answers.move_to_end(ref)
            if len(self.answers) > 64:
                self.answers.popitem(last=False)
        items = []
        truncated = False
        for uid in [None, *candidates]:
            if len(items) >= limit or budget <= 0:
                truncated = True
                break
            row = answer
            if uid is not None:
                unit = self.index.units[uid]
                row = {**unit, "fields": {**unit["fields"], "candidate_report_ids": candidates[uid]}}
            excerpt = row["text"][:budget]
            more = len(excerpt) < len(row["text"])
            truncated |= more
            items.append({**row, "text": excerpt, "content_truncated": more})
            budget -= len(excerpt)
        return {"items": items, "returned": len(items), "usage": result.usage,
                "coverage": {"execution_partial": False, "display_truncated": truncated,
                             "approximate": True, "consistency": "upstream_live", "scope_basis": "ranked"}}


class Handler(BaseHTTPRequestHandler):
    def setup(self):
        super().setup()
        self.connection.settimeout(5)

    def log_message(self, *args):
        pass  # 问题、凭据和引用不写入访问日志。

    def do_POST(self):
        try:
            auth = self.headers.get("Authorization", "").encode("latin1")
            if not hmac.compare_digest(auth, self.server.auth):
                raise PeerError(401, "UNAUTHORIZED")
            if (self.headers.get("Transfer-Encoding") or len(self.headers.get_all("Content-Length", [])) != 1
                    or self.headers.get_content_type() != "application/json"):
                raise PeerError(400, "INVALID_REQUEST")
            size = positive_int(int(self.headers["Content-Length"]), MAX_BODY)
            body = json.loads(self.rfile.read(size).decode("utf-8-sig"), object_pairs_hook=unique_fields)
            status, data = 200, self.server.peer.request(self.path, body)
        except PeerError as exc:
            status, data = exc.status, {"failure": {"code": exc.code}}
        except (ValueError, RecursionError):
            status, data = 400, {"failure": {"code": "INVALID_ARGUMENT"}}
        except Exception:
            status, data = 502, {"failure": {"code": "GRAPHRAG_QUERY_FAILED"}}
        if self.path == "/v1/files/read" and status >= 400:
            # XRAG 的单条回读按 error.code 识别过期引用及区间错误，保留原 peer 的 failure 字段。
            data["error"] = data["failure"]
        raw = json.dumps(data, ensure_ascii=False, allow_nan=False).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json; charset=utf-8")
        self.send_header("Content-Length", str(len(raw)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(raw)


def validate_key(key):
    if not re.fullmatch(r"[!-~]{16,512}", key):
        raise InvalidSnapshot("请通过 XRAG_GRAPHRAG_KEY 提供独立的 16–512 位可见 ASCII 密钥")


def listener(peer, port, key):
    validate_key(key)
    server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    server.auth = ("Bearer " + key).encode()
    server.peer = peer
    return server


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", required=True, type=Path, help="可信的 GraphRAG 项目目录")
    parser.add_argument("--output", type=Path, help="索引目录，默认 ROOT/output")
    parser.add_argument("--kb", required=True, help="该实例唯一接受的上游 KB ID")
    parser.add_argument("--level", type=int, default=2, help="社区层级上限，默认 2")
    parser.add_argument("--max-batches", type=int, default=8, help="超限时在 map 前拒绝，默认 8")
    parser.add_argument("--port", type=int, default=8791)
    parser.add_argument("--serve", action="store_true", help="允许模型查询并监听本机，省略时只检查索引")
    args = parser.parse_args(argv)
    if not 0 <= args.level <= 100 or not 1 <= args.max_batches <= 100 or not 1 <= args.port <= 65535:
        parser.error("请核对 --level (0–100)、--max-batches (1–100) 和 --port (1–65535)")
    root = args.root.resolve()
    try:
        tables = load_tables(args.output or root / "output")
        index = Index(args.kb, tables)
        print(json.dumps({"kb": args.kb, "index_revision": index.revision,
                          "text_units": len(index.units), "reports": len(index.reports)}), flush=True)
        if not args.serve:
            return 0
        key = os.environ.get("XRAG_GRAPHRAG_KEY", "")
        validate_key(key)
        os.chdir(root)  # GraphRAG 的自定义提示词以项目目录为基准。
        logging.disable(logging.CRITICAL)
        peer = Peer(index, microsoft_search(root, tables, args.level, args.max_batches))
        del tables
        try:
            with listener(peer, args.port, key) as server:
                print(f"GraphRAG Global Search · 127.0.0.1:{args.port}", flush=True)
                server.serve_forever()
        finally:
            peer.close()
    except KeyboardInterrupt:
        return 0
    except InvalidSnapshot as exc:
        print(str(exc), file=sys.stderr)
        return 2
    except Exception:
        print(f"启动失败，请检查 Parquet、graphrag=={SDK}、项目设置、模型配置和本机端口", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
