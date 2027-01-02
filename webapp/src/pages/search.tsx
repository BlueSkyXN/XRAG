import { KeyboardEvent, SyntheticEvent, useEffect, useMemo, useRef, useState } from 'react'
import { BookmarkPlus, ChevronDown, ChevronLeft, ChevronRight, Code2, Filter, X } from 'lucide-react'
import { api, ApiError, Item, KBDiscovery, QueryResponse } from '../lib/api'
import { errorText, useData, useFeedback, useRun } from '../lib/feedback'
import { invocation } from '../lib/invocation'
import { useMediaQuery } from '../lib/media'
import { navigate, useLocation } from '../lib/router'
import { useSession } from '../lib/session'
import { cn, describeRef, lineRange, tail } from '../lib/utils'
import { Badge, Kbd, RouteTag } from '../components/badge'
import { Button } from '../components/button'
import { Chip, Segmented } from '../components/chip'
import { CodeBlock, JsonBlock } from '../components/code'
import { Dialog, DialogContent, DialogTitle } from '../components/dialog'
import { Condition, describeFilter, FilterDialog, GroupOptions, rangeFilter, toFilter } from '../features/search-options'
import { AggregateSummary, GroupRow } from '../features/group-results'
import { Field, Input, Select } from '../components/input'
import { Marked, queryTerms } from '../components/marked'
import { Menu, MenuContent, MenuItem, MenuLabel, MenuTrigger } from '../components/menu'
import { Page } from '../components/page'
import { Empty, ErrorLine, Loading, Panel, PanelHeader } from '../components/panel'
import { Pipeline } from '../components/pipeline'
import { Tabs, TabsContent, TabsList, TabsTrigger } from '../components/tabs'
import { FeedbackDialog } from '../features/feedback-dialog'
import { EmptyKb } from '../features/empty-kb'
import { Reader, ReaderSheet, ReadTarget } from '../features/reader'
import { canCiteSummary, Completeness, emptyResultCopy, isCandidateHandle, itemRoutes, itemView, pipelineStages, rankingLabels, resultHeading, savedScopeLabel, summaryCiteLabel, totalDuration, translateNote } from '../features/result-meta'

type SearchAction = '+ask' | 'search.keyword' | 'search.semantic' | 'files.grep' | 'search.external' | 'search.notes' | 'data.aggregate'

const actionLabels: Record<SearchAction, { label: string; hint: string }> = {
  '+ask': { label: '组合检索', hint: '组合关键词、语义与关系结果' },
  'search.keyword': { label: '关键词', hint: '按编号或关键词查找，可统计文件数' },
  'search.semantic': { label: '语义', hint: '按语义相似度返回候选结果' },
  'files.grep': { label: '原文正则', hint: '在已发布原文里逐行匹配正则' },
  'search.notes': { label: '笔记检索', hint: '查别名、标签、小节、块 ID 和反向链接' },
  'data.aggregate': { label: '字段统计', hint: '按文件属性分组、去重并抽查原文' },
  'search.external': { label: '外部服务', hint: '只查询本库已登记的外部服务' }
}

type Submitted = { action: SearchAction; body: Record<string, unknown>; text: string }

const examples = ['E203', '日志丢失', '组件B', '分页样本记录']
const serviceNames: Record<string, string> = { xrag: 'XRAG', weknora: 'WeKnora', graphrag: 'GraphRAG' }

function ResultRow({
  item,
  index,
  action,
  terms,
  active,
  onSelect,
  onFocus,
  onFeedback,
  onCite,
  cited,
  canWrite
}: {
  item: Item
  index: number
  action: string
  terms: string[]
  active: boolean
  onSelect: () => void
  onFocus: () => void
  onFeedback: () => void
  onCite: () => void
  cited: boolean
  canWrite: boolean
}) {
  const view = itemView(item)
  const routes = itemRoutes(item, action)
  const lines = lineRange(item.line_start, item.line_end)
  return (
    <li className={cn('border-b transition-colors hover:bg-hover', active && 'bg-raised shadow-[inset_2px_0_0_var(--color-fg)] hover:bg-raised')}>
      <button
        type="button"
        tabIndex={active ? 0 : -1}
        data-row={index}
        aria-current={active ? 'true' : undefined}
        onClick={onSelect}
        onFocus={onFocus}
        className="grid w-full cursor-pointer grid-cols-[1.75rem_minmax(0,1fr)_auto] gap-x-2.5 gap-y-1 px-3.5 py-3 text-left focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus"
      >
        <span className="row-span-3 pt-px text-right font-mono text-xs leading-6 text-faint tabular-nums">{index + 1}</span>
        <span className="min-w-0 truncate leading-6">
          <b className="font-semibold">{view.title}</b>
          {view.section && (
            <>
              <span className="mx-1.5 text-faint">›</span>
              <span className="text-dim">{view.section}</span>
            </>
          )}
        </span>
        <span className="text-right font-mono text-xs leading-6 text-faint tabular-nums">
          {action !== 'search.notes' && item.score !== undefined && item.score !== 0 && `${rankingLabels[item.ranking ?? ''] ?? item.ranking ?? ''} ${item.score.toFixed(4)}`}
        </span>
        <span className="col-span-2 flex min-w-0 flex-wrap items-center gap-x-2.5 gap-y-1 font-mono text-xs text-dim">
          <span className="min-w-0 truncate">
            {item.path}
            {lines && `:${lines}`}
          </span>
          {routes.map(route => (
            <RouteTag key={route} route={route} />
          ))}
          {item.external?.provider && <span className="max-w-48 truncate">{item.external.provider}</span>}
          {item.kind === 'external' && (item.fields?.evidence_kind === 'generated' || (item.external?.kind === 'weknora' && item.fields?.chunk_type === 'summary')) && <Badge tone="warn">模型综述</Badge>}
          {item.kind === 'external' && item.fields?.evidence_kind === 'text_unit' && <Badge>候选原文</Badge>}
          {item.external?.kind === 'weknora' && typeof item.fields?.chunk_type === 'string' && item.fields.chunk_type !== 'summary' && (
            <Badge>{item.fields.chunk_type === 'text' ? '文本分块' : item.fields.chunk_type}</Badge>
          )}
          {item.kind !== 'chunk' && item.kind !== 'external' && <Badge>{item.kind === 'file' ? '文件' : item.kind}</Badge>}
        </span>
        {view.snippet && (
          <p className="col-span-2 line-clamp-2 text-[13px] leading-relaxed text-fg-soft">
            <Marked text={view.snippet} terms={terms} />
          </p>
        )}
      </button>
      {active && canWrite && (
        <div className="flex flex-wrap gap-1.5 pb-3 pl-[3.25rem] pr-3.5">
          <Button size="sm" variant="outline" onClick={onFeedback}>
            <Kbd>F</Kbd>
            反馈这条结果
          </Button>
          <Button size="sm" variant="outline" disabled={cited} onClick={onCite}>
            <Kbd>D</Kbd>
            {cited ? '已加入草稿依据' : '用作草稿依据'}
          </Button>
        </div>
      )}
    </li>
  )
}

export default function SearchPage() {
  const { kb } = useSession()
  const [text, setText] = useState(() => new URLSearchParams(window.location.search).get('q') ?? '')
  // 保留问题以便同题对照，切换库后不沿用外部联查选择和迟到的旧响应。
  return <SearchWorkspace key={kb} text={text} setText={setText} />
}

function SearchWorkspace({ text, setText }: { text: string; setText: (value: string) => void }) {
  const session = useSession()
  const { kb, caps, actions, scope, setScope, may, profile, addCite, cites } = session
  const location = useLocation()
  const run = useRun()
  const { toast } = useFeedback()
  const desktop = useMediaQuery('(min-width: 1024px)')

  const initialAction = (location.search.get('action') as SearchAction) || '+ask'
  const [action, setAction] = useState<SearchAction>(Object.hasOwn(actionLabels, initialAction) ? initialAction : '+ask')
  const [graph, setGraph] = useState(false)
  const [rerank, setRerank] = useState(false)
  const [includeExternal, setIncludeExternal] = useState(false)
  const [provider, setProvider] = useState('')
  const [countFiles, setCountFiles] = useState(false)
  const [grepUnit, setGrepUnit] = useState<'matches' | 'lines' | 'files'>('matches')
  const [trace, setTrace] = useState(true)
  const [limit, setLimit] = useState(10)
  const [tag, setTag] = useState('')
  const [linkedTo, setLinkedTo] = useState('')
  const [groups, setGroups] = useState<string[]>([])
  const [distinct, setDistinct] = useState('')
  const [filters, setFilters] = useState<Condition[]>([])
  const [filterOpen, setFilterOpen] = useState(false)

  const [pages, setPages] = useState<QueryResponse[]>([])
  const [submitted, setSubmitted] = useState<Submitted | null>(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [paging, setPaging] = useState(false)
  const [selected, setSelected] = useState(0)
  const [support, setSupport] = useState(0)
  const [tab, setTab] = useState('read')
  const [sheetOpen, setSheetOpen] = useState(false)
  const [inspectOpen, setInspectOpen] = useState(false)
  const [feedbackItem, setFeedbackItem] = useState<Item | null>(null)
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLOListElement>(null)

  const discover = useData(() => api.discover(kb), [kb])
  const fields: string[] = discover.data?.data?.fields ?? []
  const catalog: KBDiscovery | undefined = discover.data?.data?.by_kb?.[kb]
  const providers = catalog?.external_providers ?? []
  const targets = provider ? providers.filter(p => p.id === provider) : providers

  const response = pages[pages.length - 1]
  const offset = pages.slice(0, -1).reduce((n, p) => n + p.returned, 0)
  const items = response?.items ?? []
  const current = items[selected]
  const terms = useMemo(() => (submitted && submitted.action !== 'files.grep' && submitted.action !== 'data.aggregate' ? queryTerms(submitted.text) : []), [submitted])
  const spec = actions.find(a => a.action === action)
  const submittedSpec = submitted ? actions.find(a => a.action === submitted.action) : undefined

  useEffect(() => {
    const a = location.search.get('action') as SearchAction | null
    if (a && Object.hasOwn(actionLabels, a)) setAction(a)
  }, [location.search])

  useEffect(() => {
    function onKey(event: globalThis.KeyboardEvent) {
      const target = event.target as HTMLElement | null
      // 输入法组词时的 '/' 是待上屏内容，不能抢走
      if (event.key !== '/' || event.metaKey || event.ctrlKey || event.altKey || event.isComposing) return
      if (target && (['INPUT', 'TEXTAREA', 'SELECT'].includes(target.tagName) || target.isContentEditable)) return
      event.preventDefault()
      inputRef.current?.focus()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])

  const aggregate = action === 'data.aggregate'
  const noteSearch = action === 'search.notes'
  const canSubmit = (q: string) => aggregate || Boolean(q.trim() || (noteSearch && (tag.trim() || linkedTo.trim())))
  const externalConfigured = discover.data?.data?.external ?? caps.external
  const queriesExternal = action === 'search.external' || (action === '+ask' && includeExternal)
  const allowsRange = (a: SearchAction) => a !== 'search.semantic' && a !== 'search.external'
  const unavailable = (a: SearchAction) => {
    if (!actions.some(s => s.action === a)) return '当前服务不支持此动作'
    if (a === 'search.semantic' && !caps.embedding) return '未配置向量模型'
    if (!allowsRange(a) && filters.some(f => rangeFilter(f.op))) return '此动作不支持区间，请先修改字段筛选'
    if (a === 'search.external' || (a === '+ask' && includeExternal)) {
      if (!externalConfigured) return '未登记外部检索服务'
      if (discover.loading || discover.error) return '请先确认外部服务配置'
      if (provider && !targets.length) return '当前服务不可用，请重新选择'
      if (targets.length > 32) return '外部服务超过 32 个，请指定要查询的服务'
      if (scope) return '外部服务无法使用本库范围，请先清除范围或只查本库'
      if (filters.length && targets.some(p => p.kind !== 'xrag')) return '所选服务不支持字段筛选，请清除筛选或更换服务'
    }
    return undefined
  }

  function buildBody(q: string): Record<string, unknown> {
    const body: Record<string, unknown> = { kbs: [kb] }
    if (aggregate) {
      if (groups.length) body.group_by = groups
      if (distinct) body.distinct_by = distinct
    } else if (noteSearch) {
      if (q.trim()) body.q = q.trim()
      if (tag.trim()) body.tag = tag.trim()
      if (linkedTo.trim()) body.linked_to = linkedTo.trim()
    } else {
      body[action === 'files.grep' ? 'pattern' : 'q'] = q
    }
    body.limit = limit
    if (trace) body.trace = true
    if (scope) body.within = scope.handle
    if (action === 'search.keyword' && countFiles) body.count_by = 'files'
    if (action === 'files.grep' && grepUnit !== 'matches') body.grep_unit = grepUnit
    if (action === '+ask' && graph) body.graph = true
    if (action === '+ask' && includeExternal) body.external = true
    if (queriesExternal && targets.length) body.external_providers = targets.map(p => p.id)
    if (action === '+ask' && rerank) body.rerank = true
    if (filters.length) body.filters = filters.map(toFilter)
    return body
  }

  const preview = spec ? invocation(spec, buildBody(text || (noteSearch ? '' : '…')), profile).cli : ''

  async function search(q = text) {
    if (!canSubmit(q) || !spec || busy || paging || unavailable(action)) return
    const body = buildBody(q)
    setBusy(true)
    setError('')
    try {
      const r = await api.query(spec.path, body)
      setPages([r])
      let label = q
      if (aggregate) label = groups.length ? groups.join('、') : '文件合计'
      if (noteSearch) label = [q, tag.trim() && '#' + tag.trim().replace(/^#/, ''), linkedTo.trim()].filter(Boolean).join(' ')
      setSubmitted({ action, body, text: label })
      setSelected(0)
      setSupport(0)
      setTab('read')
    } catch (err) {
      setPages([])
      setSubmitted(null)
      // 会话过期交给 run 处理（回到登录页）；其他错误留在检索框下方，便于对照修改查询
      if (err instanceof ApiError && err.status === 401) await run(() => Promise.reject(err))
      else if (aggregate && err instanceof ApiError && err.code === 'FILTER_UNSUPPORTED' && err.message.includes('nonempty scalar')) {
        setError('每个匹配文件都需要有值，且分组或去重字段不能是列表。请筛选文件或选择其他字段。')
      } else setError(errorText(err))
    } finally {
      setBusy(false)
    }
  }

  function submit(event: SyntheticEvent) {
    event.preventDefault()
    void search()
  }

  async function nextPage() {
    if (!response?.result_id || !response.next_cursor || busy || paging) return
    setPaging(true)
    const r = await run(() => api.page(kb, response.result_id!, response.next_cursor!, limit))
    setPaging(false)
    if (r) {
      setPages(p => [...p, r])
      setSelected(0)
      setSupport(0)
    }
  }

  function focusRow(index: number) {
    setSelected(index)
    setSupport(0)
  }

  function select(index: number, refIndex = 0) {
    setSelected(index)
    setSupport(refIndex)
    if (items[index]?.kind === 'group') setTab('read')
    if (!desktop) setSheetOpen(true)
  }

  function citeRefFor(item: Item) {
    return submitted?.action === 'search.notes' ? item.support_refs?.[0] ?? item.ref : item.ref
  }

  function cite(item: Item) {
    const ref = citeRefFor(item)
    if (!ref || item.kind === 'external' || item.kind === 'group') return
    const v = itemView(item)
    addCite({ ref, kb, label: `${item.path ?? v.title}${item.line_start ? `:${lineRange(item.line_start, item.line_end)}` : ''}` })
  }

  function onListKey(event: KeyboardEvent<HTMLOListElement>) {
    if (event.metaKey || event.ctrlKey || event.altKey) return
    const move = event.key === 'ArrowDown' ? 1 : event.key === 'ArrowUp' ? -1 : 0
    if (move) {
      event.preventDefault()
      const next = Math.min(items.length - 1, Math.max(0, selected + move))
      setSelected(next)
      setSupport(0)
      listRef.current?.querySelector<HTMLElement>(`[data-row="${offset + next}"]`)?.focus()
    } else if (current?.kind === 'group') {
      return
    } else if ((event.key === 'f' || event.key === 'F') && current?.ref && current.kind !== 'external' && may('contributor')) {
      setFeedbackItem(current)
    } else if ((event.key === 'd' || event.key === 'D') && current?.ref && may('contributor')) {
      cite(current)
    }
  }

  const calls = submitted && submittedSpec ? invocation(submittedSpec, submitted.body, profile) : null
  let readTarget: ReadTarget | null = null
  if (current?.kind === 'group') {
    // 组的 ref 只能回读结构化统计，抽查原文必须使用本组的样本引用。
    const ref = current.support_refs?.[support]
    if (ref) readTarget = { ref, kb, path: describeRef(ref)?.path, title: `第 ${offset + selected + 1} 组 · 原文 ${support + 1}`, chunkOnly: Boolean(submitted?.body.within) }
  } else if (current?.ref) {
    const view = itemView(current)
    const noteRef = submitted?.action === 'search.notes' ? current.support_refs?.[0] : undefined
    readTarget = {
      ref: noteRef ?? current.ref,
      kb,
      path: current.path,
      title: view.title + (view.section ? ` › ${view.section}` : ''),
      lineStart: current.line_start,
      lineEnd: current.line_end,
      external: current.kind === 'external',
      chunkOnly: current.external?.kind === 'weknora' || current.external?.kind === 'graphrag' ||
        (submitted?.action === 'search.notes' && Boolean(submitted.body.within) && !noteRef),
      generated: current.kind === 'external' && (current.fields?.evidence_kind === 'generated' || (current.external?.kind === 'weknora' && current.fields?.chunk_type === 'summary'))
    }
  }
  const disc = discover.data?.data
  const emptyKb = disc?.documents === 0 && !scope
  const disabledReason = unavailable(action)
  const emptyLibrary = (
    <EmptyKb kb={kb} external={externalConfigured} onSelectExternal={queriesExternal || scope ? undefined : () => {
      setAction('search.external')
      inputRef.current?.focus()
    }} />
  )
  const emptyCopy = response ? emptyResultCopy(response, Boolean(submitted?.body.within), Boolean(submitted?.body.filters)) : null
  const notes = response?.notes.map(translateNote).filter((note): note is string => note !== null) ?? []
  const candidateHandle = response ? isCandidateHandle(response) : false
  const cachedMembers = typeof response?.strategy?.cached_members === 'number' ? response.strategy.cached_members : null

  const summaryCited = Boolean(response?.summary_ref && cites.some(c => c.ref === response.summary_ref))

  return (
    <Page>
      <h1 className="sr-only">检索</h1>
      {/* 命令卡 */}
      <form onSubmit={submit} className="rounded-[10px] border border-line-strong bg-panel transition-shadow focus-within:border-focus focus-within:ring-2 focus-within:ring-focus/20" aria-label="检索">
        <div className="flex min-h-[52px] items-center gap-2.5 px-3.5 font-mono text-[15px]">
          <span aria-hidden="true" className="text-faint">
            ❯
          </span>
          <span className="hidden text-dim sm:inline">xrag</span>
          <Menu>
            <MenuTrigger asChild>
              <button type="button" className="inline-flex shrink-0 items-center gap-1 rounded-md border border-line-strong bg-raised px-2 py-0.5 font-semibold text-fg hover:bg-hover" aria-label="切换检索动作">
                <span className="hidden sm:inline">{spec?.cli ?? action}</span>
                <span className="sm:hidden">{actionLabels[action].label}</span>
                <ChevronDown className="h-3 w-3 text-faint" />
              </button>
            </MenuTrigger>
            <MenuContent align="start" className="max-h-[var(--radix-dropdown-menu-content-available-height)] w-[min(25rem,calc(100vw-1.5rem))] overflow-y-auto">
              <MenuLabel>检索动作</MenuLabel>
              {(Object.keys(actionLabels) as SearchAction[]).map(a => {
                const s = actions.find(x => x.action === a)
                const off = unavailable(a)
                const hint = a === 'files.grep' && grepUnit === 'matches' ? '逐处匹配已发布原文，可跨行' : actionLabels[a].hint
                return (
                  <MenuItem key={a} disabled={Boolean(off)} onSelect={() => setAction(a)} className="h-auto items-start py-1.5">
                    <span className="w-32 shrink-0 font-mono text-[12.5px]">{s?.cli ?? a}</span>
                    <span className="text-xs leading-relaxed text-dim">
                      {actionLabels[a].label} · {off ?? hint}
                    </span>
                  </MenuItem>
                )
              })}
            </MenuContent>
          </Menu>
          {aggregate ? (
            <span className="min-w-0 flex-1 truncate font-sans text-[13px] text-dim">{scope ? '仅统计已选范围' : '统计已发布文件'}</span>
          ) : (
            <input
              ref={inputRef}
              value={text}
              onChange={e => setText(e.target.value)}
              placeholder={action === 'files.grep' ? '正则，例如 E20[0-9]' : noteSearch ? '标题、别名、文件名、小节或 ^块ID' : '编号、术语或问题'}
              aria-label={action === 'files.grep' ? '正则表达式' : '查询'}
              autoComplete="off"
              spellCheck={false}
              className="min-w-0 flex-1 bg-transparent text-fg outline-none placeholder:text-faint"
            />
          )}
          <Button type="submit" variant="primary" size="lg" aria-label={aggregate ? '统计' : '检索'} disabled={busy || paging || !canSubmit(text) || Boolean(disabledReason)}>
            {busy ? (aggregate ? '统计中…' : '检索中…') : (aggregate ? '统计' : '检索')}
            {!busy && <Kbd className="border-bg/20 bg-bg/10 text-bg/70">↵</Kbd>}
          </Button>
        </div>

        {noteSearch && (
          <div className="grid gap-2 border-t px-3.5 py-2.5 sm:grid-cols-2">
            <Field label="标签">
              <Input aria-label="标签" value={tag} onChange={e => setTag(e.target.value)} placeholder="例如 项目/设计" />
            </Field>
            <Field label="反向链接 · 哪些笔记指向此处">
              <Input aria-label="链接目标" value={linkedTo} onChange={e => setLinkedTo(e.target.value)} placeholder="笔记名、路径或 目标#小节" />
            </Field>
            <p className="text-xs text-dim sm:col-span-2">查询词、标签和链接目标至少填一项，填写的条件需同时满足。</p>
          </div>
        )}
        {aggregate && <GroupOptions fields={fields} groups={groups} setGroups={setGroups} distinct={distinct} setDistinct={setDistinct} />}

        <div className="flex flex-wrap items-center gap-1.5 border-t px-3.5 py-2">
          <span className="mr-0.5 text-xs text-faint">选项</span>
          {action === 'search.keyword' && (
            <Chip pressed={countFiles} onClick={() => setCountFiles(v => !v)} title="同一文件只计一次，列表保留各处命中的原文">
              <code>--count-by files</code> 统计文件数
            </Chip>
          )}
          {action === 'files.grep' && (
            <Segmented
              label="正则结果单位"
              value={grepUnit}
              onChange={setGrepUnit}
              options={[
                { value: 'matches', label: '每处匹配', title: '列出每次匹配的原文，可跨行' },
                { value: 'lines', label: '命中行', title: '逐行查找，同一行只显示一次' },
                { value: 'files', label: '命中文件', title: '逐行查找，每份文件只显示首个命中行' }
              ]}
            />
          )}
          {action === '+ask' && (
            <Chip pressed={graph} onClick={() => setGraph(v => !v)} title="把显式关系涉及的文本块作为补充候选">
              <code>--graph</code> 图关系补充
            </Chip>
          )}
          {action === '+ask' && (
            <Chip pressed={rerank} disabled={!caps.rerank} onClick={() => setRerank(v => !v)} title={caps.rerank ? undefined : '未配置重排模型'}>
              <code>--rerank</code> 重排
            </Chip>
          )}
          <Chip pressed={trace} onClick={() => setTrace(v => !v)}>
            <code>--trace</code> 执行过程
          </Chip>
          <Chip
            onClick={() => setLimit(l => (l === 10 ? 20 : l === 20 ? 5 : 10))}
            aria-label={`每页 ${limit} 条，点击切换 5、10、20`}
            title="每页条数，点击切换 5 / 10 / 20"
          >
            <code>--limit</code> {limit}
          </Chip>
          {action === '+ask' && (externalConfigured || includeExternal) && (
            <Chip pressed={includeExternal} disabled={Boolean(scope) && !includeExternal} onClick={() => setIncludeExternal(v => !v)} title={scope ? '外部服务无法使用本库范围' : '同时向已登记的外部服务发送问题'}>
              同时查外部
            </Chip>
          )}
          {queriesExternal && providers.length > 1 && (
            <Select aria-label="选择外部服务" className="h-[26px] w-auto max-w-full text-xs" value={provider} onChange={e => setProvider(e.target.value)}>
              <option value="">全部已登记服务（{providers.length}）</option>
              {providers.map(p => <option key={p.id} value={p.id}>{serviceNames[p.kind] ?? p.kind} · {p.id}</option>)}
            </Select>
          )}
          {(action !== 'search.external' || filters.length > 0) && (
            <Chip pressed={filters.length > 0} onClick={() => setFilterOpen(true)} className="max-w-full" title={filters.map(describeFilter).join('，')}>
              <Filter className="h-3 w-3 shrink-0" />
              <span className="truncate">字段{filters.length ? ' ' + filters.map(describeFilter).join('，') : ''}</span>
            </Chip>
          )}
          {scope && (
            <span className="inline-flex h-[26px] max-w-full items-center gap-1.5 rounded-md border border-line-strong bg-raised pl-2.5 pr-1 text-[12.5px] text-fg" title={scope.label}>
              <code className="text-[12px]">--within</code>
              <span className="font-mono text-[12px]">{tail(scope.handle, 10)}</span>
              <span className="max-w-[220px] truncate text-dim">{scope.label}</span>
              <button type="button" className="rounded p-0.5 text-faint hover:bg-hover hover:text-fg" onClick={() => setScope(null)} aria-label="清除范围">
                <X className="h-3.5 w-3.5" />
              </button>
            </span>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t px-3.5 py-1.5 text-xs text-faint">
          {disabledReason ? <span className="text-warn">{disabledReason}</span> : queriesExternal && (
            <span className="break-all text-dim">提交后将问题{filters.length ? '及筛选条件' : ''}发送到 {targets.map(p => p.id).join('、') || '已登记的外部服务'}</span>
          )}
          {scope && (aggregate || noteSearch) && <span className="text-warn">仅查当前范围，清除范围后可查所选知识库。</span>}
          {action !== 'search.external' && (disc ? (
            <>
              <span>
                <b className="font-medium text-dim">{kb}</b> {scope ? '库内共 ' : ''}{disc.documents} 个文件 · {disc.chunks} 块
              </span>
              {!aggregate && disc.fields?.length > 0 && (
                <span className="max-w-full truncate">
                  字段 <b className="font-medium text-dim">{disc.fields.join(' · ')}</b>
                </span>
              )}
              <span>
                关系 <b className="font-medium text-dim">{disc.relation_types?.length ?? 0} 类</b>
              </span>
              <span className={caps.embedding ? undefined : 'opacity-70'}>语义 {caps.embedding ? <b className="font-medium text-dim">已配置</b> : '未配置向量模型'}</span>
              <span className={caps.rerank ? undefined : 'opacity-70'}>重排 {caps.rerank ? <b className="font-medium text-dim">已配置</b> : '未配置'}</span>
            </>
          ) : (
            <span>{discover.error || '读取知识库能力…'}</span>
          ))}
          <span className="ml-auto hidden max-w-[50%] truncate font-mono lg:inline" title={preview}>
            {preview}
          </span>
        </div>
      </form>

      {filterOpen && <FilterDialog
        allowRange={allowsRange(action)}
        onClose={() => setFilterOpen(false)}
        fields={fields}
        value={filters}
        onApply={f => {
          setFilters(f)
          setFilterOpen(false)
        }}
      />}

      {response?.trace && response.trace.length > 0 && (
        <Pipeline
          label="执行过程"
          stages={pipelineStages(response, Boolean(caps.embedding))}
          total={{ label: '总耗时', value: totalDuration(response) }}
        />
      )}

      <ErrorLine>{error}</ErrorLine>

      <div className="grid gap-3 lg:grid-cols-[minmax(0,1.12fr)_minmax(0,1fr)] lg:items-start">
        <Panel aria-label="结果">
          <PanelHeader
            title={response ? resultHeading(response) : '结果'}
            meta={
              response && (
                <>
                  <span>{submitted ? actionLabels[submitted.action].label : ''}</span>
                  {response.coverage.execution_partial && <Badge tone="warn">部分执行 · 结果不完整</Badge>}
                  {pages.length > 1 && <span>第 {pages.length} 页</span>}
                  {notes.map(note => (
                    <span key={note}>{note}</span>
                  ))}
                </>
              )
            }
            actions={
              response && (
                <>
                  <Button size="sm" variant="ghost" className="lg:hidden" onClick={() => setInspectOpen(true)}>
                    <Code2 />
                    调用 / JSON
                  </Button>
                  {canCiteSummary(response) && may('contributor') && (
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={summaryCited}
                      onClick={() => {
                        addCite({ ref: response.summary_ref!, kb, label: summaryCiteLabel(response, submitted?.text ?? '') })
                        toast('已将统计摘要加入草稿依据', 'ok')
                      }}
                    >
                      <BookmarkPlus />
                      {summaryCited ? '已作依据' : '统计作依据'}
                    </Button>
                  )}
                  {response.handle && submitted?.action !== 'data.aggregate' && (
                    <span
                      className="inline-flex min-h-7 max-w-full flex-wrap items-center gap-x-2 gap-y-1 rounded-md border border-line-strong px-2 py-0.5 text-xs"
                      title={candidateHandle ? '仅保存本次候选集合（有效期 24 小时），后续筛选将限定在这些候选中。' : '保存本次检索范围（有效期 24 小时），可在其中继续筛选。'}
                    >
                      <span>
                        {savedScopeLabel(response)} <code className="text-fg">{tail(response.handle, 10)}</code>
                      </span>
                      <Button
                        size="sm"
                        variant="subtle"
                        className="h-5 px-2"
                        disabled={scope?.handle === response.handle}
                        onClick={() =>
                          setScope({
                            handle: response.handle!,
                            label: `${actionLabels[submitted?.action ?? '+ask'].label}“${submitted?.text ?? ''}”的${candidateHandle ? '候选集合' : '结果'}`
                          })
                        }
                      >
                        {scope?.handle === response.handle ? '正在使用' : '在此范围内继续查'}
                      </Button>
                    </span>
                  )}
                </>
              )
            }
          />
          {submitted?.action === 'data.aggregate' && response && <AggregateSummary response={pages[0]} />}
          {!response && busy && <Loading label={aggregate ? '正在统计…' : '正在检索…'} />}
          {!response && !busy && !error && emptyKb && emptyLibrary}
          {!response && !busy && !emptyKb && (aggregate ? (
            <Empty mark title="按文件统计">
              不选分组时统计匹配的文件总数，最多可按三个字段分组。要统计不同编号的数量，请选择对应的去重字段。
            </Empty>
          ) : noteSearch ? (
            <Empty mark title="查找笔记或反向链接">
              查标题、别名和小节时在上方输入查询词。只填链接目标可以找出引用该笔记的文件。
            </Empty>
          ) : (
            <Empty mark title="从一个编号、术语或问题开始" action={
                kb === 'demo'
                  ? examples.map(x => (
                      <Button
                        key={x}
                        size="sm"
                        onClick={() => {
                          setText(x)
                          void search(x)
                        }}
                      >
                        {x}
                      </Button>
                    ))
                  : undefined
              }
            >
              每条结果带文件路径、行号和版本。按 <Kbd>/</Kbd> 回到检索框，<Kbd>⌘K</Kbd> 查看全部动作。
              <div className="mt-2 flex gap-2">
                {(['search.notes', 'data.aggregate'] as const).map(a => actions.some(s => s.action === a) && (
                  <Button key={a} size="sm" onClick={() => setAction(a)}>{actionLabels[a].label}</Button>
                ))}
              </div>
            </Empty>
          ))}
          {response && items.length === 0 && (emptyKb && !response.coverage.execution_partial && !response.strategy.external && submitted?.action !== 'search.external'
            ? emptyLibrary : <Empty title={emptyCopy?.title ?? '未找到匹配结果'}>{emptyCopy?.detail}</Empty>)}
          {items.length > 0 && (
            <ol ref={listRef} onKeyDown={onListKey} aria-label="结果列表">
              {items.map((item, index) => item.kind === 'group' ? (
                <GroupRow key={index} item={item} index={offset + index} active={index === selected} support={support}
                  distinct={String(submitted?.body.distinct_by ?? '')} onSelect={i => select(index, i)} />
              ) : (
                <ResultRow
                  key={item.ref ?? `${item.path}-${index}`}
                  item={item}
                  index={offset + index}
                  action={submitted?.action ?? action}
                  terms={terms}
                  active={index === selected}
                  onSelect={() => select(index)}
                  onFocus={() => focusRow(index)}
                  onFeedback={() => setFeedbackItem(item)}
                  onCite={() => cite(item)}
                  cited={Boolean(citeRefFor(item) && cites.some(c => c.ref === citeRefFor(item)))}
                  canWrite={may('contributor') && Boolean(item.ref) && item.kind !== 'external'}
                />
              ))}
            </ol>
          )}
          {response && (pages.length > 1 || response.next_cursor || !response.cache_complete) && (
            <div className="flex flex-wrap items-center gap-2 border-b px-3.5 py-2 text-xs text-faint">
              <Button size="sm" variant="ghost" disabled={pages.length < 2 || busy || paging} onClick={() => (setPages(p => p.slice(0, -1)), setSelected(0), setSupport(0))}>
                <ChevronLeft />
                上一页
              </Button>
              <Button size="sm" variant="ghost" disabled={!response.next_cursor || busy || paging} onClick={() => void nextPage()}>
                {paging ? '加载中…' : '下一页'}
                <ChevronRight />
              </Button>
              {items.length > 0 && (
                <span>
                  第 {pages.length} 页 · 显示第 {offset + 1}–{offset + items.length} 条
                </span>
              )}
              {!response.cache_complete && cachedMembers != null && (
                <span className="ml-auto text-warn">仅缓存前 {cachedMembers} 条成员</span>
              )}
            </div>
          )}
          {response && <Completeness response={response} className="px-3.5 py-2.5" />}
        </Panel>

        <Panel aria-label="检查器" className="hidden lg:sticky lg:top-4 lg:flex lg:max-h-[calc(100dvh-7rem)]">
          <Tabs value={tab} onValueChange={setTab} className="flex min-h-0 flex-1 flex-col">
            <TabsList>
              <TabsTrigger value="read">{readTarget?.generated ? '模型综述' : '原文'}</TabsTrigger>
              <TabsTrigger value="call">调用</TabsTrigger>
              <TabsTrigger value="json">响应 JSON</TabsTrigger>
              {response && <span className="ml-auto self-center pr-2 font-mono text-xs text-faint">{tail(response.query_id, 12)}</span>}
            </TabsList>
            <TabsContent value="read" className="flex min-h-0 flex-1 flex-col">
              {desktop && readTarget ? (
                <Reader key={readTarget.ref} target={readTarget} terms={terms} className="min-h-[360px] flex-1" />
              ) : (
                <Empty title={response && items.length === 0 ? '没有可显示的原文' : '选择结果查看原文'} />
              )}
            </TabsContent>
            <TabsContent value="call" className="min-h-0 flex-1 space-y-2.5 overflow-y-auto p-3">
              {calls ? (
                <>
                  <CodeBlock label="CLI" meta={`xrag Client · profile ${profile}`} code={calls.cli} />
                  <CodeBlock label="HTTP" meta={submittedSpec?.path} code={calls.http} />
                  <CodeBlock label="MCP" meta={`tools/call · ${submittedSpec?.tool} · ${submittedSpec?.group} 工具组`} code={calls.mcp} />
                  <p className="text-xs text-faint">
                    profile 名称可在
                    <button type="button" className="mx-1 text-dim underline underline-offset-2 hover:text-fg" onClick={() => navigate('/access')}>
                      接入
                    </button>
                    页修改。调用时请设置 <code>XRAG_KEY</code> 环境变量。
                  </p>
                </>
              ) : (
                <Empty mark={false} title="检索之后显示等价调用" />
              )}
            </TabsContent>
            <TabsContent value="json" className="min-h-0 flex-1 overflow-y-auto p-3">
              {response ? <JsonBlock value={response} open summary="完整响应" /> : <Empty mark={false} title="检索之后显示完整响应" />}
            </TabsContent>
          </Tabs>
        </Panel>
      </div>

      {!desktop && <ReaderSheet target={sheetOpen ? readTarget : null} onClose={() => setSheetOpen(false)} terms={terms} />}
      {!desktop && (
        <Dialog open={inspectOpen && Boolean(response)} onOpenChange={setInspectOpen}>
          <DialogContent side="sheet">
            <DialogTitle>调用与响应</DialogTitle>
            <Tabs defaultValue="call" className="flex min-h-0 flex-1 flex-col">
              <TabsList>
                <TabsTrigger value="call">调用</TabsTrigger>
                <TabsTrigger value="json">响应 JSON</TabsTrigger>
                {response && <span className="ml-auto self-center pr-2 font-mono text-xs text-faint">{tail(response.query_id, 12)}</span>}
              </TabsList>
              <TabsContent value="call" className="min-h-0 flex-1 space-y-2.5 overflow-y-auto p-3">
                {calls && (
                  <>
                    <CodeBlock label="CLI" meta={`xrag Client · profile ${profile}`} code={calls.cli} />
                    <CodeBlock label="HTTP" meta={submittedSpec?.path} code={calls.http} />
                    <CodeBlock label="MCP" meta={`tools/call · ${submittedSpec?.tool} · ${submittedSpec?.group} 工具组`} code={calls.mcp} />
                  </>
                )}
              </TabsContent>
              <TabsContent value="json" className="min-h-0 flex-1 overflow-y-auto p-3">
                {response && <JsonBlock value={response} open summary="完整响应" />}
              </TabsContent>
            </Tabs>
          </DialogContent>
        </Dialog>
      )}
      <FeedbackDialog
        open={Boolean(feedbackItem)}
        onOpenChange={open => !open && setFeedbackItem(null)}
        target={feedbackItem?.ref ? { kb, ref: feedbackItem.ref, label: `${feedbackItem.path ?? ''}${feedbackItem.line_start ? `:${lineRange(feedbackItem.line_start, feedbackItem.line_end)}` : ''}` } : null}
      />
    </Page>
  )
}
