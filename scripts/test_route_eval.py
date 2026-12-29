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
    def test_file_count_routes_are_opt_in_and_use_the_returned_unit(self):
        def handler(name, args):
            unit = args.get('count_by') or args.get('grep_unit') or 'chunks'
            return {'total': exact_total(3, unit), 'coverage': {'execution_partial': False},
                    'items': [], 'returned': 0}, False

        mcp = _FakeMCP(['ask', 'files_grep', 'search_keyword'], handler)
        runner = r.Runner('local', mcp, _FakeModels(), '', semantic=False)
        case = BY_ID['count-03']
        normal = runner.count_routes(case)
        mcp.calls.clear()
        routes = runner.count_routes(case, compare_counts=True)
        self.assertEqual(set(routes) - set(normal), {'keyword_files', 'grep_files'})
        for name in ('keyword_files', 'grep_files'):
            self.assertTrue(r.score_count(routes[name], case['expected_count'])['count_ok'])
            self.assertFalse(r.score_count(routes[name], {'value': 3, 'unit': 'chunks'})['count_ok'])
            self.assertEqual(routes[name]['steps'], 1)
        calls = [args for _, args in mcp.calls if 'grep_unit' in args or 'count_by' in args]
        self.assertEqual(len(calls), 2)
        for args in calls:
            self.assertEqual(args['filters'], case['plan']['filters'])
            self.assertTrue(args['require_complete'])
        self.assertEqual(calls[1]['pattern'], r'\bVSU\b')

    def test_exact_count_and_empty_answer_require_consistent_coverage(self):
        for coverage in ({'approximate': True}, {'scope_basis': 'candidate'}, {'execution_partial': True}):
            body = {'total': exact_total(0, 'chunks'), 'items': [], 'returned': 0,
                    'coverage': {'execution_partial': False, **coverage}}
            self.assertIsNone(r.derive_count_then_tree({'body': body})['answer'])
            score = r.score_case(BY_ID['absent-01'], {'grep': body}, '')['grep']
            self.assertFalse(score['strict_zero_ok'])
            self.assertFalse(r.score_condition(body, [], '')['exact'])
            count = {**body, 'answer': 0, 'unit': 'chunks'}
            self.assertFalse(r.score_count(count, {'value': 0, 'unit': 'chunks'})['count_ok'])
        # 返回空页不能推断总数是零。
        empty_page = {'total': exact_total(2, 'files'), 'items': [], 'returned': 0,
                      'coverage': {'execution_partial': False}}
        score = r.score_case(BY_ID['absent-01'], {'grep': empty_page}, '')['grep']
        self.assertFalse(score['strict_zero_ok'])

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


class _FakeModels:
    def snapshot(self) -> dict:
        return {'embedding_requests': 0, 'embedding_inputs': 0, 'rerank_requests': 0}


class _FakeMCP:
    def __init__(self, tools: list[str], handler):
        self.tools = tools
        self.handler = handler
        self.calls: list[tuple[str, dict]] = []

    def rpc(self, method: str, params: dict) -> dict:
        if method == 'tools/list':
            return {'result': {'tools': [{'name': name} for name in self.tools]}}
        if method == 'tools/call':
            name = params['name']
            args = params['arguments']
            self.calls.append((name, args))
            body, is_error = self.handler(name, args)
            return {'result': {'isError': is_error, 'content': [{'type': 'text', 'text': json.dumps(body, ensure_ascii=False)}]}}
        raise AssertionError(f'unexpected rpc method: {method}')


def _simulate_grep_items(text: str, pattern: str, path: str = 'codes/test.md') -> list[dict]:
    """用与 Go files.grep 一致的 FindAllStringIndex 语义在单文本上模拟返回条目。"""
    items = []
    for m in re.finditer(pattern, text):
        lo, hi = m.start(), m.end()
        if hi == lo:
            continue
        line_start = text[:lo].count('\n') + 1
        line_end = line_start + text[lo:hi].count('\n')
        items.append({
            'path': path,
            'kind': 'match',
            'text': text[lo:hi],
            'line_start': line_start,
            'line_end': line_end,
            'char_start': lo,
            'char_end': hi,
            'ref': f'ref:{path}:{lo}:{hi}',
        })
    return items


class C1CodeVariantTest(unittest.TestCase):
    def test_extract_and_select_c1_target_codes(self):
        # 正例：独立编号（半角、全角、带连字符、紧贴中文）
        self.assertEqual(['E203'], r.extract_code_identifiers('错误码E203表示队列已满'))
        self.assertEqual(['Ｅ２０３'], r.extract_code_identifiers('扫描件：Ｅ２０３出现时'))
        self.assertEqual(['E-417', 'CTR-77'], r.extract_code_identifiers('检查 E-417 与 CTR-77'))
        # 反例：纯数字、纯字母、版本号、下划线复合词、过短实体名
        self.assertEqual([], r.extract_code_identifiers('报表时间对不上，差了 8 小时'))
        self.assertEqual([], r.extract_code_identifiers('2025 年 VSU 和 ABC 整改'))
        self.assertEqual([], r.extract_code_identifiers('版本 v1.2.3 与 foo_E203 不应拆分'))
        self.assertEqual([], r.extract_code_identifiers('网关G1 部署在 站点S2'))

        # 在 34 题套件上只选中单编号题（code-01..06、absent-01、absent-05）
        selected = {cid: r.select_c1_target_code(case) for cid, case in BY_ID.items() if case['type'] in ('code', 'fuzzy', 'absent', 'relation', 'condition')}
        non_empty = {cid: code for cid, code in selected.items() if code}
        self.assertEqual({
            'code-01': 'E203', 'code-02': 'E2030', 'code-03': 'E2031',
            'code-04': 'E-417', 'code-05': 'E417', 'code-06': 'E203',
            'absent-01': 'E9999', 'absent-05': 'QX-0000',
        }, non_empty)
        # 反例：多词合取查询含编号也不得丢弃其他约束词
        self.assertIsNone(r.select_c1_target_code({'type': 'absent', 'question': 'E203 的出厂日期', 'plan': {'keyword': 'E203 出厂日期'}}))

    def test_bounded_pattern_fullwidth_hyphens_repeated_and_adjacent_negatives(self):
        spec_e203 = r.build_code_variant_spec('E203')
        self.assertLessEqual(spec_e203['pattern_bytes'], r.C1_GREP_PATTERN_MAX_BYTES)

        sample = '\n'.join([
            'E203 表示日志写入队列已满。',
            '全角：Ｅ２０３出现，以及小写ｅ２０３、带短横线 E-203 与 Ｅ－２０３。',
            '重复连续：E203,E203 E203/E203 Ｅ２０３、Ｅ２０３ (E203) See E203.',
            '混合边界：E2030,E203,E2031,Ｅ２０３',
            '负例长编号：E2030 E2031 Ｅ２０３０ XE203 E203A E203_1 PRE_E203 E203-1 E203.1 v1.E203 E203E203 2025-E203',
        ])
        raw = _simulate_grep_items(sample, spec_e203['grep_pattern'])
        res = r.filter_bounded_code_matches(raw, spec_e203)

        kept_texts = [it['text'] for it in res['items']]
        self.assertEqual([
            'E203',
            'Ｅ２０３', 'ｅ２０３', 'E-203', 'Ｅ－２０３',
            'E203', 'E203', 'E203', 'E203', 'Ｅ２０３', 'Ｅ２０３', 'E203', 'E203',
            'E203', 'Ｅ２０３',
        ], kept_texts)
        self.assertEqual(15, res['kept_matches'])
        self.assertEqual(14, res['boundary_rejected'])
        for bad in ('E2030', 'E2031', 'Ｅ２０３０', 'XE203', 'E203A', 'E203_1', 'PRE_E203', 'E203-1', 'E203.1', 'v1.E203', 'E203E203', '2025-E203'):
            self.assertIn(bad, res['rejected_texts'])

    def test_hyphen_variants_and_homographic_business_code_tradeoff(self):
        # 正例：E417 找回 E-417、Ｅ－４１７、E–417，且拒绝 E-417-2 与 2025-E-417
        spec_e417 = r.build_code_variant_spec('E417')
        text = 'E-417;E417;Ｅ－４１７;E–417;E-417-2;2025-E-417;E--417'
        res = r.filter_bounded_code_matches(_simulate_grep_items(text, spec_e417['grep_pattern']), spec_e417)
        self.assertEqual(['E-417', 'E417', 'Ｅ－４１７', 'E–417'], [it['text'] for it in res['items']])
        self.assertEqual(['E-417-2', '2025-E-417'], res['rejected_texts'])

        # D4 反例：同形但不同业务编号（M-10 硬件模块 vs M10 公制螺栓）
        # 开启连字符等价时会误召回不同业务编号；关闭 allow_hyphen_variants 可严格区分
        homograph = '零件 M10 螺栓与模块 M-10 以及全角 Ｍ－１０ 是不同物料。'
        loose = r.build_code_variant_spec('M-10', allow_hyphen_variants=True)
        strict_hyphen = r.build_code_variant_spec('M-10', allow_hyphen_variants=False)
        loose_res = r.filter_bounded_code_matches(_simulate_grep_items(homograph, loose['grep_pattern']), loose)
        strict_res = r.filter_bounded_code_matches(_simulate_grep_items(homograph, strict_hyphen['grep_pattern']), strict_hyphen)
        self.assertEqual(['M10', 'M-10', 'Ｍ－１０'], [it['text'] for it in loose_res['items']])
        self.assertEqual(['M-10', 'Ｍ－１０'], [it['text'] for it in strict_res['items']])

    def test_pattern_byte_cap_and_invalid_inputs_rejected(self):
        with self.assertRaises(ValueError):
            r.build_code_variant_spec('2025')
        with self.assertRaises(ValueError):
            r.build_code_variant_spec('VSU')
        with self.assertRaises(ValueError):
            r.build_code_variant_spec('E203_1')
        with self.assertRaises(ValueError):
            r.build_code_variant_spec('A' * 40 + '12345')

    def test_c1_routes_code06_code05_absent_and_pagination(self):
        err_text = (r.DOCS / 'codes/errors.md').read_text(encoding='utf-8')
        leg_text = (r.DOCS / 'codes/legacy-scan.md').read_text(encoding='utf-8')
        c1_text = (r.DOCS / 'cases/c1.md').read_text(encoding='utf-8')
        corpus_docs = [
            ('manual/cases/c1.md', c1_text),
            ('manual/codes/errors.md', err_text),
            ('manual/codes/legacy-scan.md', leg_text),
        ]

        pages: dict[str, list[dict]] = {}

        def handler(tool: str, args: dict):
            if tool == 'files_grep':
                all_hits = []
                for p, txt in corpus_docs:
                    all_hits.extend(_simulate_grep_items(txt, args['pattern'], path=p))
                # 模拟翻页：每次最多返回 5 条，测试 results_page 续读
                rid = f'rs_{len(pages) + 1}'
                pages[rid] = all_hits
                lim = min(5, args.get('limit', 10))
                page1 = all_hits[:lim]
                cur = f'offset:{lim}' if len(all_hits) > lim else ''
                return {
                    'result_id': rid,
                    'items': page1,
                    'returned': len(page1),
                    'next_cursor': cur,
                    'cache_complete': True,
                    'total': exact_total(len(all_hits), 'matches'),
                    'coverage': {'execution_partial': False},
                }, False
            if tool == 'results_page':
                all_hits = pages[args['result_id']]
                off = int(args['cursor'].split(':')[1])
                lim = min(5, args.get('limit', 10))
                chunk = all_hits[off:off + lim]
                cur = f'offset:{off + len(chunk)}' if off + len(chunk) < len(all_hits) else ''
                return {
                    'result_id': args['result_id'],
                    'items': chunk,
                    'returned': len(chunk),
                    'next_cursor': cur,
                    'cache_complete': True,
                }, False
            raise AssertionError(f'unexpected tool {tool}')

        mcp = _FakeMCP(['files_grep', 'results_page', 'search_keyword', 'ask'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)

        # code-06：原 keyword 仅找到 errors.md（recall=0.5），C1 剔除 4 条 E2030/E2031 误匹配并补回 legacy-scan.md
        c6 = BY_ID['code-06']
        base_c6 = {
            'keyword': {
                'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None,
                'items': [
                    {'path': 'manual/codes/errors.md', 'text': '## E203\nE203 表示日志写入队列已满', 'line_start': 6, 'line_end': 8},
                    {'path': 'manual/codes/errors.md', 'text': '## E2030\nE2030 表示远程采集服务握手失败，和 E203 无关。', 'line_start': 9, 'line_end': 11},
                    {'path': 'manual/cases/c1.md', 'text': '五月又出现一次 E203', 'line_start': 7, 'line_end': 9},
                ],
                'total': exact_total(3, 'chunks'), 'coverage': {'execution_partial': False},
            },
            'ask_lexical': {
                'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None,
                'items': [
                    {'path': 'manual/codes/errors.md', 'text': '## E203\nE203 表示日志写入队列已满', 'line_start': 6, 'line_end': 8},
                    {'path': 'manual/notes/note-001.md', 'text': '出现干扰 1', 'line_start': 1, 'line_end': 3},
                    {'path': 'manual/notes/note-002.md', 'text': '出现干扰 2', 'line_start': 1, 'line_end': 3},
                    {'path': 'manual/notes/note-003.md', 'text': '出现干扰 3', 'line_start': 1, 'line_end': 3},
                    {'path': 'manual/notes/note-004.md', 'text': '出现干扰 4', 'line_start': 1, 'line_end': 3},
                ],
                'total': {'value': None, 'accuracy': 'unknown', 'calculation_complete': False}, 'coverage': {},
            },
        }
        c1_c6 = runner.c1_routes(c6, base_c6)
        scored_c6 = r.score_case(c6, {**base_c6, **c1_c6}, 'manual/')
        self.assertEqual((True, False, 0.5), (scored_c6['keyword']['hit'], scored_c6['keyword']['all_hit'], scored_c6['keyword']['recall']))
        self.assertEqual((True, True, 1.0), (scored_c6['c1_variant_grep']['hit'], scored_c6['c1_variant_grep']['all_hit'], scored_c6['c1_variant_grep']['recall']))
        self.assertEqual(9, scored_c6['c1_variant_grep']['c1']['raw_matches_scanned'])
        self.assertEqual(4, scored_c6['c1_variant_grep']['c1']['boundary_rejected'])
        self.assertEqual(5, scored_c6['c1_variant_grep']['c1']['kept_matches'])
        self.assertEqual(2, scored_c6['c1_variant_grep']['steps'])  # 9 条经 2 页翻完
        self.assertEqual((True, True, 1.0, 1.0), (
            scored_c6['c1_keyword_plus_variant']['hit'],
            scored_c6['c1_keyword_plus_variant']['all_hit'],
            scored_c6['c1_keyword_plus_variant']['recall'],
            scored_c6['c1_keyword_plus_variant']['rr'],
        ))
        self.assertEqual((True, True, 1.0, 1.0), (
            scored_c6['c1_ask_lexical_plus_variant']['hit'],
            scored_c6['c1_ask_lexical_plus_variant']['all_hit'],
            scored_c6['c1_ask_lexical_plus_variant']['recall'],
            scored_c6['c1_ask_lexical_plus_variant']['rr'],
        ))

        # code-05：原 keyword 0 命中，C1 找回 E-417
        c5 = BY_ID['code-05']
        base_c5 = {'keyword': {'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None, 'items': [], 'returned': 0, 'total': exact_total(0, 'chunks'), 'coverage': {'execution_partial': False}}}
        scored_c5 = r.score_case(c5, {**base_c5, **runner.c1_routes(c5, base_c5)}, 'manual/')
        self.assertFalse(scored_c5['keyword']['hit'])
        self.assertTrue(scored_c5['c1_keyword_plus_variant']['all_hit'])

        # absent-01：E9999 严格确认 0 命中
        a1 = BY_ID['absent-01']
        base_a1 = {'keyword': {'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None, 'items': [], 'returned': 0, 'total': exact_total(0, 'chunks'), 'coverage': {'execution_partial': False}}}
        scored_a1 = r.score_case(a1, {**base_a1, **runner.c1_routes(a1, base_a1)}, 'manual/')
        self.assertEqual('confirmed_zero', scored_a1['c1_variant_grep']['outcome'])
        self.assertEqual('confirmed_zero', scored_a1['c1_keyword_plus_variant']['outcome'])

        # 反例：若扫描达到 max_scan 上限仍有 next_cursor，不得宣称 confirmed_zero
        capped = runner.c1_variant_grep('E203', max_scan=2)
        self.assertTrue(capped['c1_meta']['truncated_by_scan_cap'])
        self.assertFalse(capped['total']['calculation_complete'])


def _make_window(body: str, cite_start: int, cite_end: int, context_lines: int) -> dict:
    lines = body.replace('\r\n', '\n').split('\n')
    if len(lines) > 1 and lines[-1] == '':
        lines = lines[:-1]
    lo = max(1, cite_start - context_lines)
    hi = min(len(lines), cite_end + context_lines)
    return {
        'line_start': lo,
        'line_end': hi,
        'cite_start': cite_start,
        'cite_end': cite_end,
        'total_lines': len(lines),
        'text': '\n'.join(lines[lo - 1:hi]),
    }


class C2ContextReadbackTest(unittest.TestCase):
    def test_c2_fuzzy02_positive_same_version_recovers_cause_and_reports_separately(self):
        case = BY_ID['fuzzy-02']
        log_gap = (r.DOCS / 'cases/log-gap.md').read_text(encoding='utf-8')
        phenomenon_chunk = '## 现象\n设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。\n'

        def handler(tool: str, args: dict):
            self.assertEqual('files_read', tool)
            self.assertEqual('ref_log_gap_ed1_phenom', args['ref'])
            self.assertEqual(4, args['context_lines'])
            return {
                'data': {
                    'ref': args['ref'],
                    'kb': 'demo',
                    'path': 'manual/cases/log-gap.md',
                    'edition': 'ed_v1',
                    'file_hash': 'hash_v1',
                    'freshness': 'historical',
                    'kind': 'chunk',
                    'text': phenomenon_chunk,
                    'window': _make_window(log_gap, 6, 8, args['context_lines']),
                },
            }, False

        mcp = _FakeMCP(['files_read', 'handle_describe', 'ask'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        base = {
            'steps': 1, 'ms': 3.0, 'model_calls': 0, 'error': None,
            'items': [{
                'path': 'manual/cases/log-gap.md',
                'text': phenomenon_chunk,
                'kb': 'demo',
                'ref': 'ref_log_gap_ed1_phenom',
                'edition': 'ed_v1',
                'file_hash': 'hash_v1',
                'kind': 'chunk',
                'line_start': 6,
                'line_end': 8,
            }],
        }
        rb = runner.c2_context_readback(base, base_route_name='ask_lexical', context_lines=4)
        scored = r.score_case(case, {'c2_readback_ask_lexical': rb}, 'manual/')['c2_readback_ask_lexical']

        # 首次命中未覆盖原因段，补读后新增找回 1 个目标，且版本一致
        self.assertFalse(scored['initial']['hit'])
        self.assertEqual(0.0, scored['initial']['recall'])
        self.assertTrue(scored['hit'])
        self.assertTrue(scored['all_hit'])
        self.assertEqual(1.0, scored['recall'])
        self.assertEqual(2, scored['steps'])
        c2 = scored['c2']
        self.assertTrue(c2['executed'])
        self.assertTrue(c2['scope_verified'])
        self.assertTrue(c2['same_version_verified'])
        self.assertEqual('historical', c2['freshness'])
        self.assertTrue(c2['top_hit_file_matches_expected'])
        self.assertTrue(c2['newly_gained_hit'])
        self.assertEqual(1, c2['newly_gained_targets'])
        self.assertFalse(c2['wasted_readback'])
        self.assertEqual(1, c2['extra_steps'])
        self.assertEqual(1, c2['readback_calls'])
        self.assertGreater(c2['extra_chars'], 0)
        self.assertEqual((2, 12), (c2['window_line_start'], c2['window_line_end']))

    def test_c2_negative_wrong_file_top_hit(self):
        """反例 (a)：首条命错文件 -> 消耗步骤和字符，但新增证据为 0 且标记 wasted_readback。"""
        case = BY_ID['fuzzy-02']  # 目标在 cases/log-gap.md
        clock_body = (r.DOCS / 'cases/clock.md').read_text(encoding='utf-8')
        wrong_chunk = '## 现象\n报表里的事件时间比实际早了八个小时。\n'

        def handler(tool: str, args: dict):
            self.assertEqual('files_read', tool)
            return {
                'data': {
                    'ref': args['ref'],
                    'kb': 'demo',
                    'path': 'manual/cases/clock.md',
                    'edition': 'ed_clock_1',
                    'file_hash': 'hash_clock_1',
                    'freshness': 'current',
                    'kind': 'chunk',
                    'text': wrong_chunk,
                    'window': _make_window(clock_body, 6, 7, args['context_lines']),
                },
            }, False

        mcp = _FakeMCP(['files_read'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        base = {
            'steps': 1, 'ms': 2.0, 'model_calls': 0, 'error': None,
            'items': [{
                'path': 'manual/cases/clock.md',
                'text': wrong_chunk,
                'kb': 'demo',
                'ref': 'ref_wrong_file',
                'edition': 'ed_clock_1',
                'file_hash': 'hash_clock_1',
                'kind': 'chunk',
                'line_start': 6,
                'line_end': 7,
            }],
        }
        rb = runner.c2_context_readback(base, base_route_name='ask', context_lines=4)
        scored = r.score_case(case, {'c2_readback_ask': rb}, 'manual/')['c2_readback_ask']
        self.assertFalse(scored['initial']['hit'])
        self.assertFalse(scored['hit'])
        self.assertEqual(0, scored['c2']['newly_gained_targets'])
        self.assertFalse(scored['c2']['top_hit_file_matches_expected'])
        self.assertEqual('cases/clock.md', scored['c2']['top_hit_file'])
        self.assertTrue(scored['c2']['wasted_readback'])
        self.assertEqual(1, scored['c2']['extra_steps'])
        self.assertGreater(scored['c2']['extra_chars'], 0)

    def test_c2_negative_partial_or_unverified_scope_must_stop(self):
        """反例 (b)：局部/未核验范围无法证明允许区间时必须停止补读，不得调用 files_read。"""
        case = BY_ID['fuzzy-02']
        log_gap = (r.DOCS / 'cases/log-gap.md').read_text(encoding='utf-8')
        phenom = '## 现象\n设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。\n'
        base = {
            'steps': 1, 'ms': 2.0, 'model_calls': 0, 'error': None,
            'items': [{
                'path': 'manual/cases/log-gap.md',
                'text': phenom,
                'kb': 'demo',
                'ref': 'ref_phenom',
                'edition': 'ed_1',
                'file_hash': 'hash_1',
                'kind': 'chunk',
                'line_start': 6,
                'line_end': 8,
            }],
        }

        # b1: within 句柄经 handle_describe 返回 unit=chunks（局部块范围）-> 必须停止，0 次 files_read
        def partial_handle_handler(tool: str, args: dict):
            if tool == 'handle_describe':
                return {'data': {'handle': args['id'], 'members': 1, 'set_semantics': 'candidate'}, 'total': exact_total(1, 'chunks', scope='candidate')}, False
            raise AssertionError(f'files_read MUST NOT be called under partial chunk handle: {tool}')

        mcp_partial = _FakeMCP(['files_read', 'handle_describe'], partial_handle_handler)
        runner_partial = r.Runner('server', mcp_partial, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        rb_partial = runner_partial.c2_context_readback(base, base_route_name='ask_lexical', scope_policy={'within_handle': 'h_partial_1'})
        s_partial = r.score_case(case, {'c2': rb_partial}, 'manual/')['c2']
        self.assertFalse(s_partial['c2']['executed'])
        self.assertEqual('partial_chunk_scope_unverified_bounds', s_partial['c2']['stop_reason'])
        self.assertEqual(0, s_partial['c2']['readback_calls'])
        self.assertEqual(0, s_partial['c2']['extra_chars'])
        self.assertEqual(1, s_partial['c2']['scope_check_steps'])
        self.assertFalse(s_partial['hit'])

        # b2: 显式 unverified 局部范围 -> 立即停止，0 次任何工具调用
        mcp_unv = _FakeMCP(['files_read'], lambda tool, args: (_ for _ in ()).throw(AssertionError(f'must not call {tool}')))
        runner_unv = r.Runner('local', mcp_unv, _FakeModels(), '', semantic=False)
        rb_unv = runner_unv.c2_context_readback(base, scope_policy={'mode': 'unverified'})
        self.assertFalse(rb_unv['c2_meta']['executed'])
        self.assertEqual('unverified_allowed_bounds', rb_unv['c2_meta']['stop_reason'])
        self.assertEqual([], mcp_unv.calls)

        # b3: within 句柄但 handle_describe 报错（或缺失）-> 停止补读
        mcp_err = _FakeMCP(['files_read', 'handle_describe'], lambda tool, args: ({'error': {'code': 'HANDLE_EXPIRED'}}, True) if tool == 'handle_describe' else (_ for _ in ()).throw(AssertionError('must not read')))
        runner_err = r.Runner('server', mcp_err, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        rb_err = runner_err.c2_context_readback(base, scope_policy={'within_handle': 'h_expired'})
        self.assertFalse(rb_err['c2_meta']['executed'])
        self.assertEqual('unverified_allowed_bounds', rb_err['c2_meta']['stop_reason'])
        self.assertEqual(0, rb_err['c2_meta']['readback_calls'])

        # b4: partial_scope 仅授权命中块本身 [6, 8] -> 0 行可扩，必须停止
        rb_eq = runner_unv.c2_context_readback(base, scope_policy={'mode': 'partial_scope', 'allowed_line_range': (6, 8)})
        self.assertFalse(rb_eq['c2_meta']['executed'])
        self.assertEqual('allowed_range_equals_hit_only', rb_eq['c2_meta']['stop_reason'])

        # b5: partial_scope 仅允许到第 9 行（不包含第 10 行原因句）-> 裁剪窗口，绝不泄露第 10 行
        def read_log_gap(tool: str, args: dict):
            if tool == 'handle_describe':
                return {'data': {'handle': args['id'], 'members': 1, 'set_semantics': 'corpus'}, 'total': exact_total(1, 'files')}, False
            self.assertEqual('files_read', tool)
            return {
                'data': {
                    'ref': args['ref'], 'kb': 'demo', 'path': 'manual/cases/log-gap.md',
                    'edition': 'ed_1', 'file_hash': 'hash_1', 'freshness': 'current', 'kind': 'chunk',
                    'text': phenom, 'window': _make_window(log_gap, 6, 8, args['context_lines']),
                },
            }, False

        mcp_clip = _FakeMCP(['files_read', 'handle_describe'], read_log_gap)
        runner_clip = r.Runner('server', mcp_clip, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        rb_clip = runner_clip.c2_context_readback(base, scope_policy={'mode': 'partial_scope', 'allowed_line_range': (5, 9)})
        s_clip = r.score_case(case, {'c2': rb_clip}, 'manual/')['c2']
        self.assertTrue(s_clip['c2']['executed'])
        self.assertTrue(s_clip['c2']['window_clipped'])
        self.assertEqual((5, 9), (s_clip['c2']['window_line_start'], s_clip['c2']['window_line_end']))
        self.assertFalse(s_clip['hit'])
        self.assertNotIn('写入队列被长期占满', rb_clip['readback_item']['text'])

        # b6: 整文件句柄（handle_describe 返回 unit=files）-> 允许补读并找回原因句
        rb_whole = runner_clip.c2_context_readback(base, scope_policy={'within_handle': 'h_whole_files'})
        s_whole = r.score_case(case, {'c2': rb_whole}, 'manual/')['c2']
        self.assertTrue(s_whole['c2']['executed'])
        self.assertEqual('whole_file_handle_verified', s_whole['c2']['scope_reason'])
        self.assertEqual(1, s_whole['c2']['scope_check_steps'])
        self.assertEqual(2, s_whole['c2']['extra_steps'])
        self.assertTrue(s_whole['hit'])

    def test_c2_negative_adjacent_section_unrelated_noise(self):
        """反例 (c)：相邻章节是无关噪声 -> 补读消耗字符与步数但新增目标证据为 0。"""
        doc = '\n'.join([
            '---',
            'title: "噪声邻段样本"',
            '---',
            '# 噪声邻段样本',
            '',
            '## 现象',
            '后台看不到新的运行记录。',
            '',
            '## 值班表与联系方式',
            '周一至周五由值班室 A 接听电话，分机 8001。',
            '节假日值班表另见内网公告。',
        ]) + '\n'
        phenom = '## 现象\n后台看不到新的运行记录。\n'
        expected = [{'path': 'cases/log-gap.md', 'anchor': '写入队列被长期占满'}]
        custom_case = {'id': 'c2-noise-adj', 'type': 'fuzzy', 'question': '为什么看不到记录', 'expected': expected}

        def handler(tool: str, args: dict):
            return {
                'data': {
                    'ref': args['ref'], 'kb': 'demo', 'path': 'manual/cases/log-gap.md',
                    'edition': 'ed_noise', 'file_hash': 'hash_noise', 'freshness': 'current', 'kind': 'chunk',
                    'text': phenom, 'window': _make_window(doc, 6, 7, args['context_lines']),
                },
            }, False

        mcp = _FakeMCP(['files_read'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        base = {
            'steps': 1, 'ms': 2.0, 'model_calls': 0, 'error': None,
            'items': [{
                'path': 'manual/cases/log-gap.md', 'text': phenom, 'kb': 'demo',
                'ref': 'ref_noise', 'edition': 'ed_noise', 'file_hash': 'hash_noise',
                'kind': 'chunk', 'line_start': 6, 'line_end': 7,
            }],
        }
        rb = runner.c2_context_readback(base, base_route_name='ask_lexical', context_lines=4)
        scored = r.score_case(custom_case, {'c2': rb}, 'manual/')['c2']
        self.assertTrue(scored['c2']['executed'])
        self.assertTrue(scored['c2']['top_hit_file_matches_expected'])
        self.assertFalse(scored['hit'])
        self.assertEqual(0, scored['c2']['newly_gained_targets'])
        self.assertTrue(scored['c2']['wasted_readback'])
        self.assertIn('值班表与联系方式', rb['readback_item']['text'])
        self.assertGreater(scored['c2']['extra_chars'], 0)

    def test_c2_no_top_hit_and_window_unavailable_and_text_routes_untouched(self):
        # 空结果不触发 files_read
        mcp_empty = _FakeMCP(['files_read'], lambda tool, args: (_ for _ in ()).throw(AssertionError('must not read')))
        runner_empty = r.Runner('server', mcp_empty, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        rb_empty = runner_empty.c2_context_readback({'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None, 'items': []})
        self.assertFalse(rb_empty['c2_meta']['executed'])
        self.assertEqual('no_top_hit', rb_empty['c2_meta']['stop_reason'])

        # Direct 等无正文存储返回 window=None -> 记录 window_unavailable，不报错
        mcp_nowin = _FakeMCP(['files_read'], lambda tool, args: ({'data': {'ref': args['ref'], 'path': 'manual/cases/log-gap.md', 'text': 'x', 'window': None}}, False))
        runner_nowin = r.Runner('direct', mcp_nowin, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        rb_nowin = runner_nowin.c2_context_readback({'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None, 'items': [{'path': 'manual/cases/log-gap.md', 'text': 'x', 'ref': 'r1'}]})
        self.assertEqual('window_unavailable', rb_nowin['c2_meta']['stop_reason'])
        self.assertIsNone(rb_nowin['readback_item'])

        # 确认 text_routes 保持纯粹，不含任何 c1_* 或 c2_* 实验路线
        mcp_tr = _FakeMCP(['search_keyword', 'files_grep', 'ask'], lambda tool, args: ({'items': [], 'returned': 0, 'total': exact_total(0, 'chunks'), 'coverage': {}}, False))
        runner_tr = r.Runner('server_lexical', mcp_tr, _FakeModels(), 'manual/', kbs=['plain'], semantic=False)
        tr = runner_tr.text_routes(BY_ID['code-06'])
        self.assertEqual({'keyword', 'keyword_question', 'grep', 'ask'}, set(tr.keys()))
        tr_fuzzy = runner_tr.text_routes(BY_ID['fuzzy-02'])
        self.assertEqual({'keyword', 'keyword_question', 'ask'}, set(tr_fuzzy.keys()))

    def test_c1_c2_combined_composition(self):
        err_text = (r.DOCS / 'codes/errors.md').read_text(encoding='utf-8')
        leg_text = (r.DOCS / 'codes/legacy-scan.md').read_text(encoding='utf-8')
        log_gap = (r.DOCS / 'cases/log-gap.md').read_text(encoding='utf-8')
        docs_by_path = {
            'manual/codes/errors.md': err_text,
            'manual/codes/legacy-scan.md': leg_text,
            'manual/cases/log-gap.md': log_gap,
        }

        def handler(tool: str, args: dict):
            if tool == 'files_grep':
                hits = []
                for p, txt in docs_by_path.items():
                    hits.extend(_simulate_grep_items(txt, args['pattern'], path=p))
                return {
                    'result_id': 'rs_grep', 'items': hits, 'returned': len(hits),
                    'next_cursor': '', 'cache_complete': True,
                    'total': exact_total(len(hits), 'matches'), 'coverage': {'execution_partial': False},
                }, False
            if tool == 'files_read':
                ref = args['ref']
                if ref == 'ref_log_gap_phenom':
                    return {
                        'data': {
                            'ref': ref, 'kb': 'demo', 'path': 'manual/cases/log-gap.md',
                            'edition': 'ed_1', 'file_hash': 'h_1', 'freshness': 'current', 'kind': 'chunk',
                            'text': '## 现象\n设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。\n',
                            'window': _make_window(log_gap, 6, 8, args['context_lines']),
                        },
                    }, False
                if ref == 'ref_errors_e203':
                    return {
                        'data': {
                            'ref': ref, 'kb': 'demo', 'path': 'manual/codes/errors.md',
                            'edition': 'ed_e', 'file_hash': 'h_e', 'freshness': 'current', 'kind': 'chunk',
                            'text': '## E203\nE203 表示日志写入队列已满，新的记录会被丢弃。先检查日志目录剩余空间和写入频率。\n',
                            'window': _make_window(err_text, 6, 8, args['context_lines']),
                        },
                    }, False
            raise AssertionError(f'unexpected tool/args: {tool} {args}')

        mcp = _FakeMCP(['files_grep', 'files_read', 'handle_describe', 'search_keyword', 'ask'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)

        # code-06：C1 补回全角目标，C1+C2 组合保持 2/2 齐备且不产生回归
        c6 = BY_ID['code-06']
        base_c6 = {
            'keyword': {
                'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None,
                'items': [{'path': 'manual/codes/errors.md', 'text': '## E203\nE203 表示日志写入队列已满', 'ref': 'ref_errors_e203', 'edition': 'ed_e', 'file_hash': 'h_e', 'line_start': 6, 'line_end': 8}],
                'total': exact_total(1, 'chunks'), 'coverage': {},
            },
            'ask': {
                'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None,
                'items': [{'path': 'manual/codes/errors.md', 'text': '## E203\nE203 表示日志写入队列已满', 'ref': 'ref_errors_e203', 'edition': 'ed_e', 'file_hash': 'h_e', 'line_start': 6, 'line_end': 8}],
                'total': {'value': None, 'accuracy': 'unknown', 'calculation_complete': False}, 'coverage': {},
            },
        }
        r_c6 = {**base_c6}
        r_c6.update(runner.c1_routes(c6, r_c6))
        r_c6.update(runner.c2_routes(c6, r_c6, include_c1_combined=True))
        s_c6 = r.score_case(c6, r_c6, 'manual/')
        self.assertTrue(s_c6['c1_c2_keyword']['all_hit'])
        self.assertEqual(1.0, s_c6['c1_c2_keyword']['recall'])
        self.assertEqual(0, s_c6['c1_c2_keyword']['c2']['newly_gained_targets'])
        self.assertTrue(s_c6['c1_c2_ask_lexical']['all_hit'])

        # fuzzy-02：C1 不触发，C1+C2 组合由 C2 找回原因段
        f2 = BY_ID['fuzzy-02']
        base_f2 = {
            'ask': {
                'steps': 1, 'ms': 1.0, 'model_calls': 0, 'error': None,
                'items': [{'path': 'manual/cases/log-gap.md', 'text': '## 现象\n后台再也看不到新的运行记录', 'ref': 'ref_log_gap_phenom', 'edition': 'ed_1', 'file_hash': 'h_1', 'line_start': 6, 'line_end': 8}],
                'total': {'value': None, 'accuracy': 'unknown', 'calculation_complete': False}, 'coverage': {},
            },
        }
        r_f2 = {**base_f2}
        self.assertEqual({}, runner.c1_routes(f2, r_f2))
        r_f2.update(runner.c2_routes(f2, r_f2, include_c1_combined=True))
        s_f2 = r.score_case(f2, r_f2, 'manual/')
        self.assertFalse(s_f2['c1_c2_ask_lexical']['initial']['hit'])
        self.assertTrue(s_f2['c1_c2_ask_lexical']['all_hit'])
        self.assertEqual(1, s_f2['c1_c2_ask_lexical']['c2']['newly_gained_targets'])


class C3BoundedSchedulerRouteTest(unittest.TestCase):
    def test_c3_routes_opt_in_and_text_routes_untouched(self):
        seen_calls = []

        def handler(tool: str, args: dict):
            seen_calls.append((tool, dict(args)))
            if tool == 'ask' and args.get('schedule'):
                if args.get('semantic') is False:
                    return {
                        'items': [
                            {'path': 'manual/cases/log-gap.md', 'text': '## 现象\n后台看不到新的运行记录', 'kind': 'chunk', 'line_start': 6, 'line_end': 8},
                            {'path': 'manual/cases/log-gap.md', 'text': '## 原因\n写入队列被长期占满，后续条目全部被丢弃。', 'kind': 'chunk', 'line_start': 9, 'line_end': 11},
                        ],
                        'returned': 2,
                        'total': {'value': None, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
                        'coverage': {'execution_partial': False},
                        'strategy': {
                            'schedule': {
                                'enabled': True,
                                'mode': 'bounded_v1',
                                'max_follow_up_steps': 1,
                                'steps_executed': 1,
                                'follow_up_action': 'context_readback',
                                'trigger': 'causal_query_on_phenomenon_hit',
                                'stop_reason': 'completed',
                                'stop_detail': 'same_version_window_lines=2..12',
                                'fallback_to_baseline': False,
                                'calls_used': 1,
                                'extra_chars_used': 87,
                                'model_calls_used': 0,
                                'disabled_model_routes': ['semantic:explicit_off', 'rerank:not_requested'],
                                'baseline_candidates': 1,
                                'final_candidates': 2,
                                'added_candidates': 1,
                                'promoted_candidates': 0,
                                'readback': {'path': 'manual/cases/log-gap.md', 'edition_id': 'ed_1', 'freshness': 'current', 'line_start': 2, 'line_end': 12, 'extra_chars': 87, 'added_chunk_id': 'ch_2'},
                            },
                        },
                        'trace': [
                            {'stage': 'keyword', 'count': 1, 'status': 'executed'},
                            {'stage': 'schedule_decision', 'count': 1, 'status': 'executed', 'reason': 'completed'},
                            {'stage': 'schedule_followup', 'count': 2, 'status': 'executed', 'reason': 'completed'},
                        ],
                    }, False
                return {
                    'items': [
                        {'path': 'manual/cases/log-gap.md', 'text': '## 现象\n后台看不到新的运行记录', 'kind': 'chunk', 'line_start': 6, 'line_end': 8},
                    ],
                    'returned': 1,
                    'total': {'value': None, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
                    'coverage': {'execution_partial': False},
                    'strategy': {
                        'schedule': {
                            'enabled': True,
                            'mode': 'bounded_v1',
                            'max_follow_up_steps': 1,
                            'steps_executed': 0,
                            'follow_up_action': 'context_readback',
                            'stop_reason': 'ambiguous',
                            'stop_detail': 'cross_route_file_disagreement',
                            'fallback_to_baseline': True,
                            'calls_used': 0,
                            'extra_chars_used': 0,
                            'model_calls_used': 0,
                            'baseline_candidates': 1,
                            'final_candidates': 1,
                            'added_candidates': 0,
                        },
                    },
                    'trace': [{'stage': 'schedule_decision', 'count': 1, 'status': 'skipped', 'reason': 'ambiguous'}],
                }, False
            return {
                'items': [{'path': 'manual/cases/log-gap.md', 'text': '## 现象\n后台看不到新的运行记录', 'kind': 'chunk', 'line_start': 6, 'line_end': 8}],
                'returned': 1,
                'total': {'value': None, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
                'coverage': {'execution_partial': False},
                'strategy': {'name': '+ask'},
            }, False

        mcp = _FakeMCP(['search_keyword', 'search_semantic', 'ask'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=True)
        case = BY_ID['fuzzy-02']

        # Default text_routes MUST NOT pass schedule=True and MUST NOT emit c3_* routes.
        base_routes = runner.text_routes(case)
        self.assertNotIn('c3_ask', base_routes)
        self.assertNotIn('c3_ask_lexical', base_routes)
        for tool, args in seen_calls:
            self.assertNotIn('schedule', args, f'default route {tool} must not send schedule param')

        # Opt-in c3_routes calls ask with schedule=True, trace=True (and semantic=False for c3_ask_lexical).
        c3_routes = runner.c3_routes(case)
        self.assertEqual({'c3_ask', 'c3_ask_lexical'}, set(c3_routes))
        scored = r.score_case(case, {**base_routes, **c3_routes}, 'manual/')
        self.assertFalse(scored['ask_lexical']['hit'])
        self.assertTrue(scored['c3_ask_lexical']['hit'])
        self.assertTrue(scored['c3_ask_lexical']['all_hit'])
        self.assertEqual('completed', scored['c3_ask_lexical']['c3']['stop_reason'])
        self.assertEqual('context_readback', scored['c3_ask_lexical']['c3']['follow_up_action'])
        self.assertEqual(0, scored['c3_ask_lexical']['c3']['model_calls_used'])
        self.assertEqual(87, scored['c3_ask_lexical']['c3']['extra_chars_used'])
        self.assertEqual(['keyword', 'schedule_decision', 'schedule_followup'], scored['c3_ask_lexical']['c3']['trace_stages'])
        self.assertEqual('ambiguous', scored['c3_ask']['c3']['stop_reason'])
        self.assertTrue(scored['c3_ask']['c3']['fallback_to_baseline'])

    def test_c3_count_route_preserves_unknown_candidate_contract(self):
        def handler(tool: str, args: dict):
            self.assertEqual('ask', tool)
            self.assertTrue(args.get('schedule'))
            return {
                'items': [],
                'returned': 0,
                'total': {'value': None, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
                'coverage': {'execution_partial': False},
                'strategy': {'schedule': {'enabled': True, 'mode': 'bounded_v1', 'stop_reason': 'no_new_evidence', 'fallback_to_baseline': True}},
            }, False

        mcp = _FakeMCP(['ask'], handler)
        runner = r.Runner('server', mcp, _FakeModels(), 'manual/', kbs=['demo'], semantic=False)
        case = BY_ID['count-01']
        c3_cnt = runner.c3_count_routes(case)
        scored = r.score_case(case, c3_cnt, 'manual/')['c3_ask_total']
        self.assertFalse(scored['count_ok'])
        self.assertIsNone(scored['answer'])
        self.assertEqual('unknown', scored['accuracy'])
        self.assertEqual('no_new_evidence', scored['c3']['stop_reason'])

    def test_extract_c3_meta_none_when_schedule_absent(self):
        self.assertIsNone(r.extract_c3_meta({'name': '+ask'}, []))
        self.assertIsNone(r.extract_c3_meta(None, None))


if __name__ == '__main__':
    unittest.main()
