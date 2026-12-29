import { useState } from 'react'
import { Plus, X } from 'lucide-react'
import { Button } from '../components/button'
import { Dialog, DialogBody, DialogContent, DialogFooter, DialogTitle } from '../components/dialog'
import { Field, Input, Select } from '../components/input'
import { ErrorLine } from '../components/panel'

const operators = { eq: '等于', in: '属于任一值', prefix: '目录前缀', gt: '大于', gte: '大于等于', lt: '小于', lte: '小于等于' }
type Operator = keyof typeof operators
type ValueType = 'string' | 'number' | 'boolean' | 'date'

export type Condition = { field: string; op: Operator; type: ValueType; text: string }

export const rangeFilter = (op: Operator) => ['gt', 'gte', 'lt', 'lte'].includes(op)
export const fieldLabel = (field: string) => field === 'path' ? '文件路径' : field === 'kb' ? '知识库' : field === 'title' ? '文件标题' : field.replace(/^fields\./, '')

function FieldOptions({ fields, chosen = [] }: { fields: string[]; chosen?: string[] }) {
  return (
    <>
      {['path', 'title', 'kb'].map(field => <option key={field} value={field} disabled={chosen.includes(field)}>{fieldLabel(field)}</option>)}
      {!!fields.length && <optgroup label="文件属性">
        {fields.map(key => <option key={key} value={`fields.${key}`} disabled={chosen.includes(`fields.${key}`)}>{key}</option>)}
      </optgroup>}
    </>
  )
}

export function GroupOptions({ fields, groups, setGroups, distinct, setDistinct }: {
  fields: string[]; groups: string[]; setGroups: (groups: string[]) => void; distinct: string; setDistinct: (field: string) => void
}) {
  const choices = groups.length < 3 ? [...groups, ''] : groups
  return (
    <div className="flex flex-wrap items-end gap-2 border-t px-3.5 py-2.5">
      {choices.map((value, i) => (
        <Field key={i} label={i ? `分组字段 ${i + 1}` : '按字段分组'} className="min-w-0 flex-[1_1_9rem]">
          <Select aria-label={`分组字段 ${i + 1}`} value={value} onChange={e => {
            const next = [...groups]
            next[i] = e.target.value
            setGroups(next.filter(Boolean))
          }}>
            <option value="">{value ? '移除分组' : i ? '再选一项（可选）' : '不分组'}</option>
            <FieldOptions fields={fields} chosen={groups.filter(g => g !== value)} />
          </Select>
        </Field>
      ))}
      <Field label="按字段去重" className="min-w-0 flex-[1_1_9rem]">
        <Select aria-label="去重字段" value={distinct} onChange={e => setDistinct(e.target.value)}>
          <option value="">不去重，统计文件数</option>
          <FieldOptions fields={fields} />
        </Select>
      </Field>
    </div>
  )
}

export function toFilter({ field, op, type, text }: Condition) {
  function parse(value: string) {
    if (!value) throw new Error('请填写筛选值，或移除空条件。')
    if (type === 'number') {
      if (!/^-?(?:0|[1-9]\d*)(?:\.\d+)?(?:e[+-]?\d+)?$/i.test(value) || !(Math.abs(Number(value)) < 2 ** 53)) {
        throw new Error('请输入有效数字，绝对值需小于 2⁵³。')
      }
      return Number(value)
    }
    if (type === 'boolean') {
      if (value !== 'true' && value !== 'false') throw new Error('布尔值请填写 true 或 false。')
      return value === 'true'
    }
    if (type === 'date' && (!/^\d{4}-\d{2}-\d{2}$/.test(value) || !Number.isFinite(Date.parse(value)) || new Date(value).toISOString().slice(0, 10) !== value)) {
      throw new Error('请输入有效日期，格式为 YYYY-MM-DD。')
    }
    return value
  }
  const value = op === 'in' ? text.split(/[,，]/).map(s => parse(s.trim())) : parse(text.trim())
  return { field, op, value }
}

export function describeFilter(filter: Condition) {
  return `${fieldLabel(filter.field)}${operators[filter.op]}${filter.text}`
}

export function FilterDialog({ fields, value, onApply, onClose, allowRange }: {
  fields: string[]; allowRange: boolean; value: Condition[]; onApply: (filters: Condition[]) => void; onClose: () => void
}) {
  const blank: Condition = { field: fields.length ? `fields.${fields[0]}` : 'path', op: 'eq', type: 'string', text: '' }
  const [draft, setDraft] = useState(value.length ? value : [blank])
  const [error, setError] = useState('')
  function update(index: number, changes: Partial<Condition>) {
    setError('')
    setDraft(rows => rows.map((old, i) => {
      if (i !== index) return old
      const row = { ...old, ...changes }
      if ((row.op === 'prefix' && row.field !== 'path') || (rangeFilter(row.op) && !row.field.startsWith('fields.'))) row.op = 'eq'
      if (!row.field.startsWith('fields.')) row.type = 'string'
      if (rangeFilter(row.op) && !['number', 'date'].includes(row.type)) row.type = 'number'
      return row
    }))
  }

  function apply() {
    try {
      if (!allowRange && draft.some(row => rangeFilter(row.op))) throw new Error('此动作不支持区间，请修改比较方式或移除条件。')
      draft.forEach(toFilter)
      onApply(draft)
    } catch (err) {
      setError((err as Error).message)
    }
  }

  return (
    <Dialog open onOpenChange={open => !open && onClose()}>
      <DialogContent>
        <DialogTitle>按字段筛选</DialogTitle>
        <DialogBody className="space-y-3">
          <p className="text-xs text-dim">多个条件同时生效。{allowRange && '选择同一字段两次，可以限定数值或日期区间。'}</p>
          {draft.map((row, i) => (
            <div key={i} className="grid grid-cols-2 items-center gap-2 sm:grid-cols-[1fr_1fr_5.5rem_1.4fr_auto]">
              <Select aria-label={`筛选字段 ${i + 1}`} value={row.field} onChange={e => update(i, { field: e.target.value })}>
                <FieldOptions fields={fields} />
              </Select>
              <Select aria-label={`比较方式 ${i + 1}`} value={row.op} onChange={e => update(i, { op: e.target.value as Operator })}>
                {(Object.keys(operators) as Operator[]).filter(op => op === 'prefix' ? row.field === 'path' : !rangeFilter(op) || (row.field.startsWith('fields.') && (allowRange || op === row.op))).map(op =>
                  <option key={op} disabled={!allowRange && rangeFilter(op)} value={op}>{operators[op]}</option>
                )}
              </Select>
              <Select aria-label={`值类型 ${i + 1}`} disabled={!row.field.startsWith('fields.')} value={row.type} onChange={e => update(i, { type: e.target.value as ValueType })}>
                {!rangeFilter(row.op) && <option value="string">文本</option>}
                <option value="number">数字</option>
                <option value="date">日期</option>
                {!rangeFilter(row.op) && <option value="boolean">布尔</option>}
              </Select>
              <div className="flex min-w-0 items-center gap-1 sm:contents">
                <Input aria-label={`筛选值 ${i + 1}`} value={row.text} onChange={e => update(i, { text: e.target.value })}
                  placeholder={row.op === 'in' ? '逗号分隔' : row.type === 'date' ? 'YYYY-MM-DD' : row.type === 'boolean' ? 'true / false' : '筛选值'}
                  onKeyDown={e => { if (e.key === 'Enter' && !e.nativeEvent.isComposing) { e.preventDefault(); apply() } }} />
                <Button size="icon-sm" variant="ghost" aria-label={`移除条件 ${i + 1}`} onClick={() => { setDraft(draft.filter((_, j) => i !== j)); setError('') }}><X /></Button>
              </div>
            </div>
          ))}
          <Button size="sm" variant="ghost" disabled={draft.length >= 16} onClick={() => setDraft([...draft, blank])}><Plus />添加条件</Button>
          <ErrorLine>{error}</ErrorLine>
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" onClick={() => onApply([])}>清除筛选</Button>
          <Button variant="primary" onClick={apply}>应用</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
