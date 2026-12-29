#!/usr/bin/env python3
"""离线查看、查询本地表，或将完整表导出为 XRAG Markdown 目录。"""
from __future__ import annotations

import argparse
import csv
import ctypes
import datetime
import decimal
import hashlib
import json
from itertools import islice
import math
import operator
import os
from pathlib import Path
import re
import shutil
import sqlite3
import sys
import tempfile
from contextlib import ExitStack, closing, contextmanager

MIB = 1024 * 1024
MAX_ROWS, MAX_KEYS, MAX_ROW = 100_000, 20_000, MIB
FORMATS = {".csv": "csv", ".jsonl": "jsonl", ".db": "sqlite", ".sqlite": "sqlite",
           ".sqlite3": "sqlite", ".duckdb": "duckdb", ".parquet": "parquet"}
TYPES = ("string", "number", "boolean", "date")
OPS = {"eq": operator.eq, "ne": operator.ne, "gt": operator.gt, "gte": operator.ge,
       "lt": operator.lt, "lte": operator.le, "contains": operator.contains}


class Invalid(ValueError):
    """只返回可操作的错误，不回显行内容或驱动诊断。"""


def check(ok, message):
    if not ok:
        raise Invalid(message)


def encode(value):
    return json.dumps(value, ensure_ascii=False, allow_nan=False, separators=(",", ":"))


def unique_object(items):
    result = {}
    for k, v in items:
        check(k not in result, "JSON 包含重复字段")
        result[k] = v
    return result


def parse_json(data):
    def invalid_number(_):
        raise Invalid("不支持非有限数值")
    def exact_float(raw):
        # 先按十进制原值校验，避免超界或极小的数字转 float 后碰巧等于另一个主键。
        original = decimal.Decimal(raw)
        value = float(raw)
        check(original.copy_abs() <= 2**53 - 1 and decimal.Decimal(str(value)) == original,
              "小数超出安全范围或精度会丢失，请将精确编号和高精度值存为文本")
        return value
    try:
        return json.loads(data, object_pairs_hook=unique_object, parse_constant=invalid_number, parse_float=exact_float)
    except (ValueError, RecursionError, decimal.InvalidOperation, OverflowError) as exc:
        raise Invalid("JSON 格式错误、数字越界或字段重名") from exc


def local_path(raw):
    check(raw and not raw.startswith(("//", "\\\\")) and "://" not in raw
          and (os.name == "nt" and Path(raw).is_absolute() or not re.match(r"^[a-zA-Z][\w+.-]*:", raw))
          and "\0" not in raw,
          "请使用本地文件路径，不接受 URL 或连接串")
    path = Path(raw)
    check(not path.is_symlink(), "请使用实际路径，不接受符号链接")
    return path.absolute()


def input_file(raw, maximum):
    path = local_path(raw)
    check(path.is_file() and path.stat().st_size <= maximum,
          f"输入必须是已有普通文件，最大 {maximum // 1024} KiB")
    return path.resolve(strict=True)


def valid_name(name):
    return isinstance(name, str) and re.fullmatch(r"[^\W\d]\w{0,63}", name)


def names(values, known=None):
    check(1 <= len(values) <= 128 and all(valid_name(v) for v in values)
          and len({v.casefold() for v in values}) == len(values),
          "请使用 1–128 个不重名的列，列名限 64 个文字、数字或下划线且不能以数字开头")
    if known is not None:
        check(all(v in known for v in values), "列不存在或大小写不匹配，请先 inspect")
    return list(values)


def scalar(value):
    if isinstance(value, (datetime.date, datetime.time)):
        return value.isoformat()
    if isinstance(value, decimal.Decimal):
        check(value.is_finite(), "不支持非有限数值")
        return str(value)
    check(value is None or type(value) in (bool, int, float, str), "只支持标量，不能读取二进制或嵌套值")
    if isinstance(value, str):
        check("\0" not in value, "文本不能含有空字符")
    if type(value) is float:
        check(math.isfinite(value), "不支持非有限数值")
    return value


def typed(value, kind):
    if kind == "number":
        if isinstance(value, str):
            check(re.fullmatch(r"-?(?:0|[1-9]\d*)(?:\.\d+)?(?:[eE][+-]?\d+)?", value, re.ASCII),
                  "数字格式错误，请使用十进制数字")
            value = parse_json(value)
        check(type(value) in (int, float) and abs(value) <= 2**53 - 1, "需要有限数字，绝对值不能超过 2^53-1")
    elif kind == "boolean":
        if type(value) is int and value in (0, 1):
            return bool(value)
        if isinstance(value, str) and value.lower() in ("true", "false", "0", "1"):
            return value.lower() in ("true", "1")
        check(type(value) is bool, "布尔值需要 true、false、0 或 1")
    elif kind == "date":
        try:
            check(isinstance(value, str) and datetime.date.fromisoformat(value).isoformat() == value, "")
        except ValueError as exc:
            raise Invalid("日期需要有效的 YYYY-MM-DD") from exc
    else:
        check(kind == "string" and isinstance(value, str), "需要字符串")
    return value


def predicates(raw, columns):
    check(len(raw.encode()) <= 65536, "过滤条件最大 64 KiB")
    filters = parse_json(raw)
    check(isinstance(filters, list) and len(filters) <= 32, "--filters 需要最多 32 个条件的 JSON 数组")
    result = []
    for item in filters:
        check(isinstance(item, dict) and {"field", "op", "value"} <= item.keys()
              and not item.keys() - {"field", "op", "value", "type"}, "过滤条件需要 field、op、value，可选 type")
        field, op, value = item["field"], item["op"], scalar(item["value"])
        check(field in columns and isinstance(op, str) and op in OPS, "未知过滤列或操作符")
        inferred = {str: "string", int: "number", float: "number", bool: "boolean"}.get(type(value))
        kind = item.get("type", inferred)
        check((kind in TYPES or value is None and kind is None)
              and (op in ("eq", "ne") or value is not None and
                   (op == "contains" and kind == "string" or op != "contains" and kind in ("number", "date"))),
              "过滤操作与字段类型不匹配")
        result.append((field, op, kind, None if value is None else typed(value, kind)))
    return result


def matches(row, filters):
    keep = True
    for field, op, kind, target in filters:
        value = row[field]
        if target is None:
            ok = OPS[op](value, None)
        else:
            ok = value is not None and OPS[op](typed(value, kind), target)
        keep = keep and ok
    return keep


def text_rows(stream, fmt):
    # 同时约束一条物理行和跨多行的 CSV 记录。
    size = 0

    def lines():
        nonlocal size
        while line := stream.readline(MAX_ROW + 1):
            size += len(line.encode())
            check(size <= MAX_ROW, "单条记录超过 1 MiB")
            yield line

    if fmt == "csv":
        reader = csv.reader(lines(), strict=True)
        columns = names(next(reader, []))
        yield columns
        size = 0
        for fields in reader:
            check(len(fields) == len(columns), "CSV 每行的列数必须与表头相同")
            yield dict(zip(columns, fields))
            size = 0
    else:
        columns = None
        for line in lines():
            item = parse_json(line)
            check(isinstance(item, dict), "JSONL 每行需要一个对象")
            if columns is None:
                columns = names(item)
                yield columns
            check(item.keys() == set(columns), "JSONL 各行的字段必须相同")
            yield item
            size = 0
        check(columns is not None, "JSONL 没有可检查的记录")


def table_info(tables, table):
    check(len(tables) <= 1000, "普通表超过 1000 张，请拆分数据库")
    if table is None:
        return {"tables": sorted(tables)}
    check(valid_name(table) and table in tables, "请指定 main 中已存在的普通表，不接受视图、表达式或系统表")
    return {"table": table}


def sqlite_source(stack, path, table):
    check(sqlite3.sqlite_version_info >= (3, 37), "需要 SQLite 3.37 或更高版本")
    check(not any(os.path.lexists(str(path) + ext) for ext in ("-wal", "-shm", "-journal")),
          "请提供已关闭且无事务旁文件的 SQLite 快照")
    db = stack.enter_context(closing(sqlite3.connect(path.as_uri() + "?mode=ro&immutable=1", uri=True)))
    db.setlimit(sqlite3.SQLITE_LIMIT_LENGTH, MAX_ROW)
    db.execute("PRAGMA trusted_schema=OFF")
    db.execute("PRAGMA query_only=ON")
    tables = (r[1] for r in db.execute("PRAGMA main.table_list")
              if r[0] == "main" and r[2] == "table" and not r[1].lower().startswith("sqlite_") and valid_name(r[1]))
    info = table_info(list(islice(tables, 1001)), table)
    if table is None:
        return info, None
    fields = list(db.execute(f'PRAGMA main.table_xinfo("{table}")'))
    check(all(r[6] == 0 for r in fields), "不接受包含隐藏列或生成列的 SQLite 表")
    info["columns"] = names([r[1] for r in fields])
    return info, lambda cols: sql_rows(db, f'main."{table}"', cols)


def sql_rows(db, relation, columns, params=()):
    projection = ",".join(f'"{c}"' for c in columns)
    cur = db.execute(f"SELECT {projection} FROM {relation} LIMIT {MAX_ROWS + 1}", params)
    while (values := cur.fetchone()) is not None:
        yield dict(zip(columns, values))


@contextmanager
def duck_connection(path, parquet):
    try:
        import duckdb
    except ImportError as exc:
        raise Invalid("读取 DuckDB 或 Parquet 需要当前 Python 环境中的 duckdb 包") from exc
    check(not any(c in str(path) for c in "*?[]{}"), "DuckDB 输入路径不能含通配符")
    check(parquet or not any(os.path.lexists(str(path) + ext) for ext in (".wal", ".wal.recovery", ".wal.checkpoint")),
          "请提供已关闭且没有 WAL 的可信 DuckDB 快照")
    config = {"threads": "1", "memory_limit": "128MB", "max_temp_directory_size": "0B", "temp_directory": "",
              "autoinstall_known_extensions": "false", "autoload_known_extensions": "false",
              "allow_community_extensions": "false", "allow_unsigned_extensions": "false",
              "allow_persistent_secrets": "false", "python_enable_replacements": "false"}
    if not parquet:
        config["enable_external_access"] = "false"
    try:
        with duckdb.connect(":memory:" if parquet else str(path), read_only=not parquet, config=config) as db:
            if parquet:
                # 空内存库先设置唯一输入文件，再关外部访问。锁定之前不读取文件或执行用户查询。
                db.execute("SET allowed_paths = ?", [[str(path)]])
                db.execute("SET enable_external_access = false")
            db.execute("SET lock_configuration = true")
            yield db
    except duckdb.Error as exc:
        raise Invalid("DuckDB 无法离线读取，请检查版本、文件格式、内存和内置 Parquet 支持") from exc


@contextmanager
def duck_source(path, fmt, table):
    with duck_connection(path, fmt == "parquet") as db:
        if fmt == "parquet":
            # 读取原始 schema，防止驱动自动重命名重复列或注入分区列。
            schema = db.execute("SELECT name, num_children FROM parquet_schema(?) LIMIT 130", [str(path)]).fetchall()
            check(schema and schema[0][1] == len(schema) - 1 and all(n is None for _, n in schema[1:]),
                  "请提供不超过 128 列的扁平 Parquet 表")
            info = {"columns": names([name for name, _ in schema[1:]])}
            yield info, lambda cols: sql_rows(db, "read_parquet(?, hive_partitioning=false)", cols, [str(path)])
            return
        tables = db.execute("""SELECT table_name FROM system.main.duckdb_tables()
            WHERE database_name=current_database() AND schema_name='main'
            AND NOT internal AND NOT temporary LIMIT 1001""").fetchall()
        check(len(tables) <= 1000, "普通表超过 1000 张，请拆分数据库")
        info = table_info([name for name, in tables if valid_name(name)], table)
        if table is None:
            yield info, None
            return
        fields = db.execute("""SELECT column_name,is_generated FROM system.main.duckdb_columns()
            WHERE database_name=current_database() AND schema_name='main' AND table_name=?
            ORDER BY column_index LIMIT 129""", [table]).fetchall()
        check(not any(generated for _, generated in fields), "不接受带有生成列的 DuckDB 表")
        info["columns"] = names([name for name, _ in fields])
        yield info, lambda cols: sql_rows(db, f'main."{table}"', cols)


def query(args, columns, read):
    selection = args.group_by if args.group_by is not None else args.select
    selected = names(selection.split(","), columns) if selection is not None else columns
    filters = predicates(args.filters, columns)
    ids, group_ids = set(), {}
    if args.distinct_by is not None:
        names([args.distinct_by], columns)
        check(not args.distinct and args.select is None, "--distinct-by 可以和 --group-by 组合，不能和 --select 或 --distinct 组合")
        if args.group_by is None:
            selected = []
    needed = list(dict.fromkeys(selected + [f[0] for f in filters] + ([args.distinct_by] if args.distinct_by else [])))
    check(0 <= args.limit <= 500, "--limit 需要 0 到 500 之间的整数")
    check(not args.distinct or not args.group_by, "--distinct 与 --group-by 不能一起使用")
    keys, rows = {}, []
    scanned = matched = total = result_bytes = key_bytes = memberships = 0
    for scanned, row in enumerate(checked_rows(read(needed)), 1):
        if not matches(row, filters):
            continue
        matched += 1
        item = {k: row[k] for k in selected}
        if args.distinct or args.group_by or args.distinct_by:
            # Python 的 True 和 1 相等，但 JSON 布尔值与数字应分别计数。
            key = tuple((type(v) is bool, v) for v in item.values())
            if args.distinct_by:
                value = row[args.distinct_by]
                check(value is not None and (not isinstance(value, str) or value.strip()),
                      "--distinct-by 需要每条匹配记录的编号均非空")
                record = (type(value) is bool, value)
                group = group_ids.setdefault(key, set())
                if record not in group:
                    key_bytes += len(encode(value).encode())
                    memberships += 1
                    check(memberships <= MAX_KEYS and key_bytes <= 8 * MIB, "组内去重记录超过 20000 个键或 8 MiB")
                    group.add(record)
                    ids.add(record)
            if key in keys:
                if args.distinct_by:
                    keys[key]["records"] += 1
                    keys[key]["count"] = len(group)
                elif args.group_by:
                    keys[key]["count"] += 1
                continue
            key_bytes += len(encode(item).encode())
            check(len(keys) < MAX_KEYS and key_bytes <= 8 * MIB and (len(keys) + 1) * len(selected) <= 250_000,
                  "分组或去重超过 20000 个键、250000 个键值或 8 MiB")
            if args.distinct_by:
                item = {"group": item, "count": 1, "records": 1}
            elif args.group_by:
                item = {"group": item, "count": 1}
            keys[key] = item
        total += 1
        if len(rows) < args.limit:
            result_bytes += len(encode(item).encode())
            check(result_bytes <= 4 * MIB, "返回数据超过 4 MiB，请减少选择列或降低 --limit")
            rows.append(item)
    result = {"columns": selected, "scanned": scanned, "matched": matched, "total": total, "returned": len(rows),
              "truncated": total > len(rows), "rows": rows}
    if args.distinct_by:
        result.update(distinct_by=args.distinct_by, distinct_count=len(ids))
    return result


def checked_rows(rows):
    size = 0
    for n, raw in enumerate(rows, 1):
        check(n <= MAX_ROWS, "超过 100000 行，请拆分输入")
        row = {k: scalar(v) for k, v in raw.items()}
        length = len(encode(row).encode())
        size += length
        check(length <= MAX_ROW and size <= 64 * MIB, "读取结果超过单行 1 MiB 或总计 64 MiB")
        yield row


def mapping(raw, columns):
    spec = parse_json(input_file(raw, 65536).read_text(encoding="utf-8-sig"))
    base = ("id", "title", "body")
    check(isinstance(spec, dict) and {*base, "source_id"} <= spec.keys()
          and not spec.keys() - {*base, "source_id", "fields"}, "映射需要 source_id、id、title、body，可选 fields")
    label = spec.get("source_id")
    check(isinstance(label, str) and re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}", label),
          "映射需要 1–64 位的 source_id，以字母或数字开头，可含点、短横线和下划线")
    fields = spec.get("fields", {})
    check(isinstance(fields, dict) and len(fields) <= 64, "fields 需要最多 64 个字段的对象")
    required = [spec[k] for k in base]
    for key, item in fields.items():
        check(re.fullmatch(r"[a-z][a-z0-9_]{0,62}", key) and
              key not in {*base, "record_id", "source_id", "source_type", "source_table", "path", "kb"},
              "字段名以小写字母开头，限 63 个小写字母、数字、下划线，并避开保留字段")
        check(isinstance(item, dict) and item.keys() == {"column", "type"} and item["type"] in TYPES,
              "每个映射字段都需要 column 和有效的 type")
        required.append(item["column"])
    return spec, names(required, columns)


def document(spec, row, fmt, table):
    record = row[spec["id"]]
    check(type(record) in (str, int) and re.fullmatch(r"[\w./:-]{1,128}", str(record)),
          "主键需要 1–128 位文字、数字、下划线、点、斜杠、冒号或短横线")
    record = str(record)
    title, body = row[spec["title"]], row[spec["body"]]
    check(isinstance(title, str) and title.strip() and len(title) <= 1024 and title.splitlines() == [title],
          "标题需要 1–1024 个字符的单行文本")
    check(isinstance(body, str) and body.strip(), "正文需要非空文本")
    metadata = {"title": title, "source_type": fmt, "source_id": spec["source_id"], "record_id": record}
    if table:
        metadata["source_table"] = table
    for key, item in sorted(spec.get("fields", {}).items()):
        value = row[item["column"]]
        if value is not None:
            converted = typed(value, item["type"])
            check(not isinstance(converted, str) or len(converted) <= 4096, "单个筛选字段最多 4096 个字符")
            metadata[key] = converted
    header = "".join(f"{k}: {encode(v)}\n" for k, v in metadata.items())
    body = body.replace("\r\n", "\n").replace("\r", "\n")
    data = f"---\n{header}---\n# {title}\n\n来源：{spec['source_id']} · 记录：{record}\n\n{body}\n"
    # 文件名与内容、行序无关，主键永远不作为路径片段。
    digest = hashlib.sha256(encode([spec["source_id"], record]).encode()).hexdigest()
    return f"record-{digest}.md", data.encode()


def publish(stage, out):
    # POSIX 默认 rename 可以覆盖空目录。使用系统的排他改名，防止两个导出并发占用目标。
    if os.name == "nt":
        os.rename(stage, out)
        return
    lib = ctypes.CDLL(None, use_errno=True)
    if sys.platform == "darwin" and hasattr(lib, "renamex_np"):
        status = lib.renamex_np(os.fsencode(stage), os.fsencode(out), 4)  # RENAME_EXCL
    elif sys.platform.startswith("linux") and hasattr(lib, "renameat2"):
        status = lib.renameat2(-100, os.fsencode(stage), -100, os.fsencode(out), 1)  # RENAME_NOREPLACE
    else:
        raise Invalid("系统缺少排他目录改名功能，请改用支持此操作的本地系统")
    check(status == 0, "无法提交导出目录，请确认目标不存在且磁盘支持排他改名")


def export(args, fmt, columns, read):
    spec, required = mapping(args.mapping, columns)
    out = local_path(args.out)
    check(out.parent.is_dir() and not os.path.lexists(out), "--out 需要尚不存在的目录，父目录必须已存在")
    stage = None if args.dry_run else Path(tempfile.mkdtemp(prefix=".xrag-data-", dir=out.parent))
    seen = set()
    count = size = 0
    try:
        for count, row in enumerate(checked_rows(read(required)), 1):
            check(count <= 5000, "导出最多 5000 个文件，请拆分输入")
            try:
                filename, data = document(spec, row, fmt, args.table)
            except Invalid as exc:
                raise Invalid(f"第 {count} 条记录：{exc}") from exc
            size += len(data)
            check(len(data) <= 5 * MIB and size <= 50 * MIB, "导出超过单文件 5 MiB 或总计 50 MiB")
            check(filename not in seen, f"第 {count} 条记录的主键重复")
            seen.add(filename)
            if stage is not None:
                with (stage / filename).open("xb") as f:
                    f.write(data)
        check(count, "空表不能导出，请核对输入")
        if stage is not None:
            publish(stage, out)
    except BaseException:
        if stage is not None:
            shutil.rmtree(stage, ignore_errors=True)
        raise
    return {"source_id": spec["source_id"], "files": count, "bytes": size, "out": str(out), "dry_run": args.dry_run}


def execute(args):
    path = input_file(args.input, 128 * MIB)
    fmt = FORMATS.get(path.suffix.lower())
    check(fmt, "支持 CSV、JSONL、SQLite、DuckDB 和 Parquet 文件")
    check(not args.trust_database or fmt == "duckdb", "--trust-database 只适用于 .duckdb")
    check(fmt != "duckdb" or args.trust_database, "只对可信 .duckdb 文件使用 --trust-database")
    if fmt in ("sqlite", "duckdb"):
        check(args.table is not None or args.action == "inspect", "数据库查询和导出需要 --table")
    else:
        check(args.table is None, "--table 只适用于数据库")
    before = path.stat()
    with ExitStack() as stack:
        if fmt in ("csv", "jsonl"):
            if fmt == "csv":
                stack.callback(csv.field_size_limit, csv.field_size_limit(MAX_ROW))
            stream = stack.enter_context(path.open(encoding="utf-8-sig", newline=""))
            source = text_rows(stream, fmt)
            info, fetch = {"columns": next(source)}, lambda _: source
        elif fmt == "sqlite":
            info, fetch = sqlite_source(stack, path, args.table)
        else:
            info, fetch = stack.enter_context(duck_source(path, fmt, args.table))

        def read(selected):
            yield from fetch(selected)
            now = path.stat()
            check((now.st_dev, now.st_ino, now.st_size, now.st_mtime_ns, now.st_ctime_ns) ==
                  (before.st_dev, before.st_ino, before.st_size, before.st_mtime_ns, before.st_ctime_ns),
                  "读取期间文件已改变，请改用静态快照")

        if args.action == "query":
            info.update(query(args, info["columns"], read))
        elif args.action == "export":
            info = export(args, fmt, info["columns"], read)
    return {"source_type": fmt, **info}


class Parser(argparse.ArgumentParser):
    def error(self, message):
        raise Invalid("参数无效，请用 --help 核对命令、参数及取值")

    def parse_args(self, args=None, namespace=None):
        seen = set()
        for arg in sys.argv[1:] if args is None else args:
            if arg == "--":
                break
            if arg.startswith("--"):
                option = arg.split("=", 1)[0]
                check(option not in seen, "选项不能重复；多个过滤条件请放在同一个 --filters 数组里")
                seen.add(option)
        return super().parse_args(args, namespace)


def main(argv=None):
    parser = Parser(prog="xrag data" if sys.argv[0] == "-" else None, description=__doc__, allow_abbrev=False)
    commands = parser.add_subparsers(dest="action", required=True)
    for action in ("inspect", "query", "export"):
        command = commands.add_parser(action, allow_abbrev=False)
        command.add_argument("input", metavar="INPUT", help="本地文件路径")
        command.add_argument("--table", help="SQLite 或 DuckDB 的 main 普通表")
        command.add_argument("--trust-database", action="store_true", help="确认 .duckdb 文件来自可信来源")
        if action == "query":
            choice = command.add_mutually_exclusive_group()
            choice.add_argument("--select", help="逗号分隔的列名")
            choice.add_argument("--group-by", help="按逗号分隔的列分组计数")
            command.add_argument("--distinct", action="store_true", help="对选出的列组合去重")
            command.add_argument("--distinct-by", help="按一列去重计数，配合 --group-by 查看每组和全局唯一数")
            command.add_argument("--filters", default="[]", help="field、op、value 和可选 type 组成的 JSON 条件数组")
            command.add_argument("--limit", type=int, default=50, help="返回 0–500 行，默认 50；仍完整计数")
        if action == "export":
            command.add_argument("--mapping", required=True, help="映射 JSON 路径")
            command.add_argument("--out", required=True, help="尚不存在的 Markdown 目录")
            command.add_argument("--dry-run", action="store_true", help="完整校验输入、主键和容量，只返回预览，不创建目录")
    try:
        print(encode(execute(parser.parse_args(argv))))
        return 0
    except Invalid as exc:
        message = str(exc)
    except (OSError, ValueError, sqlite3.Error, csv.Error, OverflowError, RecursionError):
        message = "无法完整读取或导出，请检查 UTF-8、数据类型、文件权限和容量"
    print(encode({"error": message}), file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main())
