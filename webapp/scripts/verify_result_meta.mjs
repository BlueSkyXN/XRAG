import assert from 'node:assert/strict'
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { createRequire } from 'node:module'
import React from 'react'
import { renderToStaticMarkup } from 'react-dom/server'

const here = path.dirname(fileURLToPath(import.meta.url))
const webappDir = path.resolve(here, '..')
const require = createRequire(import.meta.url)
const esbuild = require(path.join(webappDir, 'node_modules/esbuild'))

async function loadModule(entry) {
  const built = await esbuild.build({
    entryPoints: [path.join(webappDir, entry)],
    bundle: true,
    format: 'cjs',
    platform: 'node',
    external: ['react', 'react/jsx-runtime', 'react-dom'],
    write: false
  })
  const mod = { exports: {} }
  const fn = new Function('require', 'module', 'exports', built.outputFiles[0].text)
  fn(id => require(id), mod, mod.exports)
  return mod.exports
}

const meta = await loadModule('src/features/result-meta.tsx')

function makeResponse(overrides = {}) {
  return {
    schema_version: '0.7-demo',
    query_id: 'q_test',
    action: 'search.keyword',
    mode: 'server',
    kbs: ['demo'],
    items: [],
    returned: 0,
    total: { value: 0, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'corpus' },
    coverage: { execution_partial: false, display_truncated: false, approximate: false, consistency: 'file_view', scope_basis: 'corpus' },
    cache_complete: true,
    strategy: {},
    notes: [],
    summary_ref: 'xr1:summary',
    ...overrides
  }
}

// 1. Scope wording: corpus must NOT render as "全库".
assert.equal(meta.scopeLabel('corpus'), '所选资料域')
assert.equal(meta.scopeLabel('candidate'), '候选集合')
assert.equal(meta.scopeLabel('expanded'), '扩展范围')

// 2. Paginated exact count: 6 chunks with limit=1 (1 visible, 6 total, truncated).
const paginated = makeResponse({
  returned: 1,
  next_cursor: 'cur_1',
  handle: 'h_all6',
  total: { value: 6, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'corpus' },
  coverage: { execution_partial: false, display_truncated: true, approximate: false, consistency: 'file_view', scope_basis: 'corpus' }
})
assert.equal(meta.resultHeading(paginated), '本页 1 条 · 共 6 块')
assert.equal(meta.canCiteSummary(paginated), true)
assert.equal(meta.summaryCiteLabel(paginated, 'CTR-77'), '统计（所选资料域）：CTR-77 · 6 块')
assert.equal(meta.isCandidateHandle(paginated), false)
const paginatedHTML = renderToStaticMarkup(React.createElement(meta.Completeness, { response: paginated }))
assert.ok(paginatedHTML.includes('6 块'), paginatedHTML)
assert.ok(paginatedHTML.includes('已截断'), paginatedHTML)
assert.ok(paginatedHTML.includes('所选资料域'), paginatedHTML)
assert.ok(!paginatedHTML.includes('全库'), `rendered HTML must not label corpus as 全库: ${paginatedHTML}`)

// 3. Trimmed per_file=1 result: raw total stays 6, handle is candidate.
const trimmed = makeResponse({
  returned: 1,
  handle: 'h_cand1',
  notes: ['per_file limits selected results, not the complete keyword count'],
  total: { value: 6, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'corpus' }
})
assert.equal(meta.isCandidateHandle(trimmed), true)
assert.ok(meta.translateNote(trimmed.notes[0])?.includes('候选集合'))
const saved = { members: 1, unit: 'chunks', basis: 'candidate', reason: 'per_file' }
assert.equal(meta.savedScopeLabel({ ...trimmed, notes: [], saved_scope: saved }), '候选范围 · 1 块')
assert.equal(meta.savedScopeLabel({ ...trimmed, saved_scope: { members: 3, unit: 'files', basis: 'corpus' } }), '范围 · 3 个文件')
assert.equal(meta.savedScopeLabel({ ...trimmed, saved_scope: { members: 2, unit: 'chunks', basis: 'expanded' } }), '扩展范围 · 2 块')
assert.equal(meta.resultHeading({ ...trimmed, matched_chunks: 5, total: { ...trimmed.total, value: 3, unit: 'files', scope: 'candidate' } }), '本页 1 块 · 候选内 3 个文件，命中 5 块')
assert.equal(meta.resultHeading({ ...paginated, returned: 5, matched_chunks: 5, total: { ...paginated.total, value: 3, unit: 'files' } }), '3 个文件，命中 5 块')

// 4. Follow-up count inside candidate handle: preserves candidate restriction in heading, Completeness, and citation label.
const candCount = makeResponse({
  returned: 1,
  handle: 'h_cand2',
  total: { value: 1, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'candidate' },
  coverage: { execution_partial: false, display_truncated: false, approximate: false, consistency: 'file_view', scope_basis: 'candidate' }
})
assert.equal(meta.resultHeading(candCount), '本页 1 条 · 候选内 1 块')
assert.equal(meta.canCiteSummary(candCount), true)
assert.equal(meta.summaryCiteLabel(candCount, 'TRIMTOKEN'), '统计（候选集合）：TRIMTOKEN · 候选内 1 块')
assert.equal(meta.isCandidateHandle(candCount), true)
const candHTML = renderToStaticMarkup(React.createElement(meta.Completeness, { response: candCount }))
assert.ok(candHTML.includes('候选内 1 块'), candHTML)
assert.ok(candHTML.includes('候选集合'), candHTML)

// 5. Unknown total (+ask) and partial execution: cannot cite summary, clearly distinguished from 0.
const partialAsk = makeResponse({
  action: '+ask',
  returned: 2,
  notes: ['semantic branch unavailable: BACKEND_UNAVAILABLE'],
  total: { value: null, accuracy: 'unknown', unit: 'chunks', calculation_complete: false, scope: 'corpus' },
  coverage: { execution_partial: true, display_truncated: false, approximate: false, consistency: 'file_view', scope_basis: 'corpus' }
})
assert.equal(meta.resultHeading(partialAsk), '本页 2 条候选 · 总数不提供')
assert.equal(meta.canCiteSummary(partialAsk), false)
assert.equal(meta.isCandidateHandle(partialAsk), true)
const partialHTML = renderToStaticMarkup(React.createElement(meta.Completeness, { response: partialAsk }))
assert.ok(partialHTML.includes('不提供（未知）'), partialHTML)
assert.ok(partialHTML.includes('部分失败'), partialHTML)

// Partial execution with numeric total still cannot be cited as summary evidence.
const partialNumeric = makeResponse({
  total: { value: 3, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'corpus' },
  coverage: { execution_partial: true, display_truncated: false, approximate: false, consistency: 'file_view', scope_basis: 'corpus' }
})
assert.equal(meta.canCiteSummary(partialNumeric), false)

// Scope mismatch between total.scope and coverage.scope_basis cannot be cited.
const scopeMismatch = makeResponse({
  total: { value: 3, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'corpus' },
  coverage: { execution_partial: false, display_truncated: false, approximate: false, consistency: 'file_view', scope_basis: 'candidate' }
})
assert.equal(meta.canCiteSummary(scopeMismatch), false)

// 6. Strict zero match vs candidate zero match.
const strictZero = makeResponse({ returned: 0 })
assert.equal(meta.resultHeading(strictZero), '0 条匹配（所选资料域共 0 块）')
assert.equal(meta.canCiteSummary(strictZero), true)
assert.ok(meta.emptyResultCopy(strictZero, false, false).title.includes('所选资料域'))

const candZero = makeResponse({
  action: '+ask',
  returned: 0,
  total: { value: null, accuracy: 'unknown', unit: 'chunks', calculation_complete: false, scope: 'corpus' }
})
assert.equal(meta.resultHeading(candZero), '本次未找到候选（总数不提供）')
assert.equal(meta.canCiteSummary(candZero), false)
assert.ok(meta.emptyResultCopy(candZero, false, false).detail.includes('并非知识库中确定不存在'))

// 7. Bounded window (cache_complete=false) renders truncated.
const bounded = makeResponse({
  returned: 2,
  cache_complete: false,
  handle: undefined,
  total: { value: 9, accuracy: 'exact', unit: 'chunks', calculation_complete: true, scope: 'corpus' },
  coverage: { execution_partial: false, display_truncated: false, approximate: false, consistency: 'file_view', scope_basis: 'corpus' }
})
const boundedHTML = renderToStaticMarkup(React.createElement(meta.Completeness, { response: bounded }))
assert.ok(boundedHTML.includes('已截断'), boundedHTML)

// 8. Verify reader.tsx reads body from data.text (not items).
const readerSrc = fs.readFileSync(path.join(webappDir, 'src/features/reader.tsx'), 'utf8')
assert.ok(readerSrc.includes('const read = data?.data'), 'reader must read response.data')
assert.ok(readerSrc.includes("typeof read?.text === 'string'"), 'reader must inspect data.text')
assert.ok(readerSrc.includes('text={read.text}') && readerSrc.includes('text={window.text}'), 'reader must render data.text and data.window.text')

// 9. Verify pipelineStages uses strategy.by_kb to distinguish skipped vs failed semantic routes.
const semExplicitOff = makeResponse({
  action: '+ask',
  trace: [{ stage: 'keyword', count: 3, duration_ms: 1 }, { stage: 'fusion', count: 3, duration_ms: 0 }],
  strategy: {
    name: '+ask',
    semantic: false,
    by_kb: {
      demo: {
        kb: 'demo',
        status: 'executed',
        routes: [
          { route: 'keyword', status: 'executed', count: 3 },
          { route: 'semantic', status: 'skipped', reason: 'explicit_off' }
        ]
      }
    }
  }
})
const offStages = meta.pipelineStages(semExplicitOff, true)
assert.equal(offStages[1].label, '语义 · 跳过')
assert.ok(offStages[1].title.includes('显式关闭'), offStages[1].title)

const semFailed = makeResponse({
  action: '+ask',
  trace: [{ stage: 'keyword', count: 2, duration_ms: 1 }],
  strategy: {
    name: '+ask',
    semantic: false,
    by_kb: {
      kb_fail: {
        kb: 'kb_fail',
        status: 'failed',
        routes: [
          { route: 'keyword', status: 'executed', count: 2 },
          { route: 'semantic', status: 'failed', reason: 'backend_error', code: 'BACKEND_UNAVAILABLE' }
        ]
      }
    }
  }
})
const failStages = meta.pipelineStages(semFailed, true)
assert.equal(failStages[1].label, '语义 · 失败')
assert.ok(failStages[1].title.includes('BACKEND_UNAVAILABLE'), failStages[1].title)

const semNoCand = makeResponse({
  action: '+ask',
  trace: [{ stage: 'keyword', count: 0, duration_ms: 1 }],
  strategy: {
    name: '+ask',
    semantic: false,
    by_kb: {
      kb_a: {
        kb: 'kb_a',
        status: 'executed',
        routes: [{ route: 'semantic', status: 'skipped', reason: 'no_candidates' }]
      }
    }
  }
})
const noCandStages = meta.pipelineStages(semNoCand, true)
assert.equal(noCandStages[1].label, '语义 · 跳过')
assert.ok(noCandStages[1].title.includes('无候选'), noCandStages[1].title)

// 外部服务返回的关键词标签描述的是上游内部路线。
assert.deepEqual(meta.itemRoutes({ kind: 'external', routes: ['keyword'] }, 'search.external'), ['external'])
assert.deepEqual(meta.itemRoutes({ kind: 'chunk', routes: ['keyword', 'graph'] }, '+ask'), ['keyword', 'graph'])
const remote = makeResponse({ action: 'search.external', strategy: { external: true }, trace: [{ stage: 'external', count: 2 }, { stage: 'result', count: 2 }] })
assert.deepEqual(meta.pipelineStages(remote, false).map(stage => stage.label), ['外部检索', '返回'])

const vectorResult = makeResponse({
  action: 'search.semantic',
  trace: [{ stage: 'semantic', count: 3 }],
  strategy: { by_kb: { demo: { kb: 'demo', routes: [
    { route: 'semantic', status: 'executed', vector_backends: ['pgvector_exact', 'pgvector_stale_sqlite_exact'] }
  ] } } }
})
const [actual] = meta.pipelineStages(vectorResult, true)
assert.equal(actual.label, '语义 · pgvector / SQLite 补查')
assert.ok(actual.title.includes('demo · SQLite 补查'))

// 文件数、全局去重值和分组数使用不同口径，候选范围不得被扩大。
const { AggregateSummary, GroupRow } = await loadModule('src/features/group-results.tsx')
const { toFilter, GroupOptions } = await loadModule('src/features/search-options.tsx')
const { invocation } = await loadModule('src/lib/invocation.ts')
const { pageForAction } = await loadModule('src/shell/nav.ts')
const aggregate = makeResponse({
  action: 'data.aggregate', returned: 1,
  data: { matched_files: 5, distinct_by: 'fields.issue', distinct_count: 3 },
  total: { ...candCount.total, value: 2, unit: 'groups' },
  coverage: candCount.coverage,
  trace: [{ stage: 'group_documents', count: 2 }]
})
assert.equal(meta.resultHeading(aggregate), '本页 1 条 · 候选内 2 组')
assert.equal(meta.summaryCiteLabel(aggregate, '按组统计'), '统计（候选集合）：按组统计 · 5 个文件 · issue 去重后 3 个值')
assert.equal(meta.pipelineStages(aggregate, false)[0].label, '文件分组')
const render = (Component, props) => renderToStaticMarkup(React.createElement(Component, props))
const summary = render(AggregateSummary, { response: aggregate }).replace(/<[^>]*>/g, '')
assert.match(summary, /候选集合内.*匹配 5 个文件.*issue 去重后 3 个值/)
assert.doesNotMatch(summary, /全库/)
const row = render(GroupRow, {
  item: { kind: 'group', ref: 'group-ref', fields: { group: { 'fields.team': '研发' }, files: 3, count: 2 }, support_refs: ['sample-1', 'sample-2'] },
  index: 0, active: true, support: 0, distinct: 'fields.issue', onSelect() {}
})
assert.match(row, /研发/)
assert.match(row.replace(/<[^>]*>/g, ''), /issue 去重 2.*3 个文件/)
assert.deepEqual(row.match(/第 1 组原文 \d/g), ['第 1 组原文 1', '第 1 组原文 2'])
assert.doesNotMatch(row, /group-ref|sample-1|sample-2/)
const groupOptions = render(GroupOptions, { fields: ['team', 'issue'], groups: ['path', 'title', 'fields.team'], distinct: '' })
assert.equal((groupOptions.match(/aria-label="分组字段 /g) ?? []).length, 3)
assert.match(groupOptions, /aria-label="去重字段"/)
assert.deepEqual(toFilter({ field: 'fields.priority', op: 'gte', type: 'number', text: '2' }), { field: 'fields.priority', op: 'gte', value: 2 })
assert.deepEqual(toFilter({ field: 'fields.active', op: 'eq', type: 'boolean', text: 'false' }).value, false)
assert.deepEqual(toFilter({ field: 'fields.team', op: 'in', type: 'string', text: '研发，销售' }).value, ['研发', '销售'])
assert.throws(() => toFilter({ field: 'fields.day', op: 'gte', type: 'date', text: '2026-02-29' }))
assert.throws(() => toFilter({ field: 'fields.priority', op: 'gt', type: 'number', text: 'Infinity' }))

// 两个查询都能从命令面板打开，等价 CLI 保留条件和当前范围。
for (const action of ['search.notes', 'data.aggregate']) {
  assert.equal(pageForAction(action), '/search?action=' + action)
}
const notes = makeResponse({ action: 'search.notes', trace: [{ stage: 'note_metadata', count: 1 }] })
assert.equal(meta.pipelineStages(notes, false)[0].label, '笔记匹配')
assert.deepEqual(meta.itemRoutes({ kind: 'file', routes: ['alias', 'tag', 'backlink'] }, 'search.notes'), ['alias', 'tag', 'backlink'])
const ambiguousNotes = makeResponse({
  action: 'search.notes',
  returned: 1,
  handle: 'h_backlinks',
  notes: ['A Wiki link can be read as a source-relative path or a mounted path. Inspect the candidates before counting. Use ./ or ../ for links within the source.'],
  total: { value: null, accuracy: 'unknown', unit: 'files', calculation_complete: false, scope: 'corpus' },
  saved_scope: { members: 2, unit: 'files', basis: 'candidate' }
})
assert.match(meta.translateNote(ambiguousNotes.notes[0]) ?? '', /Wiki.*挂载.*核对.*\.\.\//)
assert.equal(meta.resultHeading(ambiguousNotes), '本页 1 条候选 · 总数不提供')
assert.equal(meta.isCandidateHandle(ambiguousNotes), true)
assert.equal(meta.canCiteSummary(ambiguousNotes), false)
const noteCall = invocation({ action: 'search.notes', cli: 'search notes', tool: 'search_notes' },
  { kbs: ['demo'], tag: 'project/design', linked_to: 'Guide#Intro', within: 'h_1' }, 'team')
assert.equal(noteCall.cli, "xrag search notes --kb demo --tag project/design --linked-to 'Guide#Intro' --within h_1 --profile team")
assert.equal(JSON.parse(noteCall.mcp).arguments.q, undefined)
const groupCall = invocation({ action: 'data.aggregate', cli: 'data aggregate' },
  { kbs: ['demo'], group_by: ['fields.team', 'title'], distinct_by: 'fields.issue', within: 'h_1' }, 'team')
assert.equal(groupCall.cli, 'xrag data aggregate --kb demo --group-by fields.team,title --distinct-by fields.issue --within h_1 --profile team')
console.log('ALL 13 webapp result-meta & rendered UI assertions PASSED')
