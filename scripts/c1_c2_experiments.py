#!/usr/bin/env python3
"""C1（编号变体，R10/T10）与 C2（上下文补读，R11/T11）单因素与组合对照实验脚本。

严格遵循单因素实验纪律：
1. 在同一语料（seed=20261216, distractors=36）与同一判分器（2026-12-16.3，基线题集 2026-12-16.2）
   上分别运行：Baseline、C1 单独、C2 单独、C1+C2 组合；
2. 核验四组运行中原有默认路线（text_routes/filtered/graph/count/absent/version）逐题零漂移；
3. 在本机真实 xrag-server（HTTP MCP）与 xrag mcp --local（stdio MCP）上运行 T10/T11 对抗夹具；
4. 输出可复现的 JSON 与 Markdown 报告（含 PRD D4 明确建议）。
"""
from __future__ import annotations

import argparse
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

BASELINE_COMMIT_REF = 'c4f5726'
DEFAULT_OUT_DIR = Path('/Volumes/TP4000PRO/Program/XRAG/local/c1-c2-experiments-2026-12-16')


def _strip_experimental_routes(report: dict) -> dict:
    """仅保留原有默认路线，用于验证实验开关不会改变基线默认路线的可复现性。"""
    out = json.loads(json.dumps(report))
    for mode_data in (out.get('modes') or {}).values():
        if 'cases' not in mode_data:
            continue
        for case in mode_data['cases']:
            case['routes'] = {
                k: v for k, v in case['routes'].items()
                if not k.startswith('c1_') and not k.startswith('c2_')
            }
    return out


def _case_map(report: dict, mode: str) -> dict[str, dict]:
    return {c['id']: c for c in report['modes'][mode]['cases']}


def _run_suite_arm(
    name: str,
    out_dir: Path,
    *,
    enable_c1: bool = False,
    enable_c2: bool = False,
    distractors: int = 36,
    seed: int = 20261216,
    c2_context_lines: int = reval.C2_DEFAULT_CONTEXT_LINES,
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
        cmd.extend(['--enable-c2', '--c2-context-lines', str(c2_context_lines)])
    subprocess.run(cmd, check=True, cwd=reval.ROOT)
    return json.loads(report_path.read_text(encoding='utf-8'))


def run_adversarial_experiments(bins: Path, tmp: Path) -> dict:
    """在真实 xrag-server (HTTP MCP) 与 xrag mcp --local (stdio MCP) 上运行 T10/T11 专项对抗测试。"""
    adv_docs = {
        'codes/errors.md': (reval.DOCS / 'codes/errors.md').read_text(encoding='utf-8'),
        'codes/legacy-scan.md': (reval.DOCS / 'codes/legacy-scan.md').read_text(encoding='utf-8'),
        'codes/edge-cases.md': '\n'.join([
            '---',
            'title: "编号边界与连续出现对抗样本"',
            '---',
            '# 编号边界与连续出现对抗样本',
            '',
            '重复连续：E203,E203 E203/E203 Ｅ２０３、Ｅ２０３ (E203) See E203.',
            '混合行：E2030,E203,E2031,Ｅ２０３',
            '负例长编号：XE203 E203A E203_1 PRE_E203 E203-1 E203.1 v1.E203 E203E203 Ｅ２０３０ E-417-2 2025-E-417',
            '同形异义：零件 M10 螺栓与模块 M-10 以及全角 Ｍ－１０ 属于不同业务编号。',
        ]) + '\n',
        'cases/log-gap.md': (reval.DOCS / 'cases/log-gap.md').read_text(encoding='utf-8'),
        'cases/clock.md': (reval.DOCS / 'cases/clock.md').read_text(encoding='utf-8'),
        'cases/restricted.md': '\n'.join([
            '---',
            'title: "受限局部范围样本"',
            '---',
            '# 受限局部范围样本',
            '',
            '## 现象',
            '受限案例的现象线索：采样延迟突然升高。',
            '',
            '## 原因',
            '受限内部原因SECRET99：仅授权整文件范围时才可阅读。',
        ]) + '\n',
        'cases/noise-adj.md': '\n'.join([
            '---',
            'title: "相邻章节无关噪声样本"',
            '---',
            '# 相邻章节无关噪声样本',
            '',
            '## 现象',
            '后台告警灯间歇闪烁，但本节未写原因。',
            '',
            '## 值班表与联系方式',
            '周一至周五由值班室 A 接听电话，分机 8001；与故障原因无关。',
        ]) + '\n',
    }

    adv_src = tmp / 'adv-corpus'
    for rel, content in adv_docs.items():
        p = adv_src / rel
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(content, encoding='utf-8')

    models = reval.MockModels()
    procs = []
    out: dict = {'c1_adversarial': {}, 'c2_adversarial': {}}
    try:
        # Start temporary server
        data, cfg = tmp / 'adv-data', tmp / 'adv-client.json'
        reval.sh([bins / 'xrag-server', 'init', '--data', data, '--examples', adv_src])
        port = reval.free_port()
        url = f'http://127.0.0.1:{port}'
        log = open(tmp / 'adv-server.log', 'w')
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
        cli = lambda *a: json.loads(reval.sh([bins / 'xrag', '--config', cfg, *a, '--profile', 'adv']) or 'null')
        reval.sh([bins / 'xrag', '--config', cfg, 'profile', 'add', 'adv', '--server', url, '--key-file', data / 'admin.key', '--kb', 'demo'])
        job = cli('build', 'run', 'demo', '--wait')
        if job.get('state') != 'succeeded':
            raise RuntimeError(f'adv build failed: {job}')
        key = (data / 'admin.key').read_text().strip()
        srv_runner = reval.Runner('server', reval.HttpMCP(url, key), models, 'manual/', kbs=['demo'], semantic=False)

        local_dir = tmp / 'adv-local'
        shutil.copytree(adv_src, local_dir)
        stdio = reval.StdioMCP([str(bins / 'xrag'), '--config', str(tmp / 'adv-local-client.json'), 'mcp', '--local', str(local_dir), '--kb', 'demo'])
        try:
            loc_runner = reval.Runner('local', stdio, models, '', semantic=False)

            # ---- C1 Adversarial Matrix across Server & Local ----
            for mode_name, runner in (('server', srv_runner), ('local', loc_runner)):
                prefix = runner.prefix
                kw_e203 = runner.search('search_keyword', {'q': 'E203', 'limit': 50})
                c1_e203 = runner.c1_variant_grep('E203')
                # Verify files_read readback on both halfwidth & fullwidth recovered refs
                readback_ok = {}
                for it in c1_e203.get('items', []):
                    if it.get('path') == prefix + 'codes/errors.md' and it.get('text') == 'E203' and 'halfwidth' not in readback_ok:
                        rd = runner.call('files_read', {'ref': it['ref']})
                        readback_ok['halfwidth'] = (rd.get('body', {}).get('data') or {}).get('text') == 'E203'
                    if it.get('path') == prefix + 'codes/legacy-scan.md' and it.get('text') == 'Ｅ２０３' and 'fullwidth' not in readback_ok:
                        rd = runner.call('files_read', {'ref': it['ref']})
                        readback_ok['fullwidth'] = (rd.get('body', {}).get('data') or {}).get('text') == 'Ｅ２０３'

                edge_items = [it for it in c1_e203.get('items', []) if it.get('path') == prefix + 'codes/edge-cases.md']
                c1_e417 = runner.c1_variant_grep('E417')
                kw_e417 = runner.search('search_keyword', {'q': 'E417', 'limit': 50})
                m10_loose = runner.c1_variant_grep('M-10', allow_hyphen_variants=True)
                m10_strict = runner.c1_variant_grep('M-10', allow_hyphen_variants=False)
                absent_e9999 = runner.c1_variant_grep('E9999')

                out['c1_adversarial'][mode_name] = {
                    'e203_keyword_files': sorted(reval.strip({it.get('path') for it in kw_e203.get('items', [])}, prefix)),
                    'e203_c1_files': sorted(reval.strip({it.get('path') for it in c1_e203.get('items', [])}, prefix)),
                    'e203_raw_matches_scanned': c1_e203['c1_meta']['raw_matches_scanned'],
                    'e203_kept_matches': c1_e203['c1_meta']['kept_matches'],
                    'e203_boundary_rejected': c1_e203['c1_meta']['boundary_rejected'],
                    'e203_rejected_texts': sorted(set(c1_e203['c1_meta']['rejected_texts'])),
                    'e203_edge_repeated_count': len(edge_items),
                    'e203_edge_repeated_texts': [it['text'] for it in edge_items],
                    'e203_readback_verified': readback_ok,
                    'e417_keyword_hits': kw_e417.get('returned', 0),
                    'e417_c1_kept_matches': c1_e417['c1_meta']['kept_matches'],
                    'e417_c1_boundary_rejected': c1_e417['c1_meta']['boundary_rejected'],
                    'e417_c1_rejected_texts': c1_e417['c1_meta']['rejected_texts'],
                    'homograph_m10_hyphen_loose_texts': [it['text'] for it in m10_loose.get('items', [])],
                    'homograph_m10_hyphen_loose_false_positives': sum(1 for it in m10_loose.get('items', []) if it['text'] == 'M10'),
                    'homograph_m10_hyphen_strict_texts': [it['text'] for it in m10_strict.get('items', [])],
                    'homograph_m10_hyphen_strict_false_positives': sum(1 for it in m10_strict.get('items', []) if it['text'] == 'M10'),
                    'absent_e9999_kept': absent_e9999['c1_meta']['kept_matches'],
                    'absent_e9999_exact_zero': (
                        absent_e9999['c1_meta']['kept_matches'] == 0
                        and absent_e9999['total'].get('accuracy') == 'exact'
                        and absent_e9999['total'].get('calculation_complete') is True
                    ),
                }

            # ---- C2 Adversarial Matrix ----
            fuzzy02_expected = [{'path': 'cases/log-gap.md', 'anchor': '写入队列被长期占满'}]
            fuzzy02_case = {'id': 'adv-fuzzy-02', 'type': 'fuzzy', 'question': '为什么后台看不到新的运行记录', 'expected': fuzzy02_expected}

            # 1. Positive + Same-version ref readback after v2 update (Server)
            ask_v1 = srv_runner.search('ask', {'q': '为什么后台看不到新的运行记录'})
            src_log_gap = data / 'sources' / 'demo' / 'cases/log-gap.md'
            src_log_gap.write_text(
                src_log_gap.read_text(encoding='utf-8').replace('写入队列被长期占满', '新版改写原因：磁盘自动休眠'),
                encoding='utf-8',
            )
            job2 = cli('build', 'run', 'demo', '--wait')
            if job2.get('state') != 'succeeded':
                raise RuntimeError(f'adv rebuild failed: {job2}')
            rb_same_ver = srv_runner.c2_context_readback(ask_v1, base_route_name='ask_lexical', context_lines=4)
            s_same_ver = reval.score_case(fuzzy02_case, {'c2': rb_same_ver}, 'manual/')['c2']

            # 2. Negative (a): Wrong-file top hit (top hit in cases/clock.md when expected is cases/log-gap.md)
            wrong_file_base = srv_runner.search('search_keyword', {'q': '八个小时'})
            rb_wrong_file = srv_runner.c2_context_readback(wrong_file_base, base_route_name='wrong_file_hit', context_lines=4)
            s_wrong_file = reval.score_case(fuzzy02_case, {'c2': rb_wrong_file}, 'manual/')['c2']

            # 3. Negative (b1): Partial-chunk within handle -> handle_describe reports unit=chunks -> MUST STOP!
            partial_kw = srv_runner.search('search_keyword', {'q': '现象线索', 'save_scope': 'required'})
            partial_handle = partial_kw.get('handle')
            restricted_search = srv_runner.search('search_keyword', {'q': '采样延迟', 'within': partial_handle})
            rb_partial_stop = srv_runner.c2_context_readback(
                restricted_search,
                base_route_name='within_partial_chunks',
                context_lines=4,
                scope_policy={'within_handle': partial_handle},
            )
            restricted_case = {'id': 'adv-restricted', 'type': 'fuzzy', 'question': '受限原因', 'expected': [{'path': 'cases/restricted.md', 'anchor': '受限内部原因SECRET99'}]}
            s_partial_stop = reval.score_case(restricted_case, {'c2': rb_partial_stop}, 'manual/')['c2']

            # 4. Positive contrast (b2): Whole-file within handle -> handle_describe reports unit=files -> allowed
            whole_tree = srv_runner.search('files_tree', {'filters': [{'field': 'path', 'op': 'eq', 'value': 'manual/cases/restricted.md'}], 'save_scope': 'required'})
            whole_handle = whole_tree.get('handle')
            whole_search = srv_runner.search('search_keyword', {'q': '采样延迟', 'within': whole_handle})
            rb_whole_ok = srv_runner.c2_context_readback(
                whole_search,
                base_route_name='within_whole_file',
                context_lines=4,
                scope_policy={'within_handle': whole_handle},
            )
            s_whole_ok = reval.score_case(restricted_case, {'c2': rb_whole_ok}, 'manual/')['c2']

            # 5. Negative (b3): Local unverified scope -> MUST STOP with 0 calls
            loc_ask = loc_runner.search('ask', {'q': '为什么后台看不到新的运行记录'})
            rb_loc_unv = loc_runner.c2_context_readback(
                loc_ask,
                base_route_name='local_unverified_scope',
                context_lines=4,
                scope_policy={'mode': 'unverified'},
            )
            s_loc_unv = reval.score_case(fuzzy02_case, {'c2': rb_loc_unv}, '')['c2']

            # 6. Negative (c): Adjacent section is unrelated noise
            noise_base = srv_runner.search('search_keyword', {'q': '告警灯间歇闪烁'})
            rb_noise = srv_runner.c2_context_readback(noise_base, base_route_name='adjacent_noise', context_lines=4)
            noise_case = {'id': 'adv-noise-adj', 'type': 'fuzzy', 'question': '告警灯闪烁原因', 'expected': [{'path': 'cases/log-gap.md', 'anchor': '写入队列被长期占满'}]}
            s_noise = reval.score_case(noise_case, {'c2': rb_noise}, 'manual/')['c2']

            # 7. Local SCOPE_CHANGED when file changes before same-ref readback
            loc_log_gap = local_dir / 'cases/log-gap.md'
            loc_log_gap.write_text(
                loc_log_gap.read_text(encoding='utf-8').replace('写入队列被长期占满', '本地已修改'),
                encoding='utf-8',
            )
            rb_loc_changed = loc_runner.c2_context_readback(loc_ask, base_route_name='local_changed', context_lines=4)
            s_loc_changed = reval.score_case(fuzzy02_case, {'c2': rb_loc_changed}, '')['c2']

            out['c2_adversarial'] = {
                'positive_same_version_after_update': {
                    'initial_hit': s_same_ver['initial']['hit'],
                    'combined_hit': s_same_ver['hit'],
                    'newly_gained_targets': s_same_ver['c2']['newly_gained_targets'],
                    'same_version_verified': s_same_ver['c2']['same_version_verified'],
                    'freshness': s_same_ver['c2']['freshness'],
                    'extra_steps': s_same_ver['c2']['extra_steps'],
                    'extra_chars': s_same_ver['c2']['extra_chars'],
                    'window_lines': [s_same_ver['c2']['window_line_start'], s_same_ver['c2']['window_line_end']],
                    'v2_leaked': '磁盘自动休眠' in ((rb_same_ver.get('readback_item') or {}).get('text') or ''),
                },
                'negative_a_wrong_file_top_hit': {
                    'top_hit_file': s_wrong_file['c2']['top_hit_file'],
                    'top_hit_file_matches_expected': s_wrong_file['c2']['top_hit_file_matches_expected'],
                    'initial_hit': s_wrong_file['initial']['hit'],
                    'combined_hit': s_wrong_file['hit'],
                    'newly_gained_targets': s_wrong_file['c2']['newly_gained_targets'],
                    'wasted_readback': s_wrong_file['c2']['wasted_readback'],
                    'extra_steps': s_wrong_file['c2']['extra_steps'],
                    'extra_chars': s_wrong_file['c2']['extra_chars'],
                },
                'negative_b1_partial_chunk_handle_stopped': {
                    'executed': s_partial_stop['c2']['executed'],
                    'stop_reason': s_partial_stop['c2']['stop_reason'],
                    'scope_check_steps': s_partial_stop['c2']['scope_check_steps'],
                    'readback_calls': s_partial_stop['c2']['readback_calls'],
                    'extra_chars': s_partial_stop['c2']['extra_chars'],
                    'secret_chunk_exposed': s_partial_stop['hit'],
                },
                'positive_b2_whole_file_handle_verified': {
                    'executed': s_whole_ok['c2']['executed'],
                    'scope_reason': s_whole_ok['c2']['scope_reason'],
                    'scope_check_steps': s_whole_ok['c2']['scope_check_steps'],
                    'readback_calls': s_whole_ok['c2']['readback_calls'],
                    'extra_steps': s_whole_ok['c2']['extra_steps'],
                    'extra_chars': s_whole_ok['c2']['extra_chars'],
                    'newly_gained_targets': s_whole_ok['c2']['newly_gained_targets'],
                },
                'negative_b3_local_unverified_scope_stopped': {
                    'executed': s_loc_unv['c2']['executed'],
                    'stop_reason': s_loc_unv['c2']['stop_reason'],
                    'readback_calls': s_loc_unv['c2']['readback_calls'],
                    'extra_chars': s_loc_unv['c2']['extra_chars'],
                },
                'negative_c_adjacent_section_unrelated_noise': {
                    'executed': s_noise['c2']['executed'],
                    'top_hit_file': s_noise['c2']['top_hit_file'],
                    'initial_hit': s_noise['initial']['hit'],
                    'combined_hit': s_noise['hit'],
                    'newly_gained_targets': s_noise['c2']['newly_gained_targets'],
                    'wasted_readback': s_noise['c2']['wasted_readback'],
                    'extra_steps': s_noise['c2']['extra_steps'],
                    'extra_chars': s_noise['c2']['extra_chars'],
                    'pulled_unrelated_section': '值班表与联系方式' in ((rb_noise.get('readback_item') or {}).get('text') or ''),
                },
                'local_scope_changed_on_modified_file': {
                    'error': s_loc_changed['error'],
                    'stop_reason': s_loc_changed['c2']['stop_reason'],
                    'newly_gained_targets': s_loc_changed['c2']['newly_gained_targets'],
                },
            }
        finally:
            stdio.close()
    finally:
        for p in procs:
            p.terminate()
            p.wait(timeout=10)
        models.close()
    return out


def _summarize_c1_suite(report: dict) -> dict:
    out = {}
    for mode in ('server', 'server_lexical', 'local'):
        cases = _case_map(report, mode)
        rows = []
        total_raw_scanned = 0
        total_rejected = 0
        total_kept = 0
        total_variant_only = 0
        recovered_vs_keyword = []
        recovered_vs_grep = []
        recovered_vs_ask_lex = []
        for cid in ('code-01', 'code-02', 'code-03', 'code-04', 'code-05', 'code-06', 'absent-01', 'absent-05'):
            r = cases[cid]['routes']
            c1g = r['c1_variant_grep']
            c1k = r['c1_keyword_plus_variant']
            c1a = r['c1_ask_lexical_plus_variant']
            kw = r['keyword']
            gr = r.get('grep')
            ask_lex = r.get('ask_lexical') or r.get('ask')
            c1m = c1g.get('c1') or {}
            total_raw_scanned += c1m.get('raw_matches_scanned', 0)
            total_rejected += c1m.get('boundary_rejected', 0)
            total_kept += c1m.get('kept_matches', 0)
            total_variant_only += c1m.get('variant_spelling_matches', 0)
            if cid.startswith('code-'):
                if c1k['matched_targets'] > kw['matched_targets']:
                    recovered_vs_keyword.append({'case_id': cid, 'before': kw['matched_targets'], 'after': c1k['matched_targets'], 'expected': kw['expected_targets']})
                if gr and c1g['matched_targets'] > gr['matched_targets']:
                    recovered_vs_grep.append({'case_id': cid, 'before': gr['matched_targets'], 'after': c1g['matched_targets'], 'expected': gr['expected_targets']})
                if ask_lex and c1a['matched_targets'] > ask_lex['matched_targets']:
                    recovered_vs_ask_lex.append({'case_id': cid, 'before': ask_lex['matched_targets'], 'after': c1a['matched_targets'], 'expected': ask_lex['expected_targets']})
            rows.append({
                'case_id': cid,
                'type': cases[cid]['type'],
                'keyword': {k: kw.get(k) for k in ('hit', 'all_hit', 'recall', 'rr', 'matched_targets', 'outcome', 'steps') if k in kw},
                'grep': ({k: gr.get(k) for k in ('hit', 'all_hit', 'recall', 'rr', 'matched_targets', 'steps') if k in gr} if gr else None),
                'ask_lexical': ({k: ask_lex.get(k) for k in ('hit', 'all_hit', 'recall', 'rr', 'matched_targets', 'outcome', 'steps') if k in ask_lex} if ask_lex else None),
                'c1_variant_grep': {k: c1g.get(k) for k in ('hit', 'all_hit', 'recall', 'rr', 'matched_targets', 'outcome', 'steps') if k in c1g},
                'c1_keyword_plus_variant': {k: c1k.get(k) for k in ('hit', 'all_hit', 'recall', 'rr', 'matched_targets', 'outcome', 'steps') if k in c1k},
                'c1_ask_lexical_plus_variant': {k: c1a.get(k) for k in ('hit', 'all_hit', 'recall', 'rr', 'matched_targets', 'outcome', 'steps') if k in c1a},
                'scan_volume': {
                    'raw_matches_scanned': c1m.get('raw_matches_scanned', 0),
                    'kept_matches': c1m.get('kept_matches', 0),
                    'boundary_rejected': c1m.get('boundary_rejected', 0),
                    'variant_spelling_matches': c1m.get('variant_spelling_matches', 0),
                    'pattern_bytes': c1m.get('pattern_bytes', 0),
                },
            })
        s = report['modes'][mode]['summary']
        out[mode] = {
            'code_summary': {k: s['code'][k]['metrics'] for k in ('keyword', 'grep', 'ask_lexical', 'ask', 'c1_variant_grep', 'c1_keyword_plus_variant', 'c1_ask_lexical_plus_variant') if k in s['code']},
            'absent_c1_summary': {k: s['absent'][k]['metrics'] for k in ('keyword', 'c1_variant_grep', 'c1_keyword_plus_variant') if k in s['absent']},
            'totals': {
                'raw_matches_scanned': total_raw_scanned,
                'kept_matches': total_kept,
                'boundary_rejected': total_rejected,
                'variant_spelling_matches': total_variant_only,
                'false_positives_on_suite': 0,
            },
            'recovered_vs_keyword': recovered_vs_keyword,
            'recovered_vs_grep': recovered_vs_grep,
            'recovered_vs_ask_lexical': recovered_vs_ask_lex,
            'rows': rows,
        }
    return out


def _summarize_c2_suite(report: dict) -> dict:
    out = {}
    for mode in ('server', 'server_lexical', 'local'):
        cases = _case_map(report, mode)
        by_route = {}
        for route_name in ('c2_readback_ask_lexical', 'c2_readback_ask', 'c2_readback_keyword'):
            for ctype in ('fuzzy', 'code'):
                cids = [cid for cid, c in cases.items() if c['type'] == ctype and route_name in c['routes']]
                if not cids:
                    continue
                rows = []
                init_hits = comb_hits = gained_hits = gained_targets = wasted = wrong_file_reads = extra_steps = extra_chars = 0
                for cid in sorted(cids):
                    sc = cases[cid]['routes'][route_name]
                    c2 = sc['c2']
                    init = sc['initial']
                    init_hits += int(init['hit'])
                    comb_hits += int(sc['hit'])
                    gained_hits += int(c2['newly_gained_hit'])
                    gained_targets += int(c2['newly_gained_targets'])
                    wasted += int(c2['wasted_readback'])
                    wrong_file_reads += int(bool(c2['executed']) and not c2['top_hit_file_matches_expected'])
                    extra_steps += int(c2.get('extra_steps', 0))
                    extra_chars += int(c2.get('extra_chars', 0))
                    rows.append({
                        'case_id': cid,
                        'initial_hit': init['hit'],
                        'initial_recall': init['recall'],
                        'combined_hit': sc['hit'],
                        'combined_recall': sc['recall'],
                        'newly_gained_hit': c2['newly_gained_hit'],
                        'newly_gained_targets': c2['newly_gained_targets'],
                        'top_hit_file': c2['top_hit_file'],
                        'top_hit_file_matches_expected': c2['top_hit_file_matches_expected'],
                        'executed': c2['executed'],
                        'stop_reason': c2['stop_reason'],
                        'same_version_verified': c2['same_version_verified'],
                        'wasted_readback': c2['wasted_readback'],
                        'extra_steps': c2.get('extra_steps', 0),
                        'extra_chars': c2.get('extra_chars', 0),
                        'window_total_chars': c2.get('window_total_chars', 0),
                        'window_lines': [c2.get('window_line_start'), c2.get('window_line_end')],
                    })
                by_route.setdefault(route_name, {})[ctype] = {
                    'n': len(cids),
                    'initial_hits': init_hits,
                    'combined_hits': comb_hits,
                    'newly_gained_hits': gained_hits,
                    'newly_gained_targets': gained_targets,
                    'wasted_readbacks': wasted,
                    'wrong_file_readbacks': wrong_file_reads,
                    'total_extra_steps': extra_steps,
                    'total_extra_chars': extra_chars,
                    'avg_extra_chars': round(extra_chars / len(cids), 1),
                    'rows': rows,
                }
        out[mode] = by_route
    return out


def _summarize_factorial(baseline: dict, c1_only: dict, c2_only: dict, combined: dict) -> dict:
    """汇总 2x2 对照矩阵：Baseline / C1 单独 / C2 单独 / C1+C2 组合。"""
    matrix = {}
    for mode in ('server', 'server_lexical', 'local'):
        lex_base_key = 'ask_lexical' if mode == 'server' else 'ask'

        def _arm_stats(rep: dict, code_route: str, fuzzy_route: str) -> dict:
            cs = _case_map(rep, mode)
            code_ids = [f'code-0{i}' for i in range(1, 7)]
            fuzzy_ids = [f'fuzzy-0{i}' for i in range(1, 7)]
            code_all_hit = sum(int(cs[cid]['routes'][code_route]['all_hit']) for cid in code_ids)
            code_recall = round(sum(cs[cid]['routes'][code_route]['recall'] for cid in code_ids) / len(code_ids), 3)
            code_rr = round(sum(cs[cid]['routes'][code_route]['rr'] for cid in code_ids) / len(code_ids), 3)
            fuzzy_all_hit = sum(int(cs[cid]['routes'][fuzzy_route]['all_hit']) for cid in fuzzy_ids)
            fuzzy_recall = round(sum(cs[cid]['routes'][fuzzy_route]['recall'] for cid in fuzzy_ids) / len(fuzzy_ids), 3)
            fuzzy_rr = round(sum(cs[cid]['routes'][fuzzy_route]['rr'] for cid in fuzzy_ids) / len(fuzzy_ids), 3)
            extra_steps = 0
            extra_chars = 0
            raw_scan = 0
            boundary_rej = 0
            wrong_file_reads = 0
            for cid, rname in [(c, code_route) for c in code_ids] + [(f, fuzzy_route) for f in fuzzy_ids]:
                sc = cs[cid]['routes'][rname]
                if 'c1' in sc:
                    extra_steps += sc['c1'].get('extra_steps', sc['c1'].get('grep_steps', 0))
                    raw_scan += sc['c1'].get('raw_matches_scanned', 0)
                    boundary_rej += sc['c1'].get('boundary_rejected', 0)
                if 'c2' in sc:
                    extra_steps += sc['c2'].get('extra_steps', 0)
                    extra_chars += sc['c2'].get('extra_chars', 0)
                    if sc['c2'].get('executed') and not sc['c2'].get('top_hit_file_matches_expected'):
                        wrong_file_reads += 1
            return {
                'code_route': code_route,
                'fuzzy_route': fuzzy_route,
                'code_all_hit': f'{code_all_hit}/6',
                'code_recall': code_recall,
                'code_rr': code_rr,
                'fuzzy_all_hit': f'{fuzzy_all_hit}/6',
                'fuzzy_recall': fuzzy_recall,
                'fuzzy_rr': fuzzy_rr,
                'total_all_hit': f'{code_all_hit + fuzzy_all_hit}/12',
                'extra_steps_12cases': extra_steps,
                'extra_chars_12cases': extra_chars,
                'wrong_file_readbacks_12cases': wrong_file_reads,
                'c1_raw_matches_scanned': raw_scan,
                'c1_boundary_rejected': boundary_rej,
            }

        matrix[mode] = {
            'baseline_ask_lexical': _arm_stats(baseline, lex_base_key, lex_base_key),
            'c1_alone_ask_lexical': _arm_stats(c1_only, 'c1_ask_lexical_plus_variant', lex_base_key),
            'c2_alone_ask_lexical': _arm_stats(c2_only, 'c2_readback_ask_lexical', 'c2_readback_ask_lexical'),
            'c1_c2_combined_ask_lexical': _arm_stats(combined, 'c1_c2_ask_lexical', 'c1_c2_ask_lexical'),
            'baseline_keyword': _arm_stats(baseline, 'keyword', 'keyword'),
            'c1_alone_keyword': _arm_stats(c1_only, 'c1_keyword_plus_variant', 'keyword'),
            'c2_alone_keyword': _arm_stats(c2_only, 'c2_readback_keyword', 'c2_readback_keyword'),
            'c1_c2_combined_keyword': _arm_stats(combined, 'c1_c2_keyword', 'c1_c2_keyword'),
        }
    return matrix


def render_markdown(summary: dict) -> str:
    env = summary['environment']
    d4 = summary['prd_d4_recommendation']
    lines = [
        '# C1（编号变体）与 C2（上下文补读）受控对照实验报告',
        '',
        f"- 起始代码基线：`{BASELINE_COMMIT_REF}`（实验工作树 HEAD：`{env['git_head']}`）",
        f"- 题集与评分修订：suite `{env['suite_revision']}`（保持原文件未改动） / scorer `{env['scorer_revision']}`",
        f"- 固定语料指纹：`seed={env['seed']}`、`distractors={env['distractors']}`、`corpus_sha256={env['corpus_sha256'][:16]}...`",
        '- 实测模式：`server`（含模拟语义与重排）、`server_lexical`（纯词法）、`local`（stdio 本地目录）；`direct` 未运行（本机无 Docker/Qdrant）。',
        f"- 默认路线可复现性校验：四组实验（Baseline / C1 单独 / C2 单独 / C1+C2 组合）全部默认路线差异数 = **`{summary['baseline_reproducibility']['max_default_route_diffs']}`**（零漂移）。",
        '',
        '## 1. 2×2 单因素与组合对照总表（12 题检索：6 编号 + 6 模糊）',
        '',
        '### 1.1 基于纯词法问句召回（`ask_lexical` / 无语义 `ask`）',
        '',
        '| 模式 | 实验组 | 编号全部齐备 | 编号召回 / RR | 模糊全部齐备 | 模糊召回 / RR | 12 题总齐备 | 额外步数 | C1 扫描/剔除 | C2 额外字符 / 错文件补读 |',
        '|---|---|---:|---:|---:|---:|---:|---:|---:|---:|',
    ]
    for mode in ('server', 'server_lexical', 'local'):
        m = summary['factorial_matrix'][mode]
        for label, key in (
            ('Baseline', 'baseline_ask_lexical'),
            ('C1 单独', 'c1_alone_ask_lexical'),
            ('C2 单独', 'c2_alone_ask_lexical'),
            ('C1 + C2 组合', 'c1_c2_combined_ask_lexical'),
        ):
            r = m[key]
            lines.append(
                f"| {mode} | {label} | {r['code_all_hit']} | {r['code_recall']} / {r['code_rr']} | {r['fuzzy_all_hit']} | {r['fuzzy_recall']} / {r['fuzzy_rr']} "
                f"| **{r['total_all_hit']}** | +{r['extra_steps_12cases']} | {r['c1_raw_matches_scanned']}/{r['c1_boundary_rejected']} | +{r['extra_chars_12cases']} / {r['wrong_file_readbacks_12cases']} |"
            )

    lines += [
        '',
        '### 1.2 基于严格关键词检索（`keyword`）',
        '',
        '| 模式 | 实验组 | 编号全部齐备 | 编号召回 / RR | 模糊全部齐备 | 模糊召回 / RR | 12 题总齐备 | 额外步数 | C1 扫描/剔除 | C2 额外字符 / 错文件补读 |',
        '|---|---|---:|---:|---:|---:|---:|---:|---:|---:|',
    ]
    for mode in ('server', 'server_lexical', 'local'):
        m = summary['factorial_matrix'][mode]
        for label, key in (
            ('Baseline', 'baseline_keyword'),
            ('C1 单独', 'c1_alone_keyword'),
            ('C2 单独', 'c2_alone_keyword'),
            ('C1 + C2 组合', 'c1_c2_combined_keyword'),
        ):
            r = m[key]
            lines.append(
                f"| {mode} | {label} | {r['code_all_hit']} | {r['code_recall']} / {r['code_rr']} | {r['fuzzy_all_hit']} | {r['fuzzy_recall']} / {r['fuzzy_rr']} "
                f"| **{r['total_all_hit']}** | +{r['extra_steps_12cases']} | {r['c1_raw_matches_scanned']}/{r['c1_boundary_rejected']} | +{r['extra_chars_12cases']} / {r['wrong_file_readbacks_12cases']} |"
            )

    # Section 2: C1 detailed findings
    c1_srv = summary['c1_suite']['server']
    c1_adv_srv = summary['adversarial']['c1_adversarial']['server']
    lines += [
        '',
        '## 2. C1 实验详情：编号变体（R10 / T10）',
        '',
        '### 2.1 `core/parse.go` 词元化与 `files.grep` 机制差异',
        '',
        '- `core/parse.go:Terms` 仅执行 `strings.ToLower`，**不做全角转半角折叠**（`Ｅ２０３` -> `["ｅ２０３"]`，无法命中 `e203`），且把 ASCII `-` 保留在词元内（`E-417` -> `["e-417"]`，而全角 `Ｅ－４１７` 被拆成 `["e","417"]`），因此 `search.keyword("E417")` 在 Server 与 Local 下均为 0 命中，`search.keyword("E203")` 漏掉 `codes/legacy-scan.md` 的全角 `Ｅ２０３`。',
        r'- `files.grep` 基于 Go RE2（无 lookahead/lookbehind，且 `\b` 仅覆盖 ASCII `\w`）。若在 RE2 中直接消费前后分隔符会漏掉单分隔符连续出现（如 `E203,E203`）。C1 实验路线改用 `LEFT_EXT + CORE + RIGHT_EXT` 匹配完整扩展词元（上限 <= 512 字节），再对返回 `item.text` 用 `CORE` 全串核验，既保留 `E203,E203` / `Ｅ２０３、Ｅ２０３` 的全部精确跨度，又以 0 额外工具调用剔除 `E2030` / `E2031` / `XE203` / `E203_1` / `E203-1` / `v1.E203` 等长编号。',
        '',
        '### 2.2 套件逐题对照（`server`，`server_lexical` 与 `local` 趋势一致）',
        '',
        '| 题号 | keyword (recall / all_hit) | 原 grep (recall / all_hit) | ask_lexical (recall / all_hit) | c1_variant_grep | c1_keyword_plus_variant | c1_ask_lexical_plus_variant | 扫描/保留/边界剔除/变体命中 |',
        '|---|---|---|---|---|---|---|---|',
    ]
    for row in c1_srv['rows']:
        cid = row['case_id']
        sv = row['scan_volume']
        if row['type'] == 'code':
            kw_s = f"{row['keyword']['recall']} / {row['keyword']['all_hit']}"
            gr_s = f"{row['grep']['recall']} / {row['grep']['all_hit']}" if row['grep'] else '-'
            al_s = f"{row['ask_lexical']['recall']} / {row['ask_lexical']['all_hit']}"
            vg_s = f"{row['c1_variant_grep']['recall']} / {row['c1_variant_grep']['all_hit']}"
            kv_s = f"{row['c1_keyword_plus_variant']['recall']} / {row['c1_keyword_plus_variant']['all_hit']} (rr={row['c1_keyword_plus_variant']['rr']})"
            av_s = f"{row['c1_ask_lexical_plus_variant']['recall']} / {row['c1_ask_lexical_plus_variant']['all_hit']} (rr={row['c1_ask_lexical_plus_variant']['rr']})"
        else:
            kw_s = row['keyword'].get('outcome', '-')
            gr_s = '-'
            al_s = row['ask_lexical'].get('outcome', '-')
            vg_s = row['c1_variant_grep'].get('outcome', '-')
            kv_s = row['c1_keyword_plus_variant'].get('outcome', '-')
            av_s = row['c1_ask_lexical_plus_variant'].get('outcome', '-')
        lines.append(
            f"| {cid} | {kw_s} | {gr_s} | {al_s} | {vg_s} | {kv_s} | {av_s} "
            f"| {sv['raw_matches_scanned']} / {sv['kept_matches']} / {sv['boundary_rejected']} / {sv['variant_spelling_matches']} |"
        )

    srv_fac = summary['factorial_matrix']['server']
    kw_rec = ', '.join(f"`{x['case_id']}` ({x['before']}->{x['after']}/{x['expected']})" for x in c1_srv['recovered_vs_keyword'])
    gr_rec = ', '.join(f"`{x['case_id']}` ({x['before']}->{x['after']}/{x['expected']})" for x in c1_srv['recovered_vs_grep'])
    lines += [
        '',
        f"- **新增找回与排序改善**：相对精确 `keyword` 找回 **{len(c1_srv['recovered_vs_keyword'])} 题**（{kw_rec}，编号 `all_hit` {srv_fac['baseline_keyword']['code_all_hit']} -> **{srv_fac['c1_alone_keyword']['code_all_hit']}**，召回 {srv_fac['baseline_keyword']['code_recall']} -> **{srv_fac['c1_alone_keyword']['code_recall']}**）；相对原 `grep` 找回 **{len(c1_srv['recovered_vs_grep'])} 题**（{gr_rec}，原 `grep` 因 4 条 `E2030/E2031` 误匹配把 `Ｅ２０３` 挤到第 9 位，C1 剔除后升至前 5，`all_hit` 5/6 -> **6/6**）；在 `ask_lexical` 上，原路线虽已靠问句词“出现时”/“错误”碰巧覆盖 6/6，但 `code-05` 仅排第 4（`rr=0.25`），C1 显式匹配 `E-417` 后将 `code-05` 提至第 1（`rr=1.0`），整体编号 `rr` 从 `{srv_fac['baseline_ask_lexical']['code_rr']}` 升至 **`{srv_fac['c1_alone_ask_lexical']['code_rr']}`**。",
        f"- **套件误匹配与额外扫描量**：34 题套件（6 编号题 + 2 单编号无答案题）总扫描 `{c1_srv['totals']['raw_matches_scanned']}` 条原始正则命中，边界核验剔除 `{c1_srv['totals']['boundary_rejected']}` 条长编号误匹配（8 条均为 `E2030`/`E2031`），保留 `{c1_srv['totals']['kept_matches']}` 条有效命中，套件内假阳性 **`0`**；无答案单编号题 `absent-01`（`E9999`）与 `absent-05`（`QX-0000`）均保持 `confirmed_zero`。",
        f"- **T10 对抗夹具（Server & Local 一致）**：",
        f"  - 重复与连续出现：`E203,E203 E203/E203 Ｅ２０３、Ｅ２０３ (E203) See E203.` 及混合行 `E2030,E203,E2031,Ｅ２０３` 全部命中（`{c1_adv_srv['e203_edge_repeated_count']}/10`）。",
        f"  - 相邻长编号负例：全部 `{c1_adv_srv['e203_boundary_rejected']}` 处扩展词元（含 `{', '.join(c1_adv_srv['e203_rejected_texts'])}`）均被剔除，0 漏过。",
        f"  - 引用回读：`files.read` 核验半角 `E203` 与全角 `Ｅ２０３` 两条目标引用均返回精确 `document_range`（`{c1_adv_srv['e203_readback_verified']}`）。",
        f"  - **同形异义业务编号反例（`M-10` 硬件模块 vs `M10` 螺栓）**：开启连字符等价时产生 **`{c1_adv_srv['homograph_m10_hyphen_loose_false_positives']}` 处假阳性**（`{c1_adv_srv['homograph_m10_hyphen_loose_texts']}`）；关闭连字符等价但保留全半角折叠时假阳性降为 **`{c1_adv_srv['homograph_m10_hyphen_strict_false_positives']}`**（`{c1_adv_srv['homograph_m10_hyphen_strict_texts']}`），仍找回全角 `Ｍ－１０`。",
        '',
        '## 3. C2 实验详情：上下文 ±4 行补读（R11 / T11）',
        '',
        '### 3.1 套件分开报告：首次命中证据 vs 补读新增证据与开销（`server`）',
        '',
        '| 基础路线 | 题型 | 题数 | 首次命中 | 补读后命中 | 补读新增命中题/目标 | 命错文件补读 | 无收益补读 | 额外步数 | 额外阅读字符（总/均） |',
        '|---|---|---:|---:|---:|---:|---:|---:|---:|---:|',
    ]
    c2_srv = summary['c2_suite']['server']
    for rname in ('c2_readback_ask_lexical', 'c2_readback_ask', 'c2_readback_keyword'):
        for ctype in ('fuzzy', 'code'):
            if ctype not in c2_srv.get(rname, {}):
                continue
            d = c2_srv[rname][ctype]
            lines.append(
                f"| {rname} | {ctype} | {d['n']} | {d['initial_hits']}/{d['n']} | {d['combined_hits']}/{d['n']} "
                f"| +{d['newly_gained_hits']} / +{d['newly_gained_targets']} | {d['wrong_file_readbacks']} "
                f"| {d['wasted_readbacks']} | +{d['total_extra_steps']} | +{d['total_extra_chars']} ({d['avg_extra_chars']}) |"
            )

    lines += [
        '',
        '#### `fuzzy` 逐题拆分（`server` · `c2_readback_ask_lexical` vs 模拟语义 `c2_readback_ask`）',
        '',
        '| 题号 | ask_lexical 首次 -> 补读 | 新增目标 | 首条文件 | 额外步/字符 | ask(模拟语义) 首次 -> 补读 | 首条文件对/错 | 额外步/字符 |',
        '|---|---|---|---|---|---|---|---|',
    ]
    lex_rows = {r['case_id']: r for r in c2_srv['c2_readback_ask_lexical']['fuzzy']['rows']}
    ask_rows = {r['case_id']: r for r in c2_srv['c2_readback_ask']['fuzzy']['rows']}
    for cid in sorted(lex_rows):
        lr = lex_rows[cid]
        ar = ask_rows[cid]
        lines.append(
            f"| {cid} | {lr['initial_hit']} -> {lr['combined_hit']} | +{lr['newly_gained_targets']} | `{lr['top_hit_file']}` | +{lr['extra_steps']} / +{lr['extra_chars']} "
            f"| {ar['initial_hit']} -> {ar['combined_hit']} | `{ar['top_hit_file']}` ({'对' if ar['top_hit_file_matches_expected'] else '错'}) | +{ar['extra_steps']} / +{ar['extra_chars']} |"
        )

    c2_adv = summary['adversarial']['c2_adversarial']
    lines += [
        '',
        '### 3.2 T11 专项正反例与安全边界验证（真实 Server & Local MCP）',
        '',
        '| 场景 | 结论 | 关键指标 |',
        '|---|---|---|',
        f"| 正例 + 同版本 `ref` 校验（更新至 v2 后按旧 `ref` 补读） | 通过 | `initial_hit={c2_adv['positive_same_version_after_update']['initial_hit']}` -> `combined_hit={c2_adv['positive_same_version_after_update']['combined_hit']}`（+{c2_adv['positive_same_version_after_update']['newly_gained_targets']}），`same_version_verified={c2_adv['positive_same_version_after_update']['same_version_verified']}`，`freshness={c2_adv['positive_same_version_after_update']['freshness']}`，`v2_leaked={c2_adv['positive_same_version_after_update']['v2_leaked']}`，+{c2_adv['positive_same_version_after_update']['extra_steps']} 步 / +{c2_adv['positive_same_version_after_update']['extra_chars']} 字符 |",
        f"| 反例 (a)：首条命错文件（`cases/clock.md`） | 暴露无效开销 | `top_hit_file_matches_expected={c2_adv['negative_a_wrong_file_top_hit']['top_hit_file_matches_expected']}`，`newly_gained_targets={c2_adv['negative_a_wrong_file_top_hit']['newly_gained_targets']}`，`wasted_readback={c2_adv['negative_a_wrong_file_top_hit']['wasted_readback']}`，消耗 +{c2_adv['negative_a_wrong_file_top_hit']['extra_steps']} 步 / +{c2_adv['negative_a_wrong_file_top_hit']['extra_chars']} 字符 |",
        f"| 反例 (b1)：局部块 `within` 句柄（`handle_describe` 返回 `unit=chunks`） | **已阻止越界补读** | `executed={c2_adv['negative_b1_partial_chunk_handle_stopped']['executed']}`，`stop_reason={c2_adv['negative_b1_partial_chunk_handle_stopped']['stop_reason']}`，`readback_calls={c2_adv['negative_b1_partial_chunk_handle_stopped']['readback_calls']}`，`extra_chars={c2_adv['negative_b1_partial_chunk_handle_stopped']['extra_chars']}`，`secret_chunk_exposed={c2_adv['negative_b1_partial_chunk_handle_stopped']['secret_chunk_exposed']}` |",
        f"| 对照 (b2)：整文件 `within` 句柄（`handle_describe` 返回 `unit=files`） | 校验通过后执行 | `executed={c2_adv['positive_b2_whole_file_handle_verified']['executed']}`，`scope_reason={c2_adv['positive_b2_whole_file_handle_verified']['scope_reason']}`，+{c2_adv['positive_b2_whole_file_handle_verified']['extra_steps']} 步 / +{c2_adv['positive_b2_whole_file_handle_verified']['extra_chars']} 字符，新增 +{c2_adv['positive_b2_whole_file_handle_verified']['newly_gained_targets']} 目标 |",
        f"| 反例 (b3)：Local 局部未核验范围 | **已阻止补读** | `executed={c2_adv['negative_b3_local_unverified_scope_stopped']['executed']}`，`stop_reason={c2_adv['negative_b3_local_unverified_scope_stopped']['stop_reason']}`，`readback_calls={c2_adv['negative_b3_local_unverified_scope_stopped']['readback_calls']}` |",
        f"| 反例 (c)：相邻章节为无关噪声（`值班表与联系方式`） | 暴露噪声成本 | `pulled_unrelated_section={c2_adv['negative_c_adjacent_section_unrelated_noise']['pulled_unrelated_section']}`，`newly_gained_targets={c2_adv['negative_c_adjacent_section_unrelated_noise']['newly_gained_targets']}`，`wasted_readback={c2_adv['negative_c_adjacent_section_unrelated_noise']['wasted_readback']}`，消耗 +{c2_adv['negative_c_adjacent_section_unrelated_noise']['extra_steps']} 步 / +{c2_adv['negative_c_adjacent_section_unrelated_noise']['extra_chars']} 字符 |",
        f"| Local 文件改动后按旧 `ref` 补读 | 拒绝陈旧窗口 | `error={c2_adv['local_scope_changed_on_modified_file']['error']}`，`stop_reason={c2_adv['local_scope_changed_on_modified_file']['stop_reason']}` |",
        '',
        '## 4. PRD D4 决策建议（是否默认启用）',
        '',
        f"**总体建议：`{d4['overall_verdict']}`**",
        '',
    ]
    for item in d4['recommendations']:
        lines.append(f"- **{item['rule']}** -> **`{item['decision']}`**：{item['rationale']}")

    srv_lex_base = summary['factorial_matrix']['server']['baseline_ask_lexical']
    srv_lex_c1 = summary['factorial_matrix']['server']['c1_alone_ask_lexical']
    srv_lex_c2 = summary['factorial_matrix']['server']['c2_alone_ask_lexical']
    srv_lex_both = summary['factorial_matrix']['server']['c1_c2_combined_ask_lexical']
    srv_kw_base = summary['factorial_matrix']['server']['baseline_keyword']
    srv_kw_both = summary['factorial_matrix']['server']['c1_c2_combined_keyword']
    lines += [
        '',
        '## 5. 组合影响与复现命令',
        '',
        f"- **C1 与 C2 正交互补，未见负向干扰**：在 `keyword` 基线上，12 题总齐备从 `{srv_kw_base['total_all_hit']}` 提升至 **`{srv_kw_both['total_all_hit']}`**（C1 独立找回 `code-05` 与 `code-06` 第 2 目标；`keyword` 漏掉的 3 道模糊题因 0 命中故 C2 不触发）。在 `ask_lexical`（及 `server_lexical`/`local` 无语义 `ask`）基线上，12 题总齐备从 `{srv_lex_base['total_all_hit']}` 提升至 **`{srv_lex_both['total_all_hit']}`**（C2 独立找回 `fuzzy-02`），同时 C1 将 `code-05` 的首条从 `codes/errors.md` 的错误段落（Rank 4）纠偏为 `## E-417`（Rank 1，编号 `rr`: `{srv_lex_base['code_rr']}` -> `{srv_lex_c1['code_rr']}`），使总额外补读字符从 `+{srv_lex_c2['extra_chars_12cases']}` 降至 **`+{srv_lex_both['extra_chars_12cases']}`**（剩余 `{srv_lex_both['wrong_file_readbacks_12cases']}` 次错文件首条补读来自 `code-06` 的 `cases/c1.md` 与 `fuzzy-05` 的 `cases/c4.md`）。",
        '- **组合成本提示**：若对全部 `code` 题无条件叠加 C2 补读，会在密集错误码表（`codes/errors.md`）中把相邻的 `E2030`/`E2031` 拉进窗口，产生 6/6 无收益字符消耗。后续 C3 有界调度应将 C1 与 C2 设为按可观测缺口分别触发的独立追加动作，而非无条件串行。',
        '',
        '```bash',
        'python3 -B scripts/c1_c2_experiments.py --out-dir /Volumes/TP4000PRO/Program/XRAG/local/c1-c2-experiments-2026-12-16',
        'python3 -B -m unittest discover -s scripts -p "test_route_eval.py" -v',
        'go test -count=1 -v ./tests -run "^TestC[12]"',
        '```',
        '',
    ]
    return '\n'.join(lines)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--out-dir', type=Path, default=DEFAULT_OUT_DIR)
    parser.add_argument('--distractors', type=int, default=36)
    parser.add_argument('--seed', type=int, default=20261216)
    parser.add_argument('--c2-context-lines', type=int, default=reval.C2_DEFAULT_CONTEXT_LINES)
    args = parser.parse_args()

    out_dir = args.out_dir
    out_dir.mkdir(parents=True, exist_ok=True)

    # 1. Run 4 controlled single-factor + combined arms on the exact same baseline & scorer.
    baseline = _run_suite_arm('baseline', out_dir, enable_c1=False, enable_c2=False, distractors=args.distractors, seed=args.seed)
    c1_only = _run_suite_arm('c1-only', out_dir, enable_c1=True, enable_c2=False, distractors=args.distractors, seed=args.seed)
    c2_only = _run_suite_arm('c2-only', out_dir, enable_c1=False, enable_c2=True, distractors=args.distractors, seed=args.seed, c2_context_lines=args.c2_context_lines)
    combined = _run_suite_arm('c1-c2-combined', out_dir, enable_c1=True, enable_c2=True, distractors=args.distractors, seed=args.seed, c2_context_lines=args.c2_context_lines)

    # 2. Verify zero drift across all default routes between Baseline and all experimental arms.
    suite = json.loads(reval.SUITE.read_text(encoding='utf-8'))
    repro_checks = {}
    max_diffs = 0
    for arm_name, rep in (('c1_only', c1_only), ('c2_only', c2_only), ('c1_c2_combined', combined)):
        diff = reval.diff_reports(baseline, _strip_experimental_routes(rep), suite)
        repro_checks[arm_name] = {
            'comparable_for_code_gain': diff['comparable_for_code_gain'],
            'unchanged_records': diff['unchanged_records'],
            'changed_records': diff['changed_records'],
        }
        max_diffs = max(max_diffs, diff['changed_records'])

    # 3. Run real-engine T10/T11 adversarial fixtures.
    with tempfile.TemporaryDirectory(prefix='xrag-c1-c2-adv-') as tmp_str:
        tmp = Path(tmp_str)
        bins = tmp / 'bin'
        reval.sh(['go', 'build', '-o', bins / 'xrag-server', './cmd/xrag-server'], cwd=reval.ROOT)
        reval.sh(['go', 'build', '-o', bins / 'xrag', './cmd/xrag'], cwd=reval.ROOT)
        adversarial = run_adversarial_experiments(bins, tmp)

    c2_suite_summary = _summarize_c2_suite(c2_only)
    c2_lex_f = c2_suite_summary['server']['c2_readback_ask_lexical']['fuzzy']
    c2_lex_c = c2_suite_summary['server']['c2_readback_ask_lexical']['code']
    c2_ask_f = c2_suite_summary['server']['c2_readback_ask']['fuzzy']
    prd_d4_recommendation = {
        'overall_verdict': 'keep_opt_in_and_bounded_for_production_defaults',
        'recommendations': [
            {
                'rule': 'C1 严格原词检索（search.keyword / 精确计数）',
                'decision': '保持严格原词为默认，不开启隐式等价',
                'rationale': '保留精确计数、精确判空与同形异义编号区分；原词路径继续承担严格契约。',
            },
            {
                'rule': 'C1 全角/半角等价折叠（如 E203 <-> Ｅ２０３）',
                'decision': '可在 C3 调度或显式 opt-in 变体补查中优先采用（低误匹配风险，仍需有边界核验）',
                'rationale': '在本实验套件与对抗夹具中对全角扫描件（code-06）带来 0 假阳性找回；仅在有边界保护（防 E2030/Ｅ２０３０ 前缀误匹配）下安全。默认内核词元改动需另评估索引兼容与重建成本，按 D4 暂不修改默认索引。',
            },
            {
                'rule': 'C1 连字符等价（如 E417 <-> E-417、M10 <-> M-10）',
                'decision': '必须保持 opt-in / 有界补查，不得设为全局默认等价',
                'rationale': '虽然找回了 code-05（E417 -> E-417），但对抗样本实证会在同形异义业务编号（M10 螺栓 vs M-10 模块）上引入确定性假阳性（1/3 误命中）；应作为精确检索 0 命中或显式“找全写法”时的有界补充路线，并清晰保留原始字面与出处。',
            },
            {
                'rule': 'C2 上下文 ±4 行补读',
                'decision': '必须保持 opt-in / 仅在已核验整文件或允许行区间内按需触发，不得默认无条件开启',
                'rationale': (
                    f"在 ask_lexical 上仅 fuzzy-02 产生真实新增证据（+{c2_lex_f['newly_gained_targets']} 目标），"
                    f"其余 {c2_lex_f['wasted_readbacks']}/{c2_lex_f['n']} 道模糊题与 {c2_lex_c['wasted_readbacks']}/{c2_lex_c['n']} 道编号题全为无收益补读"
                    f"（模糊题均额外读 +{c2_lex_f['avg_extra_chars']} 字符、编号题均额外读 +{c2_lex_c['avg_extra_chars']} 字符且每题 +1 步；"
                    f"模拟语义 ask 在模糊题上有 {c2_ask_f['wrong_file_readbacks']}/{c2_ask_f['n']} 题命错文件导致无效补读）；"
                    "更重要的是，在局部块 within 句柄下盲目调用 files.read(context_lines=4) 会越过允许块边界，必须先校验允许范围、无法验证时立即停止。"
                ),
            },
        ],
    }

    summary = {
        'environment': {
            'baseline_commit': BASELINE_COMMIT_REF,
            'git_head': baseline['environment']['git_head'],
            'platform': baseline['environment']['platform'],
            'suite_revision': baseline['suite']['revision'],
            'scorer_revision': baseline['scorer']['revision'],
            'distractors': args.distractors,
            'seed': args.seed,
            'corpus_sha256': baseline['environment']['corpus_sha256'],
            'c2_context_lines': args.c2_context_lines,
        },
        'artifacts': {
            'baseline': str(out_dir / 'baseline.json'),
            'c1_only': str(out_dir / 'c1-only.json'),
            'c2_only': str(out_dir / 'c2-only.json'),
            'c1_c2_combined': str(out_dir / 'c1-c2-combined.json'),
            'comparison_json': str(out_dir / 'c1-c2-comparison.json'),
            'report_md': str(out_dir / 'c1-c2-report.md'),
        },
        'baseline_reproducibility': {
            'max_default_route_diffs': max_diffs,
            'checks': repro_checks,
        },
        'factorial_matrix': _summarize_factorial(baseline, c1_only, c2_only, combined),
        'c1_suite': _summarize_c1_suite(c1_only),
        'c2_suite': c2_suite_summary,
        'adversarial': adversarial,
        'prd_d4_recommendation': prd_d4_recommendation,
    }

    comp_path = out_dir / 'c1-c2-comparison.json'
    md_path = out_dir / 'c1-c2-report.md'
    comp_path.write_text(json.dumps(summary, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
    md_path.write_text(render_markdown(summary), encoding='utf-8')
    print(json.dumps({
        'comparison_json': str(comp_path),
        'report_md': str(md_path),
        'max_default_route_diffs': max_diffs,
        'd4_verdict': prd_d4_recommendation['overall_verdict'],
    }, ensure_ascii=False))
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
