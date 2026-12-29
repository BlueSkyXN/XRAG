#!/usr/bin/env python3
"""查询路线对照：在合成题集上逐题比较各条查询路线。

记录命中、计数、引用、调用步数、延迟和模型调用次数。只访问本机启动的 Server、
本机 stdio Client 和本机模拟模型服务。语义与重排用字符二元组哈希模拟，只验证
流程、调用次数与融合行为，不代表语义质量。
"""
from __future__ import annotations

import argparse
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import math
import os
from pathlib import Path
import platform
import random
import re
import shutil
import socket
import subprocess
import tempfile
import threading
import time
import urllib.request

ROOT = Path(__file__).resolve().parents[1]
SUITE = ROOT / 'examples/route-eval/suite.json'
DOCS = ROOT / 'examples/route-eval/docs'
OTHER = ROOT / 'examples/route-eval/other'
DIMENSION = 64
K = 5
LOOPBACK = urllib.request.build_opener(urllib.request.ProxyHandler({}))

# 保留 examples/route-eval/suite.json（2026-12-16.2）作为历史对照，不原地覆写。
# 任何判分口径或答案解释修订都以新修订号和受影响题号清单显式记录，禁止跨两套判分器直接宣称代码收益。
BASE_SUITE_REVISION = '2026-12-16.2'
SCORER_REVISION = '2026-12-29.1'
SCORER_CHANGES = {
    'relation-05': (
        '最终实体仅保留终点组件（组件B，排除中间跳网关G2）；'
        '分别评最终实体、最后一条边出处（graph/topology.md）、'
        '完整路径出处（graph/sites.md + graph/topology.md）及路径每一跳出处；'
        '文本路线出处召回按完整路径出处计算。'
    ),
    'count-04': (
        '零值计数不再放宽单位检查（0 chunks != 0 files）；'
        '统计计分同时核对数值、单位、accuracy=exact、calculation_complete=true、scope 与 execution_partial=false；'
        'keyword_then_tree 仅在精确、完整、非部分执行的零块前提下显式换算为 0 files。'
    ),
    'code-06': (
        '多目标检索明确区分至少命中一个（hit）、每题目标召回（recall，2 选 1 为 0.5）、'
        '全部目标齐备（all_hit）、文件命中（file_hit/file_recall）与倒数排名（rr）；'
        '原文正则命中核对目标行与字符跨度重合。'
    ),
    'condition-01': '集合计分记录交集、翻页状态（next_cursor）、截断与比较口径；存在下一页、截断或非完整枚举时 exact 为 False。',
    'condition-02': '集合计分记录交集、翻页状态（next_cursor）、截断与比较口径；存在下一页、截断或非完整枚举时 exact 为 False。',
    'condition-03': '集合计分记录交集、翻页状态（next_cursor）、截断与比较口径；存在下一页、截断或非完整枚举时 exact 为 False。',
    'condition-04': '集合计分记录交集、翻页状态（next_cursor）、截断与比较口径；存在下一页、截断或非完整枚举时 exact 为 False。',
    'condition-05': '集合计分记录交集、翻页状态（next_cursor）、截断与比较口径；存在下一页、截断或非完整枚举时 exact 为 False。',
}
for _kind, _n in [('count', 4), ('condition', 5), ('absent', 5)]:
    for _i in range(1, _n + 1):
        _cid = f'{_kind}-{_i:02d}'
        SCORER_CHANGES[_cid] = SCORER_CHANGES.get(_cid, '') + '精确计数、完整枚举和确认零命中均校验总数、范围、近似与部分执行标记。'
AFFECTED_CASE_IDS = sorted(SCORER_CHANGES)
SCORER_NOTES = [
    f'原始题集 examples/route-eval/suite.json（2026-12-16.2）保持不变，使用评分修订号 {SCORER_REVISION}。',
    '报错条目保留在端到端指标分母中并计 0 分；若存在报错，summarize 另行报告 metrics_supported（仅非报错子集）。',
    'absent 区分 confirmed_zero、no_candidates、candidates_returned、request_failed；version 区分历史回读 ok 与 local SCOPE_CHANGED 失效处理 invalidation_ok。',
]

# 在不改动 2026-12-16.2 原始题集文件的前提下，补充多跳关系每跳与完整路径出处标准。
RUBRIC_OVERRIDES = {
    'relation-04': {
        'last_edge_files': ['graph/topology.md'],
        'path_files': ['graph/topology.md'],
        'hop_files': [
            {'hop': 1, 'relation': '使用', 'files': ['graph/topology.md']},
            {'hop': 2, 'relation': '依赖', 'files': ['graph/topology.md']},
        ],
    },
    'relation-05': {
        'last_edge_files': ['graph/topology.md'],
        'path_files': ['graph/sites.md', 'graph/topology.md'],
        'hop_files': [
            {'hop': 1, 'relation': '部署于', 'files': ['graph/sites.md']},
            {'hop': 2, 'relation': '使用', 'files': ['graph/topology.md']},
        ],
    },
}


def scorer_metadata(suite_revision: str = BASE_SUITE_REVISION) -> dict:
    return {
        'revision': SCORER_REVISION,
        'base_suite_revision': suite_revision,
        'affected_cases': list(AFFECTED_CASE_IDS),
        'changes': dict(SCORER_CHANGES),
        'notes': list(SCORER_NOTES),
    }


def case_rubric(case: dict) -> dict:
    """解析单题的评判标准，不修改原始 2026-12-16.2 题集对象。"""
    ov = RUBRIC_OVERRIDES.get(case.get('id', ''), {})
    if case.get('type') == 'relation':
        default_files = list(case.get('answer_files', []))
        graph_rel = ((case.get('plan') or {}).get('graph') or {}).get('relation')
        return {
            'answer_entities': list(case.get('answer_entities', [])),
            'last_edge_files': list(ov.get('last_edge_files', default_files)),
            'path_files': list(ov.get('path_files', default_files)),
            'hop_files': [dict(h, files=list(h['files'])) for h in ov.get('hop_files', [{'hop': 1, 'relation': graph_rel, 'files': default_files}])],
        }
    return {}


# ---------- corpus ----------

TOPICS = ['设备巡检', '日志归档', '网络链路', '存储容量', '告警策略', '采样任务', '电源维护', '固件升级', '报表导出', '权限变更']
PHRASES = [
    '本周按计划完成{t}，记录已归档。', '{t}过程中发现一处配置与文档不一致，已登记待复核。',
    '{t}需要提前一天通知现场人员。', '{t}结束后请核对告警是否全部恢复。', '如果{t}超过预定窗口，先暂停再评估影响。',
    '{t}的检查清单已更新到第三版。', '队列积压时先观察十分钟，再决定是否扩容。', '日志目录按月归档，保留十二个月。',
    '证书到期前三十天会收到提醒。', '时间同步异常时先检查上游时间源。', '报表模板调整后需要重新导出历史数据。',
    '采集频率调高会增加存储占用。', '错误码 E210 表示磁盘只读，E305 表示配置文件缺失。', '计数器 CTR-12 用于统计重启次数。',
]


def distractors(count: int, seed: int, forbidden: list[str]) -> dict[str, str]:
    """可复现的干扰文档：含常见运维词汇，但不含任何答案或计数标记。"""
    rng = random.Random(seed)
    out = {}
    for i in range(count):
        topic = rng.choice(TOPICS)
        sections = []
        for s in range(2):
            lines = [rng.choice(PHRASES).format(t=rng.choice(TOPICS)) for _ in range(3)]
            sections.append(f'## 记录 {s + 1}\n' + ''.join(lines))
        text = f'---\ntitle: "{topic}记录 {i:03d}"\n---\n# {topic}记录 {i:03d}\n\n' + '\n\n'.join(sections) + '\n'
        bad = [w for w in forbidden if w in text]
        if bad:
            raise ValueError(f'distractor contains forbidden marker {bad}')
        out[f'notes/note-{i:03d}.md'] = text
    return out


def materialize(dst: Path, count: int, seed: int, forbidden: list[str]) -> None:
    shutil.copytree(DOCS, dst)
    for rel, text in distractors(count, seed, forbidden).items():
        p = dst / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text, encoding='utf-8')


def corpus_hash(root: Path) -> str:
    h = hashlib.sha256()
    for p in sorted(root.rglob('*.md')):
        h.update(p.relative_to(root).as_posix().encode())
        h.update(p.read_bytes())
    return h.hexdigest()


# ---------- mock models ----------

def bigrams(text: str) -> list[str]:
    s = ''.join(ch for ch in text.lower() if not ch.isspace())
    return [s[i:i + 2] for i in range(len(s) - 1)] or [s]


def vector(text: str) -> list[float]:
    v = [0.0] * DIMENSION
    for g in bigrams(text):
        v[int(hashlib.sha1(g.encode()).hexdigest(), 16) % DIMENSION] += 1.0
    n = math.sqrt(sum(x * x for x in v)) or 1.0
    return [x / n for x in v]


def overlap(a: str, b: str) -> float:
    x, y = set(bigrams(a)), set(bigrams(b))
    return len(x & y) / (len(x | y) or 1)


class MockModels:
    """本机模拟 embedding 与 rerank 服务，并计数。"""

    def __init__(self):
        self.lock = threading.Lock()
        self.counts = {'embedding_requests': 0, 'embedding_inputs': 0, 'rerank_requests': 0}
        owner = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers.get('Content-Length', '0'))) or b'{}')
                if self.path.endswith('/embeddings'):
                    texts = body.get('input', [])
                    with owner.lock:
                        owner.counts['embedding_requests'] += 1
                        owner.counts['embedding_inputs'] += len(texts)
                    out = {'data': [{'index': i, 'embedding': vector(t)} for i, t in enumerate(texts)], 'usage': {'total_tokens': sum(len(t) for t in texts)}}
                elif self.path.endswith('/rerank'):
                    docs = body.get('documents', [])
                    with owner.lock:
                        owner.counts['rerank_requests'] += 1
                    scores = sorted(((overlap(body.get('query', ''), d), i) for i, d in enumerate(docs)), reverse=True)
                    out = {'results': [{'index': i, 'relevance_score': s} for s, i in scores]}
                else:
                    self.send_response(404)
                    self.end_headers()
                    return
                raw = json.dumps(out).encode()
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.url = f'http://127.0.0.1:{self.server.server_address[1]}'
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def snapshot(self) -> dict:
        with self.lock:
            return dict(self.counts)

    def close(self):
        self.server.shutdown()


# ---------- MCP transports ----------

class HttpMCP:
    def __init__(self, url: str, key: str):
        self.url, self.key, self.n = url + '/mcp?toolsets=core,graph,files,utility', key, 0

    def rpc(self, method: str, params: dict) -> dict:
        self.n += 1
        req = urllib.request.Request(self.url, data=json.dumps({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params}).encode(),
                                     headers={'Authorization': 'Bearer ' + self.key, 'Content-Type': 'application/json', 'Accept': 'application/json'})
        with LOOPBACK.open(req, timeout=60) as r:
            return json.loads(r.read())

    def close(self):
        pass


class StdioMCP:
    def __init__(self, argv: list[str]):
        self.p = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
        self.n = 0
        self.rpc('initialize', {'protocolVersion': '2025-06-18', 'capabilities': {}, 'clientInfo': {'name': 'route-eval', 'version': '1'}})

    def rpc(self, method: str, params: dict) -> dict:
        self.n += 1
        self.p.stdin.write(json.dumps({'jsonrpc': '2.0', 'id': self.n, 'method': method, 'params': params}, ensure_ascii=False) + '\n')
        self.p.stdin.flush()
        return json.loads(self.p.stdout.readline())

    def close(self):
        self.p.stdin.close()
        self.p.wait(timeout=10)


# ---------- scoring & route interpretation (pure) ----------

def anchor_span(expected: dict) -> dict:
    """返回锚点在原文件中的行区间与字符跨度（字符偏移按 Unicode code point，与 Go rune 一致）。"""
    body = (DOCS / expected['path']).read_text(encoding='utf-8')
    idx = body.find(expected['anchor'])
    if idx < 0:
        raise ValueError(f"anchor not found: {expected}")
    end = idx + len(expected['anchor'])
    line_start = body[:idx].count('\n') + 1
    line_end = body[:end].count('\n') + 1
    return {
        'char_start': idx,
        'char_end': end,
        'line_start': line_start,
        'line_end': line_end,
        'text': expected['anchor'],
        'body': body,
    }


def anchor_line(expected: dict) -> int:
    """锚点句在原文件中的行号（从 1 开始，含 front matter），与 grep 返回的 line_start 一致。"""
    return anchor_span(expected)['line_start']


def item_matches(item: dict, expected: dict, prefix: str) -> bool:
    if item.get('path') != prefix + expected['path']:
        return False
    if item.get('kind') == 'match':
        span = anchor_span(expected)
        line_start = item.get('line_start')
        line_end = item.get('line_end') or line_start
        if line_start is None or line_end < span['line_start'] or line_start > span['line_end']:
            return False
        cs, ce = item.get('char_start'), item.get('char_end')
        if cs is not None and ce is not None:
            if ce <= cs or cs >= span['char_end'] or ce <= span['char_start']:
                return False
            if item.get('text') and span['body'][cs:ce] != item['text']:
                return False
            return True
        if item.get('text'):
            return item['text'] in expected['anchor']
        return True
    return expected['anchor'] in (item.get('text') or '')


def retrieval_scores(items: list[dict], expected: list[dict], prefix: str, k: int = K) -> dict:
    top = items[:k]
    found, rr = 0, 0.0
    for e in expected:
        ranks = [i for i, it in enumerate(top) if item_matches(it, e, prefix)]
        if ranks:
            found += 1
            rr = max(rr, 1 / (ranks[0] + 1))
    expected_files = {prefix + e['path'] for e in expected}
    top_files = {it.get('path') for it in top if it.get('path')}
    matched_files = expected_files & top_files
    return {
        'hit': found > 0,
        'all_hit': bool(expected) and found == len(expected),
        'recall': found / len(expected) if expected else 0.0,
        'rr': rr,
        'file_hit': bool(matched_files),
        'file_recall': len(matched_files) / len(expected_files) if expected_files else 0.0,
        'matched_targets': found,
        'expected_targets': len(expected),
    }


def set_scores(found: set, answer: set, *, has_next_page: bool = False, complete: bool = True) -> dict:
    hit = len(found & answer)
    is_complete = bool(complete) and not bool(has_next_page)
    return {
        'intersection': hit,
        'precision': hit / len(found) if found else (1.0 if not answer else 0.0),
        'recall': hit / len(answer) if answer else (1.0 if not found else 0.0),
        'exact': found == answer and is_complete,
    }


def strip(paths, prefix: str) -> set:
    return {p[len(prefix):] if p.startswith(prefix) else p for p in paths if p}


def trace_graph_items(g: dict, items: list[dict]) -> dict:
    """从图查询返回的 items 重建目标实体、最后一条边出处引用、完整路径引用及逐跳引用。"""
    tool = g['tool']
    if tool == 'graph_path':
        entities: set[str] = set()
        all_refs: list[str] = []
        last_edge_refs: list[str] = []
        hop_records: dict[int, dict] = {}
        for it in items:
            refs = list(it.get('support_refs', []))
            all_refs.extend(refs)
            edges = it.get('edges', [])
            grouped: list[dict] = []
            for e in edges:
                entities |= {e.get('from'), e.get('to')} - {g.get('from_id'), g.get('to_id')}
                key = (e.get('from'), e.get('to'), e.get('relation'))
                if grouped and grouped[-1]['key'] == key:
                    if e.get('path'):
                        grouped[-1]['paths'].add(e['path'])
                else:
                    grouped.append({'key': key, 'relation': e.get('relation'), 'paths': {e['path']} if e.get('path') else set()})
            for idx, grp in enumerate(grouped, 1):
                rec = hop_records.setdefault(idx, {'relations': set(), 'refs': [], 'edge_paths': set()})
                if grp['relation']:
                    rec['relations'].add(grp['relation'])
                rec['edge_paths'] |= grp['paths']
                rec['refs'].extend(refs)
            if grouped:
                last_edge_refs.extend(refs)
            else:
                last_edge_refs.extend(refs)
        return {
            'entities': sorted(x for x in entities if x),
            'all_refs': list(dict.fromkeys(all_refs)),
            'last_edge_refs': list(dict.fromkeys(last_edge_refs)),
            'hop_records': hop_records,
            'is_path': True,
        }

    seed = g.get('name') or g.get('entity_id')
    direction = g.get('direction', 'both')
    max_hops = g.get('hops', 2)
    want_rel = g.get('relation')
    frontier: list[tuple[list[str], list[dict]]] = [([seed], [])] if seed else []
    matched_paths: list[tuple[list[str], list[dict]]] = []
    for _depth in range(max_hops):
        nxt_frontier: list[tuple[list[str], list[dict]]] = []
        for nodes, path_edges in frontier:
            curr = nodes[-1]
            for it in items:
                u, v = it.get('from'), it.get('to')
                nxt = None
                if direction in ('out', 'both') and u == curr and v and v not in nodes:
                    nxt = v
                elif direction in ('in', 'both') and v == curr and u and u not in nodes:
                    nxt = u
                if nxt is None:
                    continue
                new_nodes = nodes + [nxt]
                new_edges = path_edges + [it]
                if want_rel:
                    if it.get('relation') == want_rel:
                        matched_paths.append((new_nodes, new_edges))
                else:
                    matched_paths.append((new_nodes, new_edges))
                nxt_frontier.append((new_nodes, new_edges))
        frontier = nxt_frontier

    entities = {nodes[-1] for nodes, _ in matched_paths if len(nodes) > 1}
    all_refs = []
    last_edge_refs = []
    hop_records = {}
    for _nodes, path_edges in matched_paths:
        last_edge_refs.extend(path_edges[-1].get('support_refs', []))
        for idx, edge_item in enumerate(path_edges, 1):
            er = list(edge_item.get('support_refs', []))
            all_refs.extend(er)
            rec = hop_records.setdefault(idx, {'relations': set(), 'refs': [], 'edge_paths': set()})
            if edge_item.get('relation'):
                rec['relations'].add(edge_item['relation'])
            rec['refs'].extend(er)
    return {
        'entities': sorted(x for x in entities if x),
        'all_refs': list(dict.fromkeys(all_refs)),
        'last_edge_refs': list(dict.fromkeys(last_edge_refs)),
        'hop_records': hop_records,
        'is_path': False,
    }


def resolve_graph_provenance(traced: dict, ref_to_path: dict[str, str], prefix: str) -> dict:
    """结合 files_read 解析后的 ref->path 映射，产出最终实体、末边出处、完整路径出处和逐跳出处。"""
    def files_from_refs(refs: list[str]) -> list[str]:
        return sorted(strip({ref_to_path[ref] for ref in refs if ref in ref_to_path and ref_to_path[ref]}, prefix))

    path_evidence = files_from_refs(traced['all_refs'])
    path_evidence_set = set(path_evidence)
    hop_evidence = []
    for hop_idx, rec in sorted(traced['hop_records'].items()):
        if traced['is_path'] and rec['edge_paths']:
            edge_files = strip(rec['edge_paths'], prefix)
            # 只计通过 files_read 实际核实过的出处文件
            files = sorted(edge_files & path_evidence_set) if path_evidence_set else sorted(edge_files)
        else:
            files = files_from_refs(rec['refs'])
        hop_evidence.append({'hop': hop_idx, 'relations': sorted(rec['relations']), 'evidence': files})
    if traced['is_path'] and hop_evidence:
        last_edge_evidence = list(hop_evidence[-1]['evidence'])
    else:
        last_edge_evidence = files_from_refs(traced['last_edge_refs'])
    return {
        'entities': list(traced['entities']),
        'evidence': path_evidence,
        'path_evidence': path_evidence,
        'last_edge_evidence': last_edge_evidence,
        'hop_evidence': hop_evidence,
    }


def exact_total_for_scope(total: dict, coverage: dict, scope: str = 'corpus') -> bool:
    """总数可以精确而页面尚未展示完。完整列举还需另外检查分页。"""
    return (
        type(total.get('value')) is int and total['value'] >= 0
        and total.get('accuracy') == 'exact'
        and total.get('calculation_complete') is True
        and total.get('scope') == scope
        and coverage.get('scope_basis', scope) == scope
        and coverage.get('execution_partial') is False
        and not coverage.get('approximate')
    )


def derive_count_then_tree(k2_step: dict, tree_step: dict | None = None) -> dict:
    """从 search_keyword(save_scope=required) + files_tree 链提取计数、单位与元数据。"""
    if tree_step is not None and 'body' in tree_step:
        tb = tree_step['body']
        total = dict(tb.get('total') or {})
        cov = dict(tb.get('coverage') or {})
        return {'answer': total.get('value'), 'unit': total.get('unit'), 'total': total, 'coverage': cov}
    if tree_step is None and 'body' in k2_step:
        kb = k2_step['body']
        kt = dict(kb.get('total') or {})
        kc = dict(kb.get('coverage') or {})
        # 只有在严格精确、计算完整且无部分执行的 0 chunks 前提下，才可显式换算为 0 files。
        if (
            not kb.get('handle')
            and kt.get('value') == 0
            and kt.get('unit') == 'chunks'
            and exact_total_for_scope(kt, kc)
        ):
            derived_total = {**kt, 'unit': 'files', 'derived_from': 'zero_chunks'}
            return {'answer': 0, 'unit': 'files', 'total': derived_total, 'coverage': kc}
        return {'answer': None, 'unit': None, 'total': kt, 'coverage': kc}
    return {'answer': None, 'unit': None, 'total': None, 'coverage': None}


def score_count(route: dict, expected_count: dict) -> dict:
    """核对统计数值、单位（零值同样严格检查单位）、准确性、完整性、范围和执行状态。"""
    err = route.get('error')
    answer = route.get('answer')
    unit = route.get('unit')
    total = route.get('total') or {}
    cov = route.get('coverage') or {}
    want_val = expected_count['value']
    want_unit = expected_count['unit']
    want_scope = expected_count.get('scope', 'corpus')
    value_ok = type(answer) is int and answer == total.get('value') == want_val
    unit_ok = unit == total.get('unit') == want_unit
    accuracy = total.get('accuracy')
    calc_complete = total.get('calculation_complete')
    scope = total.get('scope')
    exec_partial = bool(cov.get('execution_partial'))
    meta_ok = exact_total_for_scope(total, cov, want_scope)
    return {
        'answer': answer,
        'unit': unit,
        'value_ok': value_ok,
        'unit_ok': unit_ok,
        'accuracy': accuracy,
        'calculation_complete': calc_complete,
        'scope': scope,
        'execution_partial': exec_partial,
        'approximate': bool(cov.get('approximate')),
        'count_ok': (not err) and value_ok and unit_ok and meta_ok,
    }


def score_condition(route: dict, answer_files: list[str], prefix: str) -> dict:
    """评组合条件集合。明确标注比较口径；有下一页、截断或非完整枚举时不得给 exact=True。"""
    if route.get('error') or 'items' not in route:
        return {
            'intersection': 0,
            'precision': 0.0,
            'recall': 0.0,
            'exact': False,
            'has_next_page': False,
            'display_truncated': False,
            'complete_enumeration': False,
            'comparison_scope': 'error',
            'actual_files': [],
        }
    cov = route.get('coverage') or {}
    total = route.get('total') or {}
    has_next_page = bool(route.get('next_cursor'))
    display_truncated = bool(cov.get('display_truncated'))
    cache_complete = route.get('cache_complete')
    exec_partial = bool(cov.get('execution_partial'))
    if has_next_page or display_truncated or cache_complete is False or exec_partial:
        comparison_scope = 'current_page'
        complete_enumeration = False
    elif not exact_total_for_scope(total, cov):
        comparison_scope = 'top_k'
        complete_enumeration = False
    else:
        comparison_scope = 'complete_enumeration'
        complete_enumeration = True
    found = strip({i.get('path') for i in route.get('items', []) if i.get('path')}, prefix)
    ss = set_scores(found, set(answer_files), has_next_page=has_next_page, complete=complete_enumeration)
    return {
        **ss,
        'has_next_page': has_next_page,
        'display_truncated': display_truncated,
        'complete_enumeration': complete_enumeration,
        'comparison_scope': comparison_scope,
        'actual_files': sorted(found),
    }


def score_relation_graph(route: dict, case: dict) -> dict:
    rubric = case_rubric(case)
    want_entities = set(rubric['answer_entities'])
    want_last = set(rubric['last_edge_files'])
    want_path = set(rubric['path_files'])
    want_hops = rubric['hop_files']
    if route.get('error'):
        hop_scores = [
            {'hop': h['hop'], 'relation': h.get('relation'), 'intersection': 0, 'precision': 0.0, 'recall': 0.0, 'exact': False}
            for h in want_hops
        ]
        return {
            'intersection': 0,
            'precision': 0.0,
            'recall': 0.0,
            'exact': False,
            'entities': [],
            'evidence': {'intersection': 0, 'precision': 0.0, 'recall': 0.0, 'exact': False},
            'last_edge_evidence': {'intersection': 0, 'precision': 0.0, 'recall': 0.0, 'exact': False},
            'hop_evidence': hop_scores,
            'hops_exact': False,
        }
    entities = set(route.get('entities', []))
    path_ev = set(route.get('path_evidence', route.get('evidence', [])))
    last_ev = set(route.get('last_edge_evidence', route.get('evidence', [])))
    by_hop = {h['hop']: set(h.get('evidence', [])) for h in route.get('hop_evidence', [])}
    hop_scores = []
    for h in want_hops:
        found_hop = by_hop.get(h['hop'], set())
        hs = set_scores(found_hop, set(h['files']))
        hop_scores.append({'hop': h['hop'], 'relation': h.get('relation'), 'actual_files': sorted(found_hop), **hs})
    return {
        **set_scores(entities, want_entities),
        'entities': sorted(entities),
        'evidence': {**set_scores(path_ev, want_path), 'actual_files': sorted(path_ev)},
        'last_edge_evidence': {**set_scores(last_ev, want_last), 'actual_files': sorted(last_ev)},
        'hop_evidence': hop_scores,
        'hops_exact': bool(hop_scores) and all(h['exact'] for h in hop_scores),
    }


def score_version_case(mode: str, step: str, case: dict, call_result: dict, text: str) -> dict:
    err = call_result.get('error')
    ok = (not err) and (case['expect_text'] in text)
    invalidation_ok = mode == 'local' and step in ('read_old_ref', 'search_old_handle') and err == 'SCOPE_CHANGED'
    if ok:
        outcome = 'read_ok'
    elif invalidation_ok:
        outcome = 'invalidation_handled'
    elif err in ('MODE_UNSUPPORTED', 'CAPABILITY_UNAVAILABLE'):
        outcome = 'capability_unsupported'
    elif err:
        outcome = 'request_failed'
    else:
        outcome = 'text_mismatch'
    return {
        'steps': 1,
        'ms': round(call_result.get('ms', 0), 1),
        'model_calls': call_result.get('model_calls', 0),
        'error': err,
        'ok': ok,
        'invalidation_ok': invalidation_ok,
        'outcome': outcome,
    }


# ---------- C1: bounded code/ID variants (opt-in experiment, R10/T10) ----------

C1_HYPHEN_CHARS = '-－‐‑–−'
C1_ID_CHAR_CLASS = r'[A-Za-z0-9_Ａ-Ｚａ-ｚ０-９＿]'
C1_SEP_CHAR_CLASS = r'[-－‐‑–−._．]'
# RE2 无前瞻/后顾且 \b 仅覆盖 ASCII，无法直接对全角字符或单分隔符连续出现（如 E203,E203）做零宽边界判断。
# 用 LEFT + CORE + RIGHT 捕获完整扩展词元，再对 item['text'] 用 CORE 全串核验：
# 既不消耗外部逗号/空格（保留重复与连续出现），又能精确排除 E2030/XE203/E203_1/E203-1/v1.E203 等长编号。
C1_LEFT_EXT = rf'(?:{C1_ID_CHAR_CLASS}+{C1_SEP_CHAR_CLASS})*{C1_ID_CHAR_CLASS}*'
C1_RIGHT_EXT = rf'{C1_ID_CHAR_CLASS}*(?:{C1_SEP_CHAR_CLASS}{C1_ID_CHAR_CLASS}+)*'
C1_GREP_PATTERN_MAX_BYTES = 512
C1_GREP_PAGE_LIMIT = 100
C1_GREP_MAX_SCAN = 200

_C1_FULLWIDTH_MAP = str.maketrans({
    **{chr(0xFF10 + i): str(i) for i in range(10)},
    **{chr(0xFF21 + i): chr(ord('A') + i) for i in range(26)},
    **{chr(0xFF41 + i): chr(ord('a') + i) for i in range(26)},
    '－': '-',
    '‐': '-',
    '‑': '-',
    '–': '-',
    '−': '-',
    '＿': '_',
    '．': '.',
})
_C1_EXTENDED_TOKEN_RE = re.compile(rf'{C1_ID_CHAR_CLASS}+(?:{C1_SEP_CHAR_CLASS}{C1_ID_CHAR_CLASS}+)*')
_C1_PURE_CODE_RE = re.compile(r'^[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*$')
_C1_SEGMENT_RE = re.compile(r'[A-Za-z]+|[0-9]+')


def normalize_code_text(text: str) -> str:
    """将全角字母/数字/连字符/下划线/点号与常见短横线折叠为半角 ASCII，不做宽泛 NFKC 转换。"""
    return text.translate(_C1_FULLWIDTH_MAP)


def extract_code_identifiers(text: str, *, min_alnum: int = 3) -> list[str]:
    """从文本中提取独立的字母+数字编号词元；排除纯数字、纯字母以及含下划线或版本号点号的复合标识。"""
    found: list[str] = []
    seen: set[str] = set()
    for m in _C1_EXTENDED_TOKEN_RE.finditer(text or ''):
        raw = m.group(0)
        norm = normalize_code_text(raw)
        if not _C1_PURE_CODE_RE.fullmatch(norm):
            continue
        alnum = norm.replace('-', '')
        if len(alnum) < min_alnum:
            continue
        if not (any(ch.isalpha() for ch in alnum) and any(ch.isdigit() for ch in alnum)):
            continue
        key = norm.upper()
        if key not in seen:
            seen.add(key)
            found.append(raw)
    return found


def select_c1_target_code(case: dict, *, min_alnum: int = 3) -> str | None:
    """选择单编号查询的目标编号；多词合取查询（如“网关G1 出厂日期”）不擅自丢弃其他词。"""
    plan = case.get('plan') or {}
    kw = (plan.get('keyword') or '').strip()
    if kw:
        if any(ch.isspace() for ch in kw):
            return None
        codes = extract_code_identifiers(kw, min_alnum=min_alnum)
        if len(codes) == 1 and normalize_code_text(codes[0]).upper() == normalize_code_text(kw).upper():
            return codes[0]
        return None
    codes = extract_code_identifiers(case.get('question', ''), min_alnum=min_alnum)
    return codes[0] if len(codes) == 1 else None


def _c1_char_class(ch: str, *, allow_fullwidth: bool, case_insensitive: bool) -> str:
    if 'A' <= ch <= 'Z' or 'a' <= ch <= 'z':
        u, l = ch.upper(), ch.lower()
        chars = [u, l] if case_insensitive else [ch]
        if allow_fullwidth:
            if case_insensitive:
                chars.extend([chr(ord(u) + 0xFEE0), chr(ord(l) + 0xFEE0)])
            else:
                chars.append(chr(ord(ch) + 0xFEE0))
        return '[' + ''.join(dict.fromkeys(chars)) + ']' if len(chars) > 1 else chars[0]
    if '0' <= ch <= '9':
        if allow_fullwidth:
            return f'[{ch}{chr(ord(ch) + 0xFEE0)}]'
        return ch
    raise ValueError(f'unsupported code character: {ch!r}')


def build_code_variant_spec(
    code: str,
    *,
    allow_fullwidth: bool = True,
    allow_hyphen_variants: bool = True,
    case_insensitive: bool = True,
    max_bytes: int = C1_GREP_PATTERN_MAX_BYTES,
) -> dict:
    """为单个字母+数字编号构造有边界的 RE2 变体规格（覆盖全半角、连字符、并防相邻长编号误匹配）。"""
    raw = (code or '').strip()
    norm = normalize_code_text(raw)
    if not _C1_PURE_CODE_RE.fullmatch(norm):
        raise ValueError(f'not a bounded alphanumeric/hyphen code: {code!r}')
    alnum = norm.replace('-', '')
    if not (any(ch.isalpha() for ch in alnum) and any(ch.isdigit() for ch in alnum)):
        raise ValueError(f'code must contain both letters and digits: {code!r}')

    hyphen_parts = norm.split('-')
    segments: list[str] = []
    explicit_hyphen_after: list[bool] = []
    for p_idx, part in enumerate(hyphen_parts):
        sub_segs = _C1_SEGMENT_RE.findall(part)
        for s_idx, seg in enumerate(sub_segs):
            segments.append(seg)
            is_last_in_part = s_idx == len(sub_segs) - 1
            is_last_part = p_idx == len(hyphen_parts) - 1
            if not (is_last_in_part and is_last_part):
                explicit_hyphen_after.append(is_last_in_part)

    hyphen_cls = f'[{C1_HYPHEN_CHARS}]' if allow_fullwidth else '-'
    pieces: list[str] = []
    for idx, seg in enumerate(segments):
        pieces.append(''.join(_c1_char_class(ch, allow_fullwidth=allow_fullwidth, case_insensitive=case_insensitive) for ch in seg))
        if idx < len(explicit_hyphen_after):
            if allow_hyphen_variants:
                pieces.append(f'{hyphen_cls}?')
            elif explicit_hyphen_after[idx]:
                pieces.append(hyphen_cls)

    core_pattern = ''.join(pieces)
    grep_pattern = C1_LEFT_EXT + core_pattern + C1_RIGHT_EXT
    pattern_bytes = len(grep_pattern.encode('utf-8'))
    if pattern_bytes > max_bytes:
        raise ValueError(f'variant grep pattern exceeds {max_bytes} bytes ({pattern_bytes}) for {code!r}')
    return {
        'code': raw,
        'normalized': norm,
        'segments': segments,
        'core_pattern': core_pattern,
        'grep_pattern': grep_pattern,
        'pattern_bytes': pattern_bytes,
        'allow_fullwidth': allow_fullwidth,
        'allow_hyphen_variants': allow_hyphen_variants,
        'case_insensitive': case_insensitive,
    }


def filter_bounded_code_matches(items: list[dict], spec: dict) -> dict:
    """用核心变体正则对 files.grep 返回的完整扩展词元做精确边界核验，剔除相邻长编号前缀误匹配。"""
    core_re = re.compile(f'^(?:{spec["core_pattern"]})$')
    kept: list[dict] = []
    rejected_texts: list[str] = []
    exact_matches = 0
    variant_matches = 0
    exact_code = spec['code']
    for it in items:
        text = it.get('text') or ''
        if core_re.fullmatch(text):
            kept.append(it)
            if text == exact_code:
                exact_matches += 1
            else:
                variant_matches += 1
        else:
            rejected_texts.append(text)
    return {
        'items': kept,
        'raw_matches_scanned': len(items),
        'kept_matches': len(kept),
        'boundary_rejected': len(rejected_texts),
        'rejected_texts': rejected_texts,
        'exact_spelling_matches': exact_matches,
        'variant_spelling_matches': variant_matches,
    }


def _span_covered_by(item: dict, container: dict) -> bool:
    if not item.get('path') or item.get('path') != container.get('path'):
        return False
    i_lo, c_lo = item.get('line_start'), container.get('line_start')
    i_hi = item.get('line_end') or i_lo
    c_hi = container.get('line_end') or c_lo
    if i_lo is None or c_lo is None or i_hi is None or c_hi is None:
        return False
    return c_lo <= i_lo and i_hi <= c_hi


def merge_exact_and_variant_items(exact_items: list[dict], variant_items: list[dict]) -> dict:
    """保留原词检索结果顺序，仅将尚未被原词命中区间覆盖的有边界变体匹配补充在后。"""
    merged = list(exact_items)
    supplemented = 0
    deduped = 0
    for vit in variant_items:
        if any(_span_covered_by(vit, eit) for eit in exact_items):
            deduped += 1
            continue
        merged.append(vit)
        supplemented += 1
    return {
        'items': merged,
        'exact_items': len(exact_items),
        'supplemented_items': supplemented,
        'deduped_items': deduped,
    }


def supplement_ranked_with_code_variants(base_items: list[dict], variant_items: list[dict]) -> dict:
    """在宽松词法排序结果上叠加有边界编号变体：已含变体的基础块优先，其后补入未覆盖变体，其余候选殿后。"""
    if not variant_items:
        return {'items': list(base_items), 'matched_base_items': 0, 'supplemented_items': 0, 'deduped_items': 0}
    matched_base: list[dict] = []
    other_base: list[dict] = []
    for bit in base_items:
        if any(_span_covered_by(vit, bit) for vit in variant_items):
            matched_base.append(bit)
        else:
            other_base.append(bit)
    supplemented: list[dict] = []
    deduped = 0
    for vit in variant_items:
        if any(_span_covered_by(vit, bit) for bit in matched_base):
            deduped += 1
            continue
        supplemented.append(vit)
    return {
        'items': matched_base + supplemented + other_base,
        'matched_base_items': len(matched_base),
        'supplemented_items': len(supplemented),
        'deduped_items': deduped,
    }


# ---------- C2: bounded contextual readback (opt-in experiment, R11/T11) ----------

C2_DEFAULT_CONTEXT_LINES = 4


def clip_window_to_allowed_lines(window: dict, allowed_line_range: tuple[int, int] | None) -> dict:
    """将 files.read 返回的 window 严格裁剪到已验证的允许行区间内，绝不暴露越界行。"""
    if not window or allowed_line_range is None:
        return dict(window or {})
    al_lo, al_hi = allowed_line_range
    w_lo = window.get('line_start')
    w_hi = window.get('line_end')
    text = window.get('text') or ''
    if w_lo is None or w_hi is None or w_lo > w_hi:
        return {**window, 'text': '', 'clipped': True}
    new_lo = max(w_lo, al_lo)
    new_hi = min(w_hi, al_hi)
    if new_lo > new_hi:
        return {**window, 'line_start': new_lo, 'line_end': new_hi, 'text': '', 'clipped': True}
    lines = text.split('\n')
    start_idx = new_lo - w_lo
    end_idx = new_hi - w_lo + 1
    clipped_lines = lines[start_idx:end_idx]
    return {
        **window,
        'line_start': new_lo,
        'line_end': new_hi,
        'text': '\n'.join(clipped_lines),
        'clipped': (new_lo != w_lo) or (new_hi != w_hi),
    }


def verify_readback_scope(
    base_route: dict,
    *,
    context_lines: int = C2_DEFAULT_CONTEXT_LINES,
    scope_policy: dict | None = None,
    describe_handle_fn=None,
) -> dict:
    """在执行 ±N 行补读前校验允许区间；无法证明上下文位于允许范围时必须停止补读。"""
    if base_route.get('error'):
        return {'allowed': False, 'reason': 'base_route_error', 'scope_check_steps': 0, 'allowed_line_range': None}
    items = base_route.get('items') or []
    if not items:
        return {'allowed': False, 'reason': 'no_top_hit', 'scope_check_steps': 0, 'allowed_line_range': None}
    top_hit = items[0]
    if not top_hit.get('ref'):
        return {'allowed': False, 'reason': 'missing_ref', 'scope_check_steps': 0, 'allowed_line_range': None}
    if context_lines <= 0:
        return {'allowed': False, 'reason': 'zero_context_lines', 'scope_check_steps': 0, 'allowed_line_range': None}

    policy = dict(scope_policy or {})
    mode = policy.get('mode')
    within_handle = policy.get('within_handle') or base_route.get('within')
    allowed_line_range = policy.get('allowed_line_range')

    if mode == 'unverified':
        return {'allowed': False, 'reason': 'unverified_allowed_bounds', 'scope_check_steps': 0, 'allowed_line_range': None}

    # 若存在 within 句柄，必须通过 handle_describe 验证其是否为整文件范围；局部块句柄不可越块补读。
    if within_handle:
        if describe_handle_fn is None:
            return {'allowed': False, 'reason': 'unverified_allowed_bounds', 'scope_check_steps': 0, 'allowed_line_range': None}
        desc = describe_handle_fn(within_handle)
        if desc.get('error') or 'body' not in desc:
            return {'allowed': False, 'reason': 'unverified_allowed_bounds', 'scope_check_steps': 1, 'allowed_line_range': None, 'describe_error': desc.get('error')}
        body = desc['body']
        total = body.get('total') or {}
        unit = total.get('unit')
        if unit != 'files':
            return {
                'allowed': False,
                'reason': 'partial_chunk_scope_unverified_bounds',
                'scope_check_steps': 1,
                'allowed_line_range': None,
                'handle_unit': unit,
                'handle_basis': (body.get('data') or {}).get('set_semantics') or total.get('scope'),
            }
        return {
            'allowed': True,
            'reason': 'whole_file_handle_verified',
            'scope_check_steps': 1,
            'allowed_line_range': allowed_line_range,
            'handle_unit': unit,
            'handle_basis': (body.get('data') or {}).get('set_semantics') or total.get('scope'),
        }

    # 局部/片段授权模式：必须提供明确且可核验的 allowed_line_range，且须覆盖命中行之外的允许上下文。
    if mode == 'partial_scope':
        if not allowed_line_range or len(allowed_line_range) != 2:
            return {'allowed': False, 'reason': 'unverified_allowed_bounds', 'scope_check_steps': 0, 'allowed_line_range': None}
        al_lo, al_hi = int(allowed_line_range[0]), int(allowed_line_range[1])
        c_lo, c_hi = top_hit.get('line_start'), top_hit.get('line_end') or top_hit.get('line_start')
        if c_lo is None or c_hi is None or al_lo > al_hi:
            return {'allowed': False, 'reason': 'unverified_allowed_bounds', 'scope_check_steps': 0, 'allowed_line_range': None}
        if al_lo > c_lo or al_hi < c_hi:
            return {'allowed': False, 'reason': 'hit_outside_allowed_range', 'scope_check_steps': 0, 'allowed_line_range': None}
        if al_lo == c_lo and al_hi == c_hi:
            return {'allowed': False, 'reason': 'allowed_range_equals_hit_only', 'scope_check_steps': 0, 'allowed_line_range': None}
        if policy.get('strict_bounds') and (al_lo > max(1, c_lo - context_lines) or al_hi < c_hi + context_lines):
            return {'allowed': False, 'reason': 'unverified_allowed_bounds', 'scope_check_steps': 0, 'allowed_line_range': None}
        return {'allowed': True, 'reason': 'partial_scope_bounds_verified', 'scope_check_steps': 0, 'allowed_line_range': (al_lo, al_hi)}

    # 默认（无 within 限制的整库查询，且未被标记为未知/局部范围）
    return {'allowed': True, 'reason': 'whole_kb_scope_verified', 'scope_check_steps': 0, 'allowed_line_range': allowed_line_range}


def score_c2_readback(route: dict, expected: list[dict], prefix: str, k: int = K) -> dict:
    """分开报告首次命中证据与补读新增证据，以及额外阅读字符与额外步数。"""
    base_items = route.get('base_items') or []
    readback_item = route.get('readback_item')
    c2_meta = dict(route.get('c2_meta') or {})
    if route.get('error') and not base_items:
        return {
            'hit': False, 'all_hit': False, 'recall': 0.0, 'rr': 0.0,
            'file_hit': False, 'file_recall': 0.0,
            'matched_targets': 0, 'expected_targets': len(expected),
            'actual_files': [],
            'initial': {
                'hit': False, 'all_hit': False, 'recall': 0.0, 'rr': 0.0,
                'file_hit': False, 'file_recall': 0.0,
                'matched_targets': 0, 'expected_targets': len(expected),
            },
            'c2': {
                **c2_meta,
                'top_hit_file': None,
                'top_hit_file_matches_expected': False,
                'readback_hit': False,
                'readback_matched_targets': 0,
                'newly_gained_hit': False,
                'newly_gained_targets': 0,
                'readback_gained_evidence': False,
                'wasted_readback': False,
            },
        }

    initial = retrieval_scores(base_items, expected, prefix, k=k)
    top_k = base_items[:k]
    initial_matched = {
        idx for idx, exp in enumerate(expected)
        if any(item_matches(it, exp, prefix) for it in top_k)
    }
    readback_matched = {
        idx for idx, exp in enumerate(expected)
        if readback_item is not None and item_matches(readback_item, exp, prefix)
    }
    newly_gained = readback_matched - initial_matched
    combined_matched = initial_matched | readback_matched

    combined_hit = bool(combined_matched)
    combined_all_hit = bool(expected) and len(combined_matched) == len(expected)
    combined_recall = len(combined_matched) / len(expected) if expected else 0.0
    combined_rr = max(initial['rr'], 1.0) if readback_matched else initial['rr']

    top_path = base_items[0].get('path') if base_items else None
    top_rel = next(iter(strip([top_path], prefix)), None) if top_path else None
    expected_rel_files = {exp['path'] for exp in expected}
    top_file_matches = bool(top_rel and top_rel in expected_rel_files)
    executed = bool(c2_meta.get('executed'))

    return {
        'hit': combined_hit,
        'all_hit': combined_all_hit,
        'recall': combined_recall,
        'rr': combined_rr,
        'file_hit': initial['file_hit'],
        'file_recall': initial['file_recall'],
        'matched_targets': len(combined_matched),
        'expected_targets': len(expected),
        'actual_files': sorted(strip({it.get('path') for it in top_k if it.get('path')}, prefix)),
        'initial': initial,
        'c2': {
            **c2_meta,
            'top_hit_file': top_rel,
            'top_hit_file_matches_expected': top_file_matches,
            'readback_hit': bool(readback_matched),
            'readback_matched_targets': len(readback_matched),
            'newly_gained_hit': (not initial['hit']) and combined_hit,
            'newly_gained_targets': len(newly_gained),
            'readback_gained_evidence': bool(newly_gained),
            'wasted_readback': executed and not newly_gained,
        },
    }


def extract_c3_meta(strategy: dict | None, trace: list | None = None) -> dict | None:
    """提取 C3 有界调度在 strategy.schedule 与 trace 中记录的触发、成本与停止原因。"""
    sched = (strategy or {}).get('schedule')
    if not isinstance(sched, dict):
        return None
    stages = [st.get('stage') for st in (trace or []) if isinstance(st, dict) and st.get('stage')]
    rb = sched.get('readback') if isinstance(sched.get('readback'), dict) else None
    return {
        'enabled': bool(sched.get('enabled')),
        'mode': sched.get('mode'),
        'max_follow_up_steps': sched.get('max_follow_up_steps', 0),
        'steps_executed': sched.get('steps_executed', 0),
        'follow_up_action': sched.get('follow_up_action') or 'none',
        'trigger': sched.get('trigger') or '',
        'stop_reason': sched.get('stop_reason') or '',
        'stop_detail': sched.get('stop_detail') or '',
        'fallback_to_baseline': bool(sched.get('fallback_to_baseline')),
        'calls_used': sched.get('calls_used', 0),
        'extra_chars_used': sched.get('extra_chars_used', 0),
        'model_calls_used': sched.get('model_calls_used', 0),
        'disabled_model_routes': list(sched.get('disabled_model_routes') or []),
        'baseline_candidates': sched.get('baseline_candidates', 0),
        'final_candidates': sched.get('final_candidates', 0),
        'added_candidates': sched.get('added_candidates', 0),
        'promoted_candidates': sched.get('promoted_candidates', 0),
        'code_variant_target': sched.get('code_variant_target') or '',
        'code_variant_mode': sched.get('code_variant_mode') or '',
        'readback': {
            'path': rb.get('path'),
            'edition_id': rb.get('edition_id'),
            'freshness': rb.get('freshness'),
            'line_start': rb.get('line_start'),
            'line_end': rb.get('line_end'),
            'extra_chars': rb.get('extra_chars', 0),
            'added_chunk_id': rb.get('added_chunk_id'),
        } if rb else None,
        'next_step': sched.get('next_step') or '',
        'trace_stages': stages,
    }


# ---------- route execution ----------

class Runner:
    def __init__(self, mode: str, mcp, models: MockModels, prefix: str, kbs=None, semantic=True, rerank=False, graph=False):
        self.mode, self.mcp, self.models, self.prefix = mode, mcp, models, prefix
        self.kbs, self.rerank, self.graph = kbs, rerank, graph
        self.tools = {t['name'] for t in mcp.rpc('tools/list', {})['result']['tools']}
        self.semantic = semantic and 'search_semantic' in self.tools

    def call(self, name: str, args: dict, raw: bool = False) -> dict:
        """raw=True 时原样发送，不补默认的 kbs。"""
        if not raw and self.kbs and 'kbs' not in args and not (name == 'files_read' and 'ref' in args):
            args = {**args, 'kbs': self.kbs}
        before = self.models.snapshot()
        start = time.perf_counter()
        r = self.mcp.rpc('tools/call', {'name': name, 'arguments': args})
        ms = (time.perf_counter() - start) * 1000
        after = self.models.snapshot()
        if 'error' in r:
            return {'error': f"rpc {r['error'].get('code')}: {r['error'].get('message')}", 'ms': ms, 'model_calls': 0}
        res = r['result']
        body = json.loads(res['content'][0]['text'])
        calls = after['embedding_requests'] - before['embedding_requests'] + after['rerank_requests'] - before['rerank_requests']
        if res.get('isError'):
            return {'error': body['error']['code'], 'ms': ms, 'model_calls': calls}
        return {'body': body, 'ms': ms, 'model_calls': calls}

    def chain(self, steps: list[dict]) -> dict:
        """合并多步调用的计量。"""
        return {'steps': len(steps), 'ms': sum(s['ms'] for s in steps), 'model_calls': sum(s['model_calls'] for s in steps), 'error': next((s['error'] for s in steps if 'error' in s), None)}

    def search(self, tool: str, args: dict) -> dict:
        args = {'limit': 10, **args}
        r = self.call(tool, args)
        out = self.chain([r])
        if 'body' in r:
            b = r['body']
            out.update(
                items=[{
                    'path': it.get('path'),
                    'text': it.get('text', ''),
                    'kb': it.get('kb'),
                    'ref': it.get('ref'),
                    'edition': it.get('edition'),
                    'file_hash': it.get('file_hash'),
                    'kind': it.get('kind'),
                    'line_start': it.get('line_start'),
                    'line_end': it.get('line_end'),
                    'char_start': it.get('char_start'),
                    'char_end': it.get('char_end'),
                } for it in b.get('items', [])],
                total=b.get('total'),
                returned=b.get('returned'),
                result_id=b.get('result_id'),
                cache_complete=b.get('cache_complete'),
                handle=b.get('handle'),
                next_cursor=b.get('next_cursor'),
                coverage=b.get('coverage'),
                notes=b.get('notes'),
            )
            if args.get('schedule'):
                c3_meta = extract_c3_meta(b.get('strategy'), b.get('trace'))
                if c3_meta is not None:
                    out['c3_meta'] = c3_meta
        return out

    def text_routes(self, case: dict) -> dict:
        plan, q = case.get('plan', {}), case['question']
        routes = {}
        if plan.get('keyword'):
            routes['keyword'] = self.search('search_keyword', {'q': plan['keyword']})
        # 原问句直接当关键词：对照人工挑词的 keyword，看自然问句下严格匹配的表现。
        routes['keyword_question'] = self.search('search_keyword', {'q': q})
        if plan.get('pattern') and 'files_grep' in self.tools:
            routes['grep'] = self.search('files_grep', {'pattern': plan['pattern']})
        if self.semantic:
            routes['semantic'] = self.search('search_semantic', {'q': q})
        routes['ask'] = self.search('ask', {'q': q})
        if self.semantic:
            # 同一个库关掉语义再跑一次，对照语义对 ask 的贡献。
            routes['ask_lexical'] = self.search('ask', {'q': q, 'semantic': False})
        if self.graph:
            routes['ask_graph'] = self.search('ask', {'q': q, 'graph': True})
        if self.rerank:
            routes['ask_rerank'] = self.search('ask', {'q': q, 'rerank': True})
        return routes

    def filtered_routes(self, plan: dict) -> dict:
        routes = {'keyword_filters': self.search('search_keyword', {'q': plan['keyword'], 'filters': plan['filters']})}
        if 'files_tree' in self.tools:
            routes['tree_filters'] = self.search('files_tree', {'filters': plan['filters']})
        return routes

    def graph_route(self, g: dict) -> dict:
        args = {k: v for k, v in g.items() if k not in ('tool', 'relation')}
        r = self.call(g['tool'], args)
        steps = [r]
        items = r['body'].get('items', []) if 'body' in r else []
        traced = trace_graph_items(g, items)
        ref_to_path: dict[str, str] = {}
        for ref in traced['all_refs']:
            rr = self.call('files_read', {'ref': ref})
            steps.append(rr)
            if 'body' in rr:
                path = (rr['body'].get('data') or {}).get('path')
                if path:
                    ref_to_path[ref] = path
        out = self.chain(steps)
        out.update(resolve_graph_provenance(traced, ref_to_path, self.prefix))
        return out

    def count_routes(self, case: dict, *, compare_counts: bool = False) -> dict:
        plan = case['plan']
        routes = {}
        k = self.search('search_keyword', {'q': plan['keyword'], 'require_complete': True})
        routes['keyword_total'] = {**k, 'answer': (k.get('total') or {}).get('value'), 'unit': (k.get('total') or {}).get('unit')}
        k2 = self.call('search_keyword', {'q': plan['keyword'], 'save_scope': 'required', 'require_complete': True, 'limit': 1})
        steps = [k2]
        tree_step = None
        if 'body' in k2 and k2['body'].get('handle') and 'files_tree' in self.tools:
            tree_step = self.call('files_tree', {'within': k2['body']['handle'], 'require_complete': True, 'limit': 1})
            steps.append(tree_step)
        routes['keyword_then_tree'] = {**self.chain(steps), **derive_count_then_tree(k2, tree_step)}
        if compare_counts:
            # 两条路线都按文件版计数。沿用题面给定的查法，不按标准答案挑选单位。
            options = {'require_complete': True, 'limit': 1, 'save_scope': 'none'}
            if plan.get('filters'):
                options['filters'] = plan['filters']
            for route, tool, args in (
                ('keyword_files', 'search_keyword', {'q': plan['keyword'], 'count_by': 'files'}),
                ('grep_files', 'files_grep', {'pattern': r'\b' + re.escape(plan['keyword']) + r'\b', 'grep_unit': 'files'}),
            ):
                result = self.search(tool, {**options, **args})
                total = result.get('total') or {}
                routes[route] = {**result, 'answer': total.get('value'), 'unit': total.get('unit')}
        if plan.get('filters') and 'files_tree' in self.tools:
            t = self.search('files_tree', {'filters': plan['filters'], 'require_complete': True})
            routes['tree_filters'] = {**t, 'answer': (t.get('total') or {}).get('value'), 'unit': (t.get('total') or {}).get('unit')}
        a = self.search('ask', {'q': case['question']})
        routes['ask_total'] = {**a, 'answer': (a.get('total') or {}).get('value'), 'unit': (a.get('total') or {}).get('unit')}
        return routes

    def c1_variant_grep(
        self,
        code: str,
        *,
        within: str | None = None,
        filters: list | None = None,
        max_scan: int = C1_GREP_MAX_SCAN,
        allow_fullwidth: bool = True,
        allow_hyphen_variants: bool = True,
    ) -> dict:
        """C1 实验路线：用有边界的 RE2 变体正则调用 files_grep 并过滤相邻长编号。"""
        if 'files_grep' not in self.tools:
            return {'steps': 0, 'ms': 0.0, 'model_calls': 0, 'error': 'MODE_UNSUPPORTED'}
        try:
            spec = build_code_variant_spec(
                code,
                allow_fullwidth=allow_fullwidth,
                allow_hyphen_variants=allow_hyphen_variants,
            )
        except ValueError as exc:
            return {'steps': 0, 'ms': 0.0, 'model_calls': 0, 'error': f'C1_INVALID_CODE: {exc}'}

        page_limit = max(1, min(C1_GREP_PAGE_LIMIT, max_scan))
        args: dict = {'pattern': spec['grep_pattern'], 'limit': page_limit}
        if within:
            args['within'] = within
        if filters:
            args['filters'] = filters
        first = self.call('files_grep', args)
        steps = [first]
        if 'body' not in first:
            out = self.chain(steps)
            out['c1_meta'] = {'code': spec['code'], 'pattern_bytes': spec['pattern_bytes']}
            return out

        def _extract_items(body: dict) -> list[dict]:
            return [{
                'path': it.get('path'),
                'text': it.get('text', ''),
                'kb': it.get('kb'),
                'ref': it.get('ref'),
                'edition': it.get('edition'),
                'file_hash': it.get('file_hash'),
                'kind': it.get('kind'),
                'line_start': it.get('line_start'),
                'line_end': it.get('line_end'),
                'char_start': it.get('char_start'),
                'char_end': it.get('char_end'),
            } for it in body.get('items', [])]

        first_body = first['body']
        raw_items = _extract_items(first_body)
        next_cursor = first_body.get('next_cursor') or ''
        result_id = first_body.get('result_id') or ''
        while next_cursor and len(raw_items) < max_scan and result_id and 'results_page' in self.tools:
            rem = max_scan - len(raw_items)
            nxt = self.call('results_page', {
                'result_id': result_id,
                'cursor': next_cursor,
                'limit': max(1, min(C1_GREP_PAGE_LIMIT, rem)),
            })
            steps.append(nxt)
            if 'body' not in nxt:
                break
            nb = nxt['body']
            raw_items.extend(_extract_items(nb))
            next_cursor = nb.get('next_cursor') or ''

        truncated_by_cap = bool(next_cursor)
        filtered = filter_bounded_code_matches(raw_items, spec)
        out = self.chain(steps)
        grep_total = first_body.get('total') or {}
        grep_cov = dict(first_body.get('coverage') or {})
        exact_complete = (
            not out.get('error')
            and not truncated_by_cap
            and grep_total.get('accuracy') == 'exact'
            and grep_total.get('calculation_complete') is True
            and not grep_cov.get('execution_partial')
        )
        if exact_complete:
            total = {
                'value': filtered['kept_matches'],
                'unit': 'matches',
                'accuracy': 'exact',
                'calculation_complete': True,
                'scope': grep_total.get('scope', 'corpus'),
            }
        else:
            total = {
                'value': None,
                'unit': 'matches',
                'accuracy': 'unknown',
                'calculation_complete': False,
                'scope': 'candidate',
            }
        out.update(
            items=filtered['items'],
            returned=len(filtered['items']),
            total=total,
            cache_complete=not truncated_by_cap,
            next_cursor=next_cursor,
            coverage=grep_cov,
            notes=first_body.get('notes'),
            c1_meta={
                'code': spec['code'],
                'normalized_code': spec['normalized'],
                'variant_pattern': spec['grep_pattern'],
                'pattern_bytes': spec['pattern_bytes'],
                'allow_fullwidth': allow_fullwidth,
                'allow_hyphen_variants': allow_hyphen_variants,
                'raw_matches_scanned': filtered['raw_matches_scanned'],
                'kept_matches': filtered['kept_matches'],
                'boundary_rejected': filtered['boundary_rejected'],
                'rejected_texts': filtered['rejected_texts'],
                'exact_spelling_matches': filtered['exact_spelling_matches'],
                'variant_spelling_matches': filtered['variant_spelling_matches'],
                'truncated_by_scan_cap': truncated_by_cap,
                'grep_steps': len(steps),
            },
        )
        return out

    def c1_routes(
        self,
        case: dict,
        base_routes: dict,
        *,
        allow_fullwidth: bool = True,
        allow_hyphen_variants: bool = True,
    ) -> dict:
        """在保留原有精确检索路线的前提下，仅对单编号题叠加 C1 实验路线。"""
        if case.get('type') not in ('code', 'absent') or 'files_grep' not in self.tools:
            return {}
        code = select_c1_target_code(case)
        if not code:
            return {}
        vg = self.c1_variant_grep(
            code,
            allow_fullwidth=allow_fullwidth,
            allow_hyphen_variants=allow_hyphen_variants,
        )
        routes = {'c1_variant_grep': vg}

        kw = base_routes.get('keyword')
        if kw is not None:
            err = kw.get('error') or vg.get('error')
            merged = merge_exact_and_variant_items(kw.get('items', []), vg.get('items', []))
            kw_total = kw.get('total') or {}
            kw_cov = kw.get('coverage') or {}
            vg_total = vg.get('total') or {}
            vg_cov = vg.get('coverage') or {}
            both_confirmed_zero = (
                not err
                and len(merged['items']) == 0
                and kw_total.get('accuracy') == 'exact'
                and kw_total.get('calculation_complete') is True
                and not kw_cov.get('execution_partial')
                and vg_total.get('accuracy') == 'exact'
                and vg_total.get('calculation_complete') is True
                and not vg_cov.get('execution_partial')
            )
            routes['c1_keyword_plus_variant'] = {
                'steps': kw.get('steps', 0) + vg.get('steps', 0),
                'ms': kw.get('ms', 0.0) + vg.get('ms', 0.0),
                'model_calls': kw.get('model_calls', 0) + vg.get('model_calls', 0),
                'error': err,
                'items': merged['items'],
                'returned': len(merged['items']),
                'total': (
                    {'value': 0, 'unit': 'matches', 'accuracy': 'exact', 'calculation_complete': True, 'scope': kw_total.get('scope', 'corpus')}
                    if both_confirmed_zero
                    else {'value': None, 'unit': 'items', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'}
                ),
                'coverage': {'execution_partial': bool(kw_cov.get('execution_partial') or vg_cov.get('execution_partial'))},
                'c1_meta': {
                    **(vg.get('c1_meta') or {}),
                    'base_route': 'keyword',
                    'extra_steps': vg.get('steps', 0),
                    'exact_items': merged['exact_items'],
                    'supplemented_items': merged['supplemented_items'],
                    'deduped_items': merged['deduped_items'],
                },
            }

        base_ask_name = 'ask_lexical' if 'ask_lexical' in base_routes else ('ask' if 'ask' in base_routes else None)
        if base_ask_name is not None:
            ba = base_routes[base_ask_name]
            err = ba.get('error') or vg.get('error')
            sup = supplement_ranked_with_code_variants(ba.get('items', []), vg.get('items', []))
            routes['c1_ask_lexical_plus_variant'] = {
                'steps': ba.get('steps', 0) + vg.get('steps', 0),
                'ms': ba.get('ms', 0.0) + vg.get('ms', 0.0),
                'model_calls': ba.get('model_calls', 0) + vg.get('model_calls', 0),
                'error': err,
                'items': sup['items'],
                'returned': len(sup['items']),
                'total': {'value': None, 'unit': 'items', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
                'coverage': dict(ba.get('coverage') or {}),
                'c1_meta': {
                    **(vg.get('c1_meta') or {}),
                    'base_route': base_ask_name,
                    'extra_steps': vg.get('steps', 0),
                    'matched_base_items': sup['matched_base_items'],
                    'supplemented_items': sup['supplemented_items'],
                    'deduped_items': sup['deduped_items'],
                },
            }
        return routes

    def c2_context_readback(
        self,
        base_route: dict,
        *,
        base_route_name: str = '',
        context_lines: int = C2_DEFAULT_CONTEXT_LINES,
        scope_policy: dict | None = None,
    ) -> dict:
        """C2 独立回读步骤（在 text_routes 之外）：使用首条命中的同版本 ref 补读前后 ±4 行。"""
        base_items = list(base_route.get('items') or [])
        base_steps = base_route.get('steps', 0)
        base_ms = base_route.get('ms', 0.0)
        base_model_calls = base_route.get('model_calls', 0)
        base_err = base_route.get('error')

        extra_step_records: list[dict] = []

        def _describe_handle(hid: str) -> dict:
            if 'handle_describe' not in self.tools:
                return {'error': 'MODE_UNSUPPORTED', 'ms': 0.0, 'model_calls': 0}
            res = self.call('handle_describe', {'id': hid})
            extra_step_records.append(res)
            return res

        check = verify_readback_scope(
            base_route,
            context_lines=context_lines,
            scope_policy=scope_policy,
            describe_handle_fn=_describe_handle,
        )
        scope_check_steps = len(extra_step_records)
        if not check['allowed']:
            extra_ms = sum(s.get('ms', 0.0) for s in extra_step_records)
            extra_mc = sum(s.get('model_calls', 0) for s in extra_step_records)
            return {
                'steps': base_steps + scope_check_steps,
                'ms': base_ms + extra_ms,
                'model_calls': base_model_calls + extra_mc,
                'error': base_err,
                'items': base_items,
                'base_items': base_items,
                'readback_item': None,
                'c2_readback': True,
                'c1_meta': base_route.get('c1_meta'),
                'c2_meta': {
                    'base_route': base_route_name,
                    'context_lines': context_lines,
                    'executed': False,
                    'scope_verified': False,
                    'stop_reason': check['reason'],
                    'same_version_verified': None,
                    'extra_steps': scope_check_steps,
                    'scope_check_steps': scope_check_steps,
                    'readback_calls': 0,
                    'initial_hit_chars': len(base_items[0].get('text') or '') if base_items else 0,
                    'read_base_chars': 0,
                    'window_total_chars': 0,
                    'extra_chars': 0,
                    'window_line_start': None,
                    'window_line_end': None,
                    'cite_start': base_items[0].get('line_start') if base_items else None,
                    'cite_end': base_items[0].get('line_end') if base_items else None,
                    'total_lines': None,
                    'edition': base_items[0].get('edition') if base_items else None,
                    'freshness': None,
                },
            }

        if 'files_read' not in self.tools:
            return {
                'steps': base_steps + scope_check_steps,
                'ms': base_ms + sum(s.get('ms', 0.0) for s in extra_step_records),
                'model_calls': base_model_calls,
                'error': 'MODE_UNSUPPORTED',
                'items': base_items,
                'base_items': base_items,
                'readback_item': None,
                'c2_readback': True,
                'c1_meta': base_route.get('c1_meta'),
                'c2_meta': {
                    'base_route': base_route_name,
                    'context_lines': context_lines,
                    'executed': False,
                    'scope_verified': True,
                    'stop_reason': 'files_read_unavailable',
                    'same_version_verified': False,
                    'extra_steps': scope_check_steps,
                    'scope_check_steps': scope_check_steps,
                    'readback_calls': 0,
                    'initial_hit_chars': len(base_items[0].get('text') or ''),
                    'read_base_chars': 0,
                    'window_total_chars': 0,
                    'extra_chars': 0,
                },
            }

        top_hit = base_items[0]
        read_args: dict = {'ref': top_hit['ref'], 'context_lines': context_lines}
        if self.kbs:
            read_args['kbs'] = self.kbs
        rr = self.call('files_read', read_args)
        extra_step_records.append(rr)
        extra_ms = sum(s.get('ms', 0.0) for s in extra_step_records)
        extra_mc = sum(s.get('model_calls', 0) for s in extra_step_records)
        initial_hit_chars = len(top_hit.get('text') or '')

        if 'body' not in rr:
            return {
                'steps': base_steps + len(extra_step_records),
                'ms': base_ms + extra_ms,
                'model_calls': base_model_calls + extra_mc,
                'error': rr.get('error'),
                'items': base_items,
                'base_items': base_items,
                'readback_item': None,
                'c2_readback': True,
                'c1_meta': base_route.get('c1_meta'),
                'c2_meta': {
                    'base_route': base_route_name,
                    'context_lines': context_lines,
                    'executed': True,
                    'scope_verified': True,
                    'stop_reason': 'readback_error',
                    'readback_error': rr.get('error'),
                    'same_version_verified': False,
                    'extra_steps': len(extra_step_records),
                    'scope_check_steps': scope_check_steps,
                    'readback_calls': 1,
                    'initial_hit_chars': initial_hit_chars,
                    'read_base_chars': 0,
                    'window_total_chars': 0,
                    'extra_chars': 0,
                },
            }

        data = (rr['body'].get('data') or {})
        raw_window = data.get('window')
        same_path = (data.get('path') == top_hit.get('path'))
        same_edition = (not top_hit.get('edition')) or (data.get('edition') == top_hit.get('edition'))
        same_hash = (not top_hit.get('file_hash')) or (data.get('file_hash') == top_hit.get('file_hash'))
        same_version_verified = bool(same_path and same_edition and same_hash)

        read_base_chars = len(data.get('text') or '')
        if not raw_window or not raw_window.get('text'):
            return {
                'steps': base_steps + len(extra_step_records),
                'ms': base_ms + extra_ms,
                'model_calls': base_model_calls + extra_mc,
                'error': None,
                'items': base_items,
                'base_items': base_items,
                'readback_item': None,
                'c2_readback': True,
                'c1_meta': base_route.get('c1_meta'),
                'c2_meta': {
                    'base_route': base_route_name,
                    'context_lines': context_lines,
                    'executed': True,
                    'scope_verified': True,
                    'stop_reason': 'window_unavailable',
                    'same_version_verified': same_version_verified,
                    'extra_steps': len(extra_step_records),
                    'scope_check_steps': scope_check_steps,
                    'readback_calls': 1,
                    'initial_hit_chars': initial_hit_chars,
                    'read_base_chars': read_base_chars,
                    'window_total_chars': 0,
                    'extra_chars': 0,
                    'window_line_start': None,
                    'window_line_end': None,
                    'cite_start': top_hit.get('line_start'),
                    'cite_end': top_hit.get('line_end'),
                    'total_lines': None,
                    'edition': data.get('edition'),
                    'freshness': data.get('freshness'),
                },
            }

        window = clip_window_to_allowed_lines(raw_window, check.get('allowed_line_range'))
        window_text = window.get('text') or ''
        window_total_chars = len(window_text)
        extra_chars = max(0, window_total_chars - read_base_chars)
        readback_item = {
            'path': data.get('path') or top_hit.get('path'),
            'text': window_text,
            'kb': data.get('kb') or top_hit.get('kb'),
            'ref': data.get('ref') or top_hit.get('ref'),
            'edition': data.get('edition'),
            'file_hash': data.get('file_hash'),
            'kind': 'readback_window',
            'line_start': window.get('line_start'),
            'line_end': window.get('line_end'),
            'cite_start': window.get('cite_start'),
            'cite_end': window.get('cite_end'),
        }
        return {
            'steps': base_steps + len(extra_step_records),
            'ms': base_ms + extra_ms,
            'model_calls': base_model_calls + extra_mc,
            'error': None,
            'items': [readback_item, *base_items[1:]],
            'base_items': base_items,
            'readback_item': readback_item,
            'c2_readback': True,
            'c1_meta': base_route.get('c1_meta'),
            'c2_meta': {
                'base_route': base_route_name,
                'context_lines': context_lines,
                'executed': True,
                'scope_verified': True,
                'scope_reason': check['reason'],
                'stop_reason': 'readback_completed',
                'same_version_verified': same_version_verified,
                'window_clipped': bool(window.get('clipped')),
                'extra_steps': len(extra_step_records),
                'scope_check_steps': scope_check_steps,
                'readback_calls': 1,
                'initial_hit_chars': initial_hit_chars,
                'read_base_chars': read_base_chars,
                'window_total_chars': window_total_chars,
                'extra_chars': extra_chars,
                'window_line_start': window.get('line_start'),
                'window_line_end': window.get('line_end'),
                'cite_start': window.get('cite_start'),
                'cite_end': window.get('cite_end'),
                'total_lines': window.get('total_lines'),
                'edition': data.get('edition'),
                'freshness': data.get('freshness'),
            },
        }

    def c2_routes(
        self,
        case: dict,
        base_routes: dict,
        *,
        context_lines: int = C2_DEFAULT_CONTEXT_LINES,
        include_c1_combined: bool = False,
    ) -> dict:
        """在 text_routes 之外单列 C2 补读实验路线（以及可选的 C1+C2 组合路线）。"""
        if case.get('type') not in ('code', 'fuzzy') or 'files_read' not in self.tools:
            return {}
        out: dict = {}
        lex_name = 'ask_lexical' if 'ask_lexical' in base_routes else ('ask' if 'ask' in base_routes else None)
        if lex_name is not None:
            out['c2_readback_ask_lexical'] = self.c2_context_readback(
                base_routes[lex_name],
                base_route_name=lex_name,
                context_lines=context_lines,
            )
        if self.semantic and 'ask' in base_routes:
            out['c2_readback_ask'] = self.c2_context_readback(
                base_routes['ask'],
                base_route_name='ask',
                context_lines=context_lines,
            )
        if 'keyword' in base_routes:
            out['c2_readback_keyword'] = self.c2_context_readback(
                base_routes['keyword'],
                base_route_name='keyword',
                context_lines=context_lines,
            )
        if include_c1_combined:
            c1_lex_name = 'c1_ask_lexical_plus_variant' if 'c1_ask_lexical_plus_variant' in base_routes else lex_name
            if c1_lex_name is not None:
                out['c1_c2_ask_lexical'] = self.c2_context_readback(
                    base_routes[c1_lex_name],
                    base_route_name=c1_lex_name,
                    context_lines=context_lines,
                )
            c1_kw_name = 'c1_keyword_plus_variant' if 'c1_keyword_plus_variant' in base_routes else ('keyword' if 'keyword' in base_routes else None)
            if c1_kw_name is not None:
                out['c1_c2_keyword'] = self.c2_context_readback(
                    base_routes[c1_kw_name],
                    base_route_name=c1_kw_name,
                    context_lines=context_lines,
                )
        return out

    def c3_routes(self, case: dict) -> dict:
        """C3 有界调度实验路线（--enable-c3 显式开启，在 text_routes 之外单列）。"""
        if 'ask' not in self.tools:
            return {}
        q = case['question']
        routes = {
            'c3_ask': self.search('ask', {'q': q, 'schedule': True, 'trace': True}),
        }
        if self.semantic:
            routes['c3_ask_lexical'] = self.search('ask', {'q': q, 'semantic': False, 'schedule': True, 'trace': True})
        return routes

    def c3_count_routes(self, case: dict) -> dict:
        """核验 C3 在统计题上仍严格守住 +ask 的候选/未知总数契约。"""
        if 'ask' not in self.tools:
            return {}
        a = self.search('ask', {'q': case['question'], 'schedule': True, 'trace': True})
        return {
            'c3_ask_total': {**a, 'answer': (a.get('total') or {}).get('value'), 'unit': (a.get('total') or {}).get('unit')},
        }


def score_case(case: dict, routes: dict, prefix: str) -> dict:
    t = case['type']
    scores = {}
    for name, r in routes.items():
        s = {'steps': r.get('steps', 0), 'ms': round(r.get('ms', 0), 1), 'model_calls': r.get('model_calls', 0), 'error': r.get('error')}
        items = r.get('items', [])
        if t in ('code', 'fuzzy'):
            if r.get('c2_readback'):
                s.update(score_c2_readback(r, case['expected'], prefix))
            elif r.get('error') or 'items' not in r:
                s.update(hit=False, all_hit=False, recall=0.0, rr=0.0, file_hit=False, file_recall=0.0,
                         matched_targets=0, expected_targets=len(case['expected']), actual_files=[])
            else:
                s.update(retrieval_scores(items, case['expected'], prefix))
                s['actual_files'] = sorted(strip({it.get('path') for it in items[:K] if it.get('path')}, prefix))
        elif t == 'relation':
            rubric = case_rubric(case)
            if name == 'graph' or 'entities' in r:
                s.update(score_relation_graph(r, case))
            elif r.get('error') or 'items' not in r:
                s['evidence'] = {'recall': 0.0, 'actual_files': []}
            else:
                # 文本路线不给出实体，按完整路径出处集合计算前 K 条的出处召回。
                path_files = set(rubric['path_files'])
                found_files = strip({i.get('path') for i in items[:K] if i.get('path')}, prefix)
                s['evidence'] = {
                    'recall': len(found_files & path_files) / len(path_files) if path_files else 1.0,
                    'actual_files': sorted(found_files),
                }
        elif t == 'condition':
            s.update(score_condition(r, case['answer_files'], prefix))
        elif t == 'absent':
            if r.get('error') or 'items' not in r:
                s.update(empty_ok=False, strict_zero_ok=False, returned=None, outcome='request_failed')
            else:
                returned = r.get('returned')
                total = r.get('total') or {}
                cov = r.get('coverage') or {}
                if returned == 0:
                    confirmed = total.get('value') == 0 and exact_total_for_scope(total, cov)
                    s.update(
                        empty_ok=True,
                        strict_zero_ok=confirmed,
                        returned=0,
                        outcome='confirmed_zero' if confirmed else 'no_candidates',
                    )
                else:
                    s.update(empty_ok=False, strict_zero_ok=False, returned=returned, outcome='candidates_returned')
        elif t == 'count':
            s.update(score_count(r, case['expected_count']))
        if r.get('c1_meta') is not None:
            s['c1'] = dict(r['c1_meta'])
        if r.get('c3_meta') is not None:
            s['c3'] = dict(r['c3_meta'])
        scores[name] = s
    return scores


def run_mode(mode: str, runner: Runner, suite: dict, apply_change, prefix: str, *, enable_c1: bool = False, enable_c2: bool = False, enable_c3: bool = False, context_lines: int = C2_DEFAULT_CONTEXT_LINES, compare_counts: bool = False) -> dict:
    change = suite['version_change']
    before = runner.search('search_keyword', {'q': change['keyword']})
    old_ref = before['items'][0]['ref'] if before.get('items') else None
    old_handle = before.get('handle')
    cases = []
    for case in suite['cases']:
        if case['type'] == 'version':
            continue
        plan, routes = case.get('plan', {}), {}
        if case['type'] == 'count':
            routes = runner.count_routes(case, compare_counts=compare_counts)
            if enable_c3:
                routes.update(runner.c3_count_routes(case))
        else:
            routes = runner.text_routes(case)
            if plan.get('filters'):
                routes.update(runner.filtered_routes(plan))
            if plan.get('graph') and plan['graph']['tool'] in runner.tools:
                routes['graph'] = runner.graph_route(plan['graph'])
            if enable_c1:
                routes.update(runner.c1_routes(case, routes))
            if enable_c2:
                routes.update(runner.c2_routes(case, routes, context_lines=context_lines, include_c1_combined=enable_c1))
            if enable_c3:
                routes.update(runner.c3_routes(case))
        cases.append({'id': case['id'], 'type': case['type'], 'routes': score_case(case, routes, prefix)})
    apply_change()
    for case in [c for c in suite['cases'] if c['type'] == 'version']:
        step = case['plan']['step']
        if step == 'read_path':
            r = runner.call('files_read', {'path': prefix + change['path'], 'kbs': runner.kbs or [suite['kb']]})
            text = (r.get('body', {}).get('data') or {}).get('text', '')
        elif step == 'read_old_ref':
            r = runner.call('files_read', {'ref': old_ref})
            text = (r.get('body', {}).get('data') or {}).get('text', '')
        else:
            r = runner.call('search_keyword', {'q': change['keyword'], 'within': old_handle})
            text = ' '.join(it.get('text', '') for it in r.get('body', {}).get('items', []))
        cases.append({'id': case['id'], 'type': 'version', 'routes': {step: score_version_case(mode, step, case, r, text)}})
    return {'tools': sorted(runner.tools), 'cases': cases}


def server_checks(runner: Runner, kb: str) -> dict:
    """Codex 审查提出的固定用例：能力一致性、报错前模型调用、跨库扩展。"""
    d = runner.call('kb_discover', {}, raw=True)
    semantic = ((d.get('body') or {}).get('data') or {}).get('semantic')
    checks = {'discovery': {'kb_discover_semantic': semantic, 'tools_list_semantic': 'search_semantic' in runner.tools, 'consistent': bool(semantic) == ('search_semantic' in runner.tools)}}
    pre = {}
    for tool in ('search_semantic', 'ask'):
        if tool in runner.tools:
            r = runner.call(tool, {'q': '日志不再更新', 'require_complete': True})
            pre[tool] = {'error': r.get('error'), 'model_calls_before_error': r['model_calls']}
    checks['require_complete_precall'] = pre
    k = runner.call('search_keyword', {'q': '组件B', 'kbs': [kb]})
    handle = (k.get('body') or {}).get('handle')
    expand = {}
    for label, args in (('kbs_omitted', {'within': handle}), ('kbs_same', {'within': handle, 'kbs': [kb]})):
        r = runner.call('scope_expand', args, raw=True)
        expand[label] = {'error': r.get('error'), 'kbs': sorted({it.get('kb') for it in (r.get('body') or {}).get('items', [])})}
    checks['scope_expand_cross_kb'] = expand
    both = [kb, 'other']
    g = runner.call('graph_neighbors', {'name': '组件B', 'kbs': both})
    checks['same_entity_two_kbs'] = {'graph_neighbors_by_name': g.get('error') or 'ok'}
    r = runner.call('ask', {'q': '组件B', 'rerank': True, 'kbs': both})
    checks['rerank_mixed_kbs'] = {'error': r.get('error'), 'note': 'other 未配置重排'}
    return checks


def local_checks(runner: Runner) -> dict:
    r = runner.call('files_read', {'path': 'codes/errors.md'}, raw=True)
    return {'files_read_path_without_kbs': r.get('error') or 'ok'}


# ---------- summary & comparability diff ----------

SUMMARY_METRIC_KEYS = (
    'hit', 'all_hit', 'file_hit', 'file_recall', 'recall', 'rr',
    'precision', 'exact', 'hops_exact',
    'empty_ok', 'strict_zero_ok', 'count_ok', 'ok', 'invalidation_ok',
)


def _extract_metrics(s: dict) -> dict[str, float]:
    vals: dict[str, float] = {}
    for key in SUMMARY_METRIC_KEYS:
        if s.get(key) is not None:
            vals[key] = float(s[key])
    for nested, prefix in (('evidence', 'evidence_'), ('last_edge_evidence', 'last_edge_')):
        sub = s.get(nested)
        if isinstance(sub, dict):
            for key in ('precision', 'recall', 'exact'):
                if sub.get(key) is not None:
                    vals[prefix + key] = float(sub[key])
    return vals


def summarize(cases: list[dict]) -> dict:
    out = {}
    for c in cases:
        for route, s in c['routes'].items():
            agg = out.setdefault(c['type'], {}).setdefault(route, {
                'n': 0,
                'succeeded': 0,
                'errors': 0,
                'ms': [],
                'model_calls': 0,
                'steps': 0,
                'metric_sums': {},
                'supported_sums': {},
            })
            agg['n'] += 1
            is_err = bool(s.get('error'))
            if is_err:
                agg['errors'] += 1
            else:
                agg['succeeded'] += 1
            agg['ms'].append(s.get('ms', 0))
            agg['model_calls'] += s.get('model_calls', 0)
            agg['steps'] += s.get('steps', 0)
            for mk, mv in _extract_metrics(s).items():
                agg['metric_sums'][mk] = agg['metric_sums'].get(mk, 0.0) + mv
                if not is_err:
                    agg['supported_sums'][mk] = agg['supported_sums'].get(mk, 0.0) + mv
    for routes in out.values():
        for agg in routes.values():
            ms = sorted(agg.pop('ms'))
            n = agg['n']
            succ = agg['succeeded']
            metric_sums = agg.pop('metric_sums')
            supported_sums = agg.pop('supported_sums')
            agg['p50_ms'] = round(ms[len(ms) // 2], 1) if ms else None
            agg['steps_avg'] = round(agg.pop('steps') / n, 2) if n else 0.0
            # 错误留在端到端分母 n 中；若存在报错，另报仅非报错子集的 metrics_supported。
            agg['metrics'] = {k: round(v / n, 3) for k, v in metric_sums.items()} if n else {}
            if agg['errors'] > 0:
                agg['metrics_supported'] = {k: round(supported_sums.get(k, 0.0) / succ, 3) for k in metric_sums} if succ else {}
    return out


def _case_expected_label(case: dict | None) -> str:
    if not case:
        return ''
    t = case.get('type')
    if t in ('code', 'fuzzy'):
        return ', '.join(f"{e['path']}:{e['anchor'][:18]}" for e in case.get('expected', []))
    if t == 'relation':
        rubric = case_rubric(case)
        return f"entities={rubric['answer_entities']} last={rubric['last_edge_files']} path={rubric['path_files']}"
    if t == 'condition':
        return ', '.join(case.get('answer_files', []))
    if t == 'count':
        ec = case.get('expected_count', {})
        return f"{ec.get('value')} {ec.get('unit')}"
    if t == 'absent':
        return 'empty'
    if t == 'version':
        return f"contains '{case.get('expect_text', '')}'"
    return ''


def _comparable_route_view(s: dict) -> dict:
    """提取不含耗时抖动与辅助列表的可比核心指标视图。"""
    if not s:
        return {}
    keep = (
        'error', 'hit', 'all_hit', 'recall', 'rr', 'file_hit', 'file_recall',
        'precision', 'exact', 'hops_exact', 'empty_ok', 'strict_zero_ok', 'outcome',
        'count_ok', 'answer', 'unit', 'value_ok', 'unit_ok',
        'ok', 'invalidation_ok', 'has_next_page', 'comparison_scope', 'complete_enumeration',
        'entities', 'model_calls', 'steps',
    )
    out = {k: s[k] for k in keep if k in s}
    if isinstance(s.get('evidence'), dict):
        out['evidence'] = {k: v for k, v in s['evidence'].items() if k in ('precision', 'recall', 'exact')}
    if isinstance(s.get('last_edge_evidence'), dict):
        out['last_edge_evidence'] = {k: v for k, v in s['last_edge_evidence'].items() if k in ('precision', 'recall', 'exact')}
    return out


def _actual_evidence_label(s: dict) -> str:
    if not s:
        return ''
    parts = []
    if s.get('entities'):
        parts.append(f"entities={s['entities']}")
    if isinstance(s.get('evidence'), dict) and s['evidence'].get('actual_files') is not None:
        parts.append(f"files={s['evidence']['actual_files']}")
    elif s.get('actual_files') is not None:
        parts.append(f"files={s['actual_files']}")
    if isinstance(s.get('last_edge_evidence'), dict) and s['last_edge_evidence'].get('actual_files') is not None:
        parts.append(f"last={s['last_edge_evidence']['actual_files']}")
    if 'answer' in s and 'unit' in s:
        parts.append(f"{s['answer']} {s['unit']}")
    if s.get('error'):
        parts.append(f"error={s['error']}")
    return '; '.join(parts)


def _dict_shared_equal(a, b) -> bool:
    if isinstance(a, dict) and isinstance(b, dict):
        shared = set(a) & set(b)
        return all(_dict_shared_equal(a[k], b[k]) for k in shared)
    return a == b


def _primary_score(case_type: str, s: dict) -> dict:
    if not s:
        return {}
    if case_type in ('code', 'fuzzy'):
        keys = ('hit', 'all_hit', 'recall', 'rr', 'file_hit', 'error')
    elif case_type == 'relation':
        keys = ('precision', 'recall', 'exact', 'hops_exact', 'entities', 'evidence', 'last_edge_evidence', 'error')
    elif case_type == 'condition':
        keys = ('precision', 'recall', 'exact', 'has_next_page', 'comparison_scope', 'error')
    elif case_type == 'count':
        keys = ('answer', 'unit', 'count_ok', 'error')
    elif case_type == 'absent':
        keys = ('empty_ok', 'strict_zero_ok', 'returned', 'outcome', 'error')
    elif case_type == 'version':
        keys = ('ok', 'invalidation_ok', 'outcome', 'error')
    else:
        keys = ('error',)
    view = _comparable_route_view(s)
    return {k: view[k] for k in keys if k in view}


def diff_reports(baseline: dict, candidate: dict, suite: dict | None = None) -> dict:
    """先校验两份报告的可比性，再输出逐题差异表。"""
    b_suite = (baseline.get('suite') or {}).get('revision')
    c_suite = (candidate.get('suite') or {}).get('revision')
    b_scorer = (baseline.get('scorer') or {}).get('revision') or b_suite
    c_scorer = (candidate.get('scorer') or {}).get('revision') or c_suite
    b_env = baseline.get('environment') or {}
    c_env = candidate.get('environment') or {}
    checks = {
        'suite_revision_match': b_suite == c_suite,
        'scorer_revision_match': b_scorer == c_scorer,
        'corpus_sha256_match': b_env.get('corpus_sha256') == c_env.get('corpus_sha256'),
        'seed_match': b_env.get('seed') == c_env.get('seed'),
        'distractors_match': b_env.get('distractors') == c_env.get('distractors'),
    }
    warnings = []
    if not checks['scorer_revision_match']:
        warnings.append(f"scorer revision differs ({b_scorer} -> {c_scorer}): do NOT attribute score deltas to code gains")
    if not checks['suite_revision_match']:
        warnings.append(f"suite revision differs ({b_suite} -> {c_suite})")
    if not checks['corpus_sha256_match']:
        warnings.append('corpus_sha256 differs')
    if not checks['seed_match'] or not checks['distractors_match']:
        warnings.append('seed or distractors count differs')
    comparable = all(checks.values())

    case_lookup = {c['id']: c for c in (suite or {}).get('cases', [])}
    rows = []
    unchanged = 0
    all_modes = sorted(set((baseline.get('modes') or {}).keys()) | set((candidate.get('modes') or {}).keys()))
    for mode in all_modes:
        bm = (baseline.get('modes') or {}).get(mode, {})
        cm = (candidate.get('modes') or {}).get(mode, {})
        if 'cases' not in bm or 'cases' not in cm:
            continue
        b_cases = {c['id']: c for c in bm['cases']}
        c_cases = {c['id']: c for c in cm['cases']}
        for cid in sorted(set(b_cases) | set(c_cases)):
            bc = b_cases.get(cid, {})
            cc = c_cases.get(cid, {})
            ctype = cc.get('type') or bc.get('type') or ''
            b_routes = bc.get('routes', {})
            c_routes = cc.get('routes', {})
            for route in sorted(set(b_routes) | set(c_routes)):
                br = b_routes.get(route)
                cr = c_routes.get(route)
                bv = _primary_score(ctype, br or {})
                cv = _primary_score(ctype, cr or {})
                shared_keys = set(bv) & set(cv)
                if br is not None and cr is not None and all(_dict_shared_equal(bv[k], cv[k]) for k in shared_keys):
                    unchanged += 1
                    continue
                if br is None:
                    change = 'route_added'
                elif cr is None:
                    change = 'route_removed'
                else:
                    changed_keys = sorted(k for k in shared_keys if not _dict_shared_equal(bv[k], cv[k]))
                    change = 'changed:' + ','.join(changed_keys)
                reason = ''
                if not checks['scorer_revision_match'] and cid in SCORER_CHANGES:
                    reason = f'scorer {b_scorer}->{c_scorer}: {SCORER_CHANGES[cid]}'
                elif not checks['scorer_revision_match']:
                    reason = f'scorer {b_scorer}->{c_scorer}'
                else:
                    reason = 'same scorer/corpus behavior delta'
                rows.append({
                    'mode': mode,
                    'case_id': cid,
                    'type': ctype,
                    'route': route,
                    'expected_evidence': _case_expected_label(case_lookup.get(cid)),
                    'actual_evidence': _actual_evidence_label(cr or {}),
                    'baseline': bv,
                    'candidate': cv,
                    'change': change,
                    'reason': reason,
                })
    return {
        'comparable_for_code_gain': comparable,
        'checks': checks,
        'warnings': warnings,
        'baseline_meta': {'git_head': b_env.get('git_head'), 'worktree_dirty': b_env.get('worktree_dirty'), 'suite_revision': b_suite, 'scorer_revision': b_scorer},
        'candidate_meta': {'git_head': c_env.get('git_head'), 'worktree_dirty': c_env.get('worktree_dirty'), 'suite_revision': c_suite, 'scorer_revision': c_scorer},
        'unchanged_records': unchanged,
        'changed_records': len(rows),
        'rows': rows,
    }


def format_diff_markdown(diff: dict) -> str:
    b = diff['baseline_meta']
    c = diff['candidate_meta']
    lines = [
        '# 逐题差异表',
        '',
        f"- 基线：`{b.get('git_head')}`{' + 工作区改动' if b.get('worktree_dirty') else ''} · suite `{b.get('suite_revision')}` · scorer `{b.get('scorer_revision')}`",
        f"- 候选：`{c.get('git_head')}`{' + 工作区改动' if c.get('worktree_dirty') else ''} · suite `{c.get('suite_revision')}` · scorer `{c.get('scorer_revision')}`",
        f"- 可直接用于评价代码收益：`{diff['comparable_for_code_gain']}`（未变记录 {diff['unchanged_records']}，差异记录 {diff['changed_records']}）",
    ]
    for w in diff.get('warnings', []):
        lines.append(f"- 警告：{w}")
    lines += ['', '| 模式 | 题号 | 路线 | 预期证据 | 实际证据 | 基线结果 | 候选结果 | 变化 | 原因 |', '|---|---|---|---|---|---|---|---|---|']
    for row in diff['rows']:
        lines.append(
            f"| {row['mode']} | {row['case_id']} | {row['route']} | {row['expected_evidence']} | {row.get('actual_evidence', '')} "
            f"| `{json.dumps(row['baseline'], ensure_ascii=False)}` "
            f"| `{json.dumps(row['candidate'], ensure_ascii=False)}` "
            f"| {row['change']} | {row['reason']} |"
        )
    return '\n'.join(lines) + '\n'


def markdown(report: dict) -> str:
    scorer = report.get('scorer') or {}
    lines = [
        f"# 查询路线对照（题集 {report['suite']['revision']} / 评分 {scorer.get('revision', report['suite']['revision'])}）",
        '',
        report['model_note'],
        '',
    ]
    if scorer.get('affected_cases'):
        lines += [f"评分修订 `{scorer['revision']}`（基于 `{scorer.get('base_suite_revision')}`）影响题号：`{', '.join(scorer['affected_cases'])}`。", '']
    for mode, data in report['modes'].items():
        if 'not_run' in data:
            lines += [f'## {mode}', '', f"未运行：{data['not_run']}", '']
            continue
        lines += [f'## {mode}', '', '| 题型 | 路线 | 题数 | 成功/报错 | 指标 | 平均步数 | 模型调用 | p50 毫秒 |', '|---|---|---|---|---|---|---|---|']
        for t, routes in data['summary'].items():
            for route, a in routes.items():
                m = '，'.join(f'{k}={v}' for k, v in a['metrics'].items())
                lines.append(f"| {t} | {route} | {a['n']} | {a['succeeded']}/{a['errors']} | {m} | {a['steps_avg']} | {a['model_calls']} | {a['p50_ms']} |")
        if data.get('note'):
            lines += ['', data['note']]
        if data.get('checks'):
            lines += ['', '固定用例：', '', '```json', json.dumps(data['checks'], ensure_ascii=False, indent=2), '```']
        lines.append('')
    return '\n'.join(lines)


# ---------- orchestration ----------

def free_port() -> int:
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def sh(argv: list, **kw) -> str:
    return subprocess.run([str(a) for a in argv], check=True, capture_output=True, text=True, **kw).stdout


def source_version() -> dict:
    return {
        'git_head': sh(['git', 'rev-parse', 'HEAD'], cwd=ROOT).strip(),
        'worktree_dirty': bool(sh(['git', '--no-optional-locks', 'status', '--porcelain'], cwd=ROOT).strip()),
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--distractors', type=int, default=36, help='干扰文档数；构建时每块一次 embedding，单个任务上限 200 次调用')
    parser.add_argument('--seed', type=int, default=20261216)
    parser.add_argument('--report', type=Path, default=ROOT / 'checks/route-eval.json')
    parser.add_argument('--summary', type=Path, default=ROOT / 'checks/route-eval.md')
    parser.add_argument('--diff', nargs=2, metavar=('BASELINE', 'CANDIDATE'), type=Path, help='仅比较两份已有报告并生成逐题差异表，不构建服务')
    parser.add_argument('--diff-out', type=Path, help='逐题差异表 Markdown 输出路径（默认打印到 stdout）')
    parser.add_argument('--enable-c1', action='store_true', help='启用 C1 编号变体实验路线（默认关闭，不改变原有默认路线）')
    parser.add_argument('--enable-c2', action='store_true', help='启用 C2 上下文 ±N 行补读实验路线（默认关闭，在 text_routes 之外单列）')
    parser.add_argument('--enable-c3', action='store_true', help='启用 C3 有界调度实验路线（默认关闭，显式传 schedule=true 且不改变默认路线）')
    parser.add_argument('--compare-counts', action='store_true', help='在统计题中加测关键词和正则的单次文件计数，保留原有路线')
    parser.add_argument('--c2-context-lines', type=int, default=C2_DEFAULT_CONTEXT_LINES, help='C2 补读上下文行数（默认 4）')
    args = parser.parse_args()
    suite = json.loads(SUITE.read_text(encoding='utf-8'))
    if args.diff:
        baseline = json.loads(args.diff[0].read_text(encoding='utf-8'))
        candidate = json.loads(args.diff[1].read_text(encoding='utf-8'))
        diff = diff_reports(baseline, candidate, suite)
        md = format_diff_markdown(diff)
        if args.diff_out:
            args.diff_out.parent.mkdir(parents=True, exist_ok=True)
            args.diff_out.write_text(md, encoding='utf-8')
            print(json.dumps({'diff_out': str(args.diff_out), 'comparable_for_code_gain': diff['comparable_for_code_gain'], 'changed_records': diff['changed_records']}, ensure_ascii=False))
        else:
            print(md)
        return 0
    models = MockModels()
    procs = []
    with tempfile.TemporaryDirectory(prefix='xrag-route-eval-') as tmp:
        tmp = Path(tmp)
        try:
            bins = tmp / 'bin'
            sh(['go', 'build', '-o', bins / 'xrag-server', './cmd/xrag-server'], cwd=ROOT)
            sh(['go', 'build', '-o', bins / 'xrag', './cmd/xrag'], cwd=ROOT)
            corpus = tmp / 'corpus'
            materialize(corpus, args.distractors, args.seed, suite['forbidden_in_distractors'])
            exp_meta = {}
            if args.enable_c1:
                exp_meta['c1'] = True
            if args.enable_c2:
                exp_meta['c2'] = True
                exp_meta['c2_context_lines'] = args.c2_context_lines
            if args.enable_c3:
                exp_meta['c3'] = True
            if args.compare_counts:
                exp_meta['compare_counts'] = True
            route_options = dict(enable_c1=args.enable_c1, enable_c2=args.enable_c2, enable_c3=args.enable_c3,
                                 context_lines=args.c2_context_lines, compare_counts=args.compare_counts)
            report = {
                'suite': {'name': suite['name'], 'revision': suite['revision'], 'cases': len(suite['cases'])},
                'scorer': scorer_metadata(suite['revision']),
                'execution_params': {'k': K, 'search_limit': 10, 'per_file': 'default', 'max_chars': 'default', 'distractors': args.distractors, 'seed': args.seed, **({'experiments': exp_meta} if exp_meta else {})},
                'environment': {'platform': platform.platform(), **source_version(), 'distractors': args.distractors, 'seed': args.seed, 'corpus_sha256': corpus_hash(corpus)},
                'model_note': '语义与重排为本机模拟（字符二元组哈希向量、二元组重合度），数值只说明流程与调用次数，不代表真实语义质量。',
                'modes': {},
            }

            # server
            data, cfg = tmp / 'data', tmp / 'client.json'
            sh([bins / 'xrag-server', 'init', '--data', data, '--examples', corpus])
            port = free_port()
            url = f'http://127.0.0.1:{port}'
            log = open(tmp / 'server.log', 'w')
            procs.append(subprocess.Popen([bins / 'xrag-server', 'serve', '--data', data, '--listen', f'127.0.0.1:{port}', '--workers', 'embedded'], stdout=log, stderr=subprocess.STDOUT))
            for _ in range(100):
                try:
                    with LOOPBACK.open(url + '/healthz', timeout=2):
                        break
                except OSError:
                    time.sleep(0.1)
            cli = lambda *a: json.loads(sh([bins / 'xrag', '--config', cfg, *a, '--profile', 'e']) or 'null')
            sh([bins / 'xrag', '--config', cfg, 'profile', 'add', 'e', '--server', url, '--key-file', data / 'admin.key', '--kb', suite['kb']])
            rev = cli('kb', 'settings', suite['kb']).get('revision', 0)
            settings = tmp / 'settings.json'
            settings.write_text(json.dumps({'expected_revision': rev, 'settings': {'providers': {'embedding': {'url': models.url, 'model': 'bigram-hash', 'dimension': DIMENSION, 'revision': 'v1'}, 'rerank': {'url': models.url, 'model': 'bigram-overlap'}}}}))
            cli('kb', 'settings', suite['kb'], '--data', f'@{settings}')
            cli('kb', 'create', 'other', '--name', 'Other')
            cli('source', 'add', '--kb', 'other', '--kind', 'path', '--root', OTHER, '--id', 'o', '--mount', 'o')
            plain_src = tmp / 'plain-src'
            shutil.copytree(corpus, plain_src)
            cli('kb', 'create', 'plain', '--name', 'Plain')
            cli('source', 'add', '--kb', 'plain', '--kind', 'path', '--root', plain_src, '--id', 'p', '--mount', 'manual')
            for kb in (suite['kb'], 'other', 'plain'):
                job = cli('build', 'run', kb, '--wait')
                if job.get('state') != 'succeeded':
                    raise RuntimeError(f'build {kb}: {job}')
            build_calls = models.snapshot()
            key = (data / 'admin.key').read_text().strip()
            source = data / 'sources' / suite['kb']
            change = suite['version_change']

            def server_change():
                p = source / change['path']
                p.write_text(p.read_text(encoding='utf-8').replace(change['from'], change['to']), encoding='utf-8')
                job = cli('build', 'run', suite['kb'], '--wait')
                if job.get('state') != 'succeeded':
                    raise RuntimeError(f'rebuild: {job}')

            runner = Runner('server', HttpMCP(url, key), models, 'manual/', kbs=[suite['kb']], rerank=True, graph=True)
            result = run_mode('server', runner, suite, server_change, 'manual/', **route_options)
            result['checks'] = server_checks(runner, suite['kb'])
            result['build_model_calls'] = build_calls
            result['summary'] = summarize(result['cases'])
            report['modes']['server'] = result

            def plain_change():
                p = plain_src / change['path']
                p.write_text(p.read_text(encoding='utf-8').replace(change['from'], change['to']), encoding='utf-8')
                job = cli('build', 'run', 'plain', '--wait')
                if job.get('state') != 'succeeded':
                    raise RuntimeError(f'rebuild plain: {job}')

            runner = Runner('server_lexical', HttpMCP(url, key), models, 'manual/', kbs=['plain'], semantic=False, graph=True)
            result = run_mode('server_lexical', runner, suite, plain_change, 'manual/', **route_options)
            result['note'] = '同一语料、未配置 embedding 和重排的知识库，用来单独看语义融合对 ask 的影响。'
            result['summary'] = summarize(result['cases'])
            report['modes']['server_lexical'] = result

            # local
            local = tmp / 'local'
            shutil.copytree(corpus, local)

            def local_change():
                p = local / change['path']
                p.write_text(p.read_text(encoding='utf-8').replace(change['from'], change['to']), encoding='utf-8')

            stdio = StdioMCP([str(bins / 'xrag'), '--config', str(tmp / 'client-local.json'), 'mcp', '--local', str(local), '--kb', suite['kb']])
            try:
                runner = Runner('local', stdio, models, '')
                result = run_mode('local', runner, suite, local_change, '', **route_options)
                result['checks'] = local_checks(runner)
                result['summary'] = summarize(result['cases'])
                report['modes']['local'] = result
            finally:
                stdio.close()
            report['modes']['direct'] = {'not_run': '需要 Qdrant 后端；本机没有 Docker。direct 的召回基线由 CI 的 direct-recall 工作流维护。'}
        finally:
            for p in procs:
                p.terminate()
                p.wait(timeout=10)
            models.close()
    args.report.parent.mkdir(parents=True, exist_ok=True)
    args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
    args.summary.write_text(markdown(report) + '\n', encoding='utf-8')
    print(json.dumps({'report': str(args.report), 'summary': str(args.summary)}, ensure_ascii=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
