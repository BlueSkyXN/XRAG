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


# ---------- scoring (pure) ----------

def anchor_line(expected: dict) -> int:
    """锚点句在原文件中的行号（从 1 开始，含 front matter），与 grep 返回的 line_start 一致。"""
    for n, line in enumerate((DOCS / expected['path']).read_text(encoding='utf-8').splitlines(), 1):
        if expected['anchor'] in line:
            return n
    raise ValueError(f"anchor not found: {expected}")


def item_matches(item: dict, expected: dict, prefix: str) -> bool:
    if item.get('path') != prefix + expected['path']:
        return False
    if item.get('kind') == 'match':
        return item.get('line_start') == anchor_line(expected)
    return expected['anchor'] in (item.get('text') or '')


def retrieval_scores(items: list[dict], expected: list[dict], prefix: str, k: int = K) -> dict:
    top = items[:k]
    found, rr = 0, 0.0
    for e in expected:
        ranks = [i for i, it in enumerate(top) if item_matches(it, e, prefix)]
        if ranks:
            found += 1
            rr = max(rr, 1 / (ranks[0] + 1))
    files = {prefix + e['path'] for e in expected}
    return {'hit': found > 0, 'recall': found / len(expected), 'rr': rr, 'file_hit': any(it.get('path') in files for it in top)}


def set_scores(found: set, answer: set) -> dict:
    hit = len(found & answer)
    return {'precision': hit / len(found) if found else (1.0 if not answer else 0.0), 'recall': hit / len(answer) if answer else (1.0 if not found else 0.0), 'exact': found == answer}


def strip(paths, prefix: str) -> set:
    return {p[len(prefix):] if p.startswith(prefix) else p for p in paths}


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
            out.update(items=[{'path': it.get('path'), 'text': it.get('text', ''), 'kb': it.get('kb'), 'ref': it.get('ref'), 'kind': it.get('kind'), 'line_start': it.get('line_start')} for it in b.get('items', [])],
                       total=b.get('total'), returned=b.get('returned'), cache_complete=b.get('cache_complete'), handle=b.get('handle'))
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
        entities, refs = set(), []
        if 'body' in r:
            seed = g.get('name') or g.get('from_id')
            for it in r['body'].get('items', []):
                if g['tool'] == 'graph_path':
                    for e in it.get('edges', []):
                        entities |= {e.get('from'), e.get('to')} - {g['from_id'], g['to_id']}
                else:
                    # 只用符合指定关系类型的条目，答案和出处都来自它本身。
                    if g.get('relation') and it.get('relation') != g['relation']:
                        continue
                    if g['direction'] == 'in':
                        entities.add(it.get('from'))
                    elif g['direction'] == 'out':
                        entities.add(it.get('to'))
                    else:
                        entities |= {it.get('from'), it.get('to')} - {seed}
                refs += it.get('support_refs', [])
        files = set()
        for ref in dict.fromkeys(refs):
            rr = self.call('files_read', {'ref': ref})
            steps.append(rr)
            if 'body' in rr:
                files.add((rr['body'].get('data') or {}).get('path'))
        out = self.chain(steps)
        out.update(entities=sorted(x for x in entities if x), evidence=sorted(strip(files, self.prefix)))
        return out

    def count_routes(self, case: dict) -> dict:
        plan = case['plan']
        routes = {}
        k = self.search('search_keyword', {'q': plan['keyword'], 'require_complete': True})
        routes['keyword_total'] = {**k, 'answer': (k.get('total') or {}).get('value'), 'unit': (k.get('total') or {}).get('unit')}
        k2 = self.call('search_keyword', {'q': plan['keyword'], 'save_scope': 'required', 'limit': 1})
        steps = [k2]
        answer, unit = None, None
        if 'body' in k2:
            if k2['body'].get('handle') and 'files_tree' in self.tools:
                t = self.call('files_tree', {'within': k2['body']['handle'], 'require_complete': True, 'limit': 1})
                steps.append(t)
                if 'body' in t:
                    answer, unit = t['body']['total'].get('value'), t['body']['total'].get('unit')
            elif not k2['body'].get('handle') and (k2['body'].get('total') or {}).get('value') == 0:
                answer, unit = 0, 'files'
        routes['keyword_then_tree'] = {**self.chain(steps), 'answer': answer, 'unit': unit}
        if plan.get('filters') and 'files_tree' in self.tools:
            t = self.search('files_tree', {'filters': plan['filters'], 'require_complete': True})
            routes['tree_filters'] = {**t, 'answer': (t.get('total') or {}).get('value'), 'unit': (t.get('total') or {}).get('unit')}
        a = self.search('ask', {'q': case['question']})
        routes['ask_total'] = {**a, 'answer': (a.get('total') or {}).get('value'), 'unit': (a.get('total') or {}).get('unit')}
        return routes


def score_case(case: dict, routes: dict, prefix: str) -> dict:
    t = case['type']
    scores = {}
    for name, r in routes.items():
        s = {'steps': r.get('steps', 0), 'ms': round(r.get('ms', 0), 1), 'model_calls': r.get('model_calls', 0), 'error': r.get('error')}
        items = r.get('items', [])
        if t in ('code', 'fuzzy') and 'items' in r:
            s.update(retrieval_scores(items, case['expected'], prefix))
        elif t == 'relation':
            if 'entities' in r:
                s.update(set_scores(set(r['entities']), set(case['answer_entities'])))
                s['evidence'] = set_scores(set(r['evidence']), set(case['answer_files']))
            elif 'items' in r:
                # 文本路线不给出实体，只看前 K 条里有没有出处文件。
                s['evidence'] = {'recall': len(strip({i['path'] for i in items[:K]}, prefix) & set(case['answer_files'])) / len(case['answer_files'])}
        elif t == 'condition' and 'items' in r:
            s.update(set_scores(strip({i['path'] for i in items}, prefix), set(case['answer_files'])))
        elif t == 'absent' and 'items' in r:
            s['empty_ok'] = r.get('returned') == 0 and not r.get('error')
            s['returned'] = r.get('returned')
        elif t == 'count':
            want = case['expected_count']
            s['answer'], s['unit'] = r.get('answer'), r.get('unit')
            s['count_ok'] = r.get('answer') == want['value'] and (want['value'] == 0 or r.get('unit') == want['unit'])
        scores[name] = s
    return scores


def run_mode(mode: str, runner: Runner, suite: dict, apply_change, prefix: str) -> dict:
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
            routes = runner.count_routes(case)
        else:
            routes = runner.text_routes(case)
            if plan.get('filters'):
                routes.update(runner.filtered_routes(plan))
            if plan.get('graph') and plan['graph']['tool'] in runner.tools:
                routes['graph'] = runner.graph_route(plan['graph'])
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
        cases.append({'id': case['id'], 'type': 'version', 'routes': {step: {'steps': 1, 'ms': round(r['ms'], 1), 'model_calls': r['model_calls'], 'error': r.get('error'), 'ok': case['expect_text'] in text}}})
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
    r = runner.call('ask', {'q': '日志不再更新', 'require_complete': True, 'semantic': False})
    pre['ask_semantic_off'] = {'error': r.get('error'), 'model_calls_before_error': r['model_calls']}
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


# ---------- summary ----------

def summarize(cases: list[dict]) -> dict:
    out = {}
    for c in cases:
        for route, s in c['routes'].items():
            agg = out.setdefault(c['type'], {}).setdefault(route, {'n': 0, 'errors': 0, 'ms': [], 'model_calls': 0, 'steps': 0, 'metrics': {}})
            agg['n'] += 1
            agg['errors'] += 1 if s.get('error') else 0
            agg['ms'].append(s.get('ms', 0))
            agg['model_calls'] += s.get('model_calls', 0)
            agg['steps'] += s.get('steps', 0)
            for key in ('hit', 'file_hit', 'recall', 'rr', 'precision', 'exact', 'empty_ok', 'count_ok', 'ok'):
                if s.get(key) is not None:
                    agg['metrics'].setdefault(key, []).append(float(s[key]))
            for key in ('precision', 'recall'):
                if s.get('evidence') and key in s['evidence']:
                    agg['metrics'].setdefault('evidence_' + key, []).append(float(s['evidence'][key]))
    for routes in out.values():
        for agg in routes.values():
            ms = sorted(agg.pop('ms'))
            agg['p50_ms'] = round(ms[len(ms) // 2], 1) if ms else None
            agg['steps_avg'] = round(agg.pop('steps') / agg['n'], 2)
            agg['metrics'] = {k: round(sum(v) / len(v), 3) for k, v in agg['metrics'].items()}
    return out


def markdown(report: dict) -> str:
    lines = [f"# 查询路线对照（{report['suite']['revision']}）", '', report['model_note'], '']
    for mode, data in report['modes'].items():
        if 'not_run' in data:
            lines += [f'## {mode}', '', f"未运行：{data['not_run']}", '']
            continue
        lines += [f'## {mode}', '', '| 题型 | 路线 | 题数 | 指标 | 平均步数 | 模型调用 | 报错 | p50 毫秒 |', '|---|---|---|---|---|---|---|---|']
        for t, routes in data['summary'].items():
            for route, a in routes.items():
                m = '，'.join(f'{k}={v}' for k, v in a['metrics'].items())
                lines.append(f"| {t} | {route} | {a['n']} | {m} | {a['steps_avg']} | {a['model_calls']} | {a['errors']} | {a['p50_ms']} |")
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


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--distractors', type=int, default=36, help='干扰文档数；构建时每块一次 embedding，单个任务上限 200 次调用')
    parser.add_argument('--seed', type=int, default=20261216)
    parser.add_argument('--report', type=Path, default=ROOT / 'checks/route-eval.json')
    parser.add_argument('--summary', type=Path, default=ROOT / 'checks/route-eval.md')
    args = parser.parse_args()
    suite = json.loads(SUITE.read_text(encoding='utf-8'))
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
            report = {'suite': {'name': suite['name'], 'revision': suite['revision'], 'cases': len(suite['cases'])},
                      'environment': {'platform': platform.platform(), 'git_head': sh(['git', 'rev-parse', 'HEAD'], cwd=ROOT).strip(), 'distractors': args.distractors, 'seed': args.seed, 'corpus_sha256': corpus_hash(corpus)},
                      'model_note': '语义与重排为本机模拟（字符二元组哈希向量、二元组重合度），数值只说明流程与调用次数，不代表真实语义质量。', 'modes': {}}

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
            result = run_mode('server', runner, suite, server_change, 'manual/')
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
            result = run_mode('server_lexical', runner, suite, plain_change, 'manual/')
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
                result = run_mode('local', runner, suite, local_change, '')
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
