import { BookOpen } from 'lucide-react'
import { Button } from '../components/button'
import { Item, QueryResponse } from '../lib/api'
import { cn, describeRef } from '../lib/utils'
import { scopeLabel } from './result-meta'
import { fieldLabel } from './search-options'

export function AggregateSummary({ response }: { response: QueryResponse }) {
  const data = response.data as { matched_files?: number; distinct_count?: number; distinct_by?: string } | undefined
  if (typeof data?.matched_files !== 'number') return null
  const basis = response.total.scope === 'candidate' || response.coverage.scope_basis === 'candidate' ? 'candidate' : response.total.scope
  return (
    <section aria-label="统计摘要" className="space-y-1.5 border-b bg-raised px-4 py-3 text-[13px]">
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1">
        <b className={cn('font-medium', basis === 'candidate' ? 'text-warn' : 'text-dim')}>{scopeLabel(basis)}内</b>
        <span>匹配 <b className="font-mono text-base">{data.matched_files}</b> 个文件</span>
        {data.distinct_by && data.distinct_count != null && (
          <span className="break-all">{fieldLabel(data.distinct_by)} 去重后 <b className="font-mono text-base">{data.distinct_count}</b> 个值</span>
        )}
      </div>
      {data.distinct_by && (response.total.value ?? 0) > 1 && <p className="text-xs text-dim">同一值可能出现在多个组中，去重总数按整个查询范围计算。</p>}
    </section>
  )
}

export function GroupRow({ item, index, active, support, distinct, onSelect }: {
  item: Item; index: number; active: boolean; support: number; distinct: string; onSelect: (support: number) => void
}) {
  const group = item.fields?.group
  const dimensions = group && typeof group === 'object' ? Object.entries(group) : []
  const refs = item.support_refs ?? []
  return (
    <li className={cn('border-b px-3.5 py-3 transition-colors hover:bg-hover', active && 'bg-raised shadow-[inset_2px_0_0_var(--color-fg)] hover:bg-raised')}>
      <button
        type="button"
        data-row={index}
        tabIndex={active ? 0 : -1}
        aria-current={active || undefined}
        className="flex w-full flex-wrap items-baseline justify-between gap-2 text-left"
        onClick={() => {
          if (refs.length) onSelect(0)
        }}
      >
        <span className="flex min-w-0 flex-wrap items-baseline gap-x-3 gap-y-1 text-[13px]">
          <span className="font-mono text-xs text-faint tabular-nums">{index + 1}</span>
          {dimensions.length === 0 && <b>查询范围合计</b>}
          {dimensions.map(([key, value]) => (
            <span key={key} className="break-words">
              <span className="mr-1 text-xs text-dim">{fieldLabel(key)}</span>
              <b>{value == null || value === '' ? '（空）' : String(value)}</b>
            </span>
          ))}
        </span>
        <span className="text-[13px] tabular-nums">
          {distinct && <span className="mr-3 break-words">{fieldLabel(distinct)} 去重 <b>{String(item.fields?.count ?? '—')}</b></span>}
          <b>{String(item.fields?.files ?? '—')}</b> 个文件
        </span>
      </button>
      <div className="mt-2 flex flex-wrap items-center gap-1.5 text-xs text-dim">
        {refs.length ? '抽查原文' : '本组没有可回读的引用'}
        {refs.map((ref, i) => (
          <Button
            key={ref}
            size="sm"
            variant={active && i === support ? 'subtle' : 'outline'}
            title={describeRef(ref)?.path}
            aria-label={`第 ${index + 1} 组原文 ${i + 1}`}
            aria-pressed={active && i === support}
            onClick={() => onSelect(i)}
          >
            <BookOpen />原文 {i + 1}
          </Button>
        ))}
      </div>
    </li>
  )
}
