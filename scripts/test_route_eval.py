"""route_eval 的题集完整性与判分函数检查；不构建、不启动服务。"""
import json
import re
import unittest

import route_eval as r

SUITE = json.loads(r.SUITE.read_text(encoding='utf-8'))


def body(path: str) -> str:
    text = (r.DOCS / path).read_text(encoding='utf-8')
    return text.split('---', 2)[2] if text.startswith('---') else text


def sections(path: str) -> list[str]:
    return re.split(r'\n(?=#{1,3} )', body(path).strip())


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


class ScoringTest(unittest.TestCase):
    exp = [{'path': 'codes/errors.md', 'anchor': 'E203 表示日志写入队列已满'}]

    def test_retrieval_scores_rank_and_prefix(self):
        items = [{'path': 'manual/x.md', 'text': 'E203'}, {'path': 'manual/codes/errors.md', 'text': 'E203 表示日志写入队列已满，新的记录'}]
        self.assertEqual({'hit': True, 'recall': 1.0, 'rr': 0.5, 'file_hit': True}, r.retrieval_scores(items, self.exp, 'manual/'))
        self.assertFalse(r.retrieval_scores(items, self.exp, '')['hit'])
        wrong_section = [{'path': 'codes/errors.md', 'text': 'E2030 表示远程采集服务握手失败'}]
        self.assertEqual({'hit': False, 'recall': 0.0, 'rr': 0.0, 'file_hit': True}, r.retrieval_scores(wrong_section, self.exp, ''))

    def test_grep_matches_by_line(self):
        line = r.anchor_line(self.exp[0])
        hit = {'path': 'codes/errors.md', 'kind': 'match', 'text': 'E203', 'line_start': line}
        miss = {**hit, 'line_start': line + 3}
        self.assertTrue(r.item_matches(hit, self.exp[0], ''))
        self.assertFalse(r.item_matches(miss, self.exp[0], ''))

    def test_set_scores(self):
        self.assertEqual({'precision': 0.5, 'recall': 1.0, 'exact': False}, r.set_scores({'a', 'b'}, {'a'}))
        self.assertEqual({'precision': 1.0, 'recall': 1.0, 'exact': True}, r.set_scores(set(), set()))


if __name__ == '__main__':
    unittest.main()
