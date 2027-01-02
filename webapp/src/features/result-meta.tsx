import type { Coverage, Item, KBExecution, Metric, QueryResponse, Route } from '../lib/api'
import type { Stage } from '../components/pipeline'
import { Dot } from '../components/badge'
import { cn } from '../lib/utils'

// 执行过程里的阶段名（trace.stage）→ 中文与路线色。未登记的阶段原样显示。
const stageNames: Record<string, { label: string; route?: Stage['route']; unit?: string }> = {
  note_metadata: { label: '笔记匹配', unit: '个文件' },
  file_catalog: { label: '匹配文件', unit: '个文件' },
  exact_name: { label: '名称精确匹配', unit: '块', route: 'kw' },
  group_documents: { label: '文件分组', unit: '组' },
  published_view: { label: '已发布视图', unit: '块' },
  query_projection: { label: '元数据投影' },
  indexed_scope: { label: '索引范围', unit: '文件' },
  index_match: { label: '索引命中', route: 'kw' },
  result_window: { label: '结果窗口' },
  keyword: { label: '关键词', route: 'kw' },
  keyword_candidate_window: { label: '关键词候选上限' },
  semantic: { label: '语义', route: 'sem' },
  graph_supplement: { label: '图补充', route: 'gr' },
  graph_frontier: { label: '图前沿', route: 'gr' },
  external: { label: '外部检索' },
  fusion: { label: 'RRF 融合' },
  exact_code_heading: { label: '编号标题优先' },
  rerank: { label: '重排' },
  per_file: { label: '每文件上限' },
  result: { label: '返回' }
}

const skipReasonLabels: Record<string, string> = {
  explicit_off: '请求显式关闭语义检索，未执行',
  not_configured: '未配置向量模型，未执行',
  no_candidates: '当前范围内无候选参与语义检索，未执行',
  no_vector_projection: '当前知识库缺少可用向量投影，未执行',
  aborted_after_sibling_failure: '同次跨库语义路线失败后中止'
}

export function kbExecutions(response: QueryResponse): KBExecution[] {
  const raw = response.strategy?.by_kb
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return []
  return Object.values(raw as Record<string, KBExecution>).filter(v => v && typeof v === 'object' && typeof v.kb === 'string')
}

const backendNames: Record<string, string> = {
  qdrant: 'Qdrant', pgvector_exact: 'pgvector', pgvector_stale_sqlite_exact: 'SQLite 补查',
  sqlite_exact: 'SQLite', snapshot_exact: '内存快照'
}

export function pipelineStages(response: QueryResponse, semanticConfigured: boolean): Stage[] {
  const steps = response.trace ?? []
  const semRoutes = kbExecutions(response).flatMap(ex => (ex.routes ?? []).filter(rt => rt.route === 'semantic').map(rt => ({ kb: ex.kb, rt })))
  const stages: Stage[] = steps.map(step => {
    const info = stageNames[step.stage] ?? { label: step.stage }
    if (step.stage === 'semantic') {
      const backends = semRoutes.filter(({ rt }) => rt.status === 'executed')
        .flatMap(({ kb, rt }) => (rt.vector_backends ?? []).map(key => ({ kb, name: backendNames[key] ?? key })))
      if (backends.length) {
        const names = [...new Set(backends.map(b => b.name))].join(' / ')
        const title = backends.map(b => b.kb + ' · ' + b.name).join('，')
        return { label: '语义 · ' + names, value: step.count, route: info.route, title }
      }
    }
    return { label: info.label, value: step.count, unit: info.unit, route: info.route, title: step.note ? translateNote(step.note) ?? undefined : undefined }
  })
  // 组合检索在语义路线跳过或失败时不会产生 semantic 阶段；优先依据 strategy.by_kb 补一格明确状态，避免误以为未命中。
  if (response.action === '+ask' && !steps.some(s => s.stage === 'semantic')) {
    const at = steps.findIndex(s => s.stage === 'keyword')
    const insertAt = at >= 0 ? at + 1 : stages.length
    if (semRoutes.length > 0) {
      const failed = semRoutes.filter(x => x.rt.status === 'failed')
      if (failed.length > 0) {
        const detail = failed.map(x => `${x.kb}: ${x.rt.code || x.rt.reason || 'failed'}`).join('；')
        stages.splice(insertAt, 0, { label: '语义 · 失败', value: '—', route: 'sem', skipped: true, title: `语义路线失败（${detail}）` })
      } else {
        const skipped = semRoutes.filter(x => x.rt.status === 'skipped')
        if (skipped.length === semRoutes.length) {
          const reason = skipped[0].rt.reason ?? ''
          const title = skipReasonLabels[reason] ?? `语义路线跳过（${reason || 'skipped'}）`
          stages.splice(insertAt, 0, { label: '语义 · 跳过', value: '—', route: 'sem', skipped: true, title })
        }
      }
    } else if (!semanticConfigured) {
      stages.splice(insertAt, 0, { label: '语义 · 跳过', value: '—', route: 'sem', skipped: true, title: '未配置向量模型，未执行' })
    }
  }
  return stages
}

export function totalDuration(response: QueryResponse) {
  const ms = (response.trace ?? []).reduce((sum, step) => sum + (step.duration_ms || 0), 0)
  return `${ms} ms`
}

// 页面展示影响结果或下一步操作的说明，其他诊断信息保留在完整响应中。
const noteText: [RegExp, (m: RegExpMatchArray) => string | null][] = [
  [/^A Wiki link can be read as a source-relative path or a mounted path\./, () => 'Wiki 链接可能指向来源内目录或挂载路径。统计前请核对原文，来源内链接可用 ./ 或 ../ 开头。'],
  [/^Semantic is not configured; this run uses lexical retrieval\.?$/, () => '未配置向量模型，本次使用关键词检索'],
  [/^semantic branch unavailable: (.+)$/, m => `语义检索失败：${m[1]}`],
  [/^per_file limits selected results, not the complete keyword count$/, () => '已按每文件上限筛选成员；保存的范围仅为候选集合，原总数见上方统计'],
  [/^The saved result window is bounded; total accuracy and scope are stated separately\. Narrow the query for additional members\.$/, () => '结果超过保存上限，未生成完整范围句柄，请缩小检索范围'],
  [/^hybrid retrieval uses at most (\d+) lexical candidates; not an exhaustive result$/, m => `关键词候选上限：${m[1]} 条`],
  [/^removed (\d+) candidates by per-file limit$/, m => Number(m[1]) > 0 ? `按每文件上限移除 ${m[1]} 条候选` : null],
  [/^Scope was explicitly expanded to mentions in the selected knowledge bases\.$/, () => '已扩展到相关实体的提及片段']
]

export function translateNote(note: string) {
  for (const [pattern, render] of noteText) {
    const match = note.match(pattern)
    if (match) return render(match)
  }
  return null
}

export const unitLabels: Record<string, string> = {
  groups: '组',
  chunks: '块',
  files: '个文件',
  matches: '处匹配',
  lines: '行',
  relations: '条关系',
  paths: '条路径',
  entities: '个实体',
  results: '条',
  evidence: '条依据'
}

export const scopeLabels: Record<string, string> = {
  corpus: '所选资料域',
  enumerated: '指定范围',
  candidate: '候选集合',
  expanded: '扩展范围'
}

export const scopeHints: Record<string, string> = {
  corpus: '受当前所选知识库、已发布版本与筛选条件约束的资料域，不等同于全部授权资料',
  enumerated: '显式列举的固定对象范围',
  candidate: '召回或每文件裁剪后的候选集合，仅含本次保留的候选成员',
  expanded: '经显式实体提及扩展得到的范围'
}

export function scopeLabel(scope?: string) {
  if (!scope) return '未标明范围'
  return scopeLabels[scope] ?? scope
}

export function totalText(total: Metric) {
  if (total.value == null) return '不提供（未知）'
  const prefix = total.accuracy === 'lower_bound' ? '至少 ' : total.accuracy === 'estimate' ? '约 ' : ''
  const base = `${prefix}${total.value} ${unitLabels[total.unit] ?? total.unit}`
  if (total.scope === 'candidate') return `候选内 ${base}`
  if (total.scope === 'expanded') return `扩展范围内 ${base}`
  return base
}

/** 列表标题：明确区分可见条数、精确总数、候选内统计、零匹配与未知总数。 */
export function resultHeading(response: QueryResponse) {
  const shown = `本页 ${response.returned} 条`
  if (response.total.value == null) {
    if (response.returned === 0) return '本次未找到候选（总数不提供）'
    return `${shown}候选 · 总数不提供`
  }
  if (response.total.value === 0) {
    return `0 条匹配（${scopeLabel(response.total.scope)}共 0 ${unitLabels[response.total.unit] ?? response.total.unit}）`
  }
  const total = totalText(response.total)
  if (response.total.unit === 'files' && response.matched_chunks != null) {
    const page = response.returned === response.matched_chunks ? '' : `本页 ${response.returned} 块 · `
    return `${page}${total}，命中 ${response.matched_chunks} 块`
  }
  if (response.total.scope === 'candidate' || response.total.scope === 'expanded') {
    return `${shown} · ${total}`
  }
  return `${shown} · 共 ${total}`
}

/** 只有准确、完整、非近似、无部分失败且口径一致的统计结果才允许作为统计依据引用。 */
export function canCiteSummary(response: QueryResponse): boolean {
  const t = response.total
  const c = response.coverage
  return Boolean(
    response.summary_ref &&
    t.value != null &&
    t.accuracy === 'exact' &&
    t.calculation_complete &&
    !c.execution_partial &&
    !c.approximate &&
    t.unit &&
    t.scope &&
    (!c.scope_basis || t.scope === c.scope_basis)
  )
}

export function summaryCiteLabel(response: QueryResponse, query: string): string {
  const data = response.data as { matched_files?: number; distinct_by?: string; distinct_count?: number } | undefined
  if (response.action === 'data.aggregate' && typeof data?.matched_files === 'number') {
    const counts = [`${data.matched_files} 个文件`]
    if (data.distinct_by && data.distinct_count != null) {
      counts.push(`${data.distinct_by.replace(/^fields\./, '')} 去重后 ${data.distinct_count} 个值`)
    }
    return `统计（${scopeLabel(response.total.scope)}）：${query} · ${counts.join(' · ')}`
  }
  return `统计（${scopeLabel(response.total.scope)}）：${query} · ${totalText(response.total)}`
}

export function isCandidateHandle(response: QueryResponse): boolean {
  if (response.saved_scope) return response.saved_scope.basis === 'candidate'
  // 兼容旧版缓存页。新响应由内核直接给出范围属性。
  if (response.coverage.scope_basis === 'candidate') return true
  if (response.action === '+ask' || response.action === 'search.semantic' || response.action === 'search.external') return true
  if (response.total.value == null || !response.total.calculation_complete) return true
  if (response.notes.some(n => n.includes('per_file limits selected results'))) return true
  return false
}

export function savedScopeLabel(response: QueryResponse): string {
  const scope = response.saved_scope
  const label = isCandidateHandle(response) ? '候选范围' : scope?.basis === 'expanded' ? '扩展范围' : '范围'
  return scope ? `${label} · ${scope.members} ${unitLabels[scope.unit] ?? scope.unit}` : label
}

export function emptyResultCopy(response: QueryResponse, hasScope: boolean, hasFilters: boolean): { title: string; detail: string } {
  if (response.coverage.execution_partial) {
    return {
      title: '部分路线执行失败，未取得候选结果',
      detail: '部分检索路线未完成，不能据此判断知识库中没有相关资料。请检查配置或重试。'
    }
  }
  if (response.total.value === 0 && response.total.accuracy === 'exact' && response.total.calculation_complete) {
    const scopeName = scopeLabel(response.total.scope)
    if (response.action === 'data.aggregate') {
      return { title: `当前${scopeName}内没有匹配的文件`, detail: hasScope ? '清除范围或放宽字段筛选后再统计。' : '请核对字段的类型、筛选值和资料的发布状态。' }
    }
    if (response.action === 'search.notes') {
      return { title: `当前${scopeName}内没有匹配的笔记`, detail: '多项条件需同时满足。请核对标签或链接目标，也可以减少条件后再试。' }
    }
    const hint = response.action === 'files.grep'
      ? '调整正则表达式后重试。'
      : hasScope
        ? '该零匹配仅限于当前范围与条件；可更换查询词或清除范围后再查。'
        : hasFilters
          ? '该零匹配仅限于当前字段筛选条件；可更换查询词或放宽筛选。'
          : '该零匹配仅限于当前知识库与查询词；可核对关键词、编号写法或字段类型。'
    return { title: `当前${scopeName}内没有匹配结果`, detail: hint }
  }
  return {
    title: '本次未找到候选结果',
    detail: hasScope
      ? '候选为空仅说明本次召回未命中，并非所选范围内确定不存在；可更换表述或清除范围后再查。'
      : '候选为空仅说明本次召回未命中，并非知识库中确定不存在相关资料；可更换表述或改用关键词/正则核对。'
  }
}

const consistencyLabels: Record<string, string> = {
  upstream_live: '上游实时',
  file_view: '按文件版本',
  mixed_live: '混合实时',
  direct_live: '直连实时',
  filesystem_live: '本地实时'
}

/** 四种完整性（文档 V0.8 §04.10）：总数、执行、近似、展示，外加一致性与范围。 */
export function Completeness({ response, className }: { response: QueryResponse; className?: string }) {
  const c: Coverage = response.coverage
  const totalTone: 'ok' | 'warn' | 'off' =
    response.total.value == null
      ? 'off'
      : !response.total.calculation_complete || response.total.accuracy !== 'exact' || response.total.scope === 'candidate'
        ? 'warn'
        : 'ok'
  const truncated = c.display_truncated || !response.cache_complete
  const rows: { label: string; value: string; tone?: 'ok' | 'warn' | 'off'; title?: string }[] = [
    {
      label: '总数',
      value: totalText(response.total),
      tone: totalTone,
      title: response.total.value == null ? '这一动作不统计全集总数' : `统计范围：${scopeLabel(response.total.scope)}`
    },
    { label: '执行', value: c.execution_partial ? '部分失败' : '完整', tone: c.execution_partial ? 'warn' : 'ok' },
    { label: '近似', value: c.approximate ? '是' : '否', tone: c.approximate ? 'warn' : 'ok', title: c.approximate ? '向量近邻检索不穷举' : undefined },
    {
      label: '展示',
      value: truncated ? '已截断' : '未截断',
      tone: truncated ? 'warn' : 'ok',
      title: !response.cache_complete ? '结果超过缓存窗口上限，仅保留前段成员' : c.display_truncated ? '当前页未展示全部成员，可翻页或读取原文' : undefined
    },
    { label: '一致性', value: consistencyLabels[c.consistency] ?? c.consistency },
    {
      label: '范围',
      value: scopeLabel(c.scope_basis),
      tone: c.scope_basis === 'candidate' ? 'warn' : undefined,
      title: scopeHints[c.scope_basis]
    }
  ]
  return (
    <div role="group" aria-label="结果完整性" className={cn('flex flex-wrap gap-x-5 gap-y-1.5 text-xs text-faint', className)}>
      {rows.map(row => (
        <span key={row.label} className="inline-flex items-center gap-1.5" title={row.title}>
          {row.tone && <Dot tone={row.tone} />}
          {row.label}
          <b className="font-medium text-fg">{row.value}</b>
        </span>
      ))}
    </div>
  )
}

const actionRoute: Record<string, Route> = {
  'search.keyword': 'keyword',
  'search.semantic': 'semantic',
  'search.external': 'external'
}

export function itemRoutes(item: Item, action: string): Route[] {
  if (item.external || item.kind === 'external') return ['external']
  if (item.routes?.length) return item.routes
  const route = actionRoute[action]
  return route ? [route] : []
}

export const rankingLabels: Record<string, string> = {
  upstream_rank: '上游排序',
  rrf_exact_heading: '编号标题优先',
  exact_title: '标题完全匹配',
  exact_path: '文件名完全匹配',
  exact_alias: '别名完全匹配',
  exact_record_id: '记录编号完全匹配',
  exact_heading: '小节完全匹配',
  rrf: 'rrf',
  bm25: 'bm25',
  reranker: '重排',
  scan_heuristic: '扫描',
  none: '无排序'
}

/** 结果条目的标题、小节和摘要。文本块开头的 Markdown 标题作为小节名。 */
export function itemView(item: Item) {
  const title = (item.title || item.name || item.path || '结果').replace(/^#+\s*/, '')
  const raw = (item.text ?? '').replace(/\r\n/g, '\n').trim()
  const [first, ...others] = raw.split('\n')
  const heading = first?.match(/^#{1,6}\s+(.+)$/)
  const section = heading && heading[1].trim() !== title ? heading[1].trim() : ''
  const body = (heading ? others.join('\n') : raw)
    .replace(/^#{1,6}\s+/gm, '')
    .replace(/\n{2,}/g, '\n')
    .trim()
  return { title, section, snippet: body }
}
