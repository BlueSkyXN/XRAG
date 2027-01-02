import { useId, useMemo } from 'react'

export type GraphEdge = { from: string; to: string; relation: string }

const NODE_H = 30
const MIN_COL_GAP = 120
const ROW_GAP = 26
const MAX_NODE_CHARS = 24

const textWidth = (s: string) => [...s].reduce((w, ch) => w + (/[\u0000-\u00ff]/.test(ch) ? (/[A-Z]/.test(ch) ? 8.8 : 7.8) : 13.8), 0)
const clipLabel = (s: string) => {
  const chars = [...s]
  return chars.length > MAX_NODE_CHARS ? `${chars.slice(0, MAX_NODE_CHARS - 1).join('')}…` : s
}

/**
 * 关系示意图：从起点按无向距离分层，左到右排列。只画这次查询返回的边，
 * 边上的关系名来自原文的显式标注或已配置的抽取器。
 */
export function GraphDiagram({ edges, start }: { edges: GraphEdge[]; start?: string }) {
  const markerId = useId()
  const layout = useMemo(() => {
    const names = [...new Set(edges.flatMap(e => [e.from, e.to]))]
    if (!names.length) return null
    const root = start && names.includes(start) ? start : names[0]
    const adj = new Map<string, Set<string>>()
    for (const e of edges) {
      adj.set(e.from, (adj.get(e.from) ?? new Set()).add(e.to))
      adj.set(e.to, (adj.get(e.to) ?? new Set()).add(e.from))
    }
    const depth = new Map<string, number>([[root, 0]])
    const queue = [root]
    while (queue.length) {
      const n = queue.shift()!
      for (const m of adj.get(n) ?? []) {
        if (!depth.has(m)) {
          depth.set(m, depth.get(n)! + 1)
          queue.push(m)
        }
      }
    }
    // 与起点不连通的节点统一放在最后一列，避免每个孤立节点独占一列
    const disconnectedDepth = Math.max(...depth.values()) + 1
    for (const n of names) if (!depth.has(n)) depth.set(n, disconnectedDepth)

    const columns: string[][] = []
    for (const n of names) (columns[depth.get(n)!] ??= []).push(n)

    const labels = new Map(names.map(n => [n, clipLabel(n)]))
    const nodeWidths = new Map(names.map(n => [n, Math.max(64, Math.ceil(textWidth(labels.get(n)!)) + 28)]))
    const colWidth = columns.map(col => Math.max(...col.map(n => nodeWidths.get(n)!)))
    const maxRelWidth = Math.max(0, ...edges.map(e => textWidth(e.relation)))
    const colGap = Math.max(MIN_COL_GAP, Math.min(220, Math.ceil(maxRelWidth) + 44))
    const height = Math.max(...columns.map(col => col.length)) * (NODE_H + ROW_GAP) - ROW_GAP

    const pos = new Map<string, { x: number; y: number; w: number; col: number }>()
    let x = 0
    columns.forEach((col, i) => {
      const top = (height - (col.length * (NODE_H + ROW_GAP) - ROW_GAP)) / 2
      col.forEach((n, j) => {
        const w = nodeWidths.get(n)!
        pos.set(n, { x: x + (colWidth[i] - w) / 2, y: top + j * (NODE_H + ROW_GAP), w, col: i })
      })
      x += colWidth[i] + colGap
    })

    // 同一对节点间的平行/双向边按序号错开弧度，避免曲线和标签重合
    const pairCounts = new Map<string, number>()
    const edgeMeta = edges.map(e => {
      const key = e.from < e.to ? `${e.from}\0${e.to}` : `${e.to}\0${e.from}`
      const idx = pairCounts.get(key) ?? 0
      pairCounts.set(key, idx + 1)
      return { edge: e, key, idx }
    })
    const extraRight = edges.some(e => e.from !== e.to && pos.get(e.from)!.col === pos.get(e.to)!.col) ? 56 : 0
    const extraTop = edges.some(e => e.from === e.to) ? 28 : 0

    return { pos, labels, width: x - colGap + extraRight, height, extraTop, root, edgeMeta, pairCounts }
  }, [edges, start])

  if (!layout) return null
  const padX = 16
  const padY = 20 + layout.extraTop
  return (
    <div className="overflow-x-auto">
      <svg
        role="img"
        aria-label={`关系图：${edges.map(e => `${e.from} ${e.relation} ${e.to}`).join('；')}`}
        viewBox={`${-padX} ${-padY} ${layout.width + padX * 2} ${layout.height + padY + 20}`}
        width={layout.width + padX * 2}
        height={layout.height + padY + 20}
        className="mx-auto block max-w-none"
      >
        <defs>
          <marker id={markerId} viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
            <path d="M0,0 L10,5 L0,10 z" fill="var(--color-gr)" />
          </marker>
        </defs>
        {layout.edgeMeta.map(({ edge: e, key, idx }, i) => {
          const a = layout.pos.get(e.from)!
          const b = layout.pos.get(e.to)!
          const total = layout.pairCounts.get(key) ?? 1
          const offset = (idx - (total - 1) / 2) * 26

          let d: string
          let lx: number
          let ly: number
          if (e.from === e.to) {
            const cx = a.x + a.w / 2
            const top = a.y - 26 - idx * 14
            d = `M${cx - 10},${a.y} C${cx - 24},${top} ${cx + 24},${top} ${cx + 10},${a.y}`
            lx = cx
            ly = top - 2
          } else if (a.col === b.col) {
            const sideX = Math.max(a.x + a.w, b.x + b.w) + 34 + idx * 18
            const y1 = a.y + NODE_H / 2
            const y2 = b.y + NODE_H / 2
            d = `M${a.x + a.w},${y1} C${sideX},${y1} ${sideX},${y2} ${b.x + b.w},${y2}`
            lx = sideX + 4
            ly = (y1 + y2) / 2 + 4
          } else {
            const forward = a.x < b.x
            const x1 = forward ? a.x + a.w : a.x
            const x2 = forward ? b.x : b.x + b.w
            const y1 = a.y + NODE_H / 2
            const y2 = b.y + NODE_H / 2
            const mx = (x1 + x2) / 2
            const my = (y1 + y2) / 2
            if (offset === 0) {
              d = `M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`
              lx = mx
              ly = my - 6
            } else {
              d = `M${x1},${y1} Q${mx},${my + offset} ${x2},${y2}`
              lx = mx
              ly = my + offset * 0.5 - 6
            }
          }

          return (
            <g key={i}>
              <path d={d} fill="none" stroke="var(--color-gr)" strokeOpacity="0.75" strokeWidth="1.4" markerEnd={`url(#${markerId})`} />
              <text
                x={lx}
                y={ly}
                textAnchor={a.col === b.col && e.from !== e.to ? 'start' : 'middle'}
                fontSize="12"
                fill="var(--color-gr)"
                style={{ paintOrder: 'stroke', stroke: 'var(--color-panel)', strokeWidth: 4 }}
              >
                {e.relation}
              </text>
            </g>
          )
        })}
        {[...layout.pos.entries()].map(([name, p]) => (
          <g key={name}>
            <title>{name}</title>
            <rect
              x={p.x}
              y={p.y}
              width={p.w}
              height={NODE_H}
              rx="7"
              fill={name === layout.root ? 'var(--color-fg)' : 'var(--color-raised)'}
              stroke={name === layout.root ? 'none' : 'var(--color-line-strong)'}
            />
            <text
              x={p.x + p.w / 2}
              y={p.y + NODE_H / 2 + 4.5}
              textAnchor="middle"
              fontSize="13"
              fill={name === layout.root ? 'var(--color-bg)' : 'var(--color-fg)'}
              fontWeight={name === layout.root ? 600 : 400}
            >
              {layout.labels.get(name)}
            </text>
          </g>
        ))}
      </svg>
    </div>
  )
}
