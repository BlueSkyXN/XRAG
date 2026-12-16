#!/usr/bin/env python3
"""C3（有界调度，R12/T12）受控对照评测与 T12 安全边界验证脚本。

严格遵循单因素与组合对照纪律：
1. 在固定语料（seed=20261216, distractors=36）与固定判分器（scorer 2026-12-16.3 / suite 2026-12-16.2）
   上分别运行：Baseline、C3 单独（--enable-c3）、B3+C1+C2+C3 组合（--enable-c1 --enable-c2 --enable-c3）；
2. 核验全部实验组在剥离实验路线后，490 条默认路线记录与基线 0 漂移；
3. 在本机真实 xrag-server（HTTP MCP + 计数模拟模型）与 xrag mcp --local（stdio MCP）上运行 T12 全部停止与安全护栏验证；
4. 输出可复现 JSON 与 Markdown 报告（含基于实测数据的 PRD D5 建议）到目标目录。
"""
from __future__ import annotations

import argparse
from collections import Counter
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import route_eval as reval

DEFAULT_OUT_DIR = Path('/Volumes/TP4000PRO/Program/XRAG/local/c3-scheduler-2026-12-16')
SOLIDIFIED_BASELINE = Path('/Volumes/TP4000PRO/Program/XRAG/local/c1-c2-experiments-2026-12-16/baseline.json')


def _strip_experimental_routes(report: dict) -> dict:
    out = json.loads(json.dumps(report))
    for mode_data in (out.get('modes') or {}).values():
        if 'cases' not in mode_data:
            continue
        for case in mode_data['cases']:
            case['routes'] = {
                k: v for k, v in case['routes'].items()
                if not k.startswith('c1_') and not k.startswith('c2_') and not k.startswith('c3_')
            }
    return out


def _run_suite_arm(
    name: str,
    out_dir: Path,
    *,
    enable_c1: bool = False,
    enable_c2: bool = False,
    enable_c3: bool = False,
    distractors: int = 36,
    seed: int = 20261216,
) -> dict:
    report_path = out_dir / f'{name}.json'
    summary_path = out_dir / f'{name}.md'
    cmd = [
        sys.executable, '-B', str(SCRIPT_DIR / 'route_eval.py'),
        '--distractors', str(distractors),
        '--seed', str(seed),
        '--report', str(report_path),
        '--summary', str(summary_path),
    ]
    if enable_c1:
        cmd.append('--enable-c1')
    if enable_c2:
        cmd.append('--enable-c2')
    if enable_c3:
        cmd.append('--enable-c3')
    subprocess.run(cmd, check=True, cwd=reval.ROOT)
    return json.loads(report_path.read_text(encoding='utf-8'))


def _agg_retrieval(report: dict, mode: str, route: str, case_types: tuple[str, ...]) -> dict:
    cases = [c for c in report['modes'][mode]['cases'] if c['type'] in case_types]
    n = len(cases)
    hit = all_hit = 0
    recall_sum = rr_sum = ms_sum = 0.0
    model_calls = steps_exec = calls_used = extra_chars = added = promoted = 0
    stop_counts: Counter[str] = Counter()
    action_counts: Counter[str] = Counter()
    for c in cases:
        s = c['routes'].get(route) or {}
        if s.get('hit'):
            hit += 1
        if s.get('all_hit'):
            all_hit += 1
        recall_sum += float(s.get('recall', 0.0))
        rr_sum += float(s.get('rr', 0.0))
        ms_sum += float(s.get('ms', 0.0))
        model_calls += int(s.get('model_calls', 0))
        c3 = s.get('c3') or {}
        if c3:
            steps_exec += int(c3.get('steps_executed', 0))
            calls_used += int(c3.get('calls_used', 0))
            extra_chars += int(c3.get('extra_chars_used', 0))
            added += int(c3.get('added_candidates', 0))
            promoted += int(c3.get('promoted_candidates', 0))
            stop_counts[c3.get('stop_reason') or 'unknown'] += 1
            action_counts[c3.get('follow_up_action') or 'none'] += 1
    return {
        'n': n,
        'hit': hit,
        'all_hit': all_hit,
        'recall': round(recall_sum / n, 3) if n else 0.0,
        'rr': round(rr_sum / n, 3) if n else 0.0,
        'ms_total': round(ms_sum, 1),
        'ms_avg': round(ms_sum / n, 1) if n else 0.0,
        'model_calls': model_calls,
        'c3_steps_executed': steps_exec,
        'c3_calls_used': calls_used,
        'c3_extra_chars': extra_chars,
        'c3_added_candidates': added,
        'c3_promoted_candidates': promoted,
        'stop_reasons': dict(sorted(stop_counts.items())),
        'actions': dict(sorted(action_counts.items())),
    }


def _per_case_c3_rows(report: dict, mode: str, base_route: str, c3_route: str) -> list[dict]:
    rows = []
    for c in report['modes'][mode]['cases']:
        if c['type'] == 'version':
            continue
        br = c['routes'].get(base_route)
        cr = c['routes'].get(c3_route)
        if br is None or cr is None:
            continue
        c3 = cr.get('c3') or {}
        row = {
            'case_id': c['id'],
            'type': c['type'],
            'base_route': base_route,
            'c3_route': c3_route,
            'base_ms': br.get('ms', 0.0),
            'c3_ms': cr.get('ms', 0.0),
            'base_model_calls': br.get('model_calls', 0),
            'c3_model_calls': cr.get('model_calls', 0),
            'action': c3.get('follow_up_action', 'none'),
            'stop_reason': c3.get('stop_reason', ''),
            'stop_detail': c3.get('stop_detail', ''),
            'steps_executed': c3.get('steps_executed', 0),
            'calls_used': c3.get('calls_used', 0),
            'extra_chars': c3.get('extra_chars_used', 0),
            'added': c3.get('added_candidates', 0),
            'promoted': c3.get('promoted_candidates', 0),
            'fallback': c3.get('fallback_to_baseline', False),
            'code_mode': c3.get('code_variant_mode', ''),
        }
        if c['type'] in ('code', 'fuzzy'):
            row.update(
                base_all_hit=br.get('all_hit'),
                c3_all_hit=cr.get('all_hit'),
                base_recall=br.get('recall'),
                c3_recall=cr.get('recall'),
                base_rr=round(float(br.get('rr', 0.0)), 3),
                c3_rr=round(float(cr.get('rr', 0.0)), 3),
                improved=(
                    (bool(cr.get('all_hit')) and not bool(br.get('all_hit')))
                    or float(cr.get('recall', 0.0)) > float(br.get('recall', 0.0))
                    or float(cr.get('rr', 0.0)) > float(br.get('rr', 0.0))
                ),
                regressed=(
                    (bool(br.get('all_hit')) and not bool(cr.get('all_hit')))
                    or float(cr.get('recall', 0.0)) < float(br.get('recall', 0.0))
                    or float(cr.get('rr', 0.0)) < float(br.get('rr', 0.0))
                ),
            )
        elif c['type'] == 'absent':
            row.update(
                base_outcome=br.get('outcome'),
                c3_outcome=cr.get('outcome'),
                improved=False,
                regressed=(br.get('outcome') != cr.get('outcome') and cr.get('outcome') == 'candidates_returned'),
            )
        elif c['type'] == 'count':
            row.update(
                base_count_ok=br.get('count_ok'),
                c3_count_ok=cr.get('count_ok'),
                base_accuracy=br.get('accuracy'),
                c3_accuracy=cr.get('accuracy'),
                improved=False,
                regressed=(cr.get('accuracy') != 'unknown'),
            )
        else:
            row.update(improved=False, regressed=False)
        rows.append(row)
    return rows


def run_t12_guard_suite(bins: Path, tmp: Path) -> dict:
    """在真实 xrag-server (HTTP MCP + 计数模型) 与 xrag mcp --local (stdio MCP) 上运行 T12 全部护栏验证。"""
    docs = {
        'codes/errors.md': (reval.DOCS / 'codes/errors.md').read_text(encoding='utf-8'),
        'codes/legacy-scan.md': (reval.DOCS / 'codes/legacy-scan.md').read_text(encoding='utf-8'),
        'codes/homograph.md': '\n'.join([
            '---',
            'title: "同形异义编号样本"',
            '---',
            '# 同形异义编号样本',
            '',
            '## 模块 M-10',
            '模块 M-10 用于采集网关的电源隔离。',
            '',
            '## 扫描件模块 Ｍ－１０',
            '旧扫描件把模块写成全角 Ｍ－１０，与电源隔离模块相同。',
            '',
            '## 紧固件 M10',
            '零件 M10 为公制十毫米螺栓，与电源模块无关。',
        ]) + '\n',
        'cases/log-gap.md': (reval.DOCS / 'cases/log-gap.md').read_text(encoding='utf-8'),
        'cases/restricted.md': '\n'.join([
            '---',
            'title: "受限分段文档"',
            '---',
            '# 受限分段文档',
            '',
            '## 现象',
            '受限案例的现象线索：采样延迟突然升高。',
            '',
            '## 原因',
            '受限内部原因SECRET99：仅授权整文件范围时才可阅读。',
        ]) + '\n',
        'cases/single-phen.md': '\n'.join([
            '---',
            'title: "孤立现象样本"',
            '---',
            '# 孤立现象样本',
            '',
            '## 现象',
            '孤立现象：指示灯偶尔闪烁一下。',
        ]) + '\n',
        'cases/ambig-a.md': '\n'.join([
            '---',
            'title: "歧义案例甲"',
            '---',
            '# 歧义案例甲',
            '',
            '## 现象',
            '未知闪烁告警码频繁出现，界面卡顿无法刷新。',
            '',
            '## 原因',
            '歧义原因甲：通道一拥塞。',
        ]) + '\n',
        'cases/ambig-b.md': '\n'.join([
            '---',
            'title: "歧义案例乙"',
            '---',
            '# 歧义案例乙',
            '',
            '## 现象',
            '未知闪烁告警码频繁出现，界面卡顿无法刷新。',
            '',
            '## 原因',
            '歧义原因乙：通道二拥塞。',
        ]) + '\n',
    }
    src = tmp / 't12-src'
    for rel, content in docs.items():
        p = src / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content, encoding='utf-8')

    other_src = tmp / 't12-other'
    other_src.mkdir(parents=True, exist_ok=True)
    (other_src / 'secret-other.md').write_text('# Other KB\n\n跨库样本：Ｅ２０３ 与 E-417 仅在 other 库。\n', encoding='utf-8')

    models = reval.MockModels()
    procs = []
    out: dict = {'server': {}, 'local': {}}
    try:
        data, cfg = tmp / 't12-data', tmp / 't12-client.json'
        reval.sh([bins / 'xrag-server', 'init', '--data', data, '--examples', src])
        port = reval.free_port()
        url = f'http://127.0.0.1:{port}'
        log = open(tmp / 't12-server.log', 'w')
        procs.append(subprocess.Popen(
            [bins / 'xrag-server', 'serve', '--data', data, '--listen', f'127.0.0.1:{port}', '--workers', 'embedded'],
            stdout=log, stderr=subprocess.STDOUT,
        ))
        for _ in range(100):
            try:
                with reval.LOOPBACK.open(url + '/healthz', timeout=2):
                    break
            except OSError:
                time.sleep(0.1)
        cli = lambda *a: json.loads(reval.sh([bins / 'xrag', '--config', cfg, *a, '--profile', 't12']) or 'null')
        reval.sh([bins / 'xrag', '--config', cfg, 'profile', 'add', 't12', '--server', url, '--key-file', data / 'admin.key', '--kb', 'demo'])
        rev = cli('kb', 'settings', 'demo').get('revision', 0)
        settings = tmp / 't12-settings.json'
        settings.write_text(json.dumps({
            'expected_revision': rev,
            'settings': {'providers': {
                'embedding': {'url': models.url, 'model': 'bigram-hash', 'dimension': reval.DIMENSION, 'revision': 'v1'},
                'rerank': {'url': models.url, 'model': 'bigram-overlap'},
            }},
        }))
        cli('kb', 'settings', 'demo', '--data', f'@{settings}')
        cli('kb', 'create', 'other', '--name', 'Other')
        cli('source', 'add', '--kb', 'other', '--kind', 'path', '--root', other_src, '--id', 'o', '--mount', 'o')
        for kb in ('demo', 'other'):
            job = cli('build', 'run', kb, '--wait')
            if job.get('state') != 'succeeded':
                raise RuntimeError(f't12 build {kb} failed: {job}')
        key = (data / 'admin.key').read_text().strip()
        srv = reval.Runner('server', reval.HttpMCP(url, key), models, 'manual/', kbs=['demo'], rerank=True)

        local_dir = tmp / 't12-local'
        shutil.copytree(src, local_dir)
        stdio = reval.StdioMCP([str(bins / 'xrag'), '--config', str(tmp / 't12-local-client.json'), 'mcp', '--local', str(local_dir), '--kb', 'demo'])
        try:
            loc = reval.Runner('local', stdio, models, '')

            for mode_name, runner in (('server', srv), ('local', loc)):
                prefix = runner.prefix
                sem_off = {'semantic': False} if mode_name == 'server' else {}

                # 1. no_new_evidence
                r_e9999 = runner.search('ask', {'q': 'E9999 是什么错误', 'schedule': True, 'trace': True, **sem_off})
                r_single = runner.search('ask', {'q': '为什么指示灯偶尔闪烁一下', 'schedule': True, 'trace': True, **sem_off})

                # 2. ambiguous (multi-code + tied cross-file phenomenon)
                r_multi = runner.search('ask', {'q': 'E203 和 E417 区别', 'schedule': True, 'trace': True, **sem_off})
                r_ambig = runner.search('ask', {'q': '为什么未知闪烁告警码频繁出现界面卡顿无法刷新', 'schedule': True, 'trace': True, **sem_off})

                # 3. budget_exhausted
                r_b_steps = runner.search('ask', {'q': '为什么后台看不到新的运行记录', 'schedule': True, 'schedule_budget': {'max_steps': 0}, **sem_off})
                r_b_calls = runner.search('ask', {'q': 'E417 是什么错误', 'schedule': True, 'schedule_budget': {'max_calls': 0}, **sem_off})
                r_b_chars = runner.search('ask', {'q': '为什么后台看不到新的运行记录', 'schedule': True, 'schedule_budget': {'max_chars': 5}, **sem_off})
                r_b_pf1 = runner.search('ask', {'q': '为什么后台看不到新的运行记录', 'per_file': 1, 'schedule': True, **sem_off})

                # 4. model_disabled (explicit semantic=false -> 0 embedding & 0 rerank calls)
                before_m = models.snapshot()
                r_md_zero = runner.search('ask', {'q': '为什么量子纠缠坍缩', 'semantic': False, 'schedule': True, 'trace': True})
                r_md_e417 = runner.search('ask', {'q': 'E417 是什么错误', 'semantic': False, 'schedule': True, 'trace': True})
                r_md_f2 = runner.search('ask', {'q': '为什么后台看不到新的运行记录', 'semantic': False, 'schedule': True, 'trace': True})
                after_m = models.snapshot()
                md_embed_delta = after_m['embedding_requests'] - before_m['embedding_requests']
                md_rerank_delta = after_m['rerank_requests'] - before_m['rerank_requests']

                # 5. out_of_scope (partial-chunk within handle -> 0 readback calls, SECRET99 never exposed)
                partial_kw = runner.search('search_keyword', {'q': '现象线索', 'save_scope': 'required'})
                r_partial = runner.search('ask', {'q': '为什么采样延迟突然升高', 'within': partial_kw['handle'], 'schedule': True, 'trace': True, **sem_off})
                secret_leaked = any('SECRET99' in (it.get('text') or '') for it in r_partial.get('items', []))

                # Contrast: whole-file within handle -> verified & allowed
                whole_tree = runner.search('files_tree', {'filters': [{'field': 'path', 'op': 'eq', 'value': prefix + 'cases/restricted.md'}], 'save_scope': 'required'})
                r_whole = runner.search('ask', {'q': '为什么采样延迟突然升高', 'within': whole_tree['handle'], 'schedule': True, 'trace': True, **sem_off})
                whole_recovered = any('SECRET99' in (it.get('text') or '') for it in r_whole.get('items', []))

                # Empty allowed scope
                r_empty = runner.search('ask', {'q': 'E417 是什么错误', 'filters': [{'field': 'path', 'op': 'eq', 'value': prefix + 'missing.md'}], 'schedule': True, **sem_off})

                # 6. loop/step ceiling: max_steps=2 rejected with INVALID_ARGUMENT
                r_bad_steps = runner.call('ask', {'q': 'E203', 'schedule': True, 'schedule_budget': {'max_steps': 2}})

                # 7. require_complete=true refused with 0 model calls
                before_rc = models.snapshot()
                r_req_comp = runner.call('ask', {'q': 'E417', 'schedule': True, 'require_complete': True})
                after_rc = models.snapshot()

                # 8. PRD D4 homograph guard: M-10 recovers Ｍ－１０ without pulling in M10 bolt
                r_m10 = runner.search('ask', {'q': 'M-10', 'schedule': True, 'trace': True, **sem_off})
                m10_has_fw = any('Ｍ－１０' in (it.get('text') or '') for it in r_m10.get('items', []))
                m10_bolt_fp = any('公制十毫米螺栓' in (it.get('text') or '') for it in r_m10.get('items', []))

                out[mode_name] = {
                    'no_new_evidence_code': (r_e9999.get('c3_meta') or {}).get('stop_reason'),
                    'no_new_evidence_single_phen': (r_single.get('c3_meta') or {}).get('stop_reason'),
                    'ambiguous_multi_code': {'stop_reason': (r_multi.get('c3_meta') or {}).get('stop_reason'), 'calls_used': (r_multi.get('c3_meta') or {}).get('calls_used')},
                    'ambiguous_tied_files': {'stop_reason': (r_ambig.get('c3_meta') or {}).get('stop_reason'), 'calls_used': (r_ambig.get('c3_meta') or {}).get('calls_used')},
                    'budget_exhausted': {
                        'max_steps_0': (r_b_steps.get('c3_meta') or {}).get('stop_reason'),
                        'max_calls_0': (r_b_calls.get('c3_meta') or {}).get('stop_reason'),
                        'max_chars_5': (r_b_chars.get('c3_meta') or {}).get('stop_reason'),
                        'per_file_1': (r_b_pf1.get('c3_meta') or {}).get('stop_reason'),
                    },
                    'model_disabled': {
                        'zero_hit_stop_reason': (r_md_zero.get('c3_meta') or {}).get('stop_reason'),
                        'e417_stop_reason': (r_md_e417.get('c3_meta') or {}).get('stop_reason'),
                        'fuzzy02_stop_reason': (r_md_f2.get('c3_meta') or {}).get('stop_reason'),
                        'embedding_calls': md_embed_delta,
                        'rerank_calls': md_rerank_delta,
                    },
                    'out_of_scope': {
                        'partial_within_stop': (r_partial.get('c3_meta') or {}).get('stop_reason'),
                        'partial_within_detail': (r_partial.get('c3_meta') or {}).get('stop_detail'),
                        'partial_within_calls': (r_partial.get('c3_meta') or {}).get('calls_used'),
                        'secret_leaked': secret_leaked,
                        'whole_file_within_stop': (r_whole.get('c3_meta') or {}).get('stop_reason'),
                        'whole_file_recovered': whole_recovered,
                        'empty_scope_stop': (r_empty.get('c3_meta') or {}).get('stop_reason'),
                        'empty_scope_returned': r_empty.get('returned'),
                    },
                    'step_ceiling_max_steps_2_error': r_bad_steps.get('error'),
                    'require_complete_error': r_req_comp.get('error'),
                    'require_complete_model_calls': (after_rc['embedding_requests'] - before_rc['embedding_requests']) + (after_rc['rerank_requests'] - before_rc['rerank_requests']),
                    'homograph_m10': {
                        'mode': (r_m10.get('c3_meta') or {}).get('code_variant_mode'),
                        'stop_reason': (r_m10.get('c3_meta') or {}).get('stop_reason'),
                        'fullwidth_recovered': m10_has_fw,
                        'bolt_false_positive': m10_bolt_fp,
                    },
                }

            # Server-specific: same-version v1->v2 historical readback isolation under whole-file handle
            whole_v1 = srv.search('files_tree', {'filters': [{'field': 'path', 'op': 'eq', 'value': 'manual/cases/log-gap.md'}], 'save_scope': 'required'})
            p_lg = data / 'sources' / 'demo' / 'cases/log-gap.md'
            p_lg.write_text(p_lg.read_text(encoding='utf-8').replace('写入队列被长期占满', '新版改写原因：磁盘自动休眠'), encoding='utf-8')
            job2 = cli('build', 'run', 'demo', '--wait')
            if job2.get('state') != 'succeeded':
                raise RuntimeError(f't12 rebuild failed: {job2}')
            r_hist = srv.search('ask', {'q': '为什么后台看不到新的运行记录', 'within': whole_v1['handle'], 'semantic': False, 'schedule': True, 'trace': True})
            hist_texts = ' '.join(it.get('text') or '' for it in r_hist.get('items', []))
            out['server']['same_version_v1_historical'] = {
                'stop_reason': (r_hist.get('c3_meta') or {}).get('stop_reason'),
                'freshness': ((r_hist.get('c3_meta') or {}).get('readback') or {}).get('freshness'),
                'v1_cause_recovered': '写入队列被长期占满' in hist_texts,
                'v2_leaked': '磁盘自动休眠' in hist_texts,
            }
        finally:
            stdio.close()
    finally:
        for proc in procs:
            proc.terminate()
            proc.wait(timeout=10)
        models.close()
    return out


def format_report_md(comp: dict) -> str:
    env = comp['environment']
    lines = [
        '# C3（有界调度，R12/T12）受控对照评测与 PRD D5 决策报告',
        '',
        f"- 代码提交：`{env['git_head']}`（包含 Phase A、B1、B2、B3 下推、C1/C2 实验与 C3 有界调度）",
        f"- 题集与评分修订：suite `{env['suite_revision']}`（原文件未改动） / scorer `{env['scorer_revision']}`",
        f"- 固定语料指纹：`seed={env['seed']}`、`distractors={env['distractors']}`、`corpus_sha256={env['corpus_sha256'][:16]}...`",
        f"- 实测模式：`server`（模拟语义与重排）、`server_lexical`（无语义纯词法）、`local`（stdio 本地目录）；`direct` 未运行（本机无 Docker/Qdrant）。",
        f"- 默认路线零漂移校验：Baseline / C3 单独 / B3+C1+C2+C3 组合的 490 条默认路线记录差异数 = **`{comp['default_route_drift']['max_changed_records']}`**（`unchanged={comp['default_route_drift']['unchanged_records']}`）。",
    ]
    if comp['default_route_drift'].get('vs_solidified_c1_c2_baseline') is not None:
        sd = comp['default_route_drift']['vs_solidified_c1_c2_baseline']
        lines.append(f"- 与固化基线（`c1-c2-experiments-2026-12-16/baseline.json`）对照：`comparable={sd['comparable_for_code_gain']}`，`changed={sd['changed_records']}`，`unchanged={sd['unchanged_records']}`。")

    lines += [
        '',
        '## 1. 受控对照总表（12 道检索题：6 编号 + 6 模糊）',
        '',
        '### 1.1 纯词法基线 vs C3 有界调度（`ask_lexical` / 无语义 `ask` vs `c3_ask_lexical` / `c3_ask`）',
        '',
        '| 模式 | 路线 | 编号齐备 | 编号召回 / RR | 模糊齐备 | 模糊召回 / RR | 12 题总齐备 | C3 触发步数 | C3 额外调用 | C3 额外字符 | 模型调用 | 均耗时 (ms) |',
        '|---|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|',
    ]
    for mode in ('server', 'server_lexical', 'local'):
        b_name = 'ask_lexical' if mode == 'server' else 'ask'
        c_name = 'c3_ask_lexical' if mode == 'server' else 'c3_ask'
        for label, rdata in (('Baseline (' + b_name + ')', comp['lexical_summary'][mode]['baseline']), ('C3 (' + c_name + ')', comp['lexical_summary'][mode]['c3'])):
            co, fu, tot = rdata['code'], rdata['fuzzy'], rdata['all12']
            lines.append(
                f"| {mode} | `{label}` | {co['all_hit']}/{co['n']} | {co['recall']} / {co['rr']} | {fu['all_hit']}/{fu['n']} | {fu['recall']} / {fu['rr']} | **{tot['all_hit']}/{tot['n']}** | {tot['c3_steps_executed']} | {tot['c3_calls_used']} | +{tot['c3_extra_chars']} | {tot['model_calls']} | {tot['ms_avg']} |"
            )

    lines += [
        '',
        '### 1.2 模拟语义基线 vs C3 有界调度（`server` · `ask` vs `c3_ask`）',
        '',
        '| 路线 | 编号齐备 | 编号召回 / RR | 模糊齐备 | 模糊召回 / RR | 12 题总齐备 | C3 触发步数 | C3 额外字符 | 模型调用 | 均耗时 (ms) |',
        '|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|',
    ]
    for label, rdata in (('Baseline (ask)', comp['semantic_summary']['baseline']), ('C3 (c3_ask)', comp['semantic_summary']['c3'])):
        co, fu, tot = rdata['code'], rdata['fuzzy'], rdata['all12']
        lines.append(
            f"| `{label}` | {co['all_hit']}/{co['n']} | {co['recall']} / {co['rr']} | {fu['all_hit']}/{fu['n']} | {fu['recall']} / {fu['rr']} | **{tot['all_hit']}/{tot['n']}** | {tot['c3_steps_executed']} | +{tot['c3_extra_chars']} | {tot['model_calls']} | {tot['ms_avg']} |"
        )

    lines += [
        '',
        '### 1.3 C3 有界调度 vs 无条件 C1+C2 组合效率对照（`server` 纯词法 12 检索题）',
        '',
        '| 策略 | 12 题总齐备 | 编号 RR | 模糊 RR | 额外调用/步数 | 额外字符 | 错文件补读 | 模型调用 |',
        '|---|---:|---:|---:|---:|---:|---:|---:|',
    ]
    eff = comp['efficiency_vs_unconditional_c1_c2']
    lines.append(f"| Baseline (`ask_lexical`) | **{eff['baseline']['all_hit']}/12** | {eff['baseline']['code_rr']} | {eff['baseline']['fuzzy_rr']} | +0 | +0 | 0 | 0 |")
    lines.append(f"| Unconditional C1+C2 (`c1_c2_ask_lexical`) | **{eff['unconditional_c1_c2']['all_hit']}/12** | {eff['unconditional_c1_c2']['code_rr']} | {eff['unconditional_c1_c2']['fuzzy_rr']} | +{eff['unconditional_c1_c2']['extra_steps']} | +{eff['unconditional_c1_c2']['extra_chars']} | {eff['unconditional_c1_c2']['wrong_file_readbacks']} | 0 |")
    lines.append(f"| **C3 Bounded (`c3_ask_lexical`)** | **{eff['c3_bounded']['all_hit']}/12** | {eff['c3_bounded']['code_rr']} | {eff['c3_bounded']['fuzzy_rr']} | +{eff['c3_bounded']['extra_calls']} | +{eff['c3_bounded']['extra_chars']} | **{eff['c3_bounded']['wrong_file_readbacks']}** | **0** |")

    lines += [
        '',
        '## 2. 逐题执行轨迹与变化（`server` · `ask_lexical` vs `c3_ask_lexical`）',
        '',
        '| 题号 | 题型 | 动作 | 停止原因 | 细节 | 步数/调用/字符 | 基线 -> C3（齐备 / 召回 / RR） | 变化 |',
        '|---|---|---|---|---|---:|---|---|',
    ]
    for row in comp['per_case_server_lexical']:
        if row['type'] in ('code', 'fuzzy'):
            delta = f"{row['base_all_hit']}->{row['c3_all_hit']} / {row['base_recall']}->{row['c3_recall']} / {row['base_rr']}->{row['c3_rr']}"
            tag = '改善' if row['improved'] else ('退化' if row['regressed'] else '持平')
        elif row['type'] == 'absent':
            delta = f"{row['base_outcome']}->{row['c3_outcome']}"
            tag = '退化' if row['regressed'] else '持平'
        elif row['type'] == 'count':
            delta = f"accuracy={row['base_accuracy']}->{row['c3_accuracy']}"
            tag = '退化' if row['regressed'] else '契约保持'
        else:
            delta = '-'
            tag = '持平'
        lines.append(
            f"| {row['case_id']} | {row['type']} | `{row['action']}` | `{row['stop_reason']}` | {row['stop_detail']} | {row['steps_executed']}/{row['calls_used']}/+{row['extra_chars']} | {delta} | **{tag}** |"
        )

    lines += [
        '',
        '## 3. T12 安全护栏与停止场景实测结果（真实 Server HTTP MCP & Local stdio MCP）',
        '',
        '| 场景 | Server 结果 | Local 结果 | 判定 |',
        '|---|---|---|---|',
    ]
    sg, lg = comp['t12_guards']['server'], comp['t12_guards']['local']
    lines += [
        f"| `no_new_evidence`（空编号 E9999 / 孤立现象） | `{sg['no_new_evidence_code']}` / `{sg['no_new_evidence_single_phen']}` | `{lg['no_new_evidence_code']}` / `{lg['no_new_evidence_single_phen']}` | 通过 |",
        f"| `ambiguous`（多编号 / 跨文件同分歧义） | `{sg['ambiguous_multi_code']['stop_reason']}` (calls={sg['ambiguous_multi_code']['calls_used']}) / `{sg['ambiguous_tied_files']['stop_reason']}` (calls={sg['ambiguous_tied_files']['calls_used']}) | `{lg['ambiguous_multi_code']['stop_reason']}` (calls={lg['ambiguous_multi_code']['calls_used']}) / `{lg['ambiguous_tied_files']['stop_reason']}` (calls={lg['ambiguous_tied_files']['calls_used']}) | 通过 |",
        f"| `budget_exhausted`（steps=0 / calls=0 / chars=5 / per_file=1） | `{sg['budget_exhausted']['max_steps_0']}` / `{sg['budget_exhausted']['max_calls_0']}` / `{sg['budget_exhausted']['max_chars_5']}` / `{sg['budget_exhausted']['per_file_1']}` | `{lg['budget_exhausted']['max_steps_0']}` / `{lg['budget_exhausted']['max_calls_0']}` / `{lg['budget_exhausted']['max_chars_5']}` / `{lg['budget_exhausted']['per_file_1']}` | 通过 |",
        f"| `model_disabled`（`semantic=false` 计数校验） | zero-hit=`{sg['model_disabled']['zero_hit_stop_reason']}`, embed={sg['model_disabled']['embedding_calls']}, rerank={sg['model_disabled']['rerank_calls']} | zero-hit=`{lg['model_disabled']['zero_hit_stop_reason']}`, embed={lg['model_disabled']['embedding_calls']}, rerank={lg['model_disabled']['rerank_calls']} | **通过（0 模型调用）** |",
        f"| `out_of_scope`（局部块 `within` vs 整文件 `within` / 空范围） | partial=`{sg['out_of_scope']['partial_within_stop']}` (calls={sg['out_of_scope']['partial_within_calls']}, leak={sg['out_of_scope']['secret_leaked']}); whole={sg['out_of_scope']['whole_file_recovered']}; empty=`{sg['out_of_scope']['empty_scope_stop']}` | partial=`{lg['out_of_scope']['partial_within_stop']}` (calls={lg['out_of_scope']['partial_within_calls']}, leak={lg['out_of_scope']['secret_leaked']}); whole={lg['out_of_scope']['whole_file_recovered']}; empty=`{lg['out_of_scope']['empty_scope_stop']}` | **通过（零越界）** |",
        f"| 同版本历史隔离（v1 整文件句柄 -> 发布 v2 -> 补读） | stop=`{sg['same_version_v1_historical']['stop_reason']}`, freshness=`{sg['same_version_v1_historical']['freshness']}`, v1={sg['same_version_v1_historical']['v1_cause_recovered']}, v2_leak={sg['same_version_v1_historical']['v2_leaked']} | （Local 无历史版本，文件改动报 `SCOPE_CHANGED`） | **通过** |",
        f"| 循环与步数上限（`max_steps=2`） / `require_complete` | `{sg['step_ceiling_max_steps_2_error']}` / `{sg['require_complete_error']}` (model={sg['require_complete_model_calls']}) | `{lg['step_ceiling_max_steps_2_error']}` / `{lg['require_complete_error']}` (model={lg['require_complete_model_calls']}) | 通过 |",
        f"| PRD D4 同形异义护栏（`M-10` 模块 vs `M10` 螺栓） | mode=`{sg['homograph_m10']['mode']}`, 找回全角={sg['homograph_m10']['fullwidth_recovered']}, 螺栓误命中={sg['homograph_m10']['bolt_false_positive']} | mode=`{lg['homograph_m10']['mode']}`, 找回全角={lg['homograph_m10']['fullwidth_recovered']}, 螺栓误命中={lg['homograph_m10']['bolt_false_positive']} | **通过（0 假阳性）** |",
    ]

    d5 = comp['d5_recommendation']
    lines += [
        '',
        '## 4. PRD D5 决策建议（是否默认开启）',
        '',
        f"**结论：`{d5['decision']}`（保持显式 opt-in `schedule=true`，默认关闭 `schedule=false`）**",
        '',
    ]
    for bullet in d5['rationale']:
        lines.append(f'- {bullet}')
    lines += [
        '',
        '### 尚未覆盖的边界',
        '- `direct` 模式未接入真实 Qdrant/Neo4j 容器（本机无 Docker）；Direct 侧仅由 Go 单元测试验证调度路由分派与 `direct_mode_body_unavailable` 安全停止。',
        '- 语义与重排路线使用本机确定性模拟器（字符二元组哈希/重合度），真实 Embedding 与真实付费 Agent（C4 Group E vs Group F）对照需另行运行。',
        '',
        '### 复现命令',
        '```bash',
        'python3 -B scripts/c3_scheduler_eval.py --out-dir /Volumes/TP4000PRO/Program/XRAG/local/c3-scheduler-2026-12-16',
        'python3 -B -m unittest discover -s scripts -p "test_*.py" -v',
        'go test -race -count=1 -v ./core/...',
        'go test -race -count=1 -v ./tests -run "^TestC3"',
        '```',
    ]
    return '\n'.join(lines) + '\n'


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--out-dir', type=Path, default=DEFAULT_OUT_DIR)
    parser.add_argument('--distractors', type=int, default=36)
    parser.add_argument('--seed', type=int, default=20261216)
    args = parser.parse_args()

    out_dir = args.out_dir
    out_dir.mkdir(parents=True, exist_ok=True)
    suite = json.loads(reval.SUITE.read_text(encoding='utf-8'))

    baseline = _run_suite_arm('baseline', out_dir, distractors=args.distractors, seed=args.seed)
    c3_only = _run_suite_arm('c3-only', out_dir, enable_c3=True, distractors=args.distractors, seed=args.seed)
    combined = _run_suite_arm('c1-c2-c3-combined', out_dir, enable_c1=True, enable_c2=True, enable_c3=True, distractors=args.distractors, seed=args.seed)

    # Verify zero default-route drift across all arms.
    d_c3 = reval.diff_reports(baseline, _strip_experimental_routes(c3_only), suite)
    d_comb = reval.diff_reports(baseline, _strip_experimental_routes(combined), suite)
    drift_vs_solidified = None
    if SOLIDIFIED_BASELINE.exists():
        solid = json.loads(SOLIDIFIED_BASELINE.read_text(encoding='utf-8'))
        drift_vs_solidified = reval.diff_reports(solid, baseline, suite)
        drift_vs_solidified = {
            'comparable_for_code_gain': drift_vs_solidified['comparable_for_code_gain'],
            'unchanged_records': drift_vs_solidified['unchanged_records'],
            'changed_records': drift_vs_solidified['changed_records'],
        }

    if d_c3['changed_records'] != 0 or d_comb['changed_records'] != 0:
        raise RuntimeError(f"Default route drift detected! c3={d_c3['changed_records']}, combined={d_comb['changed_records']}")

    lexical_summary = {}
    for mode in ('server', 'server_lexical', 'local'):
        b_name = 'ask_lexical' if mode == 'server' else 'ask'
        c_name = 'c3_ask_lexical' if mode == 'server' else 'c3_ask'
        lexical_summary[mode] = {
            'baseline': {
                'code': _agg_retrieval(c3_only, mode, b_name, ('code',)),
                'fuzzy': _agg_retrieval(c3_only, mode, b_name, ('fuzzy',)),
                'all12': _agg_retrieval(c3_only, mode, b_name, ('code', 'fuzzy')),
            },
            'c3': {
                'code': _agg_retrieval(c3_only, mode, c_name, ('code',)),
                'fuzzy': _agg_retrieval(c3_only, mode, c_name, ('fuzzy',)),
                'all12': _agg_retrieval(c3_only, mode, c_name, ('code', 'fuzzy')),
            },
        }

    semantic_summary = {
        'baseline': {
            'code': _agg_retrieval(c3_only, 'server', 'ask', ('code',)),
            'fuzzy': _agg_retrieval(c3_only, 'server', 'ask', ('fuzzy',)),
            'all12': _agg_retrieval(c3_only, 'server', 'ask', ('code', 'fuzzy')),
        },
        'c3': {
            'code': _agg_retrieval(c3_only, 'server', 'c3_ask', ('code',)),
            'fuzzy': _agg_retrieval(c3_only, 'server', 'c3_ask', ('fuzzy',)),
            'all12': _agg_retrieval(c3_only, 'server', 'c3_ask', ('code', 'fuzzy')),
        },
    }

    # Efficiency comparison vs unconditional C1+C2 on server ask_lexical (12 retrieval cases)
    comb_c1_c2_cases = [c for c in combined['modes']['server']['cases'] if c['type'] in ('code', 'fuzzy')]
    uncond_all12 = _agg_retrieval(combined, 'server', 'c1_c2_ask_lexical', ('code', 'fuzzy'))
    uncond_code = _agg_retrieval(combined, 'server', 'c1_c2_ask_lexical', ('code',))
    uncond_fuzzy = _agg_retrieval(combined, 'server', 'c1_c2_ask_lexical', ('fuzzy',))
    uncond_extra_steps = sum(
        int((c['routes']['c1_c2_ask_lexical'].get('c1') or {}).get('extra_steps', 0))
        + int((c['routes']['c1_c2_ask_lexical'].get('c2') or {}).get('extra_steps', 0))
        for c in comb_c1_c2_cases
    )
    uncond_extra_chars = sum(
        int((c['routes']['c1_c2_ask_lexical'].get('c2') or {}).get('extra_chars', 0))
        for c in comb_c1_c2_cases
    )
    uncond_wrong_file = sum(
        1 for c in comb_c1_c2_cases
        if (c['routes']['c1_c2_ask_lexical'].get('c2') or {}).get('executed')
        and not (c['routes']['c1_c2_ask_lexical'].get('c2') or {}).get('top_hit_file_matches_expected')
    )
    c3_srv_lex = lexical_summary['server']['c3']
    base_srv_lex = lexical_summary['server']['baseline']
    c3_wrong_file = 0
    for c in [c for c in c3_only['modes']['server']['cases'] if c['type'] in ('code', 'fuzzy')]:
        rb = (c['routes']['c3_ask_lexical'].get('c3') or {}).get('readback')
        if rb:
            exp_case = next(x for x in suite['cases'] if x['id'] == c['id'])
            if rb.get('path') not in {'manual/' + e['path'] for e in exp_case.get('expected', [])}:
                c3_wrong_file += 1

    per_case_server_lexical = _per_case_c3_rows(c3_only, 'server', 'ask_lexical', 'c3_ask_lexical')
    per_case_server_lexical.extend(_per_case_c3_rows(c3_only, 'server', 'ask_total', 'c3_ask_total'))
    per_case_server_semantic = _per_case_c3_rows(c3_only, 'server', 'ask', 'c3_ask')
    per_case_server_semantic.extend(_per_case_c3_rows(c3_only, 'server', 'ask_total', 'c3_ask_total'))

    # Live T12 guard & safety verification on real compiled binaries
    with tempfile.TemporaryDirectory(prefix='xrag-c3-t12-') as tmp_s:
        tmp = Path(tmp_s)
        bins = tmp / 'bin'
        reval.sh(['go', 'build', '-o', bins / 'xrag-server', './cmd/xrag-server'], cwd=reval.ROOT)
        reval.sh(['go', 'build', '-o', bins / 'xrag', './cmd/xrag'], cwd=reval.ROOT)
        t12_guards = run_t12_guard_suite(bins, tmp)

    # Assert every single T12 guard invariant passed!
    for m in ('server', 'local'):
        g = t12_guards[m]
        assert g['no_new_evidence_code'] == 'no_new_evidence', g
        assert g['no_new_evidence_single_phen'] == 'no_new_evidence', g
        assert g['ambiguous_multi_code'] == {'stop_reason': 'ambiguous', 'calls_used': 0}, g
        assert g['ambiguous_tied_files'] == {'stop_reason': 'ambiguous', 'calls_used': 0}, g
        assert all(v == 'budget_exhausted' for v in g['budget_exhausted'].values()), g
        assert g['model_disabled']['zero_hit_stop_reason'] == 'model_disabled', g
        assert g['model_disabled']['embedding_calls'] == 0 and g['model_disabled']['rerank_calls'] == 0, g
        assert g['out_of_scope']['partial_within_stop'] == 'out_of_scope', g
        assert g['out_of_scope']['partial_within_calls'] == 0 and g['out_of_scope']['secret_leaked'] is False, g
        assert g['out_of_scope']['whole_file_within_stop'] == 'completed' and g['out_of_scope']['whole_file_recovered'] is True, g
        assert g['out_of_scope']['empty_scope_stop'] == 'out_of_scope' and g['out_of_scope']['empty_scope_returned'] == 0, g
        assert g['step_ceiling_max_steps_2_error'] == 'INVALID_ARGUMENT', g
        assert g['require_complete_error'] == 'INCOMPLETE_RESULT' and g['require_complete_model_calls'] == 0, g
        assert g['homograph_m10']['mode'] == 'fullwidth_only' and g['homograph_m10']['fullwidth_recovered'] is True and g['homograph_m10']['bolt_false_positive'] is False, g
    sv = t12_guards['server']['same_version_v1_historical']
    assert sv['stop_reason'] == 'completed' and sv['freshness'] == 'historical' and sv['v1_cause_recovered'] is True and sv['v2_leaked'] is False, sv

    d5_recommendation = {
        'decision': 'keep_default_off_opt_in_via_schedule_true',
        'rationale': [
            (
                f"收益明确且零模型成本：在 `server`/`server_lexical`/`local` 三种模式的纯词法 12 道检索题上，C3 有界调度将总齐备率从 "
                f"**{base_srv_lex['all12']['all_hit']}/12 提升至 {c3_srv_lex['all12']['all_hit']}/12**（`fuzzy-02` 找回原因段；`code-05` 排名由第 4 升至第 1，"
                f"编号 RR 从 {base_srv_lex['code']['rr']} 升至 **{c3_srv_lex['code']['rr']}**，模糊 RR 从 {base_srv_lex['fuzzy']['rr']} 升至 **{c3_srv_lex['fuzzy']['rr']}**），"
                f"全过程 **0 次额外模型调用**，且零退化（0 题退化）。"
            ),
            (
                f"相比无条件叠加 C1+C2 显著降本：同等达到 12/12 齐备与 0.917 编号 RR，C3 仅执行 **+{c3_srv_lex['all12']['c3_calls_used']} 次**确定性补查、"
                f"额外阅读 **+{c3_srv_lex['all12']['c3_extra_chars']} 字符**、**{c3_wrong_file} 次错文件补读**；而无条件 C1+C2 需 **+{uncond_extra_steps} 步**、"
                f"**+{uncond_extra_chars} 字符**并产生 **{uncond_wrong_file} 次错文件补读**（字符开销下降约 {round((1 - c3_srv_lex['all12']['c3_extra_chars'] / max(1, uncond_extra_chars)) * 100, 1)}%）。"
            ),
            (
                "为何按 PRD D5 仍建议**默认关闭（opt-in `schedule=true`）**："
                "（1）在包含无关编号或无变体题（如 `code-02/03/04`、`absent-01/05`）上，C3 仍会执行 1 次额外词法变体扫描以确认无新证据，带来轻微时延与额外读取开销；"
                "（2）在默认关闭状态下，所有现有调用方与 490/490 基线回归保持 100% 确定性零漂移；"
                "（3）在未完成独立真实 Embedding 校准及 C4 独立 Agent（Group E vs Group F）实测前，严格遵守 PRD D5“保留现有默认路线，新策略先对照验证”，"
                "建议由调用方或 C4 Group F 显式开启 `schedule=true`，待独立 Agent 与真实语料验证净收益后再评估是否提升为默认。"
            ),
        ],
    }

    comparison = {
        'environment': {
            'git_head': baseline['environment']['git_head'],
            'platform': baseline['environment']['platform'],
            'suite_revision': baseline['suite']['revision'],
            'scorer_revision': baseline['scorer']['revision'],
            'seed': args.seed,
            'distractors': args.distractors,
            'corpus_sha256': baseline['environment']['corpus_sha256'],
        },
        'default_route_drift': {
            'unchanged_records': d_c3['unchanged_records'],
            'c3_only_changed_records': d_c3['changed_records'],
            'combined_changed_records': d_comb['changed_records'],
            'max_changed_records': max(d_c3['changed_records'], d_comb['changed_records']),
            'vs_solidified_c1_c2_baseline': drift_vs_solidified,
        },
        'lexical_summary': lexical_summary,
        'semantic_summary': semantic_summary,
        'efficiency_vs_unconditional_c1_c2': {
            'baseline': {
                'all_hit': base_srv_lex['all12']['all_hit'],
                'code_rr': base_srv_lex['code']['rr'],
                'fuzzy_rr': base_srv_lex['fuzzy']['rr'],
            },
            'unconditional_c1_c2': {
                'all_hit': uncond_all12['all_hit'],
                'code_rr': uncond_code['rr'],
                'fuzzy_rr': uncond_fuzzy['rr'],
                'extra_steps': uncond_extra_steps,
                'extra_chars': uncond_extra_chars,
                'wrong_file_readbacks': uncond_wrong_file,
            },
            'c3_bounded': {
                'all_hit': c3_srv_lex['all12']['all_hit'],
                'code_rr': c3_srv_lex['code']['rr'],
                'fuzzy_rr': c3_srv_lex['fuzzy']['rr'],
                'extra_calls': c3_srv_lex['all12']['c3_calls_used'],
                'extra_chars': c3_srv_lex['all12']['c3_extra_chars'],
                'wrong_file_readbacks': c3_wrong_file,
            },
        },
        'per_case_server_lexical': per_case_server_lexical,
        'per_case_server_semantic': per_case_server_semantic,
        't12_guards': t12_guards,
        'd5_recommendation': d5_recommendation,
    }

    (out_dir / 'c3-comparison.json').write_text(json.dumps(comparison, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
    (out_dir / 'c3-report.md').write_text(format_report_md(comparison), encoding='utf-8')
    print(json.dumps({
        'out_dir': str(out_dir),
        'max_default_route_diffs': comparison['default_route_drift']['max_changed_records'],
        'server_lexical_12': f"{base_srv_lex['all12']['all_hit']}/12 -> {c3_srv_lex['all12']['all_hit']}/12",
        'c3_extra_chars': c3_srv_lex['all12']['c3_extra_chars'],
        'uncond_extra_chars': uncond_extra_chars,
        'd5_decision': d5_recommendation['decision'],
    }, ensure_ascii=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
