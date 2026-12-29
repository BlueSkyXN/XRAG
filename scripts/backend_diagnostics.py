#!/usr/bin/env python3
"""读取当前 XRAG profile 可见的查询和任务样本，仅打印聚合指标。"""
from __future__ import annotations

import argparse
from collections import Counter, defaultdict
import hashlib
import json
import math
import subprocess
import sys
import time


def fingerprint(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, ensure_ascii=False).encode()).digest()


def percentile95(values):
    return sorted(values)[math.ceil(.95 * len(values)) - 1] if values else None


def summarize(queries, jobs, window, now):
    # 请求相同还不足以证明旧结果可用。另比较返回的有序文件版和块，排除外部、失败和不完整样本。
    buckets = defaultdict(list)
    eligible = 0
    for record in queries:
        q, r = record["request"], record["response"]
        rows = r.get("items") or []
        if (r["action"] not in {"search.keyword", "search.semantic", "+ask"}
                or not q.get("q") or not record.get("owner") or not record["kbs"] or q.get("external")
                or r.get("failure") or r["coverage"].get("execution_partial") or not rows
                or len(rows) != r["returned"] or any(not it.get("edition_id") or not it.get("chunk_id")
                                                     or it.get("external") for it in rows)):
            continue
        eligible += 1
        key = fingerprint([record["owner"], record["kbs"], record["epoch"], r["action"], q])
        page = fingerprint([[x["kb"], x["edition_id"], x["chunk_id"]] for x in rows])
        routes = (r.get("strategy") or {}).get("by_kb", {}).values()
        executed = any(route["route"] == "semantic" and route["status"] == "executed"
                       for kb in routes for route in kb.get("routes", []))
        buckets[record["created"], key].append((page, executed))
    last = {}
    repeats = same = semantic = uncertain = 0
    # 同一秒的查询 ID 没有时序含义。仅当该秒的页面相同时，才能判断与相邻记录的关系。
    for (created, key), group in sorted(buckets.items()):
        previous = last.get(key)
        adjacent = previous is not None and created - previous[0] <= window
        n = len(group) - 1 + int(adjacent)
        repeats += n
        pages = {page for page, _ in group}
        current = next(iter(pages)) if len(pages) == 1 else None
        if current is None:
            uncertain += n
        else:
            consecutive = len(group) - 1
            if adjacent:
                if previous[1] is None:
                    uncertain += 1
                elif previous[1] == current:
                    consecutive += 1
            same += consecutive
            # 若同秒的语义执行状态不同，首条是哪次未知，只计确定执行的次数。
            semantic += max(0, sum(executed for _, executed in group) - (len(group) - consecutive))
        last[key] = created, current
    states = Counter(j["state"] for j in jobs)
    # 从检查点恢复的任务沿用初始创建时间，列表里没有本次重新入队的时刻。
    waiting = [max(0, now - j["created"]) for j in jobs
               if j["state"] == "queued" and j["first_started_at"] == 0]
    waits = [j["first_started_at"] - j["created"] for j in jobs if j["first_started_at"] >= j["created"] > 0]
    return {
        "window_seconds": window,
        "queries": {"sample": len(queries), "comparable": eligible, "repeated_request": repeats,
                    "same_page": same, "changed_page": repeats - same - uncertain, "ambiguous_order": uncertain,
                    "semantic_on_same_page": semantic},
        "jobs": {"sample": len(jobs), "states": dict(states), "oldest_queued_seconds": max(waiting, default=None),
                 "started": len(waits), "start_wait_p95_seconds": percentile95(waits),
                 "retried": sum(j["attempt"] > 1 for j in jobs)},
        "limits": {"query_list": 100, "job_list": 200, "cache_hit_rate": None, "cross_instance_reuse": None},
    }


def read_list(client, profile, kind):
    proc = subprocess.run([str(client), kind, "list", "--profile", profile], capture_output=True, timeout=30)
    if proc.returncode:
        raise ValueError("请检查 Client 路径、Server profile 和查询记录或任务列表权限")
    items = json.loads(proc.stdout)["items"]
    if items is None:
        return []
    if not isinstance(items, list):
        raise ValueError("无法识别列表")
    return items


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--profile", required=True, help="已有的 Server profile")
    parser.add_argument("--client", default="./bin/xrag", help="xrag 可执行文件路径")
    parser.add_argument("--window-seconds", type=int, default=300, help="相邻同请求间隔上限，默认 300 秒")
    args = parser.parse_args(argv)
    if not 1 <= args.window_seconds <= 86400:
        parser.error("--window-seconds 需要在 1 到 86400 之间")
    try:
        traces = read_list(args.client, args.profile, "trace")
        jobs = read_list(args.client, args.profile, "jobs")
        print(json.dumps(summarize(traces, jobs, args.window_seconds, int(time.time())), indent=2))
    except (ValueError, OSError, TypeError, KeyError, AttributeError, subprocess.TimeoutExpired):
        print("读取失败，请检查 Client 路径、Server profile、列表权限和响应版本", file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
