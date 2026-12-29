"""诊断只使用可见样本，重复请求、返回页和缓存命中分开。"""
from contextlib import redirect_stderr, redirect_stdout
from io import StringIO
import json
from subprocess import CompletedProcess
import unittest
from unittest.mock import patch

from backend_diagnostics import main, summarize


def query(created=20, owner="owner", epoch=1, edition="published", kb="demo", **opts):
    return {"created": created, "owner": owner, "kbs": [kb], "epoch": epoch,
            "request": {"q": "不应打印的查询", **opts},
            "response": {"action": "search.semantic", "coverage": {}, "returned": 1,
                         "strategy": {"by_kb": {kb: {"routes": [{"route": "semantic", "status": "executed"}]}}},
                         "items": [{"kb": kb, "edition_id": edition, "chunk_id": "chunk-1"}]}}


class DiagnosticsTests(unittest.TestCase):
    def test_scope_identity_versions_and_time(self):
        queries = [query(), query(21), query(22, edition="changed"), query(23, owner="another"),
                   query(24, epoch=2), query(25, kb="other"), query(26, filters=[{"field": "path"}]),
                   query(27, within="handle"), query(28, external=True), query(360)]
        report = summarize(queries[::-1], [], 60, 361)
        self.assertEqual(report["queries"], dict(sample=10, comparable=9, repeated_request=2, same_page=1,
                                                changed_page=1, ambiguous_order=0, semantic_on_same_page=1))
        self.assertIsNone(report["limits"]["cache_hit_rate"])
        self.assertNotIn("不应打印", json.dumps(report, ensure_ascii=False))
        self.assertNotIn("another", str(report))

    def test_same_second_different_editions_have_no_recoverable_order(self):
        records = [query(20), query(21), query(21, edition="changed"), query(22), query(23)]
        result = summarize(records, [], 60, 24)["queries"]
        self.assertEqual(result, summarize(records[::-1], [], 60, 24)["queries"])
        self.assertEqual((result["repeated_request"], result["same_page"], result["changed_page"],
                          result["ambiguous_order"]), (4, 1, 0, 3))

    def test_no_evidence_and_partial_pages(self):
        rows = [query() for _ in range(4)]
        rows[0]["response"]["coverage"]["execution_partial"] = True
        rows[1]["response"]["items"] = []
        rows[2]["response"]["items"][0].pop("chunk_id")
        rows[3]["response"]["returned"] = 250
        self.assertEqual(summarize(rows, [], 60, 30)["queries"]["comparable"], 0)

    def test_repeated_page_conservative_for_mixed_semantic_status(self):
        rows = [query(), query(), query(21), query(22, external=True), query(23), query(24)]
        rows[1]["response"]["strategy"]["by_kb"]["demo"]["routes"][0]["status"] = "skipped"
        rows[4]["response"]["failure"] = {"code": "UNAVAILABLE"}
        rows[5]["response"]["items"][0]["external"] = {"provider": "remote"}
        result = summarize(rows, [], 60, 30)["queries"]
        self.assertEqual((result["comparable"], result["same_page"], result["semantic_on_same_page"]), (3, 2, 1))

    def test_resumed_jobs_do_not_overstate_current_queue_age(self):
        resumed = {"state": "queued", "created": 1, "first_started_at": 8, "attempt": 1}
        fresh = {"state": "queued", "created": 98, "first_started_at": 0, "attempt": 0}
        report = summarize([], [resumed, fresh], 60, 100)["jobs"]
        self.assertEqual(report["states"]["queued"], 2)
        self.assertEqual(report["oldest_queued_seconds"], 2)
        self.assertEqual(report["start_wait_p95_seconds"], 7)
        self.assertIsNone(summarize([], [resumed], 60, 100)["jobs"]["oldest_queued_seconds"])

    def test_queue_age_and_wait_distribution(self):
        jobs = [{"state": "queued", "created": 45, "first_started_at": 0, "attempt": 0},
                {"state": "running", "created": 20, "first_started_at": 28, "attempt": 2},
                {"state": "succeeded", "created": 10, "first_started_at": 11, "attempt": 1}]
        result = summarize([], jobs, 60, 70)["jobs"]
        self.assertEqual((result["oldest_queued_seconds"], result["start_wait_p95_seconds"], result["retried"]),
                         (25, 8, 1))
        self.assertIsNone(summarize([], [], 60, 70)["jobs"]["start_wait_p95_seconds"])

    def test_cli_reads_only_lists_and_omits_content(self):
        responses = [
            {"items": [query(), query(21)]},
            {"items": [{"state": "succeeded", "created": 10, "first_started_at": 11,
                        "attempt": 1, "result": {"text": "合成任务内容"}}]},
        ]
        replies = [CompletedProcess([], 0, json.dumps(row).encode(), b"") for row in responses]
        with patch("backend_diagnostics.subprocess.run", side_effect=replies) as run, \
                redirect_stdout(StringIO()) as output:
            self.assertEqual(main(["--profile", "demo", "--client", "./bin/xrag"]), 0)
        self.assertEqual([call.args[0] for call in run.call_args_list],
                         [["./bin/xrag", kind, "list", "--profile", "demo"] for kind in ("trace", "jobs")])
        result = json.loads(output.getvalue())
        self.assertEqual(result["queries"]["same_page"], 1)
        self.assertEqual(result["jobs"]["states"], {"succeeded": 1})
        report = json.dumps(result, ensure_ascii=False)
        for text in ("不应打印的查询", "合成任务内容", "owner", "chunk-1"):
            self.assertNotIn(text, report)

    def test_failed_list_never_reports_a_partial_sample(self):
        for failure in (CompletedProcess([], 1, b"", b"sensitive-output"),
                        CompletedProcess([], 0, b"not-json", b"")):
            replies = [CompletedProcess([], 0, b'{"items":[]}', b""), failure]
            with patch("backend_diagnostics.subprocess.run", side_effect=replies), \
                    redirect_stdout(StringIO()) as output, redirect_stderr(StringIO()) as err:
                self.assertEqual(main(["--profile", "demo"]), 2)
            self.assertEqual(output.getvalue(), "")
            self.assertNotIn("sensitive-output", err.getvalue())
