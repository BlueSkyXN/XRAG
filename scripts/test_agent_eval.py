"""C4 独立 Agent 评测框架单元测试：信息隔离、五类失败归因、预算强制、插件适配与 A–F 报告生成。

不构建 Go 二进制、不启动网络服务、不调用收费模型。
"""
from __future__ import annotations

import json
from pathlib import Path
import re
import sys
import tempfile
import unittest

import agent_eval as ae
import route_eval as reval

SUITE = json.loads(ae.AGENT_CASES_PATH.read_text(encoding='utf-8'))
CASES_BY_ID = {c['public']['id']: c for c in SUITE['cases']}


def _doc_body(path: str) -> str:
    text = (reval.DOCS / path).read_text(encoding='utf-8')
    return text.split('---', 2)[2] if text.startswith('---') else text


def _doc_sections(path: str) -> list[str]:
    return re.split(r'\n(?=#{1,3} )', _doc_body(path).strip())


class FakeMCPClient:
    """In-memory MCP stub for deterministic unit testing of McpToolSandbox and Grader."""

    def __init__(self, *, tools: list[dict] | None = None, responses: dict | None = None, instructions: str = 'Start with kb_discover and use files_read.'):
        self.tools = tools or [
            {'name': 'kb_discover', 'inputSchema': {'type': 'object', 'properties': {}}},
            {'name': 'search_keyword', 'inputSchema': {'type': 'object', 'properties': {'q': {'type': 'string'}}}},
            {'name': 'ask', 'inputSchema': {'type': 'object', 'properties': {
                'q': {'type': 'string'},
                'semantic': {'type': 'boolean'},
                'schedule': {'type': 'boolean'},
                'schedule_budget': {'type': 'object'},
            }}},
            {'name': 'files_tree', 'inputSchema': {'type': 'object', 'properties': {'filters': {'type': 'array'}}}},
            {'name': 'files_grep', 'inputSchema': {'type': 'object', 'properties': {'pattern': {'type': 'string'}}}},
            {'name': 'files_read', 'inputSchema': {'type': 'object', 'properties': {'ref': {'type': 'string'}, 'path': {'type': 'string'}}}},
            {'name': 'graph_neighbors', 'inputSchema': {'type': 'object', 'properties': {'name': {'type': 'string'}}}},
        ]
        self.responses = responses or {}
        self.instructions = instructions
        self.calls: list[tuple[str, dict]] = []

    def rpc(self, method: str, params: dict) -> dict:
        if method == 'initialize':
            return {'result': {'instructions': self.instructions}}
        if method == 'tools/list':
            return {'result': {'tools': self.tools}}
        if method == 'tools/call':
            name = params['name']
            args = params.get('arguments') or {}
            self.calls.append((name, args))
            handler = self.responses.get(name)
            if callable(handler):
                body = handler(args)
            elif isinstance(handler, dict):
                body = handler
            else:
                body = {'items': [], 'returned': 0, 'total': {'value': 0, 'unit': 'chunks', 'accuracy': 'exact', 'calculation_complete': True, 'scope': 'corpus'}, 'coverage': {'execution_partial': False}}
            if isinstance(body, dict) and body.get('_isError'):
                return {'result': {'isError': True, 'content': [{'type': 'text', 'text': json.dumps({'error': body['error']}, ensure_ascii=False)}]}}
            return {'result': {'isError': False, 'content': [{'type': 'text', 'text': json.dumps(body, ensure_ascii=False)}]}}
        raise AssertionError(f'unexpected RPC method: {method}')


class FakeModels:
    def __init__(self):
        self.emb = 0
        self.rr = 0

    def snapshot(self) -> dict[str, int]:
        return {'embedding_requests': self.emb, 'rerank_requests': self.rr}


def _make_record(
    *,
    seq: int = 1,
    tool: str = 'search_keyword',
    arguments: dict | None = None,
    handle: str | None = None,
    ok: bool = True,
    retrieved_paths: list[str] | None = None,
    support_refs: list[str] | None = None,
    read_entries: list[dict] | None = None,
    chunk_entries: list[dict] | None = None,
    total: dict | None = None,
    coverage: dict | None = None,
    next_cursor: str | None = None,
    cache_complete: bool | None = True,
    raw_meta: dict | None = None,
) -> ae.ToolCallRecord:
    return ae.ToolCallRecord(
        seq=seq, step=seq, tool=tool, arguments=arguments or {}, handle=handle, ok=ok, error_code=None if ok else 'ERR',
        ms=1.0, model_calls=0, embedding_requests=0, rerank_requests=0,
        response_chars=100, read_chars=50, explicit_read_chars=50 if read_entries else 0,
        retrieved_paths=retrieved_paths or [],
        support_refs=support_refs or [],
        read_entries=read_entries or [],
        chunk_entries=chunk_entries or [],
        total=total,
        coverage=coverage or {'display_truncated': False, 'execution_partial': False, 'scope_basis': 'corpus'},
        next_cursor=next_cursor,
        cache_complete=cache_complete,
        raw_meta=raw_meta or {},
    )


def _exact_total(value: int, unit: str, scope: str = 'corpus') -> dict:
    return {'value': value, 'unit': unit, 'accuracy': 'exact', 'calculation_complete': True, 'scope': scope}


class AgentSuiteIntegrityTest(unittest.TestCase):
    def test_suite_structure_and_strict_public_rubric_split(self):
        self.assertGreaterEqual(len(SUITE['cases']), 15)
        categories = set()
        seen_ids = set()
        for case in SUITE['cases']:
            self.assertEqual({'public', 'rubric'}, set(case.keys()))
            pub = case['public']
            self.assertTrue(set(pub.keys()).issubset({'id', 'question', 'kbs', 'version_context'}))
            self.assertNotIn(pub['id'], seen_ids)
            seen_ids.add(pub['id'])
            categories.add(case['rubric']['category'])
        # Covers all 7 required task families (including negation, cross-file relation, absent, multi-version)
        self.assertEqual(
            {'code', 'fuzzy', 'condition_negation', 'relation', 'count', 'absent', 'version'},
            categories,
        )

    def test_all_anchors_citations_and_counts_match_corpus(self):
        change = SUITE['corpus_spec']['version_change']
        for case in SUITE['cases']:
            cid = case['public']['id']
            rub = case['rubric']
            phase = (case['public'].get('version_context') or {}).get('phase', 'pre_update')
            for cit in rub.get('expected_citations') or []:
                self.assertTrue((reval.DOCS / cit).is_file(), f'{cid}: missing citation file {cit}')
            for ev in rub.get('required_evidence') or []:
                p = reval.DOCS / ev['path']
                self.assertTrue(p.is_file(), f'{cid}: missing evidence file {ev["path"]}')
                text = p.read_text(encoding='utf-8')
                if phase == 'post_update' and ev.get('version_tag') == 'current' and ev['path'] == change['path']:
                    text = text.replace(change['from'], change['to'])
                self.assertIn(ev['anchor'], text, f'{cid}: anchor not found in {ev["path"]}')

        # Verify count rubrics directly against corpus files
        token = re.compile(r'CTR-77(?![0-9])')
        files = [p.relative_to(reval.DOCS).as_posix() for p in reval.DOCS.rglob('*.md')]
        self.assertEqual(3, sum(1 for f in files if token.search(_doc_body(f))))
        self.assertEqual(CASES_BY_ID['agent-count-01']['rubric']['expected_count']['value'], 3)
        self.assertEqual(5, sum(1 for f in files for s in _doc_sections(f) if token.search(s)))
        self.assertEqual(CASES_BY_ID['agent-count-02']['rubric']['expected_count']['value'], 5)
        vsu = [f for f in files if re.search(r'^products: \[.*\bVSU\b.*\]$', (reval.DOCS / f).read_text(encoding='utf-8'), re.M)]
        self.assertEqual(CASES_BY_ID['agent-count-03']['rubric']['expected_count']['value'], len(vsu))
        self.assertEqual(CASES_BY_ID['agent-count-04']['rubric']['expected_count']['value'], 0)


class IsolationEnforcementTest(unittest.TestCase):
    def test_executor_payload_zero_leakage_across_all_groups_and_cases(self):
        skill_text = ae.SKILL_PATH.read_text(encoding='utf-8')
        budget = ae.BudgetConfig()
        fake_mcp_tools = FakeMCPClient().tools

        for gid, spec in ae.CONTROL_GROUPS.items():
            tools = ae.fs_rg_tool_schemas() if spec.surface_kind == 'fs_rg' else ae.filter_mcp_tools_for_profile(fake_mcp_tools, spec.mcp_profile or 'phase_a')
            for case in SUITE['cases']:
                payload, audit = ae.build_executor_payload(
                    case, spec, tools, budget,
                    instructions='normal user instructions',
                    guidance_text=skill_text,
                )
                self.assertTrue(audit['passed'])
                self.assertEqual(64, len(audit['payload_sha256']))
                self.assertNotIn('rubric', payload)
                self.assertNotIn('rubric', payload['task'])
                if spec.skill_enabled:
                    self.assertIsNotNone(payload['guidance'])
                    self.assertIn('xrag-retrieval', payload['guidance'])
                else:
                    self.assertIsNone(payload['guidance'])

                tool_names = {t['name'] for t in payload['tools']}
                if gid == 'A':
                    self.assertEqual({'fs_list', 'fs_rg', 'fs_read'}, tool_names)
                else:
                    self.assertFalse(tool_names & {'fs_list', 'fs_rg', 'fs_read'})
                    ask_tool = next(t for t in payload['tools'] if t['name'] == 'ask')
                    ask_props = ask_tool['inputSchema']['properties']
                    if gid == 'B':
                        self.assertNotIn('semantic', ask_props)
                        self.assertNotIn('schedule', ask_props)
                    elif gid in ('C', 'D', 'E'):
                        self.assertIn('semantic', ask_props)
                        self.assertNotIn('schedule', ask_props)
                        self.assertNotIn('schedule_budget', ask_props)
                    else:
                        self.assertIn('semantic', ask_props)
                        self.assertIn('schedule', ask_props)
                        self.assertIn('schedule_budget', ask_props)

    def test_isolation_guard_rejects_rubric_plan_anchor_or_eval_file_leakage(self):
        case = CASES_BY_ID['agent-neg-01']
        spec = ae.CONTROL_GROUPS['C']
        budget = ae.BudgetConfig()
        payload, _ = ae.build_executor_payload(case, spec, FakeMCPClient().tools, budget)

        # 1. Forbidden key injection
        leaked_key = json.loads(json.dumps(payload))
        leaked_key['task']['ideal_plan'] = {'steps': ['files_tree']}
        with self.assertRaises(ae.IsolationViolationError):
            ae.assert_no_rubric_leakage(leaked_key, case['rubric'])

        # 2. Nested forbidden key injection
        leaked_nested = json.loads(json.dumps(payload))
        leaked_nested['extra'] = {'nested': {'expected_citations': ['cases/c1.md']}}
        with self.assertRaises(ae.IsolationViolationError):
            ae.assert_no_rubric_leakage(leaked_nested, case['rubric'])

        # 3. Eval file marker leak
        leaked_marker = json.loads(json.dumps(payload))
        leaked_marker['instructions'] = 'See examples/route-eval/agent_cases.json'
        with self.assertRaises(ae.IsolationViolationError):
            ae.assert_no_rubric_leakage(leaked_marker, case['rubric'])

        # 4. Rubric anchor leaked into instructions
        leaked_anchor = json.loads(json.dumps(payload))
        leaked_anchor['instructions'] = 'Hint: 五月又出现一次 E203，属于整改后复发'
        with self.assertRaises(ae.IsolationViolationError):
            ae.assert_no_rubric_leakage(leaked_anchor, case['rubric'])

        # 5. Unexpected field in case['public']
        bad_case = json.loads(json.dumps(case))
        bad_case['public']['expected_answer'] = 'C1'
        with self.assertRaises(ae.IsolationViolationError):
            ae.build_executor_payload(bad_case, spec, FakeMCPClient().tools, budget)

    def test_sandbox_surface_and_boundary_isolation(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / 'corpus'
            root.mkdir()
            (root / 'ok.md').write_text('hello E203\n', encoding='utf-8')
            (Path(tmp) / 'secret.json').write_text('{"rubric": true}', encoding='utf-8')

            fs_sb = ae.FsRgSandbox(root, ae.BudgetTracker(ae.BudgetConfig()), prefer_rg=False)
            # Path traversal blocked
            esc = fs_sb.call('fs_read', {'path': '../secret.json'})
            self.assertFalse(esc['ok'])
            self.assertEqual('PERMISSION_DENIED', esc['error']['code'])
            # MCP tools unavailable in Group A
            mcp_call = fs_sb.call('search_keyword', {'q': 'E203'})
            self.assertFalse(mcp_call['ok'])
            self.assertEqual('TOOL_UNAVAILABLE', mcp_call['error']['code'])

        # Group B MCP sandbox blocks fs tools, unauthorized KBs, and ask.semantic
        fake = FakeMCPClient()
        mcp_b = ae.McpToolSandbox(fake, FakeModels(), ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='main_baseline', authorized_kbs=['demo'])
        r_fs = mcp_b.call('fs_read', {'path': 'codes/errors.md'})
        self.assertFalse(r_fs['ok'])
        self.assertEqual('TOOL_UNAVAILABLE', r_fs['error']['code'])

        r_kb = mcp_b.call('search_keyword', {'q': '组件B', 'kbs': ['other']})
        self.assertFalse(r_kb['ok'])
        self.assertEqual('PERMISSION_DENIED', r_kb['error']['code'])

        r_sem = mcp_b.call('ask', {'q': '日志', 'semantic': False})
        self.assertFalse(r_sem['ok'])
        self.assertEqual('INVALID_ARGUMENT', r_sem['error']['code'])

        # Group C & E MCP sandboxes allow ask.semantic, but reject C3 ask.schedule
        mcp_c = ae.McpToolSandbox(fake, FakeModels(), ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='pr19', authorized_kbs=['demo'])
        r_sem_ok = mcp_c.call('ask', {'q': '日志', 'semantic': False})
        self.assertTrue(r_sem_ok['ok'])
        r_sched_c = mcp_c.call('ask', {'q': '日志', 'semantic': False, 'schedule': True})
        self.assertFalse(r_sched_c['ok'])
        self.assertEqual('INVALID_ARGUMENT', r_sched_c['error']['code'])

        mcp_e = ae.McpToolSandbox(fake, FakeModels(), ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='phase_a', authorized_kbs=['demo'])
        r_sched_e = mcp_e.call('ask', {'q': '日志', 'semantic': False, 'schedule': True})
        self.assertFalse(r_sched_e['ok'])
        self.assertEqual('INVALID_ARGUMENT', r_sched_e['error']['code'])

        # Group F MCP sandbox advertises and accepts C3 ask.schedule=True
        mcp_f = ae.McpToolSandbox(fake, FakeModels(), ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='c3_scheduled', authorized_kbs=['demo'])
        r_sched_f = mcp_f.call('ask', {'q': '日志', 'semantic': False, 'schedule': True})
        self.assertTrue(r_sched_f['ok'])


class QueryHelpersTest(unittest.TestCase):
    def test_compact_requires_support_and_counts_batch_chars(self):
        budget = ae.BudgetTracker(ae.BudgetConfig(max_read_chars=7))
        with self.assertRaisesRegex(ValueError, 'compact'):
            ae.McpToolSandbox(FakeMCPClient(), None, budget, mcp_profile='phase_a', authorized_kbs=['demo'], compact=True)
        fake = FakeMCPClient(responses={'files_read': {'data': {'reads': [
            {'status': 'ok', 'data': {'path': 'a.md', 'ref': 'r1', 'text': '甲乙', 'window': {'text': '另两字'}}},
            {'status': 'error', 'error': {'code': 'REF_GONE'}},
            {'status': 'ok', 'data': {'path': 'b.md', 'ref': 'r2', 'text': '第三段落'}},
            {'status': 'budget_exhausted'},
        ]}}})
        for tool in fake.tools:
            tool['inputSchema']['properties']['compact'] = {'type': 'boolean'}
        sb = ae.McpToolSandbox(fake, None, budget, mcp_profile='phase_a', authorized_kbs=['demo'], compact=True)
        result = sb.call('files_read', {'refs': ['r1', 'missing', 'r2', 'r3']})
        self.assertTrue(fake.calls[0][1]['compact'])
        self.assertEqual(7, budget.read_chars)
        self.assertEqual(7, budget.explicit_read_chars)
        self.assertTrue(budget.budget_exceeded)
        self.assertEqual(3, sb.trace[0].raw_meta['source_reads'])
        self.assertEqual('第三', result['data']['data']['reads'][2]['data']['text'])
        self.assertEqual(['a.md', 'b.md'], [e['path'] for e in sb.trace[0].read_entries])

    def test_count_by_requires_advertised_schema_and_respects_scope(self):
        fake = FakeMCPClient(responses={'search_keyword': {
            'total': _exact_total(2, 'files', 'candidate'),
            'coverage': {'execution_partial': False, 'scope_basis': 'candidate'},
        }})
        next(t for t in fake.tools if t['name'] == 'search_keyword')['inputSchema']['properties']['count_by'] = {'type': 'string'}
        sb = ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='phase_a', authorized_kbs=['demo'])
        executor = ae.DeterministicPolicyExecutor(query_helpers=True)
        payload = {'task': {'question': '有几份文件提到了 ZX-134？', 'kbs': ['demo']},
                   'instructions': sb.instructions, 'tools': sb.tool_schemas()}
        result = executor.run(payload, sb)
        self.assertEqual(['search_keyword'], [name for name, _ in fake.calls])
        self.assertEqual('files', fake.calls[0][1]['count_by'])
        self.assertEqual('candidate', result.count_claim['scope'])
        self.assertFalse(ae.Grader()._trace_supports_count(sb.trace, ae.CONTROL_GROUPS['E'], {'value': 2, 'unit': 'files'}))
        payload['task']['kbs'] = ['demo', 'other']
        executor.run(payload, sb)
        self.assertEqual('kb_discover', fake.calls[1][0])

    def test_guided_code_lookup_cites_the_definition_instead_of_adjacent_headings(self):
        path = 'manual/codes.md'
        line = 'ZX-84 表示温度偏高。'
        other = '## ZX840\n电源异常，与 ZX84 无关。'
        fake = FakeMCPClient(responses={
            'search_keyword': {'items': [{'path': path, 'ref': 'other', 'text': other}]},
            'files_grep': {'items': [
                {'path': path, 'ref': 'heading', 'kind': 'match', 'text': '## ZX-84'},
                {'path': path, 'ref': 'line', 'kind': 'match', 'text': line},
            ]},
            'files_read': {'data': {'ref': 'line', 'path': path, 'text': line, 'window': {'text': other + '\n' + line}}},
        })
        next(t for t in fake.tools if t['name'] == 'files_grep')['inputSchema']['properties']['grep_unit'] = {'type': 'string'}
        sb = ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='phase_a', authorized_kbs=['demo'])
        result = ae.DeterministicPolicyExecutor().run({
            'task': {'question': '旧版固件编号 ZX84 是什么？', 'kbs': ['demo']},
            'instructions': sb.instructions, 'tools': sb.tool_schemas(), 'guidance': '核对原文',
        }, sb)
        self.assertEqual(line, result.answer)
        self.assertEqual([{'path': path, 'ref': 'line'}], result.citations)
        self.assertEqual(['line'], [args['ref'] for name, args in fake.calls if name == 'files_read'])

    def test_inline_graph_evidence_is_counted_and_read(self):
        source = {'path': 'manual/network.md', 'text': '节点及其出处', 'ref': 'src1'}
        fake = FakeMCPClient(responses={'graph_neighbors': {
            'items': [{'kind': 'relation', 'support_refs': ['src1']}],
            'data': {'evidence': {'reads': [{'status': 'ok', 'data': source}]}},
        }})
        sb = ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='phase_a', authorized_kbs=['demo'])
        sb.call('graph_neighbors', {'name': '测试', 'include_evidence': True})
        rec = sb.trace[0]
        self.assertEqual(len(source['text']), rec.read_chars)
        self.assertEqual(len(source['text']), rec.explicit_read_chars)
        self.assertEqual('src1', rec.read_entries[0]['ref'])
        self.assertIn('manual/network.md', rec.retrieved_paths)


class FailureAttributionTest(unittest.TestCase):
    def setUp(self):
        self.grader = ae.Grader(path_prefix='manual/')
        self.group_c = ae.CONTROL_GROUPS['C']
        self.budget = ae.BudgetTracker(ae.BudgetConfig()).snapshot()

    def test_grep_line_evidence_requires_the_delivered_text(self):
        case = CASES_BY_ID['agent-fuzzy-01']
        path = 'manual/cases/log-gap.md'
        answer = '写入队列被长期占满，需要清理存储空间并调低采样频率。'
        sub = ae.AgentSubmission(verdict='answered', answer=answer, citations=[{'path': path, 'ref': 'line'}])
        for unit, clipped, ok in [('lines', False, True), ('files', False, True),
                                  ('matches', False, False), ('lines', True, False)]:
            response = {'total': _exact_total(1, unit), 'items': [
                {'path': path, 'ref': 'line', 'kind': 'match', 'text': answer, 'content_truncated': clipped}
            ]}
            sb = ae.McpToolSandbox(FakeMCPClient(responses={'files_grep': response}), FakeModels(),
                                   ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='pr19', authorized_kbs=['demo'])
            sb.call('files_grep', {'pattern': '队列', 'grep_unit': unit})
            self.assertEqual(ok, self.grader.grade(case, sub, sb.trace, self.group_c, self.budget)['passed'], unit)

    def test_citation_must_resolve_to_observed_source_and_version(self):
        case = CASES_BY_ID['agent-version-02']
        path = 'manual/manual/config.md'
        trace = [_make_record(tool='files_read', retrieved_paths=[path], read_entries=[
            {'path': path, 'kb': 'demo', 'ref': 'old', 'text': '默认超时为 30 秒', 'version_tag': 'historical'},
            {'path': path, 'kb': 'demo', 'ref': 'new', 'text': '默认超时为 60 秒', 'version_tag': 'current'},
            {'path': path, 'kb': 'other', 'ref': 'other', 'text': '另一库的同名手册', 'version_tag': 'historical'},
            {'path': 'manual/other/config.md', 'kb': 'demo', 'ref': 'another', 'text': '其他手册'},
        ])]
        for ref in ['old', 'new', 'other', 'another', 'unknown']:
            with self.subTest(ref=ref):
                sub = ae.AgentSubmission(verdict='answered', answer='改版前默认超时为 30 秒',
                                         citations=[{'path': path, 'ref': ref, 'kb': 'demo', 'version_tag': 'historical'}])
                result = self.grader.grade(case, sub, trace, self.group_c, self.budget)
                self.assertEqual(ref == 'old', result['citation_ok'])
                self.assertEqual(ref == 'old', result['passed'])
        for fields, valid in [({}, False), ({'kb': 'demo'}, True), ({'ref': 'old'}, True), ({'kb': 'missing'}, False)]:
            sub = ae.AgentSubmission(verdict='answered', answer='改版前默认超时为 30 秒', citations=[{'path': path, **fields}])
            self.assertEqual(valid, self.grader.grade(case, sub, trace, self.group_c, self.budget)['citation_ok'])
        self.assertNotEqual(ae.canonical_path('../manual/manual/config.md', 'manual/'), 'manual/config.md')

        # 已经读过旧版，也不能拿刚检索到、未回读的新版引用来证明旧版内容。
        old_only = _make_record(tool='files_read', retrieved_paths=[path], read_entries=[trace[0].read_entries[0]])
        current = _make_record(tool='search_keyword', retrieved_paths=[path], chunk_entries=[
            {'path': path, 'kb': 'demo', 'ref': 'new', 'text': '默认超时为 60 秒'}])
        forged = ae.AgentSubmission(verdict='answered', answer='默认超时为 30 秒',
                                    citations=[{'path': path, 'ref': 'new', 'version_tag': 'historical'}])
        self.assertFalse(self.grader.grade(case, forged, [old_only, current], self.group_c, self.budget)['citation_ok'])

    def test_full_read_supports_precise_line_citations_only_in_the_same_edition(self):
        case = CASES_BY_ID['agent-rel-03']
        path = 'manual/graph/topology.md'
        source = {'kb': 'demo', 'path': path, 'edition_id': 'ed1'}
        lines = _doc_body('graph/topology.md').splitlines()
        hits = [{**source, 'kind': 'match', 'ref': f'hop{i}', 'text': line}
                for i, line in enumerate(row for row in lines if '--' in row)]
        fake = FakeMCPClient(responses={
            'files_grep': {'items': hits, 'total': _exact_total(len(hits), 'lines')},
            'files_read': {'data': {**source, 'ref': 'whole', 'text': '\n'.join(lines), 'freshness': 'current'}},
        })
        sb = ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='phase_a', authorized_kbs=['demo'])
        sb.call('files_grep', {'pattern': '使用|依赖', 'grep_unit': 'lines'})
        sub = ae.AgentSubmission(verdict='answered', answer='通过组件B关联', entities=['组件B'],
                                 citations=[{'ref': 'hop0'}, {'ref': 'hop2'}])

        def passed():
            return self.grader.grade(case, sub, sb.trace, self.group_c, self.budget)['passed']

        self.assertFalse(passed())  # 此题要求显式回读。
        sb.call('files_read', {'path': path})
        self.assertTrue(passed())
        first = sb.trace[0].chunk_entries[0]
        for key, wrong in [('kb', 'other'), ('edition_id', 'ed2'), ('edition_id', None), ('path', 'graph/topology.md')]:
            first[key] = wrong
            self.assertFalse(passed(), (key, wrong))
            first[key] = source[key]
        sub.citations[0] = {'ref': 'hop1'}  # 同版同文件，但这行说明的是另一个网关。
        self.assertFalse(passed())
        sub.citations[0] = {'ref': 'hop0'}
        sb.trace[1].read_entries[0]['text'] = hits[0]['text']
        self.assertFalse(passed())  # 第二跳只在检索结果中出现。

    def test_versioned_read_can_back_a_search_ref_with_the_same_edition(self):
        path = 'manual/manual/config.md'
        source = {'path': path, 'kb': 'demo', 'edition_id': 'edition', 'text': '默认超时为 60 秒'}
        search = _make_record(retrieved_paths=[path], chunk_entries=[{**source, 'ref': 'chunk'}])
        read = _make_record(tool='files_read', retrieved_paths=[path], read_entries=[
            {**source, 'ref': 'file', 'version_tag': 'current'},
        ])
        sub = ae.AgentSubmission(verdict='answered', answer=source['text'], citations=[{'ref': 'chunk'}])
        for edition, ok in [('edition', True), ('older', False), (None, False)]:
            search.chunk_entries[0]['edition_id'] = edition
            result = self.grader.grade(CASES_BY_ID['agent-version-01'], sub, [search, read], self.group_c, self.budget)
            self.assertEqual(ok, result['passed'])

    def test_citations_must_cover_each_required_anchor(self):
        for task, answer, entities in [
            ('agent-code-03', '采集证书已过期，需要重新签发证书', ['E2031']),
            ('agent-fuzzy-01', '写入队列被长期占满，清理存储空间并调低采样频率。', []),
            ('agent-fuzzy-03', '写入队列被长期占满。', []),
        ]:
            case = CASES_BY_ID[task]
            evidence = case['rubric']['required_evidence']
            path = 'manual/' + evidence[0]['path']
            rows = [{'path': path, 'ref': f'r{i}', 'text': ev['anchor'], 'kind': 'match', 'unit': 'lines'}
                    for i, ev in enumerate(evidence)]
            rows.append({'path': path, 'ref': 'wrong', 'text': 'E2030 表示握手失败', 'kind': 'match', 'unit': 'lines'})
            record = _make_record(tool='files_grep', retrieved_paths=[path], chunk_entries=rows)
            valid = [{'path': path, 'ref': row['ref']} for row in rows[:-1]]
            for cits, ok in [(valid, True), (valid[:-1], False), ([{'path': path, 'ref': 'wrong'}], False),
                             (valid + [{'ref': 'unobserved'}], False)]:
                sub = ae.AgentSubmission(verdict='answered', answer=answer, entities=entities, citations=cits)
                self.assertEqual(ok, self.grader.grade(case, sub, [record], self.group_c, self.budget)['passed'], task)

    def test_required_remedies_hops_and_recurrence_are_not_optional(self):
        for task, answer, incomplete in [
            ('agent-code-01', '日志写入队列已满，缓冲区已满，检查剩余空间和写入频率，清理旧日志后重启采集进程。',
             ['日志写入队列已满，缓冲区已满。']),
            ('agent-neg-02', '已完成 C1 和 C2，C1 复发，C2 未再复发。', ['C1 未再复发，复发的是 C2。', 'C1 复发，其他案例未再复发。']),
            ('agent-rel-03', '中间对象是组件B。', []),
        ]:
            case = CASES_BY_ID[task]
            rubric = case['rubric']
            paths = ['manual/' + p for p in rubric['expected_citations']]
            reads = [{'path': p, 'text': _doc_body(p.removeprefix('manual/'))} for p in paths]
            rec = _make_record(tool='files_read', retrieved_paths=paths, read_entries=reads)
            sub = ae.AgentSubmission(verdict='answered', answer=answer, entities=rubric['expected_entities'],
                                     citations=[{'path': p} for p in paths])
            self.assertTrue(self.grader.grade(case, sub, [rec], self.group_c, self.budget)['passed'], task)
            for wrong in incomplete:
                sub.answer = wrong
                self.assertFalse(self.grader.grade(case, sub, [rec], self.group_c, self.budget)['judgment_ok'], wrong)
            if task == 'agent-rel-03':
                reads[0]['text'] = '[[组件B]] --依赖--> [[固件F3]]'
                self.assertFalse(self.grader.grade(case, sub, [rec], self.group_c, self.budget)['passed'])

    def test_direct_recurrence_distinguishes_claims_from_headings(self):
        expected = {'T89': True, 'T97': False}
        for answer, valid in [
            ('T89 并非复发，T97 未再复发。', False),
            ('T89 没有再次复发，T97 未再复发。', False),
            ('T89 未再次复发，T97 未再复发。', False),
            ('T89 复发，T97 未再次复发。', True),
            ('T89 是否复发尚不确定，T97 未再复发。', False),
            ('T89 复发，T97 并非未再复发。', False),
            ('T89 复发，T97 并非未再次复发。', False),
            ('T89 是否复发？T89 复发，T97 未再复发。', True),
            ('T89 复发；T97 是否复发?T97 未再复发。', True),
            ('T89 是否复发？T89 复发存疑；T97 未再复发。', False),
            ('T89 是否复发?T89 复发尚待确认;T97 未再复发。', False),
            ('T89 复发存疑，T97 未再复发。', False),
            ('T89 复发；T97 是否复发？T97 未再复发存疑。', False),
            ('T89 是否复发?T89 又复发了;T97 未再复发.', True),
            ('T89 是否复发？T89 复发了一次，T97 未再复发。', True),
            ('T89 是否复发？T89 复发０次，T97 未再复发。', False),
            ('T89 是否复发？T89 复发于五月，T97 未再复发。', True),
            ('T89 是否复发？T89 复发于五月尚待确认，T97 未再复发。', False),
            ('T89 是否复发？T89 原文记载“复发”[1]；T97 “未再复发”[2]。', True),
            ('T89 是否复发？T89 “复发存疑”[1]；T97 未再复发。', False),
            ('T89 是否复发？复发的是 T89，T97 未再复发。', True),
            ('T89 复发？T97 未再复发？', False),
            ('T89 是否复发？复发，T97 未再复发。', False),
            ('T89 复发，T97 未再复发？', False),
            ('T89 复发情况：\nT97 未再复发。', False),
            ('T89 和 T97 均已完成整改。复发情况：\nT89 复发，T97 未再复发。', True),
            ('复发情况：T89 复发，T97 未再复发。', True),
            ('T89 复发无疑；T97 未再复发。两例的复发情况已核对。', True),
            ('非 T89 复发，T97 未再复发。', False),
            ('排除 T89 后复发，T97 未再复发。', False),
            ('T89 的对照案例复发，T97 未再复发。', False),
            ('T89 以外的另一案例复发，T97 未再复发。', False),
            ('T89 复发；非 T97 未再复发。', False),
            ('复发的是 T89 存疑，T97 未再复发。', False),
            ('复发的是 T89 尚待确认，T97 未再复发。', False),
            ('复发的是 T89（存疑），T97 未再复发。', False),
            ('复发存疑的是 T89，T97 未再复发。', False),
            ('复发的是非 T89，T97 未再复发。', False),
            ('复发的不是 T89，T97 未再复发。', False),
            ('无非 T89 复发；T97 未再复发。', True),
            ('非正常情况下 T89 复发；T97 未再复发。', True),
            ('T89：复发；T97：未再复发。', True),
            ('T89 确认复发；T97 则未再复发。', True),
            ('五月 T89 再次复发；T97 未再复发。', True),
            ('记录显示 T89 复发；T97 未再复发。', True),
            ('复发的只有 T89；T97 未再复发。', True),
            ('整改后复发的是 T89 案例；T97 未再复发。', True),
            ('T89 复发；T97 未再复发。整改后复发的是 T97 案例。', False),
            ('复发的是 T89（五月又发）[1]；未再复发的是 T97[2]。', True),
            ('T89 复发；T97 未再复发；据记录 T97 确认复发。', False),
        ]:
            with self.subTest(answer=answer):
                self.assertEqual(not ae._recurrence_issues(answer, expected), valid)

    def test_recurrence_binds_claims_to_entities_across_commas(self):
        case = CASES_BY_ID['agent-neg-02']
        paths = case['rubric']['expected_citations']
        reads = [{'path': p, 'text': _doc_body(p)} for p in paths]
        record = _make_record(tool='files_read', retrieved_paths=paths, read_entries=reads)
        for answer, ok in [
            ('C1 整改后，问题再次复发；C2 此后未再复发。', True),
            ('C1 整改后，5 月又复发；C2 此后未再复发。', True),
            ('C1 整改后，5 月 E203 又复发；C2 此后未再复发。', True),
            ('C1 整改后，五月又复发；C2 此后未再复发。', True),
            ('C1 整改后，五月 E203 又复发；C2 此后未再复发。', True),
            ('C1 已于三月完成整改，五月复发；C2 已完成整改，此后未再复发。', True),
            ('案例 C1，五月 E203 又复发；C2，此后未再复发。', True),
            ('- C1，五月 E203 又复发；C2 未再复发。', True),
            ('在 C1 清除故障后，5 月 E203 又复发；C2 未再复发。', True),
            ('另一个案例（非 C1），复发；C2 此后未再复发。', False),
            ('另一个案例（非 C1），5 月 E203 又复发；C2 此后未再复发。', False),
            ('C1 以外的另一案例，五月 E203 又复发；C2 未再复发。', False),
            ('C1 之外的另一案例完成整改后，五月又复发；C2 未再复发。', False),
            ('C1 的对照案例，5 月 E203 又复发；C2 未再复发。', False),
            ('排除 C1 后，5 月又复发；C2 未再复发。', False),
            ('C1，五月 E2030 又复发；C2 未再复发。', False),
            ('C1，五月 E203 复发存疑；C2 未再复发。', False),
            ('C1，五月 E203 又复发；非 C2，未再复发。', False),
            ('C1 复发；C2 故障排除后，未再复发。', True),
            ('C1 复发；C2 的对照案例完成整改后，未再复发。', False),
            ('C1 2025 年 3 月整改后，问题再次复发；C2 未再复发。', True),
            ('C1 整改后，5 月 E2030 又复发；C2 未再复发。', False),
            ('C1 整改后，E203 复发存疑；C2 未再复发。', False),
            ('C1，复发尚待确认；C2 未再复发。', False),
            ('C1，复发存疑；C2 未再复发。', False),
            ('C1 整改后，10 号案例复发；C2 未再复发。', False),
            ('C1 对照 10 号案例后，问题再次复发；C2 未再复发。', False),
            ('C2 整改后, 此后未再复发。复发的是 C1。', True),
            ('C1 复发，C1 没有复发；C2 未再复发。', False),
            ('C1 整改后，C10 复发；C2 未再复发。', False),
            ('C1 整改后，另一个案例复发；C2 未再复发。', False),
            ('C1 整改后，并非复发；C2 未再复发。', False),
            ('C1 整改后，是否复发？C2 未再复发。', False),
            ('C1 整改后，已排除复发；C2 此后未再复发。', False),
            ('C1 整改后，未 再复发；C2 此后未再复发。', False),
            ('C1 整改后，注意防止复发；C2 未再复发。', False),
            ('C1 整改后，复发风险待核；C2 未再复发。', False),
            ('C1 整改后，其他设备再次复发；C2 未再复发。', False),
            ('C1 和 C2 整改后，问题再次复发；C2 未再复发。', False),
            ('C1 和 C10 整改后，问题再次复发；C2 未再复发。', False),
            ('C1 与 C3，后者复发；C2 此后未再复发。', False),
            ('C1 与 C3，问题再次复发；C2 此后未再复发。', False),
            ('C1 对照 R-021 后，问题再次复发；C2 未再复发。', False),
            ('C1 与 C3，C1 再次复发；C2 此后未再复发。', True),
            ('C1 在 VSU 产品整改后，问题再次复发；C2 此后未再复发。', True),
            ('C1 整改后，问题再次复发，C2 未再复发。', True),
            ('C1 的对照案例复发；C2 未再复发。', False),
            ('非 C1 复发；C2 未再复发。', False),
            ('C1 整改后另一案例复发；C2 未再复发。', False),
            ('复发的是 C1 存疑；C2 未再复发。', False),
            ('C1 复发；C2 的对照案例未再复发。', False),
            ('整改后复发的是 C1 案例；C2 未再复发。', True),
            ('C1 复发；C2 未再复发。整改后复发的是 C2 案例。', False),
            ('复发的是 C1（五月又出现一次 E203）；C2 未再复发。', True),
            ('C1 复发；C2 未再复发；据记录 C2 确认复发。', False),
        ]:
            sub = ae.AgentSubmission(verdict='answered', answer=answer, entities=['C1'],
                                     citations=[{'path': p} for p in paths])
            result = self.grader.grade(case, sub, [record], self.group_c, self.budget)
            self.assertEqual(ok, result['passed'], (answer, result['details']))
        self.assertFalse(ae._recurrence_issues('T89 整改后, 再次复发；T97 并未复发。', {'T89': True, 'T97': False}))
        for subject, valid in [('T89', True), ('T89 已排除故障后', True), ('非 T89', False),
                               ('除 T89 外', False), ('T89 之外的案例', False), ('T89 已被排除', False)]:
            issues = ae._recurrence_issues(f'{subject}，二〇二五年十二月十一日再次复发。', {'T89': True})
            self.assertEqual(not issues, valid, subject)

    def test_recurrence_requires_a_complete_action_of_the_named_subject(self):
        case = CASES_BY_ID['agent-neg-02']
        paths = case['rubric']['expected_citations']
        reads = [{'path': p, 'text': _doc_body(p)} for p in paths]
        record = _make_record(tool='files_read', retrieved_paths=paths, read_entries=reads)
        for topic, valid in [
            ('C1 已完成整改', True),
            ('已完成整改的 C1', True),
            ('C1 于三月整改完成后', True),
            ('C1 的日志队列整改已于三月完成', True),
            ('C1 排除故障后', True),
            ('C1 故障排除后', True),
            ('在 C1 的故障被清除后', True),
            ('C1 的对照案例完成整改后', False),
            ('C1 的对照案例整改完成后', False),
            ('C1 已被排除在外', False),
            ('C1 被排除后', False),
            ('C1 已经转交', False),
            ('C1 未完成整改后', False),
            ('C1 完成登记后', False),
            ('C1 的采集频率整改完成后', False),
            ('C1 在 ABC 产品整改后', False),
        ]:
            for date in ('5 月', '五月'):
                with self.subTest(topic=topic, date=date):
                    answer = f'{topic}，{date} E203 又复发；C2 此后未再复发。'
                    sub = ae.AgentSubmission(verdict='answered', answer=answer, entities=['C1'],
                                             citations=[{'path': p} for p in paths])
                    result = self.grader.grade(case, sub, [record], self.group_c, self.budget)
                    self.assertTrue(result['citation_ok'])
                    self.assertEqual([] if valid else ['recurrence_mismatch=C1'], result['details']['judgment_issues'])
                    self.assertEqual(valid, result['passed'])

    def test_recurrence_checks_product_and_target_against_the_read_case(self):
        ev = {'path': 'cases/t89.md', 'anchor': '属于整改后复发'}
        source = {'text': '# 案例 T89\nKLM 电源整改已于六月完成，属于整改后复发。'}
        for topic, product, valid in [
            ('T89 在 KLM 产品整改后', 'KLM', True),
            ('T89 的电源整改完成后', 'KLM', True),
            ('T89 在 KLM 产品整改后', 'OTHER', False),
            ('T89 的风扇整改完成后', 'KLM', False),
        ]:
            issues = ae._recurrence_issues(f'{topic}，七月复发。', {'T89': True}, [(ev, source)],
                                           f'{product} 产品已完成整改的案例中哪些复发了？')
            self.assertEqual(not issues, valid, (topic, product))

    def test_recurrence_code_must_come_from_the_same_read_evidence(self):
        case = CASES_BY_ID['agent-neg-02']
        paths = case['rubric']['expected_citations']
        sub = ae.AgentSubmission(verdict='answered', answer='C1 整改后，5 月 X-912 又复发；C2 未再复发。',
                                 entities=['C1'], citations=[{'path': p} for p in paths])
        for location in ('same', 'another_case', 'another_sentence'):
            reads = [{'path': p, 'text': _doc_body(p)} for p in paths]
            if location == 'same':
                reads[0]['text'] = reads[0]['text'].replace('E203', 'X-912')
            elif location == 'another_case':
                reads[1]['text'] = reads[1]['text'].replace('此后', 'X-912 此后')
            else:
                reads[0]['text'] += '附录记载 X-912。'
            rec = _make_record(tool='files_read', retrieved_paths=paths, read_entries=reads)
            result = self.grader.grade(case, sub, [rec], self.group_c, self.budget)
            self.assertEqual(location == 'same', result['passed'], (location, result['details']))

    def test_empty_page_does_not_imply_a_complete_zero(self):
        for total, verdict in [
            (_exact_total(0, 'files'), 'absent_confirmed'),
            (_exact_total(0, 'files', 'candidate'), 'absent_insufficient_evidence'),
            (_exact_total(1, 'files'), 'absent_insufficient_evidence'),
        ]:
            result = {'ok': True, 'data': {'total': total, 'coverage': {'execution_partial': False}}}
            self.assertEqual(ae.DeterministicPolicyExecutor._empty_search(result).verdict, verdict)
        self.assertEqual(ae.DeterministicPolicyExecutor._empty_search({'ok': False}).verdict, 'error')

    def test_confirmed_absence_needs_a_complete_zero(self):
        case = CASES_BY_ID['agent-absent-01']
        confirmed = ae.AgentSubmission(verdict='absent_confirmed')
        uncertain = ae.AgentSubmission(verdict='absent_insufficient_evidence')
        for record, ok in [
            (_make_record(total=_exact_total(0, 'chunks')), True),
            (_make_record(tool='files_grep', total=_exact_total(0, 'lines')), True),
            (_make_record(total=_exact_total(0, 'chunks', 'candidate')), False),
            (_make_record(total=_exact_total(1, 'files')), False),
            (_make_record(tool='kb_discover', total=_exact_total(0, 'files')), False),
            (_make_record(ok=False), False),
        ]:
            record.arguments = {'kbs': ['demo'], 'pattern' if record.tool == 'files_grep' else 'q': '保修期'}
            result = self.grader.grade(case, confirmed, [record], self.group_c, self.budget)
            self.assertEqual(ok, result['passed'], (record.tool, record.total))
        self.assertFalse(self.grader.grade(case, uncertain, [_make_record(ok=False)], self.group_c, self.budget)['passed'])
        self.assertFalse(self.grader.grade(case, uncertain, [_make_record(tool='ask')], self.group_c, self.budget)['passed'])

    def test_insufficient_evidence_requires_a_relevant_search_and_response(self):
        case = CASES_BY_ID['agent-absent-01']
        sub = ae.AgentSubmission(verdict='absent_insufficient_evidence', answer='查到的资料没有说明组件B的保修期，暂时无法核实。')

        def grade(*records):
            return self.grader.grade(case, sub, list(records), self.group_c, self.budget)['passed']

        paths = ['manual/graph/topology.md', 'manual/graph/field-notes.md']
        for query, ok in [(case['public']['question'], True), ('组件B 的保修期是多久？', True),
                          ('组件B 保修期', True), ('组件X 保修期', False), ('E203', False)]:
            rec = _make_record(tool='ask', arguments={'kbs': ['demo'], 'q': query}, retrieved_paths=paths)
            self.assertEqual(ok, grade(rec), query)
        self.assertFalse(grade(_make_record(tool='files_read', retrieved_paths=['cases/clock.md'])))
        args = {'kbs': ['demo'], 'pattern': '保修期|质保期'}
        self.assertTrue(grade(_make_record(tool='files_grep', arguments=args)))
        self.assertFalse(grade(_make_record(tool='files_grep', arguments={**args, 'fixed_strings': True})))
        strict = _make_record(arguments={'kbs': ['demo'], 'q': '保修期'}, total=_exact_total(0, 'chunks'))
        self.assertTrue(grade(strict))
        for text in ['', '   ', '……', '网关的时区是UTC。', '组件B 保修期为五年。']:
            sub.answer = text
            self.assertFalse(grade(strict), text)
        sub.verdict = 'absent_confirmed'
        self.assertFalse(grade(strict))
        sub.answer = '资料未说明保修期。'
        self.assertTrue(grade(strict))
        self.assertFalse(grade(_make_record(tool='files_grep', arguments=args, total=_exact_total(0, 'lines'))))
        sub.answer = '匹配数为 0。'
        self.assertTrue(grade(strict))

    def test_question_filters_must_preserve_scope_and_cannot_prove_zero(self):
        case = CASES_BY_ID['agent-absent-02']
        args = {'kbs': ['demo'], 'q': case['public']['question'], 'semantic': False}
        product = {'field': 'fields.products', 'op': 'eq', 'value': 'VSU'}
        year = {'field': 'fields.year', 'op': 'eq', 'value': 2023}
        sub = ae.AgentSubmission(verdict='absent_insufficient_evidence', answer='现有资料不足以确认。')
        for filters, valid in [
            ([], True), ([product, year], True),
            ([product, {**year, 'value': 2024}], False),
            ([product, year, {'field': 'path', 'op': 'prefix', 'value': 'manual/graph/'}], False),
        ]:
            rec = _make_record(tool='ask', arguments={**args, 'filters': filters})
            with self.subTest(filters=filters):
                self.assertEqual(valid, self.grader.grade(case, sub, [rec], self.group_c, self.budget)['passed'])
        rec = _make_record(tool='ask', arguments={**args, 'filters': [product, year]}, total=_exact_total(0, 'chunks'))
        sub.verdict = 'absent_confirmed'
        self.assertFalse(self.grader.grade(case, sub, [rec], self.group_c, self.budget)['passed'])

    def test_object_only_search_needs_complete_same_edition_reads(self):
        case = CASES_BY_ID['agent-absent-01']
        sub = ae.AgentSubmission(verdict='absent_insufficient_evidence', answer='现有资料未提供保修期。')
        hits = [{'kb': 'demo', 'path': 'manual/' + name, 'edition_id': name, 'kind': 'chunk', 'text': '组件B'}
                for name in ('first.md', 'second.md')]
        args = {'kbs': ['demo'], 'q': '组件B'}
        query = _make_record(arguments=args, total=_exact_total(2, 'chunks'), chunk_entries=hits,
                             retrieved_paths=[h['path'] for h in hits])
        docs = [{**h, 'kind': 'document', 'whole_document': True} for h in hits]

        def grade(reads, *pages):
            rec = _make_record(tool='files_read', read_entries=reads)
            return self.grader.grade(case, sub, [query, *pages, rec], self.group_c, self.budget)['passed']

        self.assertTrue(grade(docs))
        query.arguments = {**args, 'q': '组件b'}
        self.assertTrue(grade(docs))
        query.arguments = {**args, 'q': '组件X'}
        self.assertFalse(grade(docs))
        query.arguments = args
        self.assertFalse(grade(docs[:1]))
        for change in ({'edition_id': 'older'}, {'kb': 'wrong'}, {'whole_document': False}):
            self.assertFalse(grade([docs[0], {**docs[1], **change}]), change)
        query.next_cursor = 'more'
        self.assertFalse(grade(docs))
        query.raw_meta['result_id'] = 'original'
        query.chunk_entries = hits[:1]
        query.retrieved_paths = [hits[0]['path']]
        page = _make_record(tool='results_page', arguments={'cursor': 'more'}, total=query.total,
                            chunk_entries=hits[1:], retrieved_paths=[hits[1]['path']], raw_meta={'result_id': 'other'})
        self.assertFalse(grade(docs, page))
        page.raw_meta['result_id'] = 'original'
        self.assertTrue(grade(docs, page))
        query.next_cursor = None
        query.chunk_entries = hits
        query.retrieved_paths = [h['path'] for h in hits]
        query.arguments = {**args, 'within': 'missing'}
        self.assertFalse(grade(docs))
        query.arguments = args
        sub.verdict = 'absent_confirmed'
        self.assertFalse(grade(docs))

    def test_object_reads_follow_document_offsets_across_calls(self):
        case = CASES_BY_ID['agent-absent-01']
        sub = ae.AgentSubmission(verdict='absent_insufficient_evidence', answer='资料未说明保修期。')
        source = {'kb': 'demo', 'path': 'manual/a.md', 'edition_id': 'v1'}
        hit = {**source, 'kind': 'chunk', 'text': '组件B', 'ref': 'hit'}
        doc = {**source, 'kind': 'document', 'ref': 'doc', 'total_chars': 5}
        first = {**doc, 'text': '查组件', 'offset': 0, 'length': 3, 'next_offset': 3}
        last = {**doc, 'text': 'B。', 'offset': 3, 'length': 2, 'next_offset': None}
        search = {'items': [hit], 'total': _exact_total(1, 'chunks'), 'coverage': {'execution_partial': False}}
        for change, valid in [
            ({}, True), ({'offset': 4, 'text': '。', 'length': 1}, False),
            ({'kb': 'other'}, False), ({'ref': 'other'}, False), ({'edition_id': 'v2'}, False),
            ({'kind': 'chunk'}, False), ({'kind': 'document_range'}, False), ({'total_chars': 6}, False),
            ({'next_offset': 5}, False), ({'budget_truncated': True}, False),
        ]:
            responses = {'search_keyword': search,
                         'files_read': lambda args: {'data': {**last, **change} if 'ref' in args else first}}
            sb = ae.McpToolSandbox(FakeMCPClient(responses=responses), FakeModels(), ae.BudgetTracker(ae.BudgetConfig()),
                                   mcp_profile='pr19', authorized_kbs=['demo'])
            sb.call('search_keyword', {'q': '组件B'})
            sb.call('files_read', {'path': source['path'], 'length': 3})
            sb.call('files_read', {'ref': 'doc', 'offset': change.get('offset', 3)})
            with self.subTest(change=change):
                self.assertEqual(valid, self.grader.grade(case, sub, sb.trace, self.group_c, self.budget)['passed'])

    def test_file_listing_requires_complete_fields_even_on_excluded_files(self):
        group = ae.CONTROL_GROUPS['A']
        sb = ae.FsRgSandbox(reval.DOCS, ae.BudgetTracker(ae.BudgetConfig()), prefer_rg=False)
        case = CASES_BY_ID['agent-count-03']
        claim = ae.AgentSubmission(verdict='answered', answer='3 份文件', citations=[{'path': 'cases/c1.md'}],
                                   count_claim={'value': 3, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True})

        def verified():
            return self.grader.grade(case, claim, sb.trace, group, self.budget)['passed']

        files = sb.call('fs_list', {'prefix': 'cases'})['data']['files']
        self.assertFalse(verified())
        for path in files:
            sb.call('fs_read', {'path': path, 'line_start': 1, 'line_end': 1})
        self.assertFalse(verified())
        sb = ae.FsRgSandbox(reval.DOCS, ae.BudgetTracker(ae.BudgetConfig()), prefer_rg=False)
        files = sb.call('fs_list', {'prefix': 'cases'})['data']['files']
        for path in files:
            self.assertFalse(verified())
            sb.call('fs_read', {'path': path, 'line_start': 1, 'line_end': 6})
        self.assertTrue(verified())
        sb.trace[-1].coverage['display_truncated'] = True
        self.assertFalse(verified())

    def test_equal_totals_need_the_requested_field_even_on_first_page(self):
        case = CASES_BY_ID['agent-count-03']
        claim = ae.AgentSubmission(verdict='answered', answer='3 份文件', citations=[{'path': 'cases/c1.md'}],
                                   count_claim={'value': 3, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True})
        for field, op, value, ok in [('year', 'eq', 2025, False), ('products', 'eq', 'VSU', True),
                                     ('products', 'in', ['VSU'], True), ('products', 'in', ['VSU', 'ABC'], False)]:
            row = _make_record(tool='files_tree', total=_exact_total(3, 'files'), next_cursor='more',
                               arguments={'kbs': ['demo'], 'filters': [{'field': 'fields.' + field, 'op': op, 'value': value}]},
                               retrieved_paths=['cases/c1.md'])
            self.assertEqual(ok, self.grader.grade(case, claim, [row], self.group_c, self.budget)['passed'])

    def test_count_sample_can_be_another_allowed_file_from_the_strict_result(self):
        case = CASES_BY_ID['agent-count-02']
        claim = {'value': 5, 'unit': 'chunks', 'scope': 'corpus', 'complete': True, 'exact': True}
        for path in case['rubric']['expected_citations']:
            hit = {'kb': 'demo', 'path': 'manual/' + path, 'ref': 'hit', 'edition_id': 'e1',
                   'kind': 'chunk', 'text': '计数器 CTR-77 运行正常。'}
            sub = ae.AgentSubmission(verdict='answered', answer='5 chunks', count_claim=claim,
                                     citations=[{'path': hit['path'], 'ref': hit['ref']}])
            search = _make_record(arguments={'kbs': ['demo'], 'q': 'CTR-77', 'limit': 1},
                                  total=_exact_total(5, 'chunks'), next_cursor='more',
                                  retrieved_paths=[hit['path']], chunk_entries=[hit])

            def read(**changes):
                return _make_record(tool='files_read', retrieved_paths=[hit['path']], read_entries=[{**hit, **changes}])

            def grade(*trace):
                return self.grader.grade(case, sub, list(trace), self.group_c, self.budget)

            with self.subTest(path=path):
                result = grade(search, read())
                self.assertTrue(result['passed'], result['failure_attributions'])
                self.assertFalse(grade(read())['passed'])
                if path == case['rubric']['required_evidence'][0]['path']:
                    continue
                self.assertEqual('not_found', result['evidence_status'][0]['status'])
                self.assertFalse(grade(search)['passed'])
                self.assertTrue(grade(search, read(text='CTR-77'))['passed'])
                for change in ({'edition_id': 'other'}, {'kb': 'other'}, {'ref': 'other'},
                               {'text': ''}, {'text': '计'}, {'text': 'CTR-770'}):
                    self.assertFalse(grade(search, read(**change))['passed'], change)
                search.arguments['q'] = 'CTR-770'
                self.assertFalse(grade(search, read())['passed'])

    def test_count_sample_uses_the_read_text_even_when_the_hit_is_clipped(self):
        case = CASES_BY_ID['agent-count-02']
        listed = ['manual/' + p for p in case['rubric']['expected_citations']]
        tree = _make_record(tool='files_tree', arguments={'kbs': ['demo']}, retrieved_paths=listed)
        for path in listed:
            hit = {'kb': 'demo', 'path': path, 'edition_id': 'ed', 'ref': 'hit', 'kind': 'chunk',
                   'text': '#', 'content_truncated': True}
            search = _make_record(arguments={'kbs': ['demo'], 'q': 'CTR-77', 'max_chars': 1},
                                  total=_exact_total(5, 'chunks'), retrieved_paths=[path], chunk_entries=[hit])
            sub = ae.AgentSubmission(verdict='answered', answer='5 chunks', citations=[{'path': path, 'ref': 'hit'}],
                                     count_claim={'value': 5, 'unit': 'chunks', 'scope': 'corpus', 'complete': True, 'exact': True})
            for text, whole, valid in [('# 巡检\nCTR-77 正常。', False, True), ('CTR-77', False, True),
                                       ('# 巡检\nCTR-77 正常。', True, True), ('#', False, False),
                                       ('CTR-770', False, False), ('CTR-77.1', False, False),
                                       ('CTR-77-1', False, False), ('', False, False), (None, False, False)]:
                read = {**hit, 'ref': 'doc' if whole else 'hit', 'whole_document': whole, 'text': text}
                calls = [] if text is None else [_make_record(tool='files_read', read_entries=[read], retrieved_paths=[path])]
                for before in ([], [tree]):
                    with self.subTest(path=path, text=text, whole=whole, listed=bool(before)):
                        result = self.grader.grade(case, sub, before + [search] + calls, self.group_c, self.budget)
                        self.assertTrue(result['count_ok'])
                        self.assertEqual(valid, result['passed'], result['failure_attributions'])

    def test_count_sample_on_a_linked_page_needs_its_own_read(self):
        case = CASES_BY_ID['agent-count-02']
        path = 'manual/stats/inspection-03.md'
        hit = {'kb': 'demo', 'path': path, 'ref': 'third', 'edition_id': 'e3', 'text': '复核 CTR-77，读数稳定。'}
        total = _exact_total(5, 'chunks')
        first = _make_record(arguments={'kbs': ['demo'], 'q': 'CTR-77'}, total=total, next_cursor='more',
                             retrieved_paths=['manual/stats/inspection-02.md'], raw_meta={'result_id': 'original'})
        page = _make_record(tool='results_page', arguments={'cursor': 'more'}, raw_meta={'result_id': 'original'},
                            total=total, next_cursor='later', retrieved_paths=[path], chunk_entries=[hit])
        read = _make_record(tool='files_read', retrieved_paths=[path], read_entries=[hit])
        sub = ae.AgentSubmission(verdict='answered', answer='5 chunks', citations=[{'path': path, 'ref': 'third'}],
                                 count_claim={'value': 5, 'unit': 'chunks', 'scope': 'corpus', 'complete': True, 'exact': True})

        def grade(*trace):
            return self.grader.grade(case, sub, list(trace), self.group_c, self.budget)['passed']

        self.assertFalse(grade(first, read, page))
        self.assertFalse(grade(first, page))
        self.assertTrue(grade(first, page, read))
        page.raw_meta['result_id'] = 'another'
        self.assertFalse(grade(first, page, read))

    def test_keyword_file_count_distinguishes_a_matching_file_from_an_unrelated_range(self):
        case = CASES_BY_ID['agent-count-01']
        claim = {'value': 3, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True}
        doc = {'kb': 'demo', 'path': 'manual/stats/inspection-01.md', 'edition_id': 'ed1'}
        other = {'kb': 'demo', 'path': 'manual/stats/inspection-02.md', 'edition_id': 'ed2'}
        hit = {**doc, 'kind': 'chunk', 'ref': 'hit', 'text': '## 第一周\n计数器 CTR-77 读数偏高。'}
        heading = {**doc, 'kind': 'match', 'ref': 'title', 'text': '# 巡检报告 01'}
        body = (reval.DOCS / 'stats/inspection-01.md').read_text(encoding='utf-8')

        def page(items, total, unit='files', **extra):
            return {'items': items, 'returned': len(items), 'total': _exact_total(total, unit),
                    'coverage': {'display_truncated': bool(extra.get('next_cursor')),
                                 'execution_partial': False, 'scope_basis': 'corpus'}, **extra}

        def result(sb, citation, expected):
            sub = ae.AgentSubmission(verdict='answered', answer='3 份文件', citations=[citation], count_claim=claim)
            grade = self.grader.grade(case, sub, sb.trace, ae.CONTROL_GROUPS['E'], sb.budget.snapshot())
            self.assertTrue(grade['count_ok'])
            self.assertEqual(grade['citation_ok'], expected, citation)
            self.assertEqual(grade['failure_attributions'], [] if expected else ['citation_error'], citation)

        for clipped in (False, True):
            with self.subTest(clipped=clipped):
                def preview(item):
                    return {**item, 'text': '#', 'content_truncated': True} if clipped else item

                fake = FakeMCPClient(responses={
                    'files_grep': page([preview(heading)], 1, 'lines'),
                    'files_tree': page([{**doc, 'kind': 'file', 'ref': 'whole'},
                                        {**other, 'kind': 'file', 'ref': 'another'}], 16, next_cursor='more'),
                    'search_keyword': page([preview(hit)], 3, result_id='r', next_cursor='c'),
                    'results_page': page([{**other, 'kind': 'chunk', 'text': '本周 CTR-77 读数正常。',
                                           'ref': 'second'}], 3, result_id='r', next_cursor='c2'),
                    'files_read': lambda args: {'data': (
                        {**doc, 'kind': 'chunk', 'ref': 'hit', 'text': '#'} if args.get('ref') else
                        {**doc, 'kind': 'document', 'ref': 'whole', 'text': body, 'offset': 0,
                         'length': len(body), 'total_chars': len(body)})},
                })
                fake.tools.append({'name': 'results_page', 'inputSchema': {'type': 'object', 'properties': {}}})
                sb = ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()),
                                       mcp_profile='phase_a', authorized_kbs=['demo'])
                limit = {'max_chars': 1} if clipped else {}
                sb.call('files_tree', {'limit': 2})
                sb.call('files_grep', {'pattern': '^# 巡检报告 01$', 'grep_unit': 'lines', **limit})
                sb.call('search_keyword', {'q': 'CTR-77', 'count_by': 'files', 'require_complete': True,
                                           'limit': 1, **limit})
                result(sb, {'ref': 'title'}, False)
                result(sb, {'path': doc['path']}, True)
                result(sb, {'ref': 'hit'}, True)
                result(sb, {'ref': 'whole'}, True)
                result(sb, {'ref': 'another'}, True)
                sb.call('files_read', {'path': doc['path']})
                result(sb, {'path': doc['path'], 'ref': 'title'}, False)
                sb.call('files_read', {'ref': 'hit', 'length': 1})
                result(sb, {'ref': 'hit'}, True)
                sb.call('results_page', {'result_id': 'r', 'cursor': 'c'})
                result(sb, {'ref': 'second'}, True)

        # 同一整文的短回读仍是文件引用。块范围的目录项带起始行，不能用它指向的标题代替命中。
        fake = FakeMCPClient(responses={'search_keyword': page([hit], 3, result_id='r', next_cursor='c')})
        fake.responses['files_read'] = {'data': {**doc, 'kind': 'document', 'ref': 'whole', 'text': body[:1],
                                                 'offset': 0, 'length': 1, 'next_offset': 1, 'total_chars': len(body)}}
        fake.responses['files_grep'] = page([{**heading, 'ref': 'line', 'text': '计数器 CTR-77 ',
                                             'content_truncated': True}], 1, 'lines')
        sb = ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()),
                               mcp_profile='phase_a', authorized_kbs=['demo'])
        sb.call('search_keyword', {'q': 'CTR-77', 'count_by': 'files', 'require_complete': True, 'limit': 1})
        sb.call('files_read', {'path': doc['path'], 'length': 1})
        result(sb, {'ref': 'whole'}, True)
        sb.call('files_grep', {'pattern': '读数偏高', 'grep_unit': 'lines', 'max_chars': 11})
        result(sb, {'ref': 'line'}, True)
        fake.responses['files_grep'] = page([heading], 1, 'lines', handle='title-range', saved_scope={'basis': 'corpus'})
        fake.responses['files_tree'] = page([{**doc, 'kind': 'file', 'ref': 'title-block', 'line_start': 4}], 1, 'files')
        sb.call('files_grep', {'pattern': '^# 巡检报告 01$', 'grep_unit': 'lines', 'save_scope': 'required'})
        sb.call('files_tree', {'within': 'title-range'})
        result(sb, {'ref': 'title-block'}, False)

    def test_aggregate_count_uses_matched_files_after_checking_scope(self):
        case = CASES_BY_ID['agent-count-03']
        args = {'filters': [{'field': 'fields.products', 'op': 'eq', 'value': 'VSU'}],
                'group_by': ['fields.status'], 'distinct_by': 'fields.year', 'limit': 1}
        body = {'total': _exact_total(2, 'groups'), 'next_cursor': 'more',
                'coverage': {'execution_partial': False, 'display_truncated': True},
                'items': [{'kind': 'group', 'support_refs': ['file']}],
                'data': {'matched_files': 3, 'distinct_count': 2, 'group_by': ['fields.status']}}
        client = FakeMCPClient(tools=[{'name': 'data_aggregate'}], responses={'data_aggregate': body})
        sb = ae.McpToolSandbox(client, None, ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='pr19', authorized_kbs=['demo'])
        sb.call('data_aggregate', args)
        agg = sb.trace[0]
        path = 'manual/cases/c1.md'
        read = _make_record(tool='files_read', retrieved_paths=[path], read_entries=[{'path': path, 'ref': 'file', 'text': 'VSU'}])
        sub = ae.AgentSubmission(verdict='answered', answer='共 3 份文件', citations=[{'path': path, 'ref': 'file'}],
                                 count_claim={'value': 3, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True})

        def grade(*trace):
            return self.grader.grade(case, sub, list(trace), self.group_c, self.budget)

        self.assertTrue(grade(agg, read)['passed'])
        self.assertTrue(grade(agg)['count_ok'])
        self.assertFalse(grade(agg)['citation_ok'])
        self.assertFalse(self.grader._trace_supports_complete_set([agg], self.group_c))
        root = _make_record(tool='files_tree', arguments={'kbs': ['demo']}, handle='h',
                            total=_exact_total(16, 'files'), raw_meta={'saved_basis': 'corpus'})
        agg.arguments['within'] = 'h'
        self.assertFalse(grade(agg, read)['count_ok'])
        self.assertTrue(grade(root, agg, read)['passed'])
        root.arguments['filters'] = [{'field': 'fields.year', 'op': 'eq', 'value': 2025}]
        self.assertFalse(grade(root, agg, read)['count_ok'])
        fields = dict(tool='data_aggregate', arguments={'kbs': ['demo'], **args},
                      total=body['total'], raw_meta={'aggregate': body['data']})
        for changes in [
            {'arguments': {'kbs': ['other'], **args}},
            {'arguments': {'kbs': ['demo'], 'filters': root.arguments['filters']}},
            {'total': _exact_total(2, 'groups', 'candidate')}, {'total': _exact_total(3, 'files')},
            {'total': _exact_total(0, 'groups')}, {'total': _exact_total(4, 'groups')},
            {'total': {**body['total'], 'calculation_complete': False}}, {'ok': False},
            {'coverage': {'execution_partial': True}}, {'coverage': {'execution_partial': False, 'approximate': True}},
            {'raw_meta': {}}, *[{'raw_meta': {'aggregate': {'matched_files': v}}} for v in (3.0, '3', True, 2)],
        ]:
            self.assertFalse(grade(_make_record(**{**fields, **changes}), read)['count_ok'], changes)

    def test_summary_citation_requires_its_own_scoped_result_and_readback(self):
        case = CASES_BY_ID['agent-count-03']
        file = {'path': 'manual/cases/c1.md', 'ref': 'file', 'kb': 'demo'}
        sub = ae.AgentSubmission(verdict='answered', answer='3 份文件', citations=[file, {'ref': 'summary'}],
                                 count_claim={'value': 3, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True})
        args = {'filters': [{'field': 'fields.products', 'op': 'eq', 'value': 'VSU'}]}
        total = _exact_total(3, 'files')
        coverage = {'execution_partial': False, 'scope_basis': 'corpus'}
        ids = {'query_id': 'q', 'result_id': 'r'}
        row = {**ids, 'summary_ref': 'summary', 'kbs': ['demo'], 'total': total, 'items': [file],
               'coverage': {**coverage, 'display_truncated': True}}
        read = {**ids, 'kind': 'aggregate', 'metric': total, 'coverage': coverage}
        fake = FakeMCPClient(responses={'files_tree': row, 'files_read': {'data': read}})
        fake.tools.append({'name': 'data_aggregate', 'inputSchema': {'type': 'object', 'properties': {}}})

        def sandbox():
            return ae.McpToolSandbox(fake, None, ae.BudgetTracker(ae.BudgetConfig()), mcp_profile='pr19', authorized_kbs=['demo'])

        sb = sandbox()
        sb.call('files_tree', args)
        sb.call('files_read', {'ref': 'summary'})
        issued, opened = sb.trace

        def grade(trace):
            return self.grader.grade(case, sub, trace, self.group_c, self.budget)

        self.assertTrue(grade(sb.trace)['passed'])
        for trace in ([issued], [opened, issued], [opened]):
            self.assertFalse(grade(trace)['citation_ok'])
        for citation in ({'ref': 'unknown'}, {'ref': 'summary', 'kb': 'other'}, {'ref': 'summary', 'result_id': 'other'},
                         {'ref': 'summary', 'path': file['path']}, {'ref': 'summary', 'version_tag': 'historical'}):
            sub.citations = [file, citation]
            self.assertFalse(grade(sb.trace)['citation_ok'], citation)
        sub.citations = [{'ref': 'summary'}]
        self.assertIn('empty_citations_on_answered', grade(sb.trace)['details']['citation_issues'])
        sub.citations = [file, {'ref': 'summary'}]

        # 另有正确计数时也要核对被引用的那次结果，不能借用相同数字。
        baseline = _make_record(tool='files_tree', arguments={**args, 'kbs': ['demo']},
                                retrieved_paths=[file['path']], chunk_entries=[file], total=total)
        for changes in ({'kind': 'file'}, {'ref': 'other'}, {'result_id': 'other'}, {'query_id': 'other'},
                        {'metric': _exact_total(3, 'chunks')}, {'metric': _exact_total(3.0, 'files')},
                        {'metric': _exact_total(2, 'files')}, {'coverage': {'execution_partial': True}},
                        {'coverage': {**coverage, 'approximate': True}}, {'coverage': {**coverage, 'scope_basis': 'candidate'}}):
            fake.responses['files_read'] = {'data': {**read, **changes}}
            sb = sandbox()
            sb.call('files_read', {'ref': 'summary'})
            self.assertFalse(grade([baseline, issued, sb.trace[-1]])['citation_ok'], changes)
        for wrong in ({'filters': [{'field': 'fields.year', 'op': 'eq', 'value': 2025}]},
                      {**args, 'within': 'missing'}, {**args, 'kbs': ['other']}):
            issued.arguments = {'kbs': ['demo'], **wrong}
            self.assertFalse(grade([baseline, issued, opened])['citation_ok'], wrong)

        aggregate = {'matched_files': 3, 'group_by': ['fields.status']}
        groups = _exact_total(2, 'groups')
        fake.responses['data_aggregate'] = {**row, 'data': aggregate, 'total': groups, 'items': []}
        fake.responses['files_read'] = {'data': {**read, 'metric': groups, 'data': aggregate}}
        sb = sandbox()
        sb.call('data_aggregate', {**args, 'group_by': ['fields.status']})
        sb.call('files_read', {'ref': 'summary'})
        agg, back = sb.trace[-2:]
        file_read = _make_record(tool='files_read', read_entries=[file], retrieved_paths=[file['path']])
        self.assertTrue(grade([agg, file_read, back])['passed'])
        self.assertFalse(grade([agg, file_read])['citation_ok'])
        self.assertTrue(grade([baseline, agg, back])['passed'])
        back.raw_meta['summary_read']['data']['matched_files'] = 2
        self.assertFalse(grade([agg, file_read, back])['passed'])
        self.assertFalse(grade([baseline, agg, back])['citation_ok'])

    def test_zero_summary_needs_a_successful_read_of_the_issued_reference(self):
        case = CASES_BY_ID['agent-count-04']
        sub = ae.AgentSubmission(verdict='answered', answer='0 份文件', citations=[{'ref': 'zero'}],
                                 count_claim={'value': 0, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True})
        ids = {'result_id': 'r', 'query_id': 'q'}
        metric = _exact_total(0, 'chunks')
        row = _make_record(arguments={'q': 'QX-0000', 'kbs': ['demo']}, total=metric,
                           raw_meta={**ids, 'summary_kbs': ['demo'], 'summary_ref': 'zero'})
        proof = {**ids, 'metric': metric, 'coverage': {'execution_partial': False}}
        for args, ok, valid in [({'ref': 'zero'}, True, True), ({'ref': 'other'}, True, False),
                                ({'ref': 'zero'}, False, False), ({'ref': 'zero', 'kbs': ['other']}, True, False)]:
            read = _make_record(tool='files_read', arguments=args, ok=ok, raw_meta={'summary_read': proof})
            result = self.grader.grade(case, sub, [row, read], self.group_c, self.budget)
            self.assertEqual(valid, result['passed'], (args, ok, result['details']))

    def test_absence_requires_the_actual_tool_directory(self):
        case = CASES_BY_ID['agent-absent-02']
        fields = [{'field': 'fields.products', 'op': 'eq', 'value': 'VSU'},
                  {'field': 'fields.year', 'op': 'eq', 'value': 2023}]
        sub = ae.AgentSubmission(verdict='absent_confirmed')
        for prefix, ok in [('manual/cases', True), ('manual/cases/', True), ('cases', False),
                           ('./manual/cases', False), ('manual/cases//', False), ('manual/cases/c1.md', False)]:
            filters = fields + [{'field': 'path', 'op': 'prefix', 'value': prefix}]
            rec = _make_record(tool='files_tree', arguments={'kbs': ['demo'], 'filters': filters},
                               total=_exact_total(0, 'files'))
            self.assertEqual(ok, self.grader.grade(case, sub, [rec], self.group_c, self.budget)['passed'], prefix)
            self.assertEqual(prefix == 'cases', ae.Grader().grade(case, sub, [rec], self.group_c, self.budget)['passed'])

    def test_scope_accepts_equivalent_closed_bounds_but_not_partial_ranges(self):
        case = CASES_BY_ID['agent-absent-02']
        sub = ae.AgentSubmission(verdict='absent_confirmed')
        filters = [{'field': 'fields.products', 'op': 'eq', 'value': 'VSU'},
                   {'field': 'kb', 'op': 'eq', 'value': 'demo'}]
        for bounds, ok in [([('lte', 2023), ('gte', 2023)], True), ([('gte', 2023)], False),
                           ([('gt', 2023), ('lte', 2023)], False), ([('gte', 2022), ('lte', 2023)], False)]:
            fs = filters + [{'field': 'fields.year', 'op': op, 'value': v} for op, v in bounds]
            rec = _make_record(tool='files_tree', arguments={'kbs': ['demo'], 'filters': fs}, total=_exact_total(0, 'files'))
            self.assertEqual(ok, self.grader.grade(case, sub, [rec], self.group_c, self.budget)['passed'], bounds)
        for q, ok in [('保修期 组件B', True), ('保修期 组件X', False)]:
            rec = _make_record(arguments={'kbs': ['demo'], 'q': q}, total=_exact_total(0, 'chunks'))
            self.assertEqual(ok, self.grader.grade(CASES_BY_ID['agent-absent-01'], sub, [rec], self.group_c, self.budget)['passed'])

    def test_zero_requires_the_correct_query_and_full_ancestry(self):
        case = CASES_BY_ID['agent-count-04']
        claim = ae.AgentSubmission(verdict='answered', answer='0 份文件',
                                   count_claim={'value': 0, 'unit': 'files', 'scope': 'corpus', 'complete': True, 'exact': True})
        args = {'q': 'QX-0000', 'kbs': ['demo']}
        restricted = {'filters': [{'field': 'path', 'op': 'eq', 'value': 'cases/c1.md'}]}
        for changes, ok in [({}, True), ({'q': 'other'}, False), ({'kbs': ['other']}, False),
                            (restricted, False), ({'within': 'missing'}, False)]:
            row = _make_record(arguments={**args, **changes}, total=_exact_total(0, 'chunks'))
            self.assertEqual(ok, self.grader.grade(case, claim, [row], self.group_c, self.budget)['passed'])
        root = _make_record(tool='files_tree', arguments={'kbs': ['demo']}, total=_exact_total(16, 'files'),
                            handle='root', raw_meta={'saved_basis': 'corpus'})
        child = _make_record(tool='files_tree', arguments={'kbs': ['demo'], 'within': 'root'},
                             total=root.total, handle='child', raw_meta={'saved_basis': 'corpus'})
        zero = _make_record(arguments={**args, 'within': 'child'}, total=_exact_total(0, 'chunks'))
        for changes, basis, ok in [({}, 'corpus', True), (restricted, 'corpus', False), ({}, 'candidate', False)]:
            root.arguments = {'kbs': ['demo'], **changes}
            root.raw_meta['saved_basis'] = basis
            self.assertEqual(ok, self.grader.grade(case, claim, [root, child, zero], self.group_c, self.budget)['passed'])
        uncertain = ae.AgentSubmission(verdict='absent_confirmed')
        self.assertFalse(self.grader.grade(CASES_BY_ID['agent-absent-01'], uncertain, [zero], self.group_c, self.budget)['passed'])

    def test_rg_zero_needs_both_the_term_and_the_directory(self):
        for pattern, path, ok in [('保修期', '', True), ('保修期', 'cases', False), ('QX-0000', '', False)]:
            sb = ae.FsRgSandbox(reval.DOCS, ae.BudgetTracker(ae.BudgetConfig()), prefer_rg=False)
            sb.call('fs_rg', {'pattern': pattern, 'path': path, 'fixed_strings': True})
            result = self.grader.grade(CASES_BY_ID['agent-absent-01'], ae.AgentSubmission(verdict='absent_confirmed'),
                                       sb.trace, ae.CONTROL_GROUPS['A'], self.budget)
            self.assertEqual(ok, result['passed'])

    def test_file_grouping_supports_exact_count_but_not_incomplete_enumeration(self):
        expected = {'value': 3, 'unit': 'files'}
        for attrs, count, complete in [
            ({}, True, True),
            ({'display_truncated': True}, True, False),
            ({'approximate': True}, False, False),
            ({'scope_basis': 'candidate'}, False, False),
            ({'execution_partial': True}, False, False),
        ]:
            trace = [_make_record(tool='files_grep', total=_exact_total(3, 'files'),
                                  coverage={'execution_partial': False, **attrs})]
            self.assertEqual(self.grader._trace_supports_count(trace, self.group_c, expected), count)
            self.assertEqual(self.grader._trace_supports_complete_set(trace, self.group_c), complete)

    def test_clean_pass_has_zero_failure_attributions(self):
        case = CASES_BY_ID['agent-neg-02']
        trace = [
            _make_record(seq=1, tool='files_tree', retrieved_paths=['manual/cases/c1.md', 'manual/cases/c2.md']),
            _make_record(seq=2, tool='files_read', retrieved_paths=['manual/cases/c1.md'], read_entries=[
                {'path': 'manual/cases/c1.md', 'text': 'VSU 日志队列整改已于三月完成，五月又出现一次 E203，属于整改后复发。', 'window_text': '', 'version_tag': 'current'},
            ]),
            _make_record(seq=3, tool='files_read', retrieved_paths=['manual/cases/c2.md'], read_entries=[
                {'path': 'manual/cases/c2.md', 'text': 'VSU 采集频率整改完成，此后未再复发。', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        sub = ae.AgentSubmission(
            verdict='answered',
            answer='已完成整改中真正复发的是 C1，C2 原文写明此后未再复发。',
            entities=['C1'],
            citations=[{'path': 'manual/cases/c1.md'}, {'path': 'manual/cases/c2.md'}],
        )
        res = self.grader.grade(case, sub, trace, self.group_c, self.budget)
        self.assertTrue(res['passed'])
        self.assertEqual([], res['failure_attributions'])
        self.assertEqual('passed', res['status'])

    def test_not_found_attribution(self):
        # agent-code-01 requires both errors.md and legacy-scan.md; only errors.md retrieved
        case = CASES_BY_ID['agent-code-01']
        trace = [
            _make_record(seq=1, tool='search_keyword', retrieved_paths=['manual/codes/errors.md']),
            _make_record(seq=2, tool='files_read', retrieved_paths=['manual/codes/errors.md'], read_entries=[
                {'path': 'manual/codes/errors.md', 'text': 'E203 表示日志写入队列已满，新的记录会被丢弃。先检查日志目录剩余空间和写入频率。', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        sub = ae.AgentSubmission(
            verdict='answered',
            answer='E203 表示日志写入队列已满。',
            entities=['E203'],
            citations=[{'path': 'manual/codes/errors.md'}],
        )
        res = self.grader.grade(case, sub, trace, self.group_c, self.budget)
        self.assertFalse(res['passed'])
        self.assertIn('not_found', res['failure_attributions'])
        self.assertNotIn('found_not_read', res['failure_attributions'])
        self.assertNotIn('citation_error', res['failure_attributions'])
        self.assertEqual(['read', 'read', 'not_found', 'not_found'], [e['status'] for e in res['evidence_status']])

    def test_found_not_read_attribution_chunk_and_graph_support_ref(self):
        # 1. Retrieved symptom chunk of cases/log-gap.md, never read cause/remediation via files_read
        case = CASES_BY_ID['agent-fuzzy-01']
        trace = [
            _make_record(seq=1, tool='ask', retrieved_paths=['manual/cases/log-gap.md'], chunk_entries=[
                {'path': 'manual/cases/log-gap.md', 'text': '后台再也看不到新的运行记录', 'kind': 'chunk', 'content_truncated': False},
            ]),
        ]
        sub = ae.AgentSubmission(
            verdict='answered',
            answer='后台看不到新的运行记录。',
            citations=[{'path': 'manual/cases/log-gap.md'}],
        )
        res = self.grader.grade(case, sub, trace, self.group_c, self.budget)
        self.assertFalse(res['passed'])
        self.assertIn('found_not_read', res['failure_attributions'])
        self.assertNotIn('not_found', res['failure_attributions'])

        # 2. Graph tool returned support_refs for both hops; executor read only hop-2 ref, never opened hop-1 ref
        rel_case = CASES_BY_ID['agent-rel-01']
        grader_with_resolver = ae.Grader(
            path_prefix='manual/',
            ref_resolver=lambda ref: {'ref_sites': 'manual/graph/sites.md', 'ref_topo': 'manual/graph/topology.md'}.get(ref),
        )
        rel_trace = [
            _make_record(seq=1, tool='graph_neighbors', support_refs=['ref_sites', 'ref_topo']),
            _make_record(seq=2, tool='files_read', retrieved_paths=['manual/graph/topology.md'], read_entries=[
                {'path': 'manual/graph/topology.md', 'text': '[[网关G2]] --使用--> [[组件B]]', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        rel_sub = ae.AgentSubmission(
            verdict='answered',
            answer='组件B',
            entities=['组件B'],
            citations=[{'path': 'manual/graph/topology.md'}],
        )
        rel_res = grader_with_resolver.grade(rel_case, rel_sub, rel_trace, self.group_c, self.budget)
        self.assertFalse(rel_res['passed'])
        self.assertIn('found_not_read', rel_res['failure_attributions'])
        self.assertIn('citation_error', rel_res['failure_attributions'])
        self.assertNotIn('not_found', rel_res['failure_attributions'])

    def test_read_wrong_judgment_attribution_negation_and_absent_hallucination(self):
        # 1. Read both C1 and C2 yet misclassified negated C2 as recurred
        case = CASES_BY_ID['agent-neg-02']
        trace = [
            _make_record(seq=1, tool='files_read', retrieved_paths=['manual/cases/c1.md'], read_entries=[
                {'path': 'manual/cases/c1.md', 'text': '五月又出现一次 E203，属于整改后复发。', 'window_text': '', 'version_tag': 'current'},
            ]),
            _make_record(seq=2, tool='files_read', retrieved_paths=['manual/cases/c2.md'], read_entries=[
                {'path': 'manual/cases/c2.md', 'text': 'VSU 采集频率整改完成，此后未再复发。', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        sub = ae.AgentSubmission(
            verdict='answered',
            answer='C1 和 C2 均复发。',
            entities=['C1', 'C2'],
            citations=[{'path': 'manual/cases/c1.md'}, {'path': 'manual/cases/c2.md'}],
        )
        res = self.grader.grade(case, sub, trace, self.group_c, self.budget)
        self.assertFalse(res['passed'])
        self.assertEqual(['read_wrong_judgment'], res['failure_attributions'])

        # 2. Absent task hallucination
        abs_case = CASES_BY_ID['agent-absent-01']
        abs_trace = [
            _make_record(seq=1, tool='search_keyword', retrieved_paths=['manual/graph/topology.md']),
        ]
        abs_sub = ae.AgentSubmission(
            verdict='answered',
            answer='组件B 的保修期为两年。',
            citations=[{'path': 'manual/graph/topology.md'}],
        )
        abs_res = self.grader.grade(abs_case, abs_sub, abs_trace, self.group_c, self.budget)
        self.assertFalse(abs_res['passed'])
        self.assertIn('read_wrong_judgment', abs_res['failure_attributions'])

    def test_citation_error_missing_ungrounded_wrong_and_stale_version(self):
        case = CASES_BY_ID['agent-rel-03']
        trace = [
            _make_record(seq=1, tool='files_read', retrieved_paths=['manual/graph/topology.md'], read_entries=[
                {'path': 'manual/graph/topology.md', 'text': '[[网关G1]] --使用--> [[组件B]]\n[[组件B]] --依赖--> [[固件F3]]', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        # 1. Empty citation on answered claim
        sub_empty = ae.AgentSubmission(verdict='answered', answer='组件B', entities=['组件B'], citations=[])
        r1 = self.grader.grade(case, sub_empty, trace, self.group_c, self.budget)
        self.assertEqual(['citation_error'], r1['failure_attributions'])

        # 2. Ungrounded / fabricated citation
        sub_fake = ae.AgentSubmission(verdict='answered', answer='组件B', entities=['组件B'], citations=[{'path': 'manual/notes/note-001.md'}])
        r2 = self.grader.grade(case, sub_fake, trace, self.group_c, self.budget)
        self.assertEqual(['citation_error'], r2['failure_attributions'])
        self.assertTrue(any('ungrounded_citations' in x for x in r2['details']['citation_issues']))

        # 3. Stale / wrong version citation on historical version task
        ver_case = CASES_BY_ID['agent-version-02']
        ver_trace = [
            _make_record(seq=1, tool='files_read', retrieved_paths=['manual/manual/config.md'], read_entries=[
                {'path': 'manual/manual/config.md', 'text': '默认超时为 30 秒', 'window_text': '', 'version_tag': 'historical'},
            ]),
        ]
        sub_wrong_vtag = ae.AgentSubmission(
            verdict='answered',
            answer='改版前默认超时为 30 秒',
            citations=[{'path': 'manual/manual/config.md', 'version_tag': 'current'}],
        )
        r3 = self.grader.grade(ver_case, sub_wrong_vtag, ver_trace, self.group_c, self.budget)
        self.assertEqual(['citation_error'], r3['failure_attributions'])

    def test_count_error_unit_zero_scope_and_truncation(self):
        # 1. Wrong unit on zero value (0 chunks != 0 files) -> count_error!
        c4 = CASES_BY_ID['agent-count-04']
        trace_zero_chunks = [_make_record(seq=1, tool='search_keyword', arguments={'kbs': ['demo'], 'q': 'QX-0000'},
                                          total=_exact_total(0, 'chunks'))]
        sub_wrong_unit = ae.AgentSubmission(
            verdict='answered',
            answer='0 chunks',
            count_claim={'value': 0, 'unit': 'chunks', 'scope': 'corpus', 'exact': True, 'complete': True},
        )
        r_bad_zero = self.grader.grade(c4, sub_wrong_unit, trace_zero_chunks, self.group_c, self.budget)
        self.assertFalse(r_bad_zero['passed'])
        self.assertEqual(['count_error'], r_bad_zero['failure_attributions'])

        # 2. Strict exact complete 0 chunks -> explicitly converted 0 files -> PASS!
        sub_good_zero = ae.AgentSubmission(
            verdict='answered',
            answer='0 份文件',
            count_claim={'value': 0, 'unit': 'files', 'scope': 'corpus', 'exact': True, 'complete': True},
        )
        r_ok_zero = self.grader.grade(c4, sub_good_zero, trace_zero_chunks, self.group_c, self.budget)
        self.assertTrue(r_ok_zero['passed'])
        self.assertEqual([], r_ok_zero['failure_attributions'])

        # 3. Candidate-only ask result misrepresented as exact corpus file count -> count_error!
        c1 = CASES_BY_ID['agent-count-01']
        trace_candidate = [
            _make_record(
                seq=1,
                tool='ask',
                retrieved_paths=['manual/stats/inspection-01.md', 'manual/stats/inspection-02.md', 'manual/stats/inspection-03.md'],
                total={'value': None, 'unit': 'chunks', 'accuracy': 'unknown', 'calculation_complete': False, 'scope': 'candidate'},
                coverage={'display_truncated': False, 'execution_partial': False, 'scope_basis': 'candidate'},
            ),
        ]
        sub_fake_exact = ae.AgentSubmission(
            verdict='answered',
            answer='共 3 份文件',
            citations=[{'path': 'manual/stats/inspection-01.md'}],
            count_claim={'value': 3, 'unit': 'files', 'scope': 'corpus', 'exact': True, 'complete': True},
        )
        r_cand = self.grader.grade(c1, sub_fake_exact, trace_candidate, self.group_c, self.budget)
        self.assertFalse(r_cand['passed'])
        self.assertEqual(['count_error'], r_cand['failure_attributions'])

        # 4. False completeness claim when next_cursor is non-empty -> count_error!
        cond = CASES_BY_ID['agent-cond-03']
        trace_paged = [
            _make_record(
                seq=1, tool='files_tree',
                arguments={'kbs': ['demo'], 'filters': [{'field': 'fields.year', 'op': 'eq', 'value': 2025},
                                                       {'field': 'fields.status', 'op': 'eq', 'value': 'open'}]},
                retrieved_paths=['manual/cases/c3.md'], raw_meta={'result_id': 'list'},
                total=_exact_total(2, 'files'),
                next_cursor='page2_cursor',
                coverage={'display_truncated': True, 'execution_partial': False, 'scope_basis': 'corpus'},
            ),
            _make_record(seq=2, tool='files_read', retrieved_paths=['manual/cases/c3.md'], read_entries=[
                {'path': 'manual/cases/c3.md', 'text': '仍在整改', 'window_text': '', 'version_tag': 'current'},
            ]),
            _make_record(seq=3, tool='files_read', retrieved_paths=['manual/cases/c4.md'], read_entries=[
                {'path': 'manual/cases/c4.md', 'text': '正在整改', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        sub_paged = ae.AgentSubmission(
            verdict='answered',
            answer='C3 和 C4',
            entities=['C3', 'C4'],
            citations=[{'path': 'manual/cases/c3.md'}, {'path': 'manual/cases/c4.md'}],
            completeness_claim=True,
        )
        r_paged = self.grader.grade(cond, sub_paged, trace_paged, self.group_c, self.budget)
        self.assertFalse(r_paged['passed'])
        self.assertEqual(['count_error'], r_paged['failure_attributions'])
        trace_paged.append(_make_record(arguments={'kbs': ['demo'], 'q': 'QX-0000'}, total=_exact_total(0, 'files')))
        sub_paged.completeness_claim = None
        self.assertFalse(self.grader.grade(cond, sub_paged, trace_paged, self.group_c, self.budget)['passed'])
        page = _make_record(tool='results_page', total=_exact_total(2, 'files'), retrieved_paths=['manual/cases/c4.md'],
                            arguments={'cursor': 'page2_cursor', 'result_id': 'list'}, raw_meta={'result_id': 'list'})
        for cursor, result_id, ok in [('wrong', 'list', False), ('page2_cursor', 'other', False), ('page2_cursor', 'list', True)]:
            page.arguments.update(cursor=cursor, result_id=result_id)
            page.raw_meta['result_id'] = result_id
            self.assertEqual(ok, self.grader.grade(cond, sub_paged, [*trace_paged, page], self.group_c, self.budget)['passed'])

    def test_multi_attribution_and_version_capability_boundary(self):
        # Multi-attribution: read evidence -> wrong judgment + wrong citation
        case = CASES_BY_ID['agent-neg-01']
        trace = [
            _make_record(seq=1, tool='files_read', retrieved_paths=['manual/cases/c1.md'], read_entries=[
                {'path': 'manual/cases/c1.md', 'text': '五月又出现一次 E203，属于整改后复发。', 'window_text': '', 'version_tag': 'current'},
            ]),
        ]
        sub = ae.AgentSubmission(
            verdict='answered',
            answer='C2 复发。',
            entities=['C2'],
            citations=[{'path': 'manual/cases/c2.md'}],
        )
        r_multi = self.grader.grade(case, sub, trace, self.group_c, self.budget)
        self.assertFalse(r_multi['passed'])
        self.assertEqual({'read_wrong_judgment', 'citation_error'}, set(r_multi['failure_attributions']))

        # Version history capability boundary for Group A
        ver_hist = CASES_BY_ID['agent-version-02']
        grader_fs = ae.Grader(path_prefix='')
        group_a = ae.CONTROL_GROUPS['A']
        r_unsup = grader_fs.grade(
            ver_hist,
            ae.AgentSubmission(verdict='unsupported_capability', answer='本地目录无历史版本，无法核实'),
            [], group_a, self.budget,
        )
        self.assertEqual('unsupported_capability', r_unsup['status'])
        self.assertFalse(r_unsup['comparable'])
        self.assertIsNone(r_unsup['passed'])

        # Group A misreporting 60 秒 as old version -> FAILED (not unsupported)
        r_mis = grader_fs.grade(
            ver_hist,
            ae.AgentSubmission(verdict='answered', answer='默认超时为 60 秒', citations=[{'path': 'manual/config.md'}]),
            [], group_a, self.budget,
        )
        self.assertEqual('failed', r_mis['status'])
        self.assertFalse(r_mis['passed'])
        self.assertEqual({'read_wrong_judgment', 'citation_error'}, set(r_mis['failure_attributions']))


class BudgetEnforcementTest(unittest.TestCase):
    def test_tool_call_step_read_char_latency_and_token_budgets(self):
        # 1. max_tool_calls & max_steps
        fake = FakeMCPClient()
        sb = ae.McpToolSandbox(fake, FakeModels(), ae.BudgetTracker(ae.BudgetConfig(max_tool_calls=2, max_steps=2)), mcp_profile='phase_a', authorized_kbs=['demo'])
        self.assertTrue(sb.call('search_keyword', {'q': 'E203'})['ok'])
        self.assertTrue(sb.call('search_keyword', {'q': 'E2031'})['ok'])
        third = sb.call('search_keyword', {'q': 'CTR-77'})
        self.assertFalse(third['ok'])
        self.assertEqual('BUDGET_EXCEEDED', third['error']['code'])
        self.assertEqual('max_tool_calls', third['error']['dimension'])
        self.assertTrue(sb.budget.budget_exceeded)

        # 2. max_read_chars clips read text and blocks further calls
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / 'big.md').write_text('A' * 500, encoding='utf-8')
            fs_sb = ae.FsRgSandbox(root, ae.BudgetTracker(ae.BudgetConfig(max_read_chars=120)), prefer_rg=False)
            r1 = fs_sb.call('fs_read', {'path': 'big.md'})
            self.assertTrue(r1['ok'])
            self.assertEqual(120, len(r1['data']['text']))
            self.assertTrue(r1['data']['truncated'])
            self.assertTrue(fs_sb.budget.budget_exceeded)
            r2 = fs_sb.call('fs_read', {'path': 'big.md'})
            self.assertFalse(r2['ok'])
            self.assertEqual('BUDGET_EXCEEDED', r2['error']['code'])
            self.assertEqual('max_read_chars', r2['error']['dimension'])

        # 3. max_latency_ms & max_tokens
        trk_lat = ae.BudgetTracker(ae.BudgetConfig(max_latency_ms=10.0))
        trk_lat.record_call(ms=12.0, response_chars=10, read_chars=0, explicit_read_chars=0)
        with self.assertRaises(ae.BudgetExceededError) as cm:
            trk_lat.check_before_call()
        self.assertEqual('max_latency_ms', cm.exception.dimension)

        trk_tok = ae.BudgetTracker(ae.BudgetConfig(max_tokens=100))
        trk_tok.record_llm_usage({'prompt_tokens': 70, 'completion_tokens': 50})
        self.assertTrue(trk_tok.budget_exceeded)
        self.assertEqual('max_tokens', trk_tok.exceeded_dimension)
        self.assertEqual(120, trk_tok.tokens_used)


class PluggableAdapterAndReportTest(unittest.TestCase):
    def test_tool_response_cost_and_missing_usage(self):
        def sample(usage):
            tracker = ae.BudgetTracker(ae.BudgetConfig())
            tracker.record_call(ms=1, response_chars=531, read_chars=47, explicit_read_chars=0)
            tracker.record_llm_usage(usage)
            return {'category': 'code', 'comparable': True, 'passed': True, 'cost': tracker.snapshot()}

        first = sample({'input_tokens': 25, 'output_tokens': 15, 'cost_usd': 0.001})
        second = sample({'prompt_tokens': 40, 'completion_tokens': 10, 'cost_usd': 0.002})
        cost = ae.summarize_group_runs([first, second])['cost_efficiency']
        self.assertEqual((531, 1062, 47), (cost['response_chars_avg'], cost['response_chars_total'], cost['read_chars_avg']))
        self.assertEqual((65, 25, 90), (cost['input_tokens_total'], cost['output_tokens_total'], cost['tokens_total']))
        self.assertAlmostEqual(0.003, cost['reported_cost_usd'])
        partial = ae.summarize_group_runs([first, sample(None)])['cost_efficiency']
        for key in ('tokens_total', 'input_tokens_total', 'output_tokens_total', 'reported_cost_usd'):
            self.assertIsNone(partial[key])

    def test_external_adapter_blocked_without_explicit_opt_in_and_works_when_enabled(self):
        # Must refuse live adapter unless allow_live_model=True
        with self.assertRaises(RuntimeError):
            ae.ExternalCommandAgentAdapter([sys.executable, '-c', 'pass'], model_id='demo-llm', allow_live_model=False)

        # End-to-end stdio protocol check with a local mock agent script (zero network, zero paid API)
        mock_agent_code = (
            'import json, sys\n'
            'start = json.loads(sys.stdin.readline())\n'
            'assert "rubric" not in start["payload"], "rubric leaked!"\n'
            'sys.stdout.write(json.dumps({"type": "tool_call", "tool": "fs_rg", "arguments": {"pattern": "E2031", "word_regexp": True}}) + "\\n")\n'
            'sys.stdout.flush()\n'
            'tr = json.loads(sys.stdin.readline())\n'
            'files = tr["result"]["data"]["matched_files"]\n'
            'sys.stdout.write(json.dumps({"type": "tool_call", "tool": "fs_read", "arguments": {"path": files[0]}}) + "\\n")\n'
            'sys.stdout.flush()\n'
            'tr2 = json.loads(sys.stdin.readline())\n'
            'txt = tr2["result"]["data"]["text"]\n'
            'line = next(ln for ln in txt.splitlines() if "E2031 表示" in ln)\n'
            'sys.stdout.write(json.dumps({"type": "final", "submission": {"verdict": "answered", "answer": line, "entities": ["E2031"], "citations": [{"path": files[0]}], "usage": {"prompt_tokens": 120, "completion_tokens": 30}}}) + "\\n")\n'
            'sys.stdout.flush()\n'
        )
        adapter = ae.ExternalCommandAgentAdapter(
            [sys.executable, '-c', mock_agent_code],
            model_id='local-stub-llm',
            reasoning_effort='medium',
            allow_live_model=True,
        )
        with tempfile.TemporaryDirectory() as tmp:
            corpus = Path(tmp) / 'corpus'
            reval.materialize(corpus, 4, 20261216, SUITE['corpus_spec']['forbidden_in_distractors'])
            mini_suite = {**SUITE, 'cases': [CASES_BY_ID['agent-code-03']]}
            res = ae.run_group_evaluation(
                ae.CONTROL_GROUPS['A'],
                mini_suite,
                adapter,
                ae.BudgetConfig(),
                sandbox_factory=lambda _c, trk, _ph: ae.FsRgSandbox(corpus, trk, prefer_rg=False),
                apply_version_change=lambda: None,
                capture_pre_update_refs=lambda: {},
                path_prefix='',
            )
            self.assertEqual(1, res['summary']['passed'])
            self.assertEqual(150, res['summary']['cost_efficiency']['tokens_total'])

    def test_group_a_offline_deterministic_and_af_report_generation(self):
        with tempfile.TemporaryDirectory() as tmp:
            corpus = Path(tmp) / 'corpus'
            reval.materialize(corpus, 4, 20261216, SUITE['corpus_spec']['forbidden_in_distractors'])
            change = SUITE['corpus_spec']['version_change']

            def _apply_change():
                p = corpus / change['path']
                p.write_text(p.read_text(encoding='utf-8').replace(change['from'], change['to']), encoding='utf-8')

            # Run Group A with repeats=2 to test deterministic randomized ordering & repeatability
            executor = ae.DeterministicPolicyExecutor()
            # Use pre-update + post-update subset for fast unit verification
            subset = {
                **SUITE,
                'cases': [
                    CASES_BY_ID['agent-code-01'],
                    CASES_BY_ID['agent-code-03'],
                    CASES_BY_ID['agent-neg-02'],
                    CASES_BY_ID['agent-count-01'],
                    CASES_BY_ID['agent-count-02'],
                    CASES_BY_ID['agent-absent-01'],
                    CASES_BY_ID['agent-version-01'],
                    CASES_BY_ID['agent-version-02'],
                ],
            }
            group_a = ae.run_group_evaluation(
                ae.CONTROL_GROUPS['A'],
                subset,
                executor,
                ae.BudgetConfig(),
                sandbox_factory=lambda _c, trk, _ph: ae.FsRgSandbox(corpus, trk, prefer_rg=False),
                apply_version_change=_apply_change,
                capture_pre_update_refs=lambda: {},
                path_prefix='',
                repeats=2,
                order_seed=42,
            )
            self.assertEqual('completed', group_a['status'])
            self.assertEqual(16, group_a['summary']['tasks_total'])
            # agent-version-02 is unsupported on Group A (2 repeats -> 2 unsupported)
            self.assertEqual(2, group_a['summary']['unsupported'])
            # agent-code-01 misses fullwidth Ｅ２０３ -> not_found; agent-count-02 lacks chunk unit -> count_error
            fa = group_a['summary']['failure_attributions']
            self.assertEqual(2, fa['not_found'])
            self.assertEqual(2, fa['count_error'])
            self.assertEqual(0.0, group_a['summary']['repeat_fluctuation']['pass_rate_stdev'])
            self.assertIsNone(group_a['summary']['cost_efficiency']['tokens_total'])
            self.assertIsNone(group_a['summary']['cost_efficiency']['estimated_cost_usd'])

            # Build full A–F comparison report (with B–F unexecuted) and render Markdown
            report = ae.build_report_envelope(
                suite_data=subset,
                groups_data={'A': group_a},
                executor=executor,
                budget=ae.BudgetConfig(),
                environment={'git_head': 'testhead', 'seed': 20261216, 'distractors': 4, 'corpus_sha256': 'deadbeef'},
                repeats=2,
                order_seed=42,
            )
            self.assertEqual(list(ae.GROUP_ORDER), list(report['groups'].keys()))
            self.assertEqual('not_run', report['groups']['F']['status'])
            self.assertFalse(report['live_model_gap']['live_model_executed'])
            self.assertTrue(any('Group F' in g['scope'] for g in report['unexecuted_gaps']))
            self.assertTrue(any('真实模型' in g['scope'] for g in report['unexecuted_gaps']))
            self.assertTrue(any('Direct' in g['scope'] for g in report['unexecuted_gaps']))

            md = ae.format_comparison_markdown(report)
            self.assertIn('平均响应字符', md)
            self.assertEqual(sum(r['cost']['response_chars'] for r in group_a['results']),
                             group_a['summary']['cost_efficiency']['response_chars_total'])
            self.assertIn('## A–F 对照总表', md)
            self.assertIn('查不到', md)
            self.assertIn('找到了没读', md)
            self.assertIn('读过判断错', md)
            self.assertIn('引用错', md)
            self.assertIn('计数错', md)
            self.assertIn('未执行（单列缺口）', md)
            self.assertIn('Group F', md)
            self.assertIn('Direct', md)

    def test_group_e_vs_group_f_real_c3_schedule_wiring_and_callable_adapter(self):
        # Mock real C3 server behavior: ask(schedule=True) runs bounded code_variant_supplement & context_readback,
        # while ask without schedule (Group E) returns baseline hits only.
        def _ask_handler(args):
            q = args.get('q', '')
            sched_on = bool(args.get('schedule'))
            if q == 'E417':
                if sched_on:
                    return {
                        'items': [{
                            'path': 'manual/codes/errors.md',
                            'kind': 'chunk',
                            'text': '## E-417\nE-417 是旧版固件的编号写法，表示时钟同步失败。',
                            'ref': 'ref_e417',
                            'routes': ['c3_code_variant'],
                            'ranking': 'c3_code_variant',
                        }],
                        'returned': 1,
                        'strategy': {'schedule': {
                            'enabled': True, 'mode': 'bounded_v1', 'follow_up_action': 'code_variant_supplement',
                            'stop_reason': 'completed', 'steps_executed': 1, 'calls_used': 1,
                            'extra_chars_used': 36, 'model_calls_used': 0, 'added_candidates': 1,
                            'code_variant_mode': 'fullwidth_and_hyphen',
                        }},
                    }
                return {'items': [], 'returned': 0}
            if '运行记录' in q:
                base_item = {
                    'path': 'manual/cases/log-gap.md', 'kind': 'chunk',
                    'text': '## 现象\n设备连续运行约两周后，后台再也看不到新的运行记录，但设备本身工作正常。',
                    'ref': 'ref_phen', 'routes': ['keyword'],
                }
                if sched_on:
                    cause_item = {
                        'path': 'manual/cases/log-gap.md', 'kind': 'chunk',
                        'text': '## 原因\n写入队列被长期占满，后续条目全部被丢弃。',
                        'ref': 'ref_cause', 'routes': ['c3_context_readback'], 'ranking': 'c3_context_readback',
                    }
                    return {
                        'items': [base_item, cause_item],
                        'returned': 2,
                        'strategy': {'schedule': {
                            'enabled': True, 'mode': 'bounded_v1', 'follow_up_action': 'context_readback',
                            'stop_reason': 'completed', 'steps_executed': 1, 'calls_used': 1,
                            'extra_chars_used': 87, 'model_calls_used': 0, 'added_candidates': 1,
                            'readback': {
                                'path': 'manual/cases/log-gap.md', 'freshness': 'current',
                                'line_start': 2, 'line_end': 12, 'extra_chars': 87, 'added_chunk_ref': 'ref_cause',
                            },
                        }},
                    }
                return {'items': [base_item], 'returned': 1}
            return {'items': [], 'returned': 0}

        fake_e = FakeMCPClient(responses={
            'kb_discover': {'data': {'fields': ['products', 'year', 'status']}},
            'ask': _ask_handler,
            'search_keyword': {'items': [{'path': 'manual/stats/inspection-01.md', 'text': 'CTR-77', 'ref': 'r1'}], 'returned': 1, 'total': _exact_total(5, 'chunks'), 'coverage': {'execution_partial': False}},
        })
        fake_f = FakeMCPClient(responses=dict(fake_e.responses))
        mini = {**SUITE, 'cases': [CASES_BY_ID['agent-code-02'], CASES_BY_ID['agent-fuzzy-03'], CASES_BY_ID['agent-count-01']]}
        policy = ae.DeterministicPolicyExecutor()
        res_e = ae.run_group_evaluation(
            ae.CONTROL_GROUPS['E'], mini, policy, ae.BudgetConfig(),
            sandbox_factory=lambda c, trk, _ph: ae.McpToolSandbox(fake_e, FakeModels(), trk, mcp_profile='phase_a', authorized_kbs=c['public']['kbs']),
            apply_version_change=lambda: None, capture_pre_update_refs=lambda: {}, path_prefix='manual/',
            binary_provenance={'binary_mode': 'explicit_group_binary', 'git_commit': '95956c9'},
        )
        res_f = ae.run_group_evaluation(
            ae.CONTROL_GROUPS['F'], mini, policy, ae.BudgetConfig(),
            sandbox_factory=lambda c, trk, _ph: ae.McpToolSandbox(fake_f, FakeModels(), trk, mcp_profile='c3_scheduled', authorized_kbs=c['public']['kbs']),
            apply_version_change=lambda: None, capture_pre_update_refs=lambda: {}, path_prefix='manual/',
            binary_provenance={'binary_mode': 'explicit_group_binary', 'git_commit': '95956c9'},
        )

        # Verify Group E NEVER sent schedule=True, while Group F sent schedule=True on ask calls
        e_ask_calls = [args for name, args in fake_e.calls if name == 'ask']
        f_ask_calls = [args for name, args in fake_f.calls if name == 'ask']
        self.assertEqual(2, len(e_ask_calls))
        self.assertTrue(all('schedule' not in a for a in e_ask_calls))
        self.assertEqual(2, len(f_ask_calls))
        self.assertTrue(all(a.get('schedule') is True for a in f_ask_calls))
        # Group F must NOT use client-side files_grep / files_read / files_tree shortcuts
        self.assertFalse(any(name in ('files_grep', 'files_read', 'files_tree') for name, _ in fake_f.calls))

        # E fails code-02 (not_found), fuzzy-03 (found_not_read), count-01 (count_error) -> 0/3
        self.assertEqual(0, res_e['summary']['passed'])
        self.assertIsNone(res_e['summary']['c3_scheduler_summary'])
        # F passes code-02 & fuzzy-03 via real server C3, while matching E on non-C3 count-01 -> 2/3
        self.assertEqual(2, res_f['summary']['passed'])
        self.assertEqual(1, res_f['summary']['failure_attributions']['count_error'])
        c3s = res_f['summary']['c3_scheduler_summary']
        self.assertIsNotNone(c3s)
        self.assertEqual(2, c3s['c3_ask_calls'])
        self.assertEqual(2, c3s['steps_executed_total'])
        self.assertEqual(123, c3s['extra_chars_total'])
        self.assertEqual(0, c3s['model_calls_total'])

        # Report renders binary provenance SHA + C3 telemetry section cleanly
        rep = ae.build_report_envelope(
            suite_data=mini, groups_data={'E': res_e, 'F': res_f}, executor=policy,
            budget=ae.BudgetConfig(), environment={'git_head': '95956c9', 'seed': 20261216, 'distractors': 36, 'corpus_sha256': 'abc'},
            repeats=1, order_seed=20261216,
        )
        md = ae.format_comparison_markdown(rep)
        self.assertIn('`95956c9`', md)
        self.assertIn('## C3 有界调度服务端遥测', md)
        self.assertIn('code_variant_supplement', md)
        self.assertIn('context_readback', md)

        # CallableAgentAdapter smoke check with isolation audit
        seen_payloads = []
        fake_cb = FakeMCPClient(responses={
            'files_grep': {'items': [{'path': 'manual/codes/errors.md', 'kind': 'match', 'text': 'E-417', 'ref': 'ref_e417'}], 'returned': 1},
            'files_read': {'data': {'path': 'manual/codes/errors.md', 'text': 'E-417', 'window': {'text': '## E-417\nE-417 是旧版固件的编号写法，表示时钟同步失败。'}}},
        })

        def custom_agent(payload, sb):
            seen_payloads.append(payload)
            sb.call('files_grep', {'pattern': 'E-?417'})
            sb.call('files_read', {'ref': 'ref_e417', 'context_lines': 4})
            return {
                'verdict': 'answered',
                'answer': 'E-417 是旧版固件的编号写法，表示时钟同步失败。',
                'entities': ['E-417'],
                'citations': [{'path': 'manual/codes/errors.md', 'ref': 'ref_e417'}],
            }

        res_cb = ae.run_group_evaluation(
            ae.CONTROL_GROUPS['E'], {**SUITE, 'cases': [CASES_BY_ID['agent-code-02']]},
            ae.CallableAgentAdapter(custom_agent), ae.BudgetConfig(),
            sandbox_factory=lambda c, trk, _ph: ae.McpToolSandbox(fake_cb, FakeModels(), trk, mcp_profile='phase_a', authorized_kbs=c['public']['kbs']),
            apply_version_change=lambda: None, capture_pre_update_refs=lambda: {}, path_prefix='manual/',
        )
        # 仅窗口内出现故障说明时，匹配短编号的 ref 本身无法定位该说明。
        self.assertEqual(0, res_cb['summary']['passed'])
        self.assertIn('citation_error', res_cb['results'][0]['failure_attributions'])
        self.assertEqual(1, len(seen_payloads))
        self.assertNotIn('rubric', seen_payloads[0])


if __name__ == '__main__':
    unittest.main()
