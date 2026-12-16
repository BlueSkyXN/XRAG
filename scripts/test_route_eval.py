"""route_eval 的题集完整性、路径归因、统计单位、翻页集合与汇总判分检查；不构建、不启动服务。"""
import json
import re
import unittest

import route_eval as r

SUITE = json.loads(r.SUITE.read_text(encoding='utf-8'))
BY_ID = {c['id']: c for c in SUITE['cases']}


def body(path: str) -> str:
    text = (r.DOCS / path).read_text(encoding='utf-8')
    return text.split('---', 2)[2] if text.startswith('---') else text


def sections(path: str) -> list[str]:
    return re.split(r'\n(?=#{1,3} )', body(path).strip())


def exact_total(value: int, unit: str, scope: str = 'corpus') -> dict:
    return {'value': value, 'unit': unit, 'accuracy': 'exact', 'calculation_complete': True, 'scope': scope}


class SuiteTest(unittest.TestCase):
    def test_anchors_and_answer_files_exist(self):
        for case in SUITE['cases']:
            for e in case.get('expected', []):
                self.assertIn(e['anchor'], body(e['path']), case['id'])
                self.assertGreater(r.anchor_line(e), 0)
            for f in case.get('answer_files', []):
                self.assertTrue((r.DOCS / f).is_file(), f)

    def test_count_answers_follow_from_the_corpus(self):
        token = re.compile(r'CTR-77(?![0-9])')
        files = [p.relative_to(r.DOCS).as_posix() for p in r.DOCS.rglob('*.md')]
        want = {c['id']: c['expected_count'] for c in SUITE['cases'] if c['type'] == 'count'}
        self.assertEqual(want['count-01']['value'], sum(1 for f in files if token.search(body(f))))
        self.assertEqual(want['count-02']['value'], sum(1 for f in files for s in sections(f) if token.search(s)))
        vsu = [f for f in files if re.search(r'^products: \[.*\bVSU\b.*\]$', (r.DOCS / f).read_text(encoding='utf-8'), re.M)]
        self.assertEqual(want['count-03']['value'], len(vsu))
        self.assertEqual(want['count-04']['value'], sum(1 for f in files if 'QX-0000' in body(f)))

    def test_distractors_are_reproducible_and_answer_free(self):
        a = r.distractors(36, 7, SUITE['forbidden_in_distractors'])
        self.assertEqual(a, r.distractors(36, 7, SUITE['forbidden_in_distractors']))
        for text in a.values():
            for marker in SUITE['forbidden_in_distractors']:
                self.assertNotIn(marker, text)
        with self.assertRaises(ValueError):
            r.distractors(36, 7, ['记录'])

    def test_version_change_applies_once(self):
        change = SUITE['version_change']
        self.assertEqual(1, (r.DOCS / change['path']).read_text(encoding='utf-8').count(change['from']))

    def test_historical_suite_preserved_and_scorer_revision_documented(self):
        self.assertEqual('2026-12-16.2', SUITE['revision'])
        meta = r.scorer_metadata(SUITE['revision'])
        self.assertNotEqual(meta['revision'], meta['base_suite_revision'])
        self.assertEqual('2026-12-16.2', meta['base_suite_revision'])
        for cid in ('relation-05', 'count-04', 'code-06', 'condition-01'):
            self.assertIn(cid, meta['affected_cases'])
        for cid in meta['affected_cases']:
            self.assertIn(cid, BY_ID, f'unknown affected case id: {cid}')
        for cid, ov in r.RUBRIC_OVERRIDES.items():
            self.assertIn(cid, BY_ID)
            for key in ('last_edge_files', 'path_files'):
                for f in ov.get(key, []):
                    self.assertTrue((r.DOCS / f).is_file(), f)
            for hop in ov.get('hop_files', []):
                for f in hop['files']:
                    self.assertTrue((r.DOCS / f).is_file(), f)


class RetrievalScoringTest(unittest.TestCase):
    exp = [{'path': 'codes/errors.md', 'anchor': 'E203 表示日志写入队列已满'}]

    def test_retrieval_scores_rank_and_prefix(self):
        items = [{'path': 'manual/x.md', 'text': 'E203'}, {'path': 'manual/codes/errors.md', 'text': 'E203 表示日志写入队列已满，新的记录'}]
        got = r.retrieval_scores(items, self.exp, 'manual/')
        self.assertEqual({
            'hit': True, 'all_hit': True, 'recall': 1.0, 'rr': 0.5,
            'file_hit': True, 'file_recall': 1.0, 'matched_targets': 1, 'expected_targets': 1,
        }, got)
        self.assertFalse(r.retrieval_scores(items, self.exp, '')['hit'])
        wrong_section = [{'path': 'codes/errors.md', 'text': 'E2030 表示远程采集服务握手失败'}]
        self.assertEqual({
            'hit': False, 'all_hit': False, 'recall': 0.0, 'rr': 0.0,
            'file_hit': True, 'file_recall': 1.0, 'matched_targets': 0, 'expected_targets': 1,
        }, r.retrieval_scores(wrong_section, self.exp, ''))

    def test_code06_multi_target_recall_and_all_hit(self):
        case = BY_ID['code-06']
        t1 = {'path': 'manual/codes/errors.md', 'text': 'E203 表示日志写入队列已满，新的记录会被丢弃。'}
        t2 = {'path': 'manual/codes/legacy-scan.md', 'text': '扫描件把错误码写成全角字符：Ｅ２０３ 出现时表示缓冲区已满'}
        noise = {'path': 'manual/notes/note-000.md', 'text': '普通干扰'}

        # 正例：两个目标均在前 K=5 内 -> recall=1.0 且 all_hit=True
        both = r.retrieval_scores([noise, t1, t2], case['expected'], 'manual/', k=5)
        self.assertEqual((True, True, 1.0, 0.5, 2, 2), (both['hit'], both['all_hit'], both['recall'], both['rr'], both['matched_targets'], both['expected_targets']))

        # 正/反例：只命中一个目标（含同一目标重复命中）-> hit=True 但 recall=0.5 且 all_hit=False
        one_dup = r.retrieval_scores([t1, t1], case['expected'], 'manual/', k=5)
        self.assertEqual((True, False, 0.5, 1.0, True, 0.5), (one_dup['hit'], one_dup['all_hit'], one_dup['recall'], one_dup['rr'], one_dup['file_hit'], one_dup['file_recall']))

        # 反例：第二个目标落在第 9 位（模拟 code-06 原 grep 前 5 外）-> k=5 时 recall=0.5 且 all_hit=False
        outside_k = r.retrieval_scores([noise, noise, t1, noise, noise, noise, noise, noise, t2], case['expected'], 'manual/', k=5)
        self.assertEqual((True, False, 0.5), (outside_k['hit'], outside_k['all_hit'], outside_k['recall']))
        self.assertAlmostEqual(1 / 3, outside_k['rr'])

    def test_grep_matches_by_line_and_char_span(self):
        span = r.anchor_span(self.exp[0])
        # 正例：精确行号 + 字符跨度落在锚点内
        exact_hit = {
            'path': 'codes/errors.md', 'kind': 'match', 'text': 'E203',
            'line_start': span['line_start'], 'line_end': span['line_start'],
            'char_start': span['char_start'], 'char_end': span['char_start'] + 4,
        }
        self.assertTrue(r.item_matches(exact_hit, self.exp[0], ''))
        # 兼容无 char_start/char_end 的精简夹具
        self.assertTrue(r.item_matches({'path': 'codes/errors.md', 'kind': 'match', 'text': 'E203', 'line_start': span['line_start']}, self.exp[0], ''))
        # 反例：错行
        self.assertFalse(r.item_matches({**exact_hit, 'line_start': span['line_start'] + 3, 'line_end': span['line_start'] + 3}, self.exp[0], ''))
        # 反例：同行但匹配跨度落在锚点外（line 10: "E2030 表示远程采集服务握手失败，和 E203 无关。" 的尾部 "E203"）
        code02_exp = BY_ID['code-02']['expected'][0]
        span02 = r.anchor_span(code02_exp)
        tail_idx = span02['body'].index('和 E203 无关') + 2
        outside_anchor_same_line = {
            'path': 'codes/errors.md', 'kind': 'match', 'text': 'E203',
            'line_start': span02['line_start'], 'line_end': span02['line_start'],
            'char_start': tail_idx, 'char_end': tail_idx + 4,
        }
        self.assertFalse(r.item_matches(outside_anchor_same_line, code02_exp, ''))
        # 反例：字符跨度与实际文本不符
        self.assertFalse(r.item_matches({**exact_hit, 'text': 'XXXX'}, self.exp[0], ''))


class RelationScoringTest(unittest.TestCase):
    def test_relation05_final_entity_and_full_path_provenance_positive(self):
        case = BY_ID['relation-05']
        g = case['plan']['graph']
        items = [
            {'from': '网关G2', 'to': '站点S2', 'relation': '部署于', 'support_refs': ['ref_sites']},
            {'from': '网关G2', 'to': '组件B', 'relation': '使用', 'support_refs': ['ref_topo']},
            # 干扰一跳边不应混入实体或路径出处
            {'from': '站点S2', 'to': '运维组A', 'relation': '负责', 'support_refs': ['ref_other']},
        ]
        traced = r.trace_graph_items(g, items)
        self.assertEqual(['组件B'], traced['entities'])
        self.assertEqual(['ref_sites', 'ref_topo'], traced['all_refs'])
        self.assertEqual(['ref_topo'], traced['last_edge_refs'])

        resolved = r.resolve_graph_provenance(
            traced,
            {'ref_sites': 'manual/graph/sites.md', 'ref_topo': 'manual/graph/topology.md', 'ref_other': 'manual/other.md'},
            'manual/',
        )
        self.assertEqual(['组件B'], resolved['entities'])
        self.assertEqual(['graph/topology.md'], resolved['last_edge_evidence'])
        self.assertEqual(['graph/sites.md', 'graph/topology.md'], resolved['path_evidence'])
        self.assertEqual([
            {'hop': 1, 'relations': ['部署于'], 'evidence': ['graph/sites.md']},
            {'hop': 2, 'relations': ['使用'], 'evidence': ['graph/topology.md']},
        ], resolved['hop_evidence'])

        scored = r.score_case(case, {'graph': {**resolved, 'steps': 3, 'ms': 4.0, 'model_calls': 0, 'error': None}}, 'manual/')['graph']
        self.assertTrue(scored['exact'])
        self.assertEqual(1.0, scored['precision'])
        self.assertEqual(1.0, scored['recall'])
        self.assertTrue(scored['last_edge_evidence']['exact'])
        self.assertTrue(scored['evidence']['exact'])
        self.assertTrue(scored['hops_exact'])

    def test_relation05_negative_leaked_missing_or_disconnected_provenance(self):
        case = BY_ID['relation-05']
        g = case['plan']['graph']
        ref_map = {'ref_sites': 'manual/graph/sites.md', 'ref_topo': 'manual/graph/topology.md'}

        # 反例 1：第二跳边错误混入第一跳出处（模拟 PR #17 前缺陷）-> 末边与第 2 跳均精确率 0.5
        leaked_items = [
            {'from': '网关G2', 'to': '站点S2', 'relation': '部署于', 'support_refs': ['ref_sites']},
            {'from': '网关G2', 'to': '组件B', 'relation': '使用', 'support_refs': ['ref_sites', 'ref_topo']},
        ]
        leaked = r.resolve_graph_provenance(r.trace_graph_items(g, leaked_items), ref_map, 'manual/')
        s_leaked = r.score_case(case, {'graph': {**leaked, 'steps': 3, 'ms': 1.0, 'model_calls': 0}}, 'manual/')['graph']
        self.assertTrue(s_leaked['exact'])
        self.assertEqual(0.5, s_leaked['last_edge_evidence']['precision'])
        self.assertFalse(s_leaked['last_edge_evidence']['exact'])
        self.assertFalse(s_leaked['hops_exact'])
        self.assertTrue(s_leaked['evidence']['exact'])

        # 反例 2：缺失第一跳出处 -> 末边准确，但完整路径与第 1 跳均失败
        missing_hop1 = [
            {'from': '网关G2', 'to': '站点S2', 'relation': '部署于', 'support_refs': []},
            {'from': '网关G2', 'to': '组件B', 'relation': '使用', 'support_refs': ['ref_topo']},
        ]
        res_m1 = r.resolve_graph_provenance(r.trace_graph_items(g, missing_hop1), ref_map, 'manual/')
        s_m1 = r.score_case(case, {'graph': {**res_m1, 'steps': 2, 'ms': 1.0, 'model_calls': 0}}, 'manual/')['graph']
        self.assertTrue(s_m1['last_edge_evidence']['exact'])
        self.assertEqual(0.5, s_m1['evidence']['recall'])
        self.assertFalse(s_m1['evidence']['exact'])
        self.assertFalse(s_m1['hops_exact'])
        self.assertEqual(0.0, s_m1['hop_evidence'][0]['recall'])

        # 反例 3：第一跳边缺失导致断链 -> 无法从站点S2走到组件B
        disconnected = [{'from': '网关G2', 'to': '组件B', 'relation': '使用', 'support_refs': ['ref_topo']}]
        res_dc = r.resolve_graph_provenance(r.trace_graph_items(g, disconnected), ref_map, 'manual/')
        self.assertEqual([], res_dc['entities'])
        s_dc = r.score_case(case, {'graph': {**res_dc, 'steps': 1, 'ms': 1.0, 'model_calls': 0}}, 'manual/')['graph']
        self.assertFalse(s_dc['exact'])
        self.assertEqual(0.0, s_dc['recall'])

        # 反例 4：文本路线只找到 topology.md 而未找到 sites.md -> 完整路径出处召回仅为 0.5
        text_only_topo = {'items': [{'path': 'manual/graph/topology.md', 'text': '网关G2 使用 组件B'}], 'steps': 1, 'ms': 1.0, 'model_calls': 0}
        s_text = r.score_case(case, {'ask_lexical': text_only_topo}, 'manual/')['ask_lexical']
        self.assertEqual(0.5, s_text['evidence']['recall'])

    def test_relation_single_hop_and_graph_path(self):
        # relation-01 (direction=in, hops=1)
        g1 = BY_ID['relation-01']['plan']['graph']
        items1 = [
            {'from': '网关G1', 'to': '组件B', 'relation': '使用', 'support_refs': ['r1']},
            {'from': '网关G2', 'to': '组件B', 'relation': '使用', 'support_refs': ['r1']},
        ]
        res1 = r.resolve_graph_provenance(r.trace_graph_items(g1, items1), {'r1': 'manual/graph/topology.md'}, 'manual/')
        self.assertEqual(['网关G1', '网关G2'], res1['entities'])
        self.assertEqual(['graph/topology.md'], res1['path_evidence'])

        # relation-04 (graph_path, 2 hops)
        c4 = BY_ID['relation-04']
        items4 = [{
            'kind': 'path',
            'edges': [
                {'from': '网关G1', 'to': '组件B', 'relation': '使用', 'path': 'manual/graph/topology.md'},
                {'from': '组件B', 'to': '固件F3', 'relation': '依赖', 'path': 'manual/graph/topology.md'},
            ],
            'support_refs': ['r1'],
        }]
        res4 = r.resolve_graph_provenance(r.trace_graph_items(c4['plan']['graph'], items4), {'r1': 'manual/graph/topology.md'}, 'manual/')
        s4 = r.score_case(c4, {'graph': {**res4, 'steps': 2, 'ms': 1.0, 'model_calls': 0}}, 'manual/')['graph']
        self.assertTrue(s4['exact'])
        self.assertTrue(s4['evidence']['exact'])
        self.assertTrue(s4['last_edge_evidence']['exact'])
        self.assertTrue(s4['hops_exact'])


class CountScoringTest(unittest.TestCase):
    def test_count04_zero_value_strict_unit_positive_and_negative(self):
        case = BY_ID['count-04']  # expected_count = {unit: "files", value: 0}

        # 反例：0 chunks 不能被判成 0 files 正确（修复原 want['value'] == 0 豁免漏洞）
        kw_zero_chunks = {'answer': 0, 'unit': 'chunks', 'total': exact_total(0, 'chunks'), 'coverage': {'execution_partial': False}}
        s_chunks = r.score_case(case, {'keyword_total': kw_zero_chunks}, '')['keyword_total']
        self.assertTrue(s_chunks['value_ok'])
        self.assertFalse(s_chunks['unit_ok'])
        self.assertFalse(s_chunks['count_ok'])

        # 正例：精确、完整、非部分执行的 0 chunks 显式换算为 0 files -> count_ok=True
        k2_exact_zero = {'body': {'handle': '', 'total': exact_total(0, 'chunks'), 'coverage': {'execution_partial': False}}}
        derived = r.derive_count_then_tree(k2_exact_zero, None)
        self.assertEqual((0, 'files', 'zero_chunks'), (derived['answer'], derived['unit'], derived['total']['derived_from']))
        s_ok = r.score_case(case, {'keyword_then_tree': derived}, '')['keyword_then_tree']
        self.assertTrue(s_ok['count_ok'])

        # 反例：非精确或部分执行的 0 chunks 不得推导出 0 files
        for bad_body in (
            {'handle': '', 'total': {'value': 0, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'corpus'}, 'coverage': {}},
            {'handle': '', 'total': exact_total(0, 'chunks'), 'coverage': {'execution_partial': True}},
        ):
            bad_derived = r.derive_count_then_tree({'body': bad_body}, None)
            self.assertIsNone(bad_derived['answer'])
            self.assertFalse(r.score_case(case, {'keyword_then_tree': bad_derived}, '')['keyword_then_tree']['count_ok'])

        # 反例：数值和单位对但 scope=candidate / accuracy=approximate / execution_partial=True / 有 error -> 均不得通过
        for bad_route in (
            {'answer': 0, 'unit': 'files', 'total': exact_total(0, 'files', scope='candidate'), 'coverage': {}},
            {'answer': 0, 'unit': 'files', 'total': {'value': 0, 'unit': 'files', 'accuracy': 'approximate', 'calculation_complete': True, 'scope': 'corpus'}, 'coverage': {}},
            {'answer': 0, 'unit': 'files', 'total': exact_total(0, 'files'), 'coverage': {'execution_partial': True}},
            {'answer': 0, 'unit': 'files', 'total': exact_total(0, 'files'), 'coverage': {}, 'error': 'INCOMPLETE_RESULT'},
        ):
            self.assertFalse(r.score_case(case, {'r': bad_route}, '')['r']['count_ok'])

    def test_count_nonzero_unit_matches(self):
        c1 = BY_ID['count-01']  # 3 files
        ok = {'answer': 3, 'unit': 'files', 'total': exact_total(3, 'files'), 'coverage': {'execution_partial': False}}
        bad_unit = {'answer': 3, 'unit': 'chunks', 'total': exact_total(3, 'chunks'), 'coverage': {'execution_partial': False}}
        self.assertTrue(r.score_case(c1, {'t': ok}, '')['t']['count_ok'])
        self.assertFalse(r.score_case(c1, {'t': bad_unit}, '')['t']['count_ok'])


class ConditionSetScoringTest(unittest.TestCase):
    def test_set_scores_basic_and_next_page(self):
        self.assertEqual({'intersection': 1, 'precision': 0.5, 'recall': 1.0, 'exact': False}, r.set_scores({'a', 'b'}, {'a'}))
        self.assertEqual({'intersection': 0, 'precision': 1.0, 'recall': 1.0, 'exact': True}, r.set_scores(set(), set()))
        self.assertEqual({'intersection': 1, 'precision': 1.0, 'recall': 1.0, 'exact': False}, r.set_scores({'a'}, {'a'}, has_next_page=True))

    def test_condition_next_page_truncated_and_complete(self):
        case = BY_ID['condition-01']  # answer_files = ['cases/c1.md']
        item = [{'path': 'manual/cases/c1.md', 'text': 'VSU 2025 done'}]

        # 正例：无下一页、未截断、缓存完整、计算完整 -> complete_enumeration 且 exact=True
        complete_route = {
            'items': item, 'next_cursor': '', 'cache_complete': True,
            'total': exact_total(1, 'files'), 'coverage': {'display_truncated': False, 'execution_partial': False, 'scope_basis': 'corpus'},
        }
        s_ok = r.score_case(case, {'tree_filters': complete_route}, 'manual/')['tree_filters']
        self.assertEqual((1, 1.0, 1.0, True, False, True, 'complete_enumeration'),
                         (s_ok['intersection'], s_ok['precision'], s_ok['recall'], s_ok['exact'], s_ok['has_next_page'], s_ok['complete_enumeration'], s_ok['comparison_scope']))

        # 反例 1：存在下一页 next_cursor -> 即使当前页文件集与答案相等，也不得给 exact=True
        paged_route = {**complete_route, 'next_cursor': 'eyJyIjoicnNfMSIsIm8iOjF9', 'coverage': {'display_truncated': True, 'execution_partial': False, 'scope_basis': 'corpus'}}
        s_paged = r.score_case(case, {'tree_filters': paged_route}, 'manual/')['tree_filters']
        self.assertFalse(s_paged['exact'])
        self.assertTrue(s_paged['has_next_page'])
        self.assertFalse(s_paged['complete_enumeration'])
        self.assertEqual('current_page', s_paged['comparison_scope'])

        # 反例 2：next_cursor 单独非空（即便 display_truncated 未显式标 True）-> exact=False
        cursor_only = {**complete_route, 'next_cursor': 'cursor_page_2'}
        s_cur = r.score_case(case, {'tree_filters': cursor_only}, 'manual/')['tree_filters']
        self.assertFalse(s_cur['exact'])
        self.assertEqual('current_page', s_cur['comparison_scope'])

        # 反例 3：cache_complete=False -> exact=False
        s_cache = r.score_case(case, {'tree_filters': {**complete_route, 'cache_complete': False}}, 'manual/')['tree_filters']
        self.assertFalse(s_cache['exact'])
        self.assertEqual('current_page', s_cache['comparison_scope'])

        # 反例 4：候选 Top-K（ask，calculation_complete=False）-> comparison_scope='top_k'，exact=False
        ask_route = {
            'items': item, 'next_cursor': '', 'cache_complete': True,
            'total': {'value': None, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
            'coverage': {'display_truncated': False, 'execution_partial': False, 'scope_basis': 'candidate'},
        }
        s_ask = r.score_case(case, {'ask': ask_route}, 'manual/')['ask']
        self.assertFalse(s_ask['exact'])
        self.assertFalse(s_ask['complete_enumeration'])
        self.assertEqual('top_k', s_ask['comparison_scope'])

        # 反例 5：请求报错 -> exact=False，comparison_scope='error'
        s_err = r.score_case(case, {'tree_filters': {'error': 'FILTER_UNSUPPORTED'}}, 'manual/')['tree_filters']
        self.assertFalse(s_err['exact'])
        self.assertEqual('error', s_err['comparison_scope'])


class AbsentVersionSummaryAndDiffTest(unittest.TestCase):
    def test_absent_outcomes_distinguished(self):
        case = BY_ID['absent-01']
        routes = {
            'keyword': {'items': [], 'returned': 0, 'total': exact_total(0, 'chunks'), 'coverage': {'execution_partial': False}},
            'ask_zero': {'items': [], 'returned': 0, 'total': {'value': None, 'accuracy': 'unknown', 'calculation_complete': False}, 'coverage': {}},
            'ask_hit': {'items': [{'path': 'codes/errors.md'}], 'returned': 1, 'total': {'value': None, 'accuracy': 'unknown', 'calculation_complete': False}, 'coverage': {}},
            'semantic_err': {'error': 'CAPABILITY_UNAVAILABLE'},
        }
        s = r.score_case(case, routes, '')
        self.assertEqual((True, True, 'confirmed_zero'), (s['keyword']['empty_ok'], s['keyword']['strict_zero_ok'], s['keyword']['outcome']))
        self.assertEqual((True, False, 'no_candidates'), (s['ask_zero']['empty_ok'], s['ask_zero']['strict_zero_ok'], s['ask_zero']['outcome']))
        self.assertEqual((False, False, 'candidates_returned'), (s['ask_hit']['empty_ok'], s['ask_hit']['strict_zero_ok'], s['ask_hit']['outcome']))
        self.assertEqual((False, False, 'request_failed'), (s['semantic_err']['empty_ok'], s['semantic_err']['strict_zero_ok'], s['semantic_err']['outcome']))

    def test_version_local_scope_changed_vs_readback_ok(self):
        case = BY_ID['version-02']
        srv_ok = r.score_version_case('server', 'read_old_ref', case, {'ms': 2.0, 'model_calls': 0}, '默认超时为 30 秒')
        self.assertEqual((True, False, 'read_ok'), (srv_ok['ok'], srv_ok['invalidation_ok'], srv_ok['outcome']))
        # Local SCOPE_CHANGED 计为正确处理失效，但不得将无法历史回读算成 ok=True
        loc_inv = r.score_version_case('local', 'read_old_ref', case, {'ms': 2.0, 'model_calls': 0, 'error': 'SCOPE_CHANGED'}, '')
        self.assertEqual((False, True, 'invalidation_handled'), (loc_inv['ok'], loc_inv['invalidation_ok'], loc_inv['outcome']))
        # 缺失能力既不是成功回读，也不是正确失效处理
        unsup = r.score_version_case('direct', 'read_old_ref', case, {'ms': 2.0, 'model_calls': 0, 'error': 'MODE_UNSUPPORTED'}, '')
        self.assertEqual((False, False, 'capability_unsupported'), (unsup['ok'], unsup['invalidation_ok'], unsup['outcome']))

    def test_summarize_keeps_errors_in_end_to_end_denominator(self):
        c1 = BY_ID['code-01']
        c2 = BY_ID['code-02']
        cases = [
            {'id': c1['id'], 'type': 'code', 'routes': r.score_case(c1, {'semantic': {'items': [{'path': 'codes/errors.md', 'text': 'E203 表示日志写入队列已满'}], 'steps': 1, 'ms': 5.0, 'model_calls': 1}}, '')},
            {'id': c2['id'], 'type': 'code', 'routes': r.score_case(c2, {'semantic': {'error': 'CAPABILITY_UNAVAILABLE', 'steps': 1, 'ms': 1.0, 'model_calls': 0}}, '')},
        ]
        summary = r.summarize(cases)['code']['semantic']
        self.assertEqual((2, 1, 1), (summary['n'], summary['succeeded'], summary['errors']))
        # 端到端分母含报错项：1/2 = 0.5，而非错误地跳过报错项算出 1.0
        self.assertEqual(0.5, summary['metrics']['hit'])
        self.assertEqual(0.5, summary['metrics']['all_hit'])
        # 仅支持/非报错子集另行报告
        self.assertEqual(1.0, summary['metrics_supported']['hit'])

    def test_diff_reports_comparability_gate_and_per_case_diff(self):
        base = {
            'suite': {'revision': '2026-12-16.2'},
            'environment': {'git_head': '1cd0b80', 'corpus_sha256': 'abc', 'seed': 20261216, 'distractors': 36},
            'modes': {'server': {'cases': [
                {'id': 'count-04', 'type': 'count', 'routes': {'keyword_total': {'answer': 0, 'unit': 'chunks', 'count_ok': True, 'error': None}}},
            ]}},
        }
        cand_new_scorer = {
            'suite': {'revision': '2026-12-16.2'},
            'scorer': r.scorer_metadata('2026-12-16.2'),
            'environment': {'git_head': '1cd0b80', 'corpus_sha256': 'abc', 'seed': 20261216, 'distractors': 36},
            'modes': {'server': {'cases': [
                {'id': 'count-04', 'type': 'count', 'routes': {'keyword_total': {'answer': 0, 'unit': 'chunks', 'count_ok': False, 'error': None}}},
            ]}},
        }
        diff_cross = r.diff_reports(base, cand_new_scorer, SUITE)
        self.assertFalse(diff_cross['comparable_for_code_gain'])
        self.assertTrue(any('scorer revision differs' in w for w in diff_cross['warnings']))
        self.assertEqual(1, diff_cross['changed_records'])
        self.assertEqual('count-04', diff_cross['rows'][0]['case_id'])

        # 同判分器、同语料对比才允许用于代码收益评价
        cand_same_scorer = json.loads(json.dumps(cand_new_scorer))
        cand_same_scorer['modes']['server']['cases'][0]['routes']['keyword_total']['count_ok'] = True
        diff_same = r.diff_reports(cand_new_scorer, cand_same_scorer, SUITE)
        self.assertTrue(diff_same['comparable_for_code_gain'])
        self.assertEqual(1, diff_same['changed_records'])
        md = r.format_diff_markdown(diff_same)
        self.assertIn('count-04', md)
        self.assertIn('keyword_total', md)


if __name__ == '__main__':
    unittest.main()
