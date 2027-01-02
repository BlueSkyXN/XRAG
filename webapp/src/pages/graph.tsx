import { SyntheticEvent, useEffect, useMemo, useRef, useState } from 'react'
import { X } from 'lucide-react'
import { api, ApiError, Item, QueryResponse, ReadBatch, SourceRead } from '../lib/api'
import { errorText, useRun } from '../lib/feedback'
import { invocation } from '../lib/invocation'
import { useLocation } from '../lib/router'
import { useSession } from '../lib/session'
import { lineRange, tail } from '../lib/utils'
import { Badge } from '../components/badge'
import { Button } from '../components/button'
import { Chip, Segmented } from '../components/chip'
import { CodeBlock } from '../components/code'
import { Field, Input, Select } from '../components/input'
import { Page, PageHeader } from '../components/page'
import { Empty, ErrorLine, Loading, Note, Panel, PanelBody, PanelHeader } from '../components/panel'
import { Pipeline } from '../components/pipeline'
import { GraphDiagram, GraphEdge } from '../features/graph-diagram'
import { ReaderSheet, ReadTarget } from '../features/reader'
import { Completeness, itemView, pipelineStages, savedScopeLabel, totalDuration } from '../features/result-meta'

type GraphAction = 'graph.neighbors' | 'graph.path' | 'graph.entity' | 'graph.chunks' | '+context'

const actionInfo: Record<GraphAction, string> = {
  'graph.neighbors': '邻居',
  'graph.path': '路径',
  'graph.entity': '实体',
  'graph.chunks': '出处块',
  '+context': '上下文'
}

const originLabels: Record<string, string> = { explicit: '显式标注', llm: '模型抽取', plugin: '抽取插件' }

type GraphReadTarget = ReadTarget & { quote?: string }

function EvidencePreview({ entry, quote, open }: { entry?: SourceRead; quote?: string; open: (target: GraphReadTarget) => void }) {
  const data = entry?.data
  if (!data) {
    const reason = entry?.error?.code ?? (entry?.status === 'budget_exhausted' ? '本页字符预算已用完' : '本页未附这条原文')
    return <span className="w-full text-xs text-dim">{reason}，可单独读取出处。</span>
  }
  // 同一块可以支撑多条关系。只展示在回读版本中能逐字匹配的摘录。
  const matched = quote && data.text.includes(quote)
  return (
    <button
      type="button"
      className="w-full rounded-md border-l-2 border-line-strong bg-raised px-3 py-2 text-left hover:bg-hover"
      onClick={() => open({ ref: data.ref, kb: data.kb, path: data.path, quote })}
    >
      <span className="block break-all text-xs text-dim">
        查看原文 · {data.path}
        {data.freshness === 'historical' ? ' · 历史版本' : ''}
        {entry.status === 'truncated' ? ' · 部分内容' : ''}
      </span>
      <span className="mt-1 line-clamp-3 whitespace-pre-wrap break-words text-fg-soft">
        {matched ? quote : quote ? '已读取的片段未包含这条关系的摘录，点击核对原文。' : data.text}
      </span>
    </button>
  )
}

function edgesOf(items: Item[]): GraphEdge[] {
  const out: GraphEdge[] = []
  const seen = new Set<string>()
  for (const item of items) {
    const list = item.edges?.length ? item.edges : item.from && item.to ? [{ from: item.from, to: item.to, relation: item.relation ?? '' }] : []
    for (const e of list) {
      const key = `${e.from}|${e.relation}|${e.to}`
      if (!seen.has(key)) {
        seen.add(key)
        out.push({ from: e.from, to: e.to, relation: e.relation })
      }
    }
  }
  return out
}

export default function GraphPage() {
  const { kb, scope, setScope, actions, profile, system, caps } = useSession()
  const location = useLocation()
  const run = useRun()
  const initial = location.search.get('action') as GraphAction | null
  const [action, setAction] = useState<GraphAction>(initial && initial in actionInfo ? initial : 'graph.neighbors')
  const [name, setName] = useState(kb === 'demo' ? '设备A' : '')
  const [to, setTo] = useState(kb === 'demo' ? '日志事件' : '')
  const [direction, setDirection] = useState('out')
  const [hops, setHops] = useState(2)
  const [includeEvidence, setIncludeEvidence] = useState(false)
  const [response, setResponse] = useState<QueryResponse<{ evidence?: ReadBatch }> | null>(null)
  const [body, setBody] = useState<Record<string, unknown> | null>(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [reading, setReading] = useState<GraphReadTarget | null>(null)
  const reqSeq = useRef(0)

  useEffect(() => {
    if (initial && initial in actionInfo) setAction(initial)
  }, [initial])
  useEffect(() => {
    reqSeq.current += 1
    setResponse(null)
    setBody(null)
    setError('')
    setBusy(false)
    setName(kb === 'demo' ? '设备A' : '')
    setTo(kb === 'demo' ? '日志事件' : '')
  }, [kb])

  const spec = actions.find(a => a.action === action)
  const safeHops = Math.min(5, Math.max(1, Number.isFinite(hops) && hops >= 1 ? Math.floor(hops) : 1))

  function queryBody() {
    const b: Record<string, unknown> = { kbs: [kb], limit: 20, trace: true }
    if (action === 'graph.path') {
      b.from_id = name || '起点'
      b.to_id = to || '终点'
      b.direction = direction
      b.max_hops = safeHops
    } else {
      b.name = name || '实体'
      if (action === 'graph.neighbors') {
        b.direction = direction
        b.hops = safeHops
      }
    }
    if (scope) b.within = scope.handle
    if (includeEvidence && (action === 'graph.neighbors' || action === 'graph.path')) b.include_evidence = true
    return b
  }

  async function submit(event: SyntheticEvent) {
    event.preventDefault()
    if (!spec || !name.trim() || (action === 'graph.path' && !to.trim())) return
    const b = queryBody()
    const seq = ++reqSeq.current
    setBusy(true)
    setError('')
    try {
      const next = await api.query<{ evidence?: ReadBatch }>(spec.path, b)
      if (seq !== reqSeq.current) return
      setResponse(next)
      setBody(b)
    } catch (err) {
      if (seq !== reqSeq.current) return
      setResponse(null)
      if (err instanceof ApiError && err.status === 401) await run(() => Promise.reject(err))
      else setError(errorText(err))
    } finally {
      if (seq === reqSeq.current) setBusy(false)
    }
  }

  const items = response?.items ?? []
  const edges = useMemo(() => edgesOf(items), [items])
  const entities = items.filter(i => i.kind === 'entity')
  const chunks = items.filter(i => i.kind === 'chunk')
  const resultSpec = actions.find(a => a.action === response?.action)
  const calls = body && resultSpec ? invocation(resultSpec, body, profile) : null
  const evidence = response?.data?.evidence
  const resultName = String(body?.from_id ?? body?.name ?? '')
  const resultAction = response?.action as GraphAction

  return (
    <Page>
      <PageHeader
        title="关系"
        desc="查询实体关系，查看原文出处。"
        cli={spec ? invocation(spec, queryBody(), profile).cli : undefined}
      />

      <form onSubmit={submit} className="rounded-[10px] border border-line-strong bg-panel" aria-label="关系查询">
        <div className="flex flex-wrap items-end gap-3 px-4 py-3">
          <div className="space-y-1.5">
            <span className="block text-xs text-dim">查询</span>
            <Segmented label="关系查询动作" value={action} onChange={setAction} options={(Object.keys(actionInfo) as GraphAction[]).map(a => ({ value: a, label: actionInfo[a] }))} />
          </div>
          <Field label={action === 'graph.path' ? '起点' : '实体名'} className="min-w-[160px] flex-1">
            <Input required value={name} onChange={e => setName(e.target.value)} />
          </Field>
          {action === 'graph.path' && (
            <Field label="终点" className="min-w-[160px] flex-1">
              <Input required value={to} onChange={e => setTo(e.target.value)} />
            </Field>
          )}
          {(action === 'graph.neighbors' || action === 'graph.path') && (
            <>
              <Field label="方向">
                <Select value={direction} onChange={e => setDirection(e.target.value)}>
                  <option value="out">沿实际方向</option>
                  <option value="both">允许双向</option>
                  <option value="in">反向</option>
                </Select>
              </Field>
              <Field label={action === 'graph.path' ? '最多跳数' : '展开层数'}>
                <Input
                  type="number"
                  min={1}
                  max={5}
                  value={hops}
                  onChange={e => {
                    const n = Number(e.target.value)
                    if (Number.isFinite(n)) setHops(Math.min(5, Math.max(1, n)))
                  }}
                  className="w-20"
                />
              </Field>
            </>
          )}
          <Button type="submit" variant="primary" size="lg" disabled={!spec || busy || !name.trim() || (action === 'graph.path' && !to.trim())}>
            {busy ? '查询中…' : '查询'}
          </Button>
        </div>
        <div className="flex flex-wrap items-center gap-x-4 gap-y-1 border-t px-4 py-1.5 text-xs text-faint">
          {!spec && <span className="text-warn">当前服务不支持此关系动作</span>}
          {(action === 'graph.neighbors' || action === 'graph.path') && (
            <Chip pressed={includeEvidence} onClick={() => setIncludeEvidence(v => !v)} title="查询时一并读取当前页的支撑块，最多 32 个出处">
              附上逐跳原文
            </Chip>
          )}
          <span>
            关系后端 <b className="font-medium text-dim">{caps.graph_backend || system.graph_backend}</b>
          </span>
          {scope ? (
            <span className="inline-flex items-center gap-1.5 text-dim">
              检索范围 <code className="text-fg">{tail(scope.handle, 10)}</code> {scope.label}
              <button type="button" onClick={() => setScope(null)} className="rounded p-0.5 hover:text-fg" aria-label="清除范围">
                <X className="h-3.5 w-3.5" />
              </button>
            </span>
          ) : (
            <span>查询整个知识库</span>
          )}
        </div>
      </form>

      {response?.trace && response.trace.length > 0 && (
        <Pipeline
          label="执行过程"
          stages={pipelineStages(response, Boolean(caps.embedding))}
          total={{ label: '总耗时', value: totalDuration(response) }}
        />
      )}
      <ErrorLine>{error}</ErrorLine>

      {response && (
        <div className="grid gap-3 lg:grid-cols-[minmax(0,1.2fr)_minmax(0,1fr)] lg:items-start">
          <div className="space-y-3">
            {edges.length > 0 && (
              <Panel>
                <PanelHeader title="关系图" meta={<span>本次返回 {edges.length} 条关系</span>} />
                <PanelBody>
                  <GraphDiagram edges={edges} start={resultName} />
                </PanelBody>
              </Panel>
            )}
            <Panel>
              <PanelHeader title={`${response.returned} 项`} meta={<span>{actionInfo[resultAction]}</span>} />
              {items.length === 0 && (
                <Empty title="未找到匹配结果">
                  {body?.within
                    ? '调整实体名称，或清除范围后再查。'
                    : resultAction === 'graph.neighbors' || resultAction === 'graph.path'
                      ? '调整实体名称、方向或展开层数后再查。'
                      : '换一个实体名再查。'}
                </Empty>
              )}
              {items.length > 0 && (
                <ul>
                  {items.map((item, i) => (
                    <li key={item.ref ?? i} className="border-b px-4 py-3">
                      {item.kind === 'entity' && (
                        <p className="flex items-center gap-2 text-[13px]">
                          <Badge tone="gr">实体</Badge>
                          <b className="font-semibold">{item.name}</b>
                          <span className="text-xs text-dim">提及 {String((item as Record<string, unknown>).mentions ?? '—')} 次</span>
                        </p>
                      )}
                      {(item.kind === 'relation' || item.kind === 'path') && (
                        <div className="space-y-2">
                          {(item.edges ?? []).map(e => (
                            <div key={e.support_id} className="flex flex-wrap items-center gap-2 text-[13px]">
                              <span className="rounded-md border border-line-strong bg-raised px-2 py-0.5">{e.from}</span>
                              <span className="text-gr">— {e.relation} →</span>
                              <span className="rounded-md border border-line-strong bg-raised px-2 py-0.5">{e.to}</span>
                              <span className="break-all font-mono text-xs text-dim">{e.path}</span>
                              {e.origin && <Badge>{originLabels[e.origin] ?? e.origin}</Badge>}
                              {evidence && <EvidencePreview entry={e.evidence_index == null ? undefined : evidence.reads[e.evidence_index]} quote={e.evidence} open={setReading} />}
                            </div>
                          ))}
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="text-xs text-faint">
                              {item.kind === 'path' ? `${item.edges?.length ?? 0} 段关系` : `${item.support_count ?? 0} 个支撑块`}
                            </span>
                            {(item.support_refs ?? []).map((ref, k) => (
                              <Button key={ref} size="sm" variant="ghost" onClick={() => setReading({ ref, kb, title: `出处 ${k + 1}` })}>
                                读取出处 {k + 1}
                              </Button>
                            ))}
                          </div>
                        </div>
                      )}
                      {item.kind !== 'entity' && item.kind !== 'relation' && item.kind !== 'path' && (
                        <button
                          type="button"
                          disabled={!item.ref}
                          className="-mx-2 w-[calc(100%+1rem)] rounded-md px-2 py-1 text-left transition-colors hover:bg-hover disabled:cursor-default disabled:hover:bg-transparent"
                          onClick={() => item.ref && setReading({ ref: item.ref, kb, path: item.path, title: itemView(item).title, lineStart: item.line_start, lineEnd: item.line_end })}
                        >
                          <span className="flex items-center gap-2 text-[13px]">
                            <Badge>{item.kind === 'chunk' ? '文本块' : item.kind}</Badge>
                            <b className="truncate font-semibold">{itemView(item).title}</b>
                          </span>
                          <span className="mt-1 block break-all font-mono text-xs text-dim">
                            {item.path}
                            {item.line_start ? `:${lineRange(item.line_start, item.line_end)}` : ''}
                          </span>
                          {itemView(item).snippet && <span className="mt-1 line-clamp-2 block text-[13px] text-fg-soft">{itemView(item).snippet}</span>}
                        </button>
                      )}
                    </li>
                  ))}
                </ul>
              )}
              <Completeness response={response} className="px-4 py-2.5" />
            </Panel>
          </div>
          <Panel>
            <PanelHeader title="调用" />
            <PanelBody className="space-y-2.5">
              {calls && (
                <>
                  <CodeBlock label="CLI" meta={`profile ${profile}`} code={calls.cli} />
                  <CodeBlock label="HTTP" meta={resultSpec?.path} code={calls.http} />
                  <CodeBlock label="MCP" meta={`tools/call · ${resultSpec?.tool}`} code={calls.mcp} />
                </>
              )}
              {response.handle && (
                <div className="flex flex-wrap items-center gap-2 rounded-lg border border-line p-3 text-xs text-dim">
                  <span>
                    {savedScopeLabel(response)} <code className="text-fg">{tail(response.handle, 10)}</code>
                  </span>
                  <Button
                    size="sm"
                    variant="subtle"
                    className="ml-auto"
                    disabled={scope?.handle === response.handle}
                    onClick={() => setScope({ handle: response.handle!, label: `${actionInfo[resultAction]}“${resultName}”的结果` })}
                  >
                    {scope?.handle === response.handle ? '正在使用' : '在此范围内继续查'}
                  </Button>
                </div>
              )}
              {entities.length + chunks.length > 0 && <Note>实体与文本块可以继续用“检索”页在同一范围内查询。</Note>}
            </PanelBody>
          </Panel>
        </div>
      )}
      {!response && busy && (
        <Panel>
          <Loading label="正在查询关系…" />
        </Panel>
      )}
      {!response && !busy && !error && (
        <Panel>
          <Empty mark title="输入一个实体名开始" />
        </Panel>
      )}
      <ReaderSheet target={reading} terms={reading?.quote ? [reading.quote] : undefined} onClose={() => setReading(null)} />
    </Page>
  )
}
