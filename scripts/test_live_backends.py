"""用本机受控 Qdrant HTTP 端点检查联调脚本的集合绑定。"""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch

import direct_recall_eval
import live_backends


class LiveBindingTests(unittest.TestCase):
    def setUp(self):
        self.calls = []
        self.reference = {"o": "fixture-origin", "k": "fixture-kb", "g": "fixture-generation"}
        self.descriptor = {"origin_id": "fixture-origin", "kb": "fixture-kb", "model_identity": "fixture-generation",
                           "model": "fixture-embedding", "dimension": 32, "physical_collection": "fixture-collection"}
        self.result = {"points": [{"payload": self.descriptor}], "next_page_offset": None}
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
                fixture.calls.append((self.path, self.headers.get('api-key'), body))
                data = json.dumps({"result": fixture.result}).encode()
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def log_message(self, *_):
                pass

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.thread = threading.Thread(target=self.server.serve_forever, kwargs={'poll_interval': .01})
        self.thread.start()
        self.addCleanup(self.close_server)
        self.config = {"qdrant": {"url": f"http://127.0.0.1:{self.server.server_port}"},
                       "embedding": {"model": "fixture-embedding", "dimension": 32}}

    def close_server(self):
        self.server.shutdown()
        self.server.server_close()
        self.thread.join()

    def test_uses_descriptor_name_without_reconstructing_it(self):
        for name in ['legacy-name', 'sparse-xrag-terms-fnv1a32-bm25-v1', 'future-layout-name']:
            with self.subTest(name=name):
                self.descriptor['physical_collection'] = name
                self.assertEqual(live_backends.resolve_collection(self.config, self.reference), name)
        path, key, body = self.calls[-1]
        self.assertEqual(path, '/collections/xrag_demo_meta/points/scroll')
        self.assertIsNone(key)
        self.assertEqual({x['key']: x['match']['value'] for x in body['filter']['must']},
                         {"origin_id": "fixture-origin", "kb": "fixture-kb", "model_identity": "fixture-generation"})
        self.assertEqual(body['limit'], 2)
        self.assertTrue(body['with_payload'])
        self.assertFalse(body['with_vector'])

    def test_rejects_missing_ambiguous_or_incomplete_result(self):
        for points, offset in [([], None), ([{}, {}], None), ([{'payload': self.descriptor}], 'next-page')]:
            with self.subTest(points=len(points), offset=offset):
                self.result = {'points': points, 'next_page_offset': offset}
                with self.assertRaisesRegex(ValueError, 'exactly one'):
                    live_backends.resolve_collection(self.config, self.reference)

    def test_rejects_wrong_identity_or_embedding(self):
        for key in ['origin_id', 'kb', 'model_identity', 'model', 'dimension']:
            with self.subTest(key=key):
                wrong = {**self.descriptor, key: 'wrong'}
                self.result = {'points': [{'payload': wrong}]}
                with self.assertRaisesRegex(ValueError, 'does not match'):
                    live_backends.resolve_collection(self.config, self.reference)

    def test_requires_physical_collection(self):
        for value in [None, '', '  ', 17]:
            with self.subTest(value=value):
                self.descriptor['physical_collection'] = value
                with self.assertRaisesRegex(ValueError, 'physical_collection'):
                    live_backends.resolve_collection(self.config, self.reference)

    def test_resolves_environment_and_file_credentials(self):
        with patch.dict(os.environ, {'XRAG_BINDING_TEST_KEY': 'synthetic-key'}):
            self.config['qdrant']['key'] = 'env:XRAG_BINDING_TEST_KEY'
            live_backends.resolve_collection(self.config, self.reference)
            self.assertEqual(self.calls[-1][1], 'synthetic-key')
        with tempfile.TemporaryDirectory() as tmp:
            key = Path(tmp) / 'key'
            key.write_text('synthetic-file-key\n')
            self.config['qdrant']['key'] = 'file:' + str(key)
            live_backends.resolve_collection(self.config, self.reference)
            self.assertEqual(self.calls[-1][1], 'synthetic-file-key')

    def test_rejects_unavailable_credentials_before_network(self):
        for key in ['plain-value', 'env:XRAG_BINDING_MISSING_KEY']:
            with self.subTest(key=key), patch.dict(os.environ, {}, clear=True):
                self.config['qdrant']['key'] = key
                with self.assertRaises(ValueError):
                    live_backends.resolve_collection(self.config, self.reference)
        self.assertEqual(self.calls, [])

    def test_without_confirmation_does_not_read_config_or_contact_services(self):
        with tempfile.TemporaryDirectory() as tmp:
            report = Path(tmp) / 'report.json'
            with patch('live_backends.urllib.request.urlopen') as network:
                self.assertEqual(live_backends.run(Path(tmp) / 'absent.json', report, False), 2)
                network.assert_not_called()
            self.assertEqual(json.loads(report.read_text())['status'], 'not_run')


class DirectRecallBaselineComparisonTests(unittest.TestCase):
    def test_definition_requires_exact_source_and_preserves_all_other_results(self):
        path = 'manual/errors.md'
        case = {'expected': [{'path': path, 'anchor': 'E203 表示'}]}
        rows = [
            {'path': path, 'chunk_id': 'a', 'score': .9, 'text': '## E2030\n别把 E203 表示的含义混淆'},
            {'path': 'overview.md', 'chunk_id': 'b', 'score': .7, 'text': '## E203\nE203 表示示例'},
            {'path': path, 'chunk_id': 'c', 'score': .6, 'text': '## E203\nE203 表示队列满'},
        ]

        def measured(items, heading='E203'):
            return direct_recall_eval.measure({'items': items, 'returned': len(items), 'total': {}, 'strategy': {}},
                                              case, heading=heading)

        before = measured(rows)
        expected = direct_recall_eval.expected_order(before)
        self.assertEqual(before['definition_rank'], 3)
        self.assertEqual(measured([rows[2], rows[0], rows[1]]), expected)
        self.assertNotEqual(before, expected)
        self.assertIsNone(direct_recall_eval.expected_order(measured(rows[:2])))
        self.assertIsNone(direct_recall_eval.expected_order(measured(rows + rows[-1:])))
        self.assertNotEqual(measured([rows[2], rows[1], rows[0]]), expected)
        self.assertNotEqual(measured([{**rows[2], 'score': .8}, *rows[:2]]), expected)
        self.assertNotEqual(measured([{**rows[2], 'chunk_id': 'd'}, *rows[:2]]), expected)
        self.assertEqual(direct_recall_eval.expected_order(measured(rows, None)), measured(rows, None))

    def _sample(self):
        return {
            'hit_at_5': True,
            'paths': ['02-errors.md'],
            'returned': 1,
            'total': {'value': 1, 'accuracy': 'exact'},
            'strategy': {'name': '+ask', 'execution': 'metadata_projection_then_page_hydration', 'ranked_routes': 1},
            'items': [{'path': 'manual/02-errors.md', 'chunk_id': 'c1', 'score': 1.0, 'routes': ['keyword']}],
        }

    def test_allows_additive_by_kb_and_semantic_strategy_fields(self):
        base = self._sample()
        cur = json.loads(json.dumps(base))
        cur['strategy']['by_kb'] = {'demo': {'kb': 'demo', 'status': 'executed'}}
        cur['strategy']['semantic'] = False
        self.assertTrue(direct_recall_eval.comparable_to_baseline(cur, base))

    def test_rejects_unexpected_strategy_field_or_retrieval_drift(self):
        base = self._sample()
        unexpected = json.loads(json.dumps(base))
        unexpected['strategy']['schedule'] = {'executed': True}
        self.assertFalse(direct_recall_eval.comparable_to_baseline(unexpected, base))

        changed_base_field = json.loads(json.dumps(base))
        changed_base_field['strategy']['ranked_routes'] = 2
        self.assertFalse(direct_recall_eval.comparable_to_baseline(changed_base_field, base))

        changed_items = json.loads(json.dumps(base))
        changed_items['paths'] = ['01-overview.md']
        self.assertFalse(direct_recall_eval.comparable_to_baseline(changed_items, base))


if __name__ == '__main__':
    unittest.main()
