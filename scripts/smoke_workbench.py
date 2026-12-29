#!/usr/bin/env python3
"""End-to-end check of the workbench served at / against a fresh real XRAG process.

Without --browser it checks the HTTP contract the workbench relies on (page
fallback, +ask routes, files.read line windows, job filters). With --browser it
drives the actual pages in Chromium through scripts/workbench_browser.py.
No model, Qdrant or Neo4j is configured; nothing is mocked.
"""
from pathlib import Path
import argparse, json, shutil, socket, subprocess, sys, tempfile, time, urllib.error, urllib.request

ROOT = Path(__file__).resolve().parents[1]
CHECKS = ROOT / 'checks/workbench'
rows = []


def ck(name, ok, detail=None, kind='http'):
    if not ok:
        raise AssertionError((name, detail))
    rows.append({'name': name, 'passed': True, 'kind': kind, 'detail': detail})
    print('PASS ' + name, flush=True)


def free_port():
    with socket.socket() as s:
        s.bind(('127.0.0.1', 0))
        return s.getsockname()[1]


def main(browser):
    CHECKS.mkdir(parents=True, exist_ok=True)
    server_bin = ROOT / 'bin/xrag-server'
    if not server_bin.exists():
        raise SystemExit('run `make build` first')
    with tempfile.TemporaryDirectory(prefix='xrag-workbench-') as temp:
        data = Path(temp) / 'data'
        base = f'http://127.0.0.1:{free_port()}'
        examples = Path(temp) / 'examples'
        shutil.copytree(ROOT / 'examples/docs', examples)
        shutil.copytree(ROOT / 'examples/notes', examples / 'notes')
        expected_files = sum(p.suffix in {'.md', '.txt'} for p in examples.rglob('*'))
        subprocess.run([str(server_bin), 'init', '--data', str(data), '--examples', str(examples)], check=True, capture_output=True)
        key = (data / 'admin.key').read_text().strip()
        log = (CHECKS / 'server.log').open('w')
        server = subprocess.Popen([str(server_bin), 'serve', '--data', str(data), '--listen', base.split('://')[1], '--build', 'demo'], stdout=log, stderr=log)

        def api(path, body=None, method=None):
            req = urllib.request.Request(
                base + path,
                data=None if body is None else json.dumps(body, ensure_ascii=False).encode(),
                method=method or ('GET' if body is None else 'POST'),
                headers={'Content-Type': 'application/json', 'Authorization': 'Bearer ' + key},
            )
            try:
                with urllib.request.urlopen(req, timeout=30) as r:
                    raw = r.read()
                    return r.status, r.headers, raw
            except urllib.error.HTTPError as e:
                return e.code, e.headers, e.read()

        def op(path, body=None, method=None):
            status, _, raw = api(path, body, method)
            if status >= 300:
                raise AssertionError((path, status, raw[:300]))
            return json.loads(raw)

        try:
            for _ in range(200):
                try:
                    if api('/healthz')[0] == 200 and op('/v1/kbs')['items'][0]['files'] >= expected_files:
                        break
                except (OSError, AssertionError, IndexError, KeyError):
                    pass
                time.sleep(0.1)
            else:
                raise AssertionError('server did not finish the demo build')

            status, _, home = api('/')
            ck('home serves the workbench shell', status == 200 and b'id="root"' in home)
            ck('page paths fall back to the shell', api('/settings/keys')[2] == home)
            ck('missing assets stay 404', api('/assets/missing.js')[0] == 404)

            ask = op('/v1/ask', {'kbs': ['demo'], 'q': '组件B', 'graph': True, 'trace': True})
            routes = {tuple(item.get('routes', [])) for item in ask['items']}
            ck('+ask reports which routes found each result', ('keyword', 'graph') in routes and ('keyword',) in routes, sorted(routes))
            question = json.loads((ROOT / 'examples/eval-questions.json').read_text())['cases'][0]
            answer = op('/v1/ask', {'kbs': ['demo'], 'q': question['question'], 'limit': 5})
            ck('+ask recalls the expected file for a natural-language question', bool(answer['items']) and question['expected'][0]['path'] in [item['path'] for item in answer['items']])
            chunk = op('/v1/ask', {'kbs': ['demo'], 'q': 'E203', 'limit': 1})['items'][0]
            window = op('/v1/files/read', {'kbs': ['demo'], 'ref': chunk['ref'], 'context_lines': 3})['data']['window']
            ck('files.read returns cited lines with context', window['cite_start'] == chunk['line_start'] and window['line_start'] < window['cite_start'], window)
            ck('jobs can be filtered by knowledge base and kind', len(op('/v1/jobs?kb=demo&kind=build')['items']) >= 1 and op('/v1/jobs?kind=wiki')['items'] == [])

            if browser:
                browser_checks(base, key, op, data)
        finally:
            server.terminate()
            try:
                server.wait(timeout=15)
            except subprocess.TimeoutExpired:
                server.kill()
            log.close()
    (CHECKS / 'smoke.json').write_text(json.dumps({'passed': len(rows), 'checks': rows, 'scope': 'fresh real XRAG process, demo documents, no models'}, ensure_ascii=False, indent=2))


def browser_checks(base, key, op, data):
    sys.dont_write_bytecode = True
    sys.path.insert(0, str(ROOT / 'scripts'))
    from workbench_browser import go, login_with_key, logout, open_workbench
    from playwright.sync_api import sync_playwright

    with sync_playwright() as pw:
        browser, p, origin, transport, errors = open_workbench(pw, base)
        login_with_key(p, key)
        ck('key login opens the workbench', '/search' in p.url, transport, 'browser')

        # 唯一的永久管理员 Key 停用失败时，toast 同时给出中文说明和错误码。
        keys = op('/v1/keys')['items']
        admins = [k for k in keys if k['role'] == 'admin' and not k['disabled'] and k['expires_at'] == 0]
        assert len(admins) == 1
        go(p, origin, '/access')
        p.get_by_role('button', name=admins[0]['name'] + ' 的操作', exact=True).click()
        p.get_by_role('menuitem', name='停用', exact=True).click()
        with p.expect_response(lambda r: '/v1/keys/' in r.url and r.request.method == 'DELETE') as disabled:
            p.get_by_role('dialog').get_by_role('button', name='停用', exact=True).click()
        # 错误通知在 assertive live region 里，普通通知在 polite 区；两处都可能承载 toast 文本
        toast = p.get_by_role('region', name='通知').get_by_text('LAST_ADMIN')
        toast.wait_for(timeout=10000)
        ck('last permanent admin stays active with a Chinese error toast', disabled.value.status == 409 and any('\u4e00' <= c <= '\u9fff' for c in toast.inner_text()) and not op('/v1/keys')['items'][0]['disabled'], None, 'browser')
        p.screenshot(path=str(CHECKS / 'last-admin.png'))

        # 检索：结果、路线、执行过程、原文行窗口、等价调用
        go(p, origin, '/search')
        p.get_by_label('查询', exact=True).fill('E203')
        p.get_by_label('查询', exact=True).press('Enter')
        results = p.get_by_role('region', name='结果')
        results.get_by_role('heading', name='条候选').wait_for(timeout=15000)
        ck('search lists results with their route', results.get_by_text('关键词').count() >= 1, None, 'browser')
        ck('search shows the execution pipeline', p.get_by_role('region', name='执行过程').is_visible(), None, 'browser')
        inspector = p.get_by_role('region', name='检查器')
        inspector.get_by_text('引用 L8–10').wait_for(timeout=10000)
        ck('reader marks the cited lines inside the pinned file', 'E203 表示日志写入队列已满' in inspector.inner_text(), None, 'browser')
        inspector.get_by_role('tab', name='调用').click()
        ck('call tab shows the equivalent CLI', 'xrag +ask E203 --kb demo' in inspector.inner_text(), None, 'browser')
        p.screenshot(path=str(CHECKS / 'search.png'))

        # 空结果建议与当前范围一致；候选集合使用中文标签，诊断保留在完整响应中。
        p.get_by_label('查询', exact=True).fill('COPY_REVIEW_NO_MATCH')
        p.get_by_label('查询', exact=True).press('Enter')
        results.get_by_text('本次未找到候选结果', exact=True).wait_for(timeout=10000)
        ck('unscoped empty search offers usable guidance', '清除范围' not in results.inner_text() and inspector.get_by_text('没有可显示的原文', exact=True).is_visible(), None, 'browser')
        p.get_by_label('查询', exact=True).fill('E203')
        p.get_by_label('查询', exact=True).press('Enter')
        results.get_by_role('button', name='在此范围内继续查', exact=True).wait_for(timeout=10000)
        results.get_by_role('button', name='在此范围内继续查', exact=True).click()
        p.get_by_label('查询', exact=True).press('Enter')
        results.get_by_text('候选集合', exact=True).wait_for(timeout=10000)
        ck('saved candidate scopes have a Chinese label', True, None, 'browser')
        pipeline = p.get_by_role('region', name='执行过程')
        ck('pipeline keeps a duration label and omits internal projection prose', pipeline.get_by_text('总耗时', exact=True).is_visible() and pipeline.locator('[title*="corpus text"]').count() == 0, None, 'browser')
        inspector.get_by_role('tab', name='响应 JSON').click()
        ck('full response retains original trace diagnostics', 'corpus text and vectors are not in the View' in inspector.inner_text(), None, 'browser')
        p.get_by_label('查询', exact=True).fill('COPY_REVIEW_NO_MATCH')
        p.get_by_label('查询', exact=True).press('Enter')
        results.get_by_text('本次未找到候选结果', exact=True).wait_for(timeout=10000)
        ck('scoped empty search explains the available scope reset', '清除范围' in results.inner_text() and p.get_by_role('button', name='清除范围', exact=True).is_visible(), None, 'browser')
        p.get_by_role('button', name='清除范围', exact=True).click()

        go(p, origin, '/search?action=files.grep')
        units = p.get_by_role('group', name='正则结果单位')
        query = p.get_by_label('正则表达式', exact=True)
        query.fill(r'\bE203\b')
        for label, unit, value, caption in [('命中行', 'lines', 4, '行'), ('命中文件', 'files', 2, '个文件')]:
            units.get_by_role('button', name=label, exact=True).click()
            with p.expect_response(lambda r: r.url.endswith('/v1/files/grep') and r.request.method == 'POST') as response:
                query.press('Enter')
            found = response.value.json()
            results.get_by_role('heading', name=f'{value} {caption}').first.wait_for(timeout=10000)
            ck(f'grep returns one source row per {unit}', found['total']['unit'] == unit
               and found['returned'] == value and '你可以尝试' in found['items'][0]['text'], None, 'browser')
        inspector.get_by_role('tab', name='调用').click()
        ck('grep by file can be repeated from the CLI', '--grep-unit files' in inspector.inner_text(), None, 'browser')
        p.screenshot(path=str(CHECKS / 'grep-files.png'))

        # 同一检索同时展示去重文件数、原始匹配块数与可续查的块范围。
        go(p, origin, '/search?action=search.keyword')
        p.get_by_role('button', name='统计文件数').click()
        p.get_by_label('查询', exact=True).fill('E203')
        with p.expect_response(lambda r: r.url.endswith('/v1/search/keyword') and r.request.method == 'POST') as response:
            p.get_by_label('查询', exact=True).press('Enter')
        counted = response.value.json()
        files = counted['total']['value']
        chunks = counted['matched_chunks']
        results.get_by_role('heading', name=f'{files} 个文件，命中 {chunks} 块').wait_for(timeout=10000)
        ck('file count keeps a separate chunk scope', counted['total']['unit'] == 'files'
           and counted['saved_scope']['unit'] == 'chunks' and counted['saved_scope']['members'] == chunks
           and f'范围 · {chunks} 块' in results.inner_text(), None, 'browser')
        inspector.get_by_role('tab', name='调用').click()
        ck('file count can be repeated from the CLI', '--count-by files' in inspector.inner_text(), None, 'browser')
        p.screenshot(path=str(CHECKS / 'file-count.png'))

        go(p, origin, '/search?action=search.notes')
        p.get_by_label('查询', exact=True).fill('潮汐入口')
        with p.expect_response(lambda r: r.url.endswith('/v1/search/notes')) as matched:
            p.get_by_role('button', name='检索', exact=True).click()
        notes = matched.value.json()
        results.get_by_text('别名', exact=True).first.wait_for()
        ck('note alias finds one pinned file', notes['items'][0]['path'].endswith('gateway.md')
           and notes['saved_scope']['unit'] == 'files' and notes['total']['value'] == 1, None, 'browser')
        p.get_by_label('查询', exact=True).fill('')
        p.get_by_label('标签', exact=True).fill('交接')
        p.get_by_label('链接目标', exact=True).fill('gateway#切换步骤')
        with p.expect_response(lambda r: r.url.endswith('/v1/search/notes')) as matched:
            p.get_by_role('button', name='检索', exact=True).click()
        hit = matched.value.json()['items'][0]
        inspector.get_by_text('切换说明', exact=False).first.wait_for(timeout=10000)
        ck('nested tag and backlink lead to the original source line',
           hit['path'].endswith('duty.md') and hit['routes'] == ['tag', 'backlink'] and hit['line_start'] == 9, None, 'browser')
        p.screenshot(path=str(CHECKS / 'notes.png'))

        go(p, origin, '/search?action=data.aggregate')
        p.get_by_label('分组字段 1', exact=True).select_option('fields.team')
        p.get_by_label('去重字段', exact=True).select_option('fields.record_id')
        p.get_by_role('button', name='字段', exact=True).click()
        p.get_by_label('筛选字段 1', exact=True).select_option('fields.minutes')
        p.get_by_label('比较方式 1', exact=True).select_option('gte')
        p.get_by_label('筛选值 1', exact=True).fill('20')
        p.get_by_role('button', name='应用', exact=True).click()
        with p.expect_response(lambda r: r.url.endswith('/v1/data/aggregate')) as counted:
            p.get_by_role('button', name='统计', exact=True).click()
        groups = counted.value.json()
        summary = p.get_by_role('region', name='统计摘要')
        summary.wait_for(timeout=10000)
        ck('group totals keep file and distinct record counts separate', groups['total']['value'] == 2
           and '匹配 3 个文件' in summary.inner_text() and '去重后 2 个值' in summary.inner_text(), None, 'browser')
        group = next(i for i, row in enumerate(groups['items'], 1) if row['fields']['files'] == 2)
        with p.expect_response(lambda r: r.url.endswith('/v1/files/read')) as sample:
            p.get_by_role('button', name=f'第 {group} 组原文 2').click()
        doc = sample.value.json()['data']
        inspector.get_by_text('切换说明', exact=False).first.wait_for(timeout=10000)
        ck('a sample opens its source rather than the group result', doc['ref'] == groups['items'][group - 1]['support_refs'][1]
           and doc['path'].endswith('/duty.md'), None, 'browser')
        p.screenshot(path=str(CHECKS / 'aggregate.png'))
        p.set_viewport_size({'width': 390, 'height': 844})
        p.get_by_role('button', name=f'第 {group} 组原文 1').click()
        p.get_by_role('dialog').get_by_text('归档副本', exact=False).first.wait_for(timeout=10000)
        ck('a mobile sample shows the original in the reader drawer',
           p.evaluate('document.documentElement.scrollWidth <= innerWidth'), None, 'browser')
        p.screenshot(path=str(CHECKS / 'aggregate-mobile.png'))
        p.keyboard.press('Escape')
        p.set_viewport_size({'width': 1440, 'height': 1050})

        # 只查此文件 → 带范围回到检索
        go(p, origin, '/sources')
        p.locator('tr', has_text='manual/02-errors.md').get_by_role('button', name='只查此文件').click()
        p.get_by_text('--within').first.wait_for(timeout=10000)
        ck('a single file becomes a within scope for search', '/search' in p.url, None, 'browser')

        # 关系
        go(p, origin, '/graph')
        p.get_by_role('button', name='查询', exact=True).click()
        p.get_by_role('img', name='关系图', exact=False).wait_for(timeout=10000)
        ck('graph page draws returned relations', '组件B' in (p.get_by_role('img', name='关系图', exact=False).get_attribute('aria-label') or ''), None, 'browser')
        p.get_by_role('button', name='附上逐跳原文', exact=True).click()
        with p.expect_response(lambda r: r.url.endswith('/v1/graph/neighbors') and r.request.method == 'POST') as graph:
            p.get_by_role('button', name='查询', exact=True).click()
        graph_result = graph.value.json()
        evidence = graph_result['data']['evidence']['reads']
        first = graph_result['items'][0]['edges'][0]
        source = evidence[first['evidence_index']]['data']
        preview = p.get_by_role('button', name='查看原文 · ' + source['path'])
        preview.first.wait_for(timeout=10000)
        ck('graph evidence maps each edge to its pinned source', source['path'] == first['path']
           and source['edition_id'] == first['edition_id'] and '--include-evidence' in p.inner_text('main'), None, 'browser')
        edges = [edge for item in graph_result['items'] for edge in item['edges']]
        ck('shared source shows the matching excerpt for each edge', len(edges) == 2 and len(evidence) == 1
           and all(edge['evidence'] in preview.nth(i).inner_text() for i, edge in enumerate(edges)), None, 'browser')
        p.screenshot(path=str(CHECKS / 'graph-evidence.png'))
        with p.expect_response(lambda r: r.url.endswith('/v1/files/read') and r.request.method == 'POST') as read:
            preview.first.click()
        reader = p.get_by_role('dialog', name='原文')
        reader.locator('mark').first.wait_for(timeout=10000)
        ck('opening a graph excerpt highlights the same edition and quote', read.value.json()['data']['ref'] == source['ref']
           and reader.locator('mark').first.inner_text() == first['evidence'], None, 'browser')
        p.keyboard.press('Escape')
        reader.wait_for(state='hidden')
        p.set_viewport_size({'width': 390, 'height': 844})
        ck('graph evidence fits a 390px viewport', p.evaluate('document.documentElement.scrollWidth <= innerWidth'), None, 'browser')
        p.set_viewport_size({'width': 1440, 'height': 1050})

        p.get_by_role('button', name='实体', exact=True).click()
        p.get_by_label('实体名', exact=True).fill('COPY_REVIEW_NO_ENTITY')
        ck('graph call example stays with the submitted result after editing', 'tools/call · graph_neighbors' in p.inner_text('main')
           and '--include-evidence' in p.inner_text('main'), None, 'browser')
        p.get_by_role('button', name='查询', exact=True).click()
        p.get_by_text('未找到匹配结果', exact=True).wait_for(timeout=10000)
        ck('entity empty state does not suggest unavailable graph controls', p.get_by_label('方向', exact=True).count() == 0 and '调整方向' not in p.inner_text('main') and '展开层数后再查' not in p.inner_text('main'), None, 'browser')

        go(p, origin, '/feedback')
        p.get_by_role('button', name='已处理', exact=True).click()
        p.get_by_role('button', name='查看全部反馈', exact=True).wait_for(timeout=10000)
        p.get_by_role('button', name='查看全部反馈', exact=True).click()
        ck('filtered feedback offers a working reset', p.get_by_role('button', name='全部', exact=True).get_attribute('aria-pressed') == 'true', None, 'browser')

        # 评测：载入样例并运行一次关键词对比
        go(p, origin, '/eval')
        p.get_by_role('button', name='载入合成样例').click()
        p.get_by_text('已载入合成样例').first.wait_for(timeout=10000)
        p.get_by_role('button', name='运行对比').click()
        report = p.get_by_role('button', name='查看报告').first
        for _ in range(100):
            if report.is_enabled():
                break
            p.wait_for_timeout(200)
        report.click()
        p.get_by_text('Hit@K').wait_for(timeout=10000)
        ck('evaluation runs and shows a report', True, None, 'browser')

        # 命令面板
        p.keyboard.press('Control+k')
        palette = p.get_by_role('dialog')
        palette.get_by_text('search keyword').first.wait_for(timeout=5000)
        ck('command palette lists registry actions', palette.get_by_text('files grep').count() >= 1, None, 'browser')
        ck('command palette uses short UI descriptions', '连通不是因果' not in palette.inner_text() and '按名称查找实体' in palette.inner_text(), None, 'browser')
        first_entry = palette.locator('[data-index="0"]').inner_text()
        ck('command palette highlights an action first, not appearance', '侧栏' not in first_entry and '主题' not in first_entry, first_entry, 'browser')
        p.get_by_label('搜索命令').fill('主题：浅色多彩')
        palette.get_by_text('主题：浅色多彩').first.click()
        ck('command palette switches themes', p.evaluate("document.documentElement.dataset.theme") == 'light-color', None, 'browser')
        p.keyboard.press('Control+k')
        palette.get_by_label('搜索命令').fill('收起侧栏')
        palette.get_by_text('收起侧栏').first.click()
        p.wait_for_timeout(250)
        ck('command palette collapses the sidebar', p.get_by_role('navigation', name='工作台').first.evaluate('el => el.getBoundingClientRect().width') <= 64, None, 'browser')
        p.keyboard.press('Escape')

        # 设置：管理员看到全部标签
        go(p, origin, '/settings')
        tabs = p.get_by_role('tab')
        tabs.first.wait_for(timeout=10000)
        ck('admin sees every settings tab', tabs.count() == 5, tabs.all_inner_texts(), 'browser')

        # 主题与侧栏：这里的 localStorage 变化最后会清掉，不影响后续 Reader 检查。
        def select_theme(name):
            p.get_by_role('button', name='主题').click()
            p.get_by_role('menuitem', name=name, exact=True).click()
            p.wait_for_timeout(100)

        def clear_appearance_storage():
            p.evaluate("localStorage.removeItem('xrag.theme'); localStorage.removeItem('xrag.sidebar')")

        def sidebar_width():
            return p.get_by_role('navigation', name='工作台').first.evaluate('el => el.getBoundingClientRect().width')

        clear_appearance_storage()
        p.emulate_media(color_scheme='light')
        go(p, origin, '/search')
        ck('system light resolves to the light theme', p.evaluate("document.documentElement.dataset.theme") == 'light', None, 'browser')
        p.emulate_media(color_scheme='dark')
        go(p, origin, '/search')
        ck('system dark resolves to the dark theme', p.evaluate("document.documentElement.dataset.theme") == 'dark', None, 'browser')

        select_theme('浅色')
        ck('manual light theme applies immediately', p.evaluate("document.documentElement.dataset.theme") == 'light', None, 'browser')
        go(p, origin, '/search')
        ck(
            'manual light theme survives a reload',
            p.evaluate("document.documentElement.dataset.theme") == 'light' and p.evaluate('getComputedStyle(document.body).backgroundColor') == 'rgb(245, 245, 247)',
            p.evaluate('getComputedStyle(document.body).backgroundColor'),
            'browser',
        )

        select_theme('浅色多彩')
        search_icon_hue = p.get_by_role('navigation', name='工作台').first.locator('a[href="/search"] .nav-icon')
        ck('light-color renders the search page hue', search_icon_hue.evaluate('el => getComputedStyle(el).backgroundColor') == 'rgb(10, 124, 240)', None, 'browser')
        select_theme('深色')
        ck('dark keeps navigation icons transparent', search_icon_hue.evaluate('el => getComputedStyle(el).backgroundColor') in ('transparent', 'rgba(0, 0, 0, 0)'), None, 'browser')

        p.set_viewport_size({'width': 1440, 'height': 1050})
        clear_appearance_storage()
        go(p, origin, '/search')
        ck('wide viewports expand the sidebar by default', sidebar_width() >= 200, sidebar_width(), 'browser')
        ck('expanded sidebar shows page labels', p.get_by_role('link', name='资料与来源').first.is_visible(), None, 'browser')
        p.get_by_role('button', name='收起侧栏').click()
        p.wait_for_timeout(250)
        ck('the sidebar toggle collapses the rail', sidebar_width() <= 64, sidebar_width(), 'browser')
        go(p, origin, '/search')
        ck('a manually collapsed sidebar survives a reload', sidebar_width() <= 64, sidebar_width(), 'browser')
        p.keyboard.press('ControlOrMeta+b')
        p.wait_for_timeout(250)
        ck('command+b expands the sidebar again', sidebar_width() >= 200, sidebar_width(), 'browser')

        p.set_viewport_size({'width': 1024, 'height': 768})
        clear_appearance_storage()
        go(p, origin, '/search')
        ck('medium viewports collapse the sidebar by default', sidebar_width() <= 64, sidebar_width(), 'browser')

        # 三套主题都用同一检索结果截图，便于对照路线色和状态色。
        p.set_viewport_size({'width': 1440, 'height': 1050})
        go(p, origin, '/search')
        p.get_by_label('查询', exact=True).fill('E203')
        p.get_by_label('查询', exact=True).press('Enter')
        p.get_by_role('region', name='结果').get_by_role('heading', name='条候选').wait_for(timeout=15000)
        select_theme('深色')
        p.screenshot(path=str(CHECKS / 'theme-dark.png'))
        select_theme('浅色')
        p.screenshot(path=str(CHECKS / 'theme-light.png'))
        select_theme('浅色多彩')
        p.screenshot(path=str(CHECKS / 'theme-light-color.png'))
        go(p, origin, '/overview')
        p.get_by_role('heading', name='概览').wait_for(timeout=10000)
        p.screenshot(path=str(CHECKS / 'overview-light-color.png'))
        p.get_by_role('button', name='收起侧栏').click()
        p.wait_for_timeout(250)
        go(p, origin, '/search')
        p.screenshot(path=str(CHECKS / 'sidebar-collapsed.png'))

        p.set_viewport_size({'width': 390, 'height': 844})
        go(p, origin, '/search')
        p.wait_for_timeout(600)
        ck('the desktop sidebar is hidden on phones', p.get_by_role('navigation', name='工作台').first.is_hidden(), None, 'browser')
        ck('/search still fits a 390px viewport with themes', p.evaluate('document.documentElement.scrollWidth <= innerWidth'), None, 'browser')
        clear_appearance_storage()
        p.set_viewport_size({'width': 1440, 'height': 1050})

        # 移动端不出现整页横向滚动
        p.set_viewport_size({'width': 390, 'height': 844})
        for path in ('/search', '/sources', '/jobs', '/settings'):
            go(p, origin, path)
            p.wait_for_timeout(600)
            ck(f'{path} fits a 390px viewport', p.evaluate('document.documentElement.scrollWidth <= innerWidth'), None, 'browser')
        p.screenshot(path=str(CHECKS / 'mobile.png'))
        # 通过真实表单保存两个不同协议的连接，再加载后改动一项，核对另一项仍是原数组成员。
        go(p, origin, '/settings/providers')
        add = p.get_by_role('button', name='添加服务', exact=True)
        add.click()
        wk = p.get_by_role('group', name='外部服务 1')
        wk.get_by_label('服务类型').select_option('weknora')
        wk.get_by_label('服务 ID').fill('wk')
        wk.get_by_label('服务根地址').fill('https://weknora.example')
        wk.get_by_label('上游知识库 ID').fill('wk-demo')
        wk.get_by_label('凭据引用').fill('env:WEKNORA_TEST_KEY')
        wk.get_by_label('认证方式').select_option('Authorization')
        ck('external service form fits the mobile viewport', p.evaluate('document.documentElement.scrollWidth <= innerWidth'), None, 'browser')
        p.set_viewport_size({'width': 1440, 'height': 1050})
        add.click()
        gr = p.get_by_role('group', name='外部服务 2')
        gr.get_by_label('服务类型').select_option('graphrag')
        gr.get_by_label('服务 ID').fill('graph')
        gr.get_by_label('服务根地址').fill('http://127.0.0.1:8791')
        gr.get_by_label('上游知识库 ID').fill('reviews')
        gr.get_by_label('凭据引用').fill('env:GRAPHRAG_TEST_KEY')
        save = p.get_by_role('button', name='保存配置', exact=True)
        def save_connections():
            with p.expect_response(lambda r: r.url.endswith('/v1/settings/providers') and r.request.method == 'PUT') as saved:
                save.click()
            assert saved.value.status == 200
            return op('/v1/settings/providers')['config']['external']
        original = save_connections()
        ck('admin can register WeKnora and GraphRAG without contacting them', [x['kind'] for x in original] == ['weknora', 'graphrag'] and original[0]['auth_header'] == 'Authorization', None, 'browser')
        p.reload()
        gr.get_by_label('启用此服务').uncheck()
        revised = save_connections()
        ck('editing an external connection preserves the other binding', revised == [original[0], {**original[1], 'disabled': True}], None, 'browser')

        logout(p)
        ck('logout returns to the login form', p.locator('#key-form').is_visible(), None, 'browser')

        # Reader：导航只显示查找与系统页面；直接访问维护页面得到角色说明
        op('/v1/kbs', {'id': 'copy-empty', 'name': '文案回归空库'})
        # 临时库只绑定已发布的 demo。用服务自己的 HTTP 接口验证不构建也能查上游。
        op('/v1/kbs', {'id': 'peer-only', 'name': '外部手册'})
        peer_key = data / 'peer-reader.key'
        peer_key.touch(mode=0o600)
        peer_key.write_text(op('/v1/keys', {'name': 'upstream', 'role': 'reader', 'kbs': ['demo'], 'expires_at': 0})['key'])
        peer = {'id': 'manual-search', 'url': base, 'key': 'file:' + str(peer_key), 'kbs': ['demo']}
        op('/v1/kbs/peer-only/settings', {'expected_revision': 0, 'settings': {
            'parser_plugin': 'not-installed', 'providers': {'external': [peer, {**peer, 'id': 'manual-extra'}]}}}, 'PUT')
        reader = op('/v1/keys', {'name': 'smoke reader', 'role': 'reader', 'kbs': ['demo', 'copy-empty', 'peer-only'], 'expires_at': 0})['key']
        login_with_key(p, reader)
        nav = p.get_by_role('navigation', name='工作台').first
        ck('reader navigation hides maintainer pages', nav.get_by_role('link', name='评测').count() == 0 and nav.get_by_role('link', name='知识与 Wiki').count() == 0 and nav.get_by_role('link', name='检索').count() == 1, None, 'browser')
        go(p, origin, '/eval')
        p.get_by_text('评测需要').wait_for(timeout=10000)
        ck('maintainer pages explain the required role', True, None, 'browser')
        go(p, origin, '/sources')
        p.get_by_text('查看和管理来源需要 Maintainer 角色').wait_for(timeout=10000)
        ck('readers can browse published files but not sources', p.get_by_role('heading', name='已发布文件').is_visible(), None, 'browser')
        go(p, origin, '/settings')
        p.get_by_role('tab').first.wait_for(timeout=10000)
        ck('reader sees only the capability settings tab', p.get_by_role('tab').count() == 1, p.get_by_role('tab').all_inner_texts(), 'browser')
        p.get_by_role('button', name='切换知识库', exact=True).click()
        p.get_by_role('menuitem', name='copy-empty', exact=False).click()
        go(p, origin, '/search')
        p.get_by_text('请联系知识库维护者添加资料。', exact=True).wait_for(timeout=10000)
        ck('read-only empty libraries avoid management actions', p.get_by_role('button', name='去资料与来源', exact=True).count() == 0, None, 'browser')
        p.get_by_role('button', name='切换知识库', exact=True).click()
        p.get_by_role('menuitem', name='peer-only', exact=False).click()
        switch = p.get_by_role('button', name='查询外部服务', exact=True)
        switch.wait_for(timeout=10000)
        box = p.get_by_label('查询', exact=True)
        box.fill('E203')
        with p.expect_response(lambda r: r.url.endswith('/v1/ask')) as local:
            box.press('Enter')
        ck('default ask keeps an external-only library local', local.value.json()['returned'] == 0 and not local.value.request.post_data_json.get('external'), None, 'browser')
        switch.click()
        ck('external selection keeps query text and waits for submit', box.input_value() == 'E203' and not p.locator('[data-row]').count(), None, 'browser')
        p.get_by_role('combobox', name='选择外部服务').select_option('manual-search')
        with p.expect_response(lambda r: r.url.endswith('/v1/search/external')) as selected:
            box.press('Enter')
        ck('external search targets only the selected service', selected.value.request.post_data_json.get('external_providers') == ['manual-search'], None, 'browser')
        results.get_by_text('manual-search', exact=True).first.wait_for(timeout=10000)
        inspector.get_by_text('引用 L8–10').wait_for(timeout=10000)
        ck('external-only library reads original text despite a missing build plugin', 'E203 表示日志写入队列已满' in inspector.inner_text() and results.get_by_text('外部', exact=True).count() > 0, None, 'browser')
        box.fill('COPY_REVIEW_NO_MATCH')
        box.press('Enter')
        results.get_by_text('本次未找到候选结果', exact=True).wait_for(timeout=10000)
        ck('zero remote hits do not suggest a local build', not results.get_by_text('联系知识库维护者').count(), None, 'browser')
        go(p, origin, '/search')
        p.get_by_role('button', name='同时查外部', exact=True).click()
        box.fill('E203')
        with p.expect_response(lambda r: r.url.endswith('/v1/ask')) as combined:
            box.press('Enter')
        ck('explicit combined search invokes the configured peer', combined.value.request.post_data_json.get('external') is True and combined.value.json()['returned'] > 0, None, 'browser')
        p.get_by_role('button', name='切换知识库', exact=True).click()
        p.get_by_role('menuitem', name='copy-empty', exact=False).click()
        p.get_by_text('请联系知识库维护者添加资料。', exact=True).wait_for(timeout=10000)
        ck('switching libraries clears previous external results', not p.locator('[data-row]').count() and not p.get_by_role('button', name='同时查外部', exact=True).count(), None, 'browser')
        go(p, origin, '/overview')
        p.get_by_role('heading', name='常用操作', exact=True).wait_for(timeout=10000)
        ck('overview shortcuts follow the reader role', p.get_by_text('构建资料', exact=True).count() == 0 and p.get_by_text('处理反馈', exact=True).count() == 0 and p.get_by_text('查看检索能力', exact=True).is_visible(), None, 'browser')
        logout(p)
        ck('no JavaScript exceptions', not errors, errors, 'browser')
        browser.close()


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    parser.add_argument('--browser', action='store_true')
    main(parser.parse_args().browser)
