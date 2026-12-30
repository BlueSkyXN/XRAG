"""本地协议、固定索引与回读检查。默认不加载 GraphRAG 或调用模型。"""
import asyncio
from http.client import HTTPConnection
import json
import os
from pathlib import Path
import secrets
import tempfile
from types import SimpleNamespace
import threading
import unittest
from unittest.mock import patch

import graphrag_peer as gr


def tables():
    return {
        "text_units": [{"id": f"u{i}", "document_id": f"d{i}", "text": f"原文 {i}，请核对。\r\n下一行"}
                       for i in range(3)],
        "communities": [{"level": 1, "community": 0, "text_unit_ids": ["u0", "u1"], "entity_ids": ["e0"]},
                        {"level": 1, "community": 1, "text_unit_ids": ["u1"], "entity_ids": ["e0"]},
                        {"level": 1, "community": 2, "text_unit_ids": ["u2"], "entity_ids": ["e0"]}],
        "community_reports": [{"level": 1, "id": f"r{i}", "community": i, "full_content": f"报告 {i}"}
                              for i in range(3)],
        "entities": [{"id": "e0", "text_unit_ids": ["u0", "u1", "u2"]}],
    }


async def search(query):
    return gr.Result(query + " [Data: Reports (0, 1, 2, 99, +more)]", ["0", "1"], {"llm_calls": 2})


class PeerTests(unittest.TestCase):
    def setUp(self):
        self.index = gr.Index("reviews", tables())
        self.peer = gr.Peer(self.index, search)
        self.addCleanup(self.peer.close)

    def ask(self, **options):
        return self.peer.request("/v1/ask", {"kbs": ["reviews"], "q": "归纳原因", **options})

    def read(self, ref, **options):
        return self.peer.request("/v1/files/read", {"kbs": ["reviews"], "ref": ref, **options})["data"]

    def test_citations_are_intersected_with_actual_context(self):
        out = self.ask()
        self.assertEqual(out["returned"], 3)
        summary, first, second = out["items"]
        self.assertEqual(summary["fields"]["evidence_kind"], "generated")
        self.assertEqual(summary["fields"]["unresolved_citations"], 2)
        self.assertEqual(summary["fields"]["cited_reports"], ["0", "1"])
        self.assertEqual(first["fields"]["candidate_report_ids"], ["r0"])
        self.assertCountEqual(second["fields"]["candidate_report_ids"], ["r0", "r1"])
        self.assertEqual(self.read(summary["ref"])["text"], summary["text"])
        self.assertEqual(self.read(first["ref"])["text"], tables()["text_units"][0]["text"])
        self.assertNotIn("原文 2", json.dumps(out, ensure_ascii=False))
        self.assertEqual(out["usage"]["llm_calls"], 2)

    def test_uncited_summary_never_implies_an_original(self):
        out = self.peer.results(gr.Result("正文中有 0 和 1。", ["0", "1"], {}), 10, 100)
        self.assertEqual(out["returned"], 1)
        self.assertEqual(out["items"][0]["fields"]["candidate_units"], 0)
        with self.assertRaisesRegex(gr.PeerError, "CONTEXT_INVALID"):
            self.peer.results(gr.Result("答案", ["99"], {}), 10, 100)

    def test_sdk_output_requires_an_actual_context_citation(self):
        raw = SimpleNamespace(
            map_responses=[SimpleNamespace(output_tokens=5, response=[{"answer": "要点", "score": 80}])],
            context_data={"reports": {"id": SimpleNamespace(tolist=lambda: [0, 1])}},
            llm_calls=2, prompt_tokens=10, output_tokens=5)
        for answer in ("正文中有 0 和 1。", "自造引用 [Data: Reports (2)]"):
            raw.response = answer
            with self.assertRaisesRegex(gr.PeerError, "INSUFFICIENT_EVIDENCE") as error:
                gr.checked_result(raw)
            self.assertEqual(error.exception.status, 422)
        raw.response = "有出处 [Data: Reports (1, 2)]"
        result = gr.checked_result(raw)
        self.assertEqual(result.reports, ["0", "1"])
        self.assertEqual(result.usage, {"llm_calls": 2, "prompt_tokens": 10, "output_tokens": 5})

    def test_first_page_has_room_for_more_than_one_community(self):
        result = gr.Result("主题 [Data: Reports (0, 2)]", ["0", "2"], {})
        page = self.peer.results(result, 3, 1000)
        self.assertEqual([r["fields"]["text_unit_id"] for r in page["items"][1:]], ["u0", "u2"])
        self.assertEqual(page["items"][0]["fields"]["candidate_units"], 3)
        self.assertTrue(page["coverage"]["display_truncated"])

    def test_read_is_pinned_and_summary_retention_is_bounded(self):
        summary, unit, *_ = self.ask()["items"]
        for i in range(64):
            self.ask(q=str(i))
        with self.assertRaisesRegex(gr.PeerError, "REF_GONE"):
            self.read(summary["ref"])
        self.assertEqual(self.read(unit["ref"])["fields"]["text_unit_id"], "u0")
        changed = tables()
        changed["text_units"][0]["text"] = "新版本"
        self.assertIn(unit["ref"], gr.Index("reviews", tables()).by_ref)
        self.assertNotIn(unit["ref"], gr.Index("reviews", changed).by_ref)
        self.assertNotIn(unit["ref"], gr.Index("other", tables()).by_ref)

    def test_ranges_preserve_unicode_and_do_not_invent_document_lines(self):
        summary, unit, *_ = self.ask(q="🪴归纳", schedule=True, schedule_budget={"context_lines": 4})["items"]
        for item in (summary, unit):
            ref, text = item["ref"], item["text"]
            first = self.read(ref, offset=0, length=2, context_lines=2)
            self.assertEqual(first["text"], text[:2])
            self.assertEqual(first["next_offset"], 2)
            self.assertTrue(first["context_omitted"])
            self.assertNotIn("window", first)
            rest = self.read(ref, offset=first["next_offset"])
            self.assertEqual(first["text"] + rest["text"], text)
            self.assertEqual(rest["ref"], ref)
            self.assertEqual(rest["offset"] + rest["length"], rest["total_chars"])
            self.assertIsNone(rest["next_offset"])
            self.assertFalse(rest["content_truncated"])
            self.assertEqual(self.read(ref, offset=len(text))["text"], "")
            for options in ({"offset": -1}, {"offset": True}, {"offset": len(text) + 1},
                            {"length": 0}, {"length": 100001}, {"context_lines": 501},
                            {"context_lines": False}, {"path": "unrelated"}):
                with self.subTest(options=options), self.assertRaisesRegex(gr.PeerError, "INVALID_ARGUMENT"):
                    self.read(ref, **options)

    def test_reject_broken_and_ambiguous_indexes(self):
        for target, row, patch in [
                ("communities", 1, {"text_unit_ids": ["unknown"]}),
                ("communities", 1, {"text_unit_ids": []}),
                ("communities", 1, {"community": 0, "level": 2}),
                ("communities", 2, {"entity_ids": ["unknown"]}),
                ("entities", 0, {"text_unit_ids": ["unknown"]}),
                ("community_reports", 2, {"level": 3}),
                ("community_reports", 1, {"community": 0}),
                ("community_reports", 0, {"id": "r1"}),
                ("text_units", 1, {"id": "u0"}),
                ("text_units", 2, {"text": "中" * (gr.MAX_READ + 1)})]:
            with self.subTest(target=target, row=row), self.assertRaises(gr.InvalidSnapshot):
                data = tables()
                data[target][row].update(patch)
                gr.Index("reviews", data)

    def test_limits_and_scope_before_model(self):
        for patch in [{"filters": [{"field": "team"}]}, {"within": "local"}, {"require_complete": True},
                      {"limit": True}, {"q": ""}, {"q": "x" * 4097}, {"path": "unknown"}, {"kbs": ["other"]}]:
            with self.subTest(patch=patch), self.assertRaises(gr.PeerError):
                self.ask(**patch)
        self.assertFalse(self.peer.answers)
        out = self.ask(max_chars=4)
        self.assertTrue(out["coverage"]["display_truncated"])
        self.assertEqual(len(out["items"][0]["text"]), 4)
        self.assertGreater(len(self.read(out["items"][0]["ref"])["text"]), 4)
        self.assertEqual(self.ask(limit=2)["returned"], 2)

    @unittest.skipUnless(os.environ.get("XRAG_TEST_GRAPHRAG_PARQUET") == "1",
                         "设置 XRAG_TEST_GRAPHRAG_PARQUET=1 后使用 PyArrow 测试合成索引")
    def test_parquet_matches_stable_evidence(self):
        import pyarrow as pa
        import pyarrow.parquet as pq
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            data = tables()
            for name, rows in data.items():
                for row in rows:
                    for column in gr.COLUMNS[name]:
                        row.setdefault(column, None)
                pq.write_table(pa.Table.from_pylist(rows), root / (name + ".parquet"))
            index = gr.Index("reviews", gr.load_tables(root))
            self.assertEqual(index.revision, gr.Index("reviews", data).revision)
            self.assertEqual(index.units["u0"]["text"], data["text_units"][0]["text"])
            (root / "entities.parquet").unlink()
            with self.assertRaisesRegex(gr.InvalidSnapshot, "entities.parquet"):
                gr.load_tables(root)

    def test_busy_timeout_and_failure_are_explicit(self):
        with self.peer.busy, self.assertRaisesRegex(gr.PeerError, "BUSY"):
            self.ask()
        self.peer.search, self.peer.timeout = lambda _: asyncio.sleep(1), .01
        with self.assertRaisesRegex(gr.PeerError, "TIMEOUT"):
            self.ask()
        raw = SimpleNamespace(response="空响应", map_responses=[SimpleNamespace(output_tokens=0)])
        with self.assertRaisesRegex(gr.PeerError, "MAP_FAILED"):
            gr.checked_result(raw)
        with self.assertRaisesRegex(gr.PeerError, "MAP_FAILED"):
            gr.check_batches([SimpleNamespace(output_tokens=20, response=[{"answer": "", "score": 0}])])
        raw.map_responses = [SimpleNamespace(output_tokens=20, response=[{"answer": "资料不足", "score": 0}])]
        with self.assertRaisesRegex(gr.PeerError, "INSUFFICIENT_EVIDENCE") as err:
            gr.checked_result(raw)
        self.assertEqual(err.exception.status, 422)
        self.assertFalse(self.peer.answers)

    def test_http_contract_and_authentication(self):
        key = secrets.token_hex(16)
        with gr.listener(self.peer, 0, key) as server:
            thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": .02})
            thread.start()
            try:
                def post(path, payload, token=key):
                    conn = HTTPConnection(*server.server_address, timeout=3)
                    try:
                        conn.request("POST", path, body=json.dumps(payload).encode(),
                                     headers={"Content-Type": "application/json", "Authorization": "Bearer " + token})
                        response = conn.getresponse()
                        return response.status, json.loads(response.read())
                    finally:
                        conn.close()
                body = {"kbs": ["reviews"], "q": "跨项目问题", "save_scope": "none",
                        "limit": 100, "max_chars": 200000}
                self.assertEqual(post("/v1/ask", body, "missing")[0], 401)
                status, result = post("/v1/ask", body)
                self.assertEqual(status, 200)
                read = {"kbs": ["reviews"], "ref": result["items"][1]["ref"], "length": 100000}
                self.assertEqual(post("/v1/files/read", read)[1]["data"]["fields"]["document_id"], "d0")
                self.assertEqual(post("/v1/files/read", {**read, "kbs": ["elsewhere"]})[0], 403)
                for extra, expected, code in (({"ref": "missing"}, 410, "REF_GONE"),
                                              ({"offset": -1}, 400, "INVALID_ARGUMENT")):
                    status, error = post("/v1/files/read", {**read, **extra})
                    self.assertEqual(status, expected)
                    self.assertEqual(error["error"], {"code": code})
                    self.assertEqual(error["failure"], error["error"])
                status, page = post("/v1/files/read", {**read, "offset": 1, "length": 2, "context_lines": 2})
                self.assertEqual(status, 200)
                self.assertEqual(page["data"]["next_offset"], 3)
                self.assertEqual(page["data"]["text"], result["items"][1]["text"][1:3])
                self.assertEqual(post("/v1/other", body)[0], 404)
                self.assertEqual(post("/v1/ask", {**body, "q": "x" * gr.MAX_BODY})[0], 400)

                async def insufficient(_):
                    raise gr.PeerError(422, "GRAPHRAG_INSUFFICIENT_EVIDENCE")

                self.peer.search = insufficient
                self.assertEqual(post("/v1/ask", body), (422, {"failure": {"code": "GRAPHRAG_INSUFFICIENT_EVIDENCE"}}))
            finally:
                server.shutdown()
                thread.join()


class GraphRAGEngineTests(unittest.TestCase):
    @unittest.skipUnless(os.environ.get("XRAG_TEST_GRAPHRAG_INDEX"),
                         "用已有索引测试时请设置 XRAG_TEST_GRAPHRAG_INDEX")
    def test_global_search_with_local_completion(self):
        self.check_engine(Path(os.environ["XRAG_TEST_GRAPHRAG_INDEX"]))

    @unittest.skipUnless(os.environ.get("XRAG_TEST_GRAPHRAG_SDK") == "1",
                         "设置 XRAG_TEST_GRAPHRAG_SDK=1 后用合成索引测试微软查询引擎")
    def test_global_search_from_synthetic_index(self):
        import pyarrow as pa
        import pyarrow.parquet as pq

        # 两个独立社区都进入上下文。回答只引用社区 1，不能附上社区 2 的原文。
        data = {
            "text_units": [
                dict(id=f"u{i}", document_id=f"d{i}", text=f"原文 {i}，请核对。\r\n下一行")
                for i in (1, 2)],
            "entities": [
                dict(id=f"e{i}", human_readable_id=i, title=f"模块 {i}", type="service",
                     description=f"模块 {i} 的维护记录", text_unit_ids=[f"u{i}"], degree=1)
                for i in (1, 2)],
            "communities": [
                dict(id=f"c{i}", community=i, title=f"社区 {i}", level=0, parent=-1,
                     children=[], entity_ids=[f"e{i}"], text_unit_ids=[f"u{i}"])
                for i in (1, 2)],
            "community_reports": [
                dict(id=f"r{i}", community=i, level=0, title=f"报告 {i}",
                     full_content=f"模块 {i} 的完整报告", summary=f"模块 {i} 的摘要", rank=8.0-i)
                for i in (1, 2)],
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name, rows in data.items():
                pq.write_table(pa.Table.from_pylist(rows), root / (name + ".parquet"))
            out = self.check_engine(root, expected_reports=data["community_reports"])
        summary, source = out["items"]
        self.assertEqual(summary["fields"]["context_reports"], 2)
        self.assertEqual(summary["fields"]["cited_reports"], ["1"])
        self.assertEqual(source["fields"]["candidate_report_ids"], ["r1"])
        self.assertEqual(source["fields"]["text_unit_id"], "u1")
        self.assertEqual(source["fields"]["document_id"], "d1")
        self.assertEqual(source["text"], data["text_units"][0]["text"])

    def check_engine(self, directory, *, expected_reports=None):
        # 静态索引和 SDK 走真实读取、分组及归并。仅替换分词器和模型，禁止建立网络连接。
        data = gr.load_tables(directory)
        index = gr.Index("reviews", data)
        cited = str(min(gr.community_key(row) for row in data["community_reports"])[0])
        point = f"分组阶段的候选要点 [Data: Reports ({cited})]"
        answer = f"归并后的最终结论 [Data: Reports ({cited})]"
        calls = []
        map_rows, reduce_inputs = [], []

        class Model:
            tokenizer = SimpleNamespace(encode=lambda text: list(text), num_tokens=len)

            async def completion_async(self, **kwargs):
                # 只核对合成材料。外部索引的正文不进入断言或错误输出。
                if expected_reports is not None:
                    for msg in kwargs["messages"]:
                        if msg["role"] != "system":
                            continue
                        if kwargs.get("stream"):
                            reduce_inputs.append(msg["content"])
                        else:
                            map_rows.extend(line.split("|") for line in msg["content"].splitlines())
                if kwargs.get("stream"):
                    calls.append("reduce")

                    async def stream():
                        yield SimpleNamespace(choices=[SimpleNamespace(delta=SimpleNamespace(content=answer))])

                    return stream()
                calls.append("map")
                output = json.dumps({"points": [{"description": point, "score": 80}]})
                return SimpleNamespace(choices=[SimpleNamespace(message=SimpleNamespace(content=output))])

        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, {"LITELLM_LOCAL_MODEL_COST_MAP": "True"}), \
                patch("socket.socket.connect", side_effect=AssertionError("测试禁止网络访问")), \
                patch("graphrag.query.factory.create_completion", return_value=Model()):
            root = Path(tmp)
            settings = {"completion_models": {"default_completion_model": {
                "type": "mock", "model_provider": "fixture", "model": "offline"}},
                "global_search": {"max_context_tokens": 100000}}
            (root / "settings.json").write_text(json.dumps(settings))
            engine = gr.microsoft_search(root, data, level=100, max_batches=100)
            peer = gr.Peer(index, engine)
            self.addCleanup(peer.close)
            out = peer.request("/v1/ask", {"kbs": ["reviews"], "q": "跨报告主题"})
            self.assertEqual(calls[-1], "reduce")
            self.assertGreaterEqual(calls.count("map"), 1)
            self.assertEqual(out["usage"]["llm_calls"], len(calls))
            if expected_reports is not None:
                for report in expected_reports:
                    rows = [row for row in map_rows if row[0] == str(report["community"])]
                    self.assertEqual(len(rows), 1)
                    self.assertIn(report["title"], rows[0])
                    self.assertIn(report["full_content"], rows[0])
                self.assertEqual(len(reduce_inputs), 1)
                self.assertIn(point, reduce_inputs[0])
            self.assertEqual(out["items"][0]["text"], answer)
            self.assertEqual(out["items"][0]["fields"]["cited_reports"], [cited])
            source = out["items"][1]
            read = peer.request("/v1/files/read", {"kbs": ["reviews"], "ref": source["ref"]})
            self.assertEqual(read["data"]["text"], index.units[source["fields"]["text_unit_id"]]["text"])
            return out
