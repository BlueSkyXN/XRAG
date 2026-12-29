"""仅使用临时合成表。DuckDB 用例需显式提供可选依赖。"""
import contextlib
import io
import json
import os
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import patch

import xrag_data as data

EXAMPLE = Path(__file__).resolve().parents[1] / "examples/data-query"
SAMPLE = EXAMPLE / "issues.csv"
MAPPING = EXAMPLE / "mapping.json"


class LocalData(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.mapping = self.root / "map.json"
        self.mapping.write_text(json.dumps({"source_id": "issues", "id": "id", "title": "subject",
                                            "body": "note", "fields": {"team": {"column": "team", "type": "string"}}}))

    def invoke(self, *args, error=False):
        out, err = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = data.main(list(map(str, args)))
        if error:
            self.assertEqual(code, 2, out.getvalue())
            self.assertFalse(out.getvalue())
            return json.loads(err.getvalue())["error"]
        self.assertEqual(code, 0, err.getvalue())
        self.assertFalse(err.getvalue())
        return json.loads(out.getvalue())

    def rows(self, *rows):
        path = self.root / "source.jsonl"
        path.write_text("".join(json.dumps(row) + "\n" for row in rows), encoding="utf-8")
        return path

    def test_csv_counts_filters_and_projection(self):
        self.assertEqual(self.invoke("inspect", SAMPLE)["columns"][0], "id")
        result = self.invoke("query", SAMPLE, "--group-by", "team", "--limit", 1)
        self.assertEqual((result["scanned"], result["matched"], result["total"], result["returned"]), (3, 3, 2, 1))
        self.assertTrue(result["truncated"])
        self.assertEqual(result["rows"], [{"group": {"team": "平台"}, "count": 2}])
        filters = [{"field": "closed", "op": "eq", "value": False},
                   {"field": "opened", "op": "gte", "value": "2026-01-09", "type": "date"},
                   {"field": "priority", "op": "gt", "value": 1}]
        found = self.invoke("query", SAMPLE, "--select", "id", "--filters", json.dumps(filters))
        self.assertEqual(found["rows"], [{"id": "W418"}])
        count = self.invoke("query", SAMPLE, "--select", "team", "--distinct", "--limit", 0)
        self.assertEqual((count["total"], count["rows"]), (2, []))

    def test_group_counts_keep_copies_and_deduplicate_across_groups(self):
        path = self.rows({"team": "A", "id": 1}, {"team": "A", "id": 1},
                         {"team": "B", "id": 1}, {"team": "B", "id": "1"})
        result = self.invoke("query", path, "--group-by", "team", "--distinct-by", "id")
        self.assertEqual(result["rows"], [{"group": {"team": "A"}, "count": 1, "records": 2},
                                          {"group": {"team": "B"}, "count": 2, "records": 2}])
        self.assertEqual((result["matched"], result["distinct_count"]), (4, 2))
        empty_page = self.invoke("query", path, "--distinct-by", "id", "--limit", 0)
        self.assertEqual((empty_page["rows"], empty_page["distinct_count"]), ([], 2))
        self.invoke("query", path, "--select", "team", "--distinct-by", "id", error=True)
        self.invoke("query", self.rows({"id": None}), "--distinct-by", "id", error=True)

    def test_dry_run_checks_entire_export_without_writes(self):
        out = self.root / "preview"
        result = self.invoke("export", SAMPLE, "--out", out, "--mapping", MAPPING, "--dry-run")
        self.assertEqual((result["dry_run"], result["files"]), (True, 3))
        self.assertFalse(out.exists())
        row = {"id": 1, "subject": "title", "note": "body", "team": "A"}
        self.invoke("export", self.rows(row, row), "--mapping", self.mapping, "--out", out, "--dry-run", error=True)
        self.assertFalse(out.exists())
        self.assertFalse(list(self.root.glob(".xrag-data-*")))

    def test_repeated_options_and_lossy_numbers_fail_closed(self):
        for args in (("--filters", "[]", "--filters=[]"), ("--select", "id", "--select", "body"),
                     ("--table=wrong", "--table", "valid"), ("--limit=10", "--limit=2")):
            self.assertIn("重复", self.invoke("query", SAMPLE, *args, error=True))
        path = self.root / "numbers.jsonl"
        for n in ("1e-999", "9007199254740991.1", "9007199254740993.0", "0.10000000000000001"):
            path.write_text('{"n":' + n + '}\n')
            self.invoke("query", path, "--distinct-by", "n", error=True)
        path = self.root / "numbers.csv"
        path.write_text("n\n9007199254740991.1\n")
        self.invoke("query", path, "--filters", '[{"field":"n","op":"eq","value":9007199254740991}]', error=True)
        path.write_text("n\n0.10\n")
        self.assertEqual(self.invoke("query", path, "--filters", '[{"field":"n","op":"eq","value":0.1}]')["matched"], 1)

    def test_json_types_and_duplicate_titles(self):
        source = self.rows(*({"id": i, "title": "同名", "key": v} for i, v in enumerate([True, 1, 1.0, "1", None])))
        for cols, count in (("title", 1), ("id,title", 5), ("key", 4)):
            result = self.invoke("query", source, "--select", cols, "--distinct")
            self.assertEqual((result["matched"], result["total"]), (5, count))
        result = self.invoke("query", source, "--group-by", "title")
        self.assertEqual(result["rows"][0]["count"], 5)
        only_null = self.invoke("query", source, "--filters", '[{"field":"key","op":"eq","value":null}]')
        self.assertEqual(only_null["matched"], 1)

    def test_reject_bad_inputs_and_ignored_arguments(self):
        for args in (("--select", "missing"), ("--select", "id,id"), ("--select", "count(*)"),
                     ("--select", "id", "--group-by", "id"), ("--group-by", "id", "--distinct"),
                     ("--limit", "-1"), ("--sql", "select 1"), ("--table", "x"), ("--trust-database",),
                     ("--filters", '[{"field":"id","op":"eq","value":3,"sql":"x"}]'),
                     ("--filters", '[{"field":"id","op":"unknown","value":3}]'),
                     ("--filters", '[{"field":"missing","op":"eq","value":3}]'),
                     ("--filters", '[{"field":"opened","op":"eq","type":"date","value":"2026-02-31"}]')):
            self.invoke("query", SAMPLE, *args, error=True)
        for source in ("https://example.invalid/data.csv", "file:abc.db", "//server/a.csv", self.root / "missing.db"):
            self.invoke("inspect", source, error=True)
        self.assertFalse((self.root / "missing.db").exists())
        link = self.root / "link.csv"
        link.symlink_to(SAMPLE)
        self.invoke("inspect", link, error=True)

    def test_malformed_rows_after_limit_cannot_look_complete(self):
        for i, text in enumerate(('{"id":1}\n{"id":2,"id":3}', '{"id":1}\n{"x":2}', '{"id":1}\n{"id":NaN}',
                                  '{"id":1}\n{"id":[]}', '{"id":1}\n{"id":1e999}', '{"id":1}\n\n')):
            path = self.root / f"{i}.jsonl"
            path.write_text(text)
            self.invoke("query", path, "--limit", 1, error=True)
        for text in ("id,ID\n1,2", "id,note\n1,x\n2", 'id,note\n1,"oops'):
            path = self.root / "invalid.csv"
            path.write_text(text)
            self.invoke("query", path, "--limit", 1, error=True)
        with patch.object(data, "MAX_ROWS", 2):
            self.invoke("query", SAMPLE, "--limit", 1, error=True)
        with patch.object(data, "MAX_KEYS", 1):
            self.invoke("query", SAMPLE, "--limit", 1, "--group-by", "team", error=True)

    def test_sqlite_ordinary_tables_only_and_unchanged(self):
        path = self.root / "资料 ?mode=rw#test.db"
        with contextlib.closing(sqlite3.connect(path)) as db:
            db.executescript("""CREATE TABLE issues(id INTEGER, subject TEXT, note TEXT, team TEXT, data BLOB);
              INSERT INTO issues VALUES (11, '同名', 'abc', 'a', x'00'), (12, '同名', 'def', 'b', x'01');
              CREATE VIEW v AS SELECT * FROM issues;
              CREATE TABLE calculated(x INTEGER, y INTEGER AS (x + 1));
            """)
            if db.execute("SELECT sqlite_compileoption_used('ENABLE_FTS5')").fetchone()[0]:
                db.execute("CREATE VIRTUAL TABLE idx USING fts5(note)")
        original = path.read_bytes()
        self.assertEqual(self.invoke("inspect", path)["tables"], ["calculated", "issues"])
        for table in ("v", "calculated", "idx", "idx_data", "sqlite_schema", "issues;DELETE", "other"):
            self.invoke("query", path, "--table", table, error=True)
        self.invoke("query", path, error=True)
        result = self.invoke("query", path, "--table", "issues", "--select", "id,subject")
        self.assertEqual(result["total"], 2)
        self.invoke("export", path, "--table", "issues", "--mapping", self.mapping, "--out", self.root / "docs")
        self.assertEqual(path.read_bytes(), original)
        self.assertFalse(Path(str(path) + "-shm").exists())
        Path(str(path) + "-wal").touch()
        self.invoke("inspect", path, error=True)

    def test_stable_export_preserves_values_and_source(self):
        a = {"id": "../a", "subject": '标题 " # abc', "note": "首行\r\n---\n末行", "team": 'a"\n---\nother: value'}
        b = {**a, "id": "../b", "team": None}
        def render(name, *rows):
            out = self.root / name
            result = self.invoke("export", self.rows(*rows), "--mapping", self.mapping, "--out", out)
            self.assertEqual(result["files"], 2)
            return {p.name: p.read_text(encoding="utf-8") for p in out.iterdir()}
        first = render("one", a, b)
        self.assertEqual(first.keys(), render("two", b, {**a, "note": "新正文"}).keys())
        self.assertEqual(len(first), 2)
        for filename, raw in first.items():
            self.assertRegex(filename, r"^record-[0-9a-f]{64}\.md$")
            head, text = raw[4:].split("\n---\n", 1)
            fields = {k: json.loads(v) for k, v in (line.split(": ", 1) for line in head.splitlines())}
            self.assertEqual(fields["source_type"], "jsonl")
            self.assertEqual(fields["source_id"], "issues")
            self.assertEqual(fields.get("team"), a["team"] if fields["record_id"] == "../a" else None)
            self.assertIn("首行\n---\n末行", text)
        sample = self.root / "csv"
        self.invoke("export", SAMPLE, "--out", sample, "--mapping", MAPPING)
        record = next(txt for txt in (p.read_text() for p in sample.iterdir()) if 'record_id: "E203"' in txt)
        self.assertIn("closed: false\n", record)
        self.assertIn("priority: 2\n", record)
        self.assertIn('opened: "2026-01-08"', record)

    def test_no_partial_or_overwritten_export(self):
        row = {"id": 1, "subject": "same", "note": "private example", "team": "a"}
        out = self.root / "target"
        for other in (row, {**row, "id": "1"}, {**row, "id": 2, "subject": "a\n---"},
                      {**row, "id": 2, "team": True}, {**row, "id": 2, "note": ""}):
            message = self.invoke("export", self.rows(row, other), "--out", out, "--mapping", self.mapping, error=True)
            self.assertNotIn("private example", message)
            self.assertFalse(out.exists())
            self.assertFalse(list(self.root.glob(".xrag-data-*")))
        out.mkdir()
        self.invoke("export", self.rows(row), "--out", out, "--mapping", self.mapping, error=True)
        self.assertFalse(list(out.iterdir()))
        stage = self.root / "staged"
        stage.mkdir()
        with self.assertRaises((data.Invalid, FileExistsError)):
            data.publish(stage, out)
        self.assertTrue(stage.exists())
        (out / "previous").write_text("unchanged")
        self.invoke("export", SAMPLE, "--out", out, "--mapping", MAPPING, error=True)
        self.assertEqual((out / "previous").read_text(), "unchanged")

    def test_mapping_rejects_spoofed_provenance_and_partial_exports(self):
        for key in ("source_type", "record_id", "title", "a\n---", "path"):
            spec = json.loads(MAPPING.read_text())
            spec["fields"][key] = {"column": "team", "type": "string"}
            self.mapping.write_text(json.dumps(spec))
            self.invoke("export", SAMPLE, "--mapping", self.mapping, "--out", self.root / "out", error=True)
        self.invoke("export", SAMPLE, "--mapping", MAPPING, "--out", self.root / "out", "--limit", 1, error=True)
        self.assertFalse((self.root / "out").exists())

    @unittest.skipUnless(os.environ.get("XRAG_TEST_DUCKDB") == "1", "需明确启用 DuckDB 合成测试")
    def test_duckdb_offline_and_parquet(self):
        import duckdb
        database, parquet = self.root / "sample.duckdb", self.root / "sample.parquet"
        cfg = {"autoinstall_known_extensions": "false", "autoload_known_extensions": "false"}
        with duckdb.connect(str(database), config=cfg) as db:
            db.execute("CREATE TABLE issues(id INTEGER, subject VARCHAR, note VARCHAR, team VARCHAR)")
            db.execute("INSERT INTO issues VALUES (1, 'same', 'a', 'qa'), (2, 'same', 'b', 'qa')")
            db.execute("CREATE VIEW v AS SELECT * FROM issues")
            db.execute("CREATE TABLE generated(x INT, y INT AS (x+1))")
            db.execute("COPY issues TO ? (FORMAT PARQUET)", [str(parquet)])
        previous = database.read_bytes()
        self.invoke("inspect", database, error=True)
        for table in ("v", "generated", "bad"):
            self.invoke("query", database, "--trust-database", "--table", table, error=True)
        for path, flags in ((database, ("--trust-database", "--table", "issues")), (parquet, ())):
            self.assertEqual(self.invoke("inspect", path, *flags)["columns"], ["id", "subject", "note", "team"])
            result = self.invoke("query", path, *flags, "--group-by", "team")
            self.assertEqual(result["rows"], [{"group": {"team": "qa"}, "count": 2}])
            out = self.root / (path.suffix + "-out")
            self.assertEqual(self.invoke("export", path, *flags, "--out", out, "--mapping", self.mapping)["files"], 2)
            with data.duck_connection(path.resolve(), path == parquet) as db:
                settings = dict(db.execute("SELECT name, value FROM duckdb_settings()").fetchall())
                for key in ("enable_external_access", "autoinstall_known_extensions", "autoload_known_extensions",
                            "allow_community_extensions", "allow_persistent_secrets", "python_enable_replacements"):
                    self.assertEqual(settings[key], "false")
                self.assertEqual(settings["lock_configuration"], "true")
                self.assertEqual(settings["allowed_directories"], "[]")
                with self.assertRaises(duckdb.Error):
                    db.execute("SELECT * FROM read_csv(?)", [str(SAMPLE)])
                with self.assertRaises(duckdb.Error):
                    db.execute("COPY (SELECT 1) TO ?", [str(self.root / "blocked.csv")])
                self.assertFalse((self.root / "blocked.csv").exists())
        self.assertEqual(database.read_bytes(), previous)


if __name__ == "__main__":
    unittest.main()
