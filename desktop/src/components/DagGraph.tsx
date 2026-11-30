import { memo, useId, useMemo } from 'react'

export type DagTone = 'done' | 'active' | 'waiting' | 'blocked' | 'pending'

export interface DagNodeItem {
  id: string
  eyebrow: string
  tag?: string
  title: string
  meta?: string
  tone: DagTone
  badge?: string
}

export interface DagEdgeItem {
  from: string
  to: string
  label?: string
  tone?: DagTone
}

interface PositionedNode {
  item: DagNodeItem
  x: number
  y: number
  layer: number
}

interface LayoutResult {
  nodes: PositionedNode[]
  byId: Map<string, PositionedNode>
  width: number
  height: number
}

const PAD_X = 28
const PAD_Y = 24
const COL_GAP = 56
const ROW_GAP = 20

function computeDagLayout(
  items: readonly DagNodeItem[],
  edges: readonly DagEdgeItem[],
  nodeWidth: number,
  nodeHeight: number
): LayoutResult {
  const idSet = new Set(items.map(n => n.id))
  const indegree = new Map<string, number>()
  const outgoing = new Map<string, string[]>()
  for (const n of items) {
    indegree.set(n.id, 0)
    outgoing.set(n.id, [])
  }
  for (const e of edges) {
    if (!idSet.has(e.from) || !idSet.has(e.to) || e.from === e.to) {
      continue
    }
    outgoing.get(e.from)!.push(e.to)
    indegree.set(e.to, (indegree.get(e.to) ?? 0) + 1)
  }

  // Kahn topological layering: assign column by longest path from any root.
  const layerById = new Map<string, number>()
  const queue: string[] = []
  for (const n of items) {
    if ((indegree.get(n.id) ?? 0) === 0) {
      queue.push(n.id)
      layerById.set(n.id, 0)
    }
  }

  const visited = new Set<string>()
  while (queue.length > 0) {
    const curr = queue.shift()!
    visited.add(curr)
    const currLayer = layerById.get(curr) ?? 0
    for (const next of outgoing.get(curr) ?? []) {
      const prevLayer = layerById.get(next) ?? 0
      if (currLayer + 1 > prevLayer) {
        layerById.set(next, currLayer + 1)
      }
      const nextDeg = (indegree.get(next) ?? 1) - 1
      indegree.set(next, nextDeg)
      if (nextDeg === 0) {
        queue.push(next)
      }
    }
  }

  // Fallback for any disconnected/cyclic nodes so every node renders deterministically.
  for (const n of items) {
    if (!visited.has(n.id)) {
      layerById.set(n.id, 0)
    }
  }

  const columns = new Map<number, DagNodeItem[]>()
  let maxLayer = 0
  for (const n of items) {
    const layer = layerById.get(n.id) ?? 0
    if (layer > maxLayer) {
      maxLayer = layer
    }
    const bucket = columns.get(layer) ?? []
    bucket.push(n)
    columns.set(layer, bucket)
  }

  let maxRows = 1
  for (const bucket of columns.values()) {
    if (bucket.length > maxRows) {
      maxRows = bucket.length
    }
  }

  const contentHeight = maxRows * nodeHeight + Math.max(0, maxRows - 1) * ROW_GAP
  const totalHeight = Math.max(180, contentHeight + PAD_Y * 2)
  const totalWidth = Math.max(
    360,
    (maxLayer + 1) * nodeWidth + maxLayer * COL_GAP + PAD_X * 2
  )

  const positioned: PositionedNode[] = []
  const byId = new Map<string, PositionedNode>()

  for (let layer = 0; layer <= maxLayer; layer++) {
    const bucket = columns.get(layer) ?? []
    const colHeight = bucket.length * nodeHeight + Math.max(0, bucket.length - 1) * ROW_GAP
    const startY = Math.round((totalHeight - colHeight) / 2)
    const x = PAD_X + layer * (nodeWidth + COL_GAP)
    bucket.forEach((item, idx) => {
      const y = startY + idx * (nodeHeight + ROW_GAP)
      const entry: PositionedNode = { item, x, y, layer }
      positioned.push(entry)
      byId.set(item.id, entry)
    })
  }

  return { nodes: positioned, byId, width: totalWidth, height: totalHeight }
}

const NODE_TONE_CLASSES: Record<DagTone, { card: string; accentBar: string; eyebrow: string; dot: string }> = {
  done: {
    card: 'border-success/40 bg-base-100 hover:border-success/75',
    accentBar: 'bg-success',
    eyebrow: 'text-success',
    dot: 'status-success',
  },
  active: {
    card: 'border-primary bg-base-100 ring-2 ring-primary/20',
    accentBar: 'bg-primary',
    eyebrow: 'text-primary',
    dot: 'status-primary',
  },
  waiting: {
    card: 'border-info/50 bg-base-100 hover:border-info',
    accentBar: 'bg-info',
    eyebrow: 'text-info',
    dot: 'status-info',
  },
  blocked: {
    card: 'border-error/55 bg-base-100 ring-1 ring-error/15 hover:border-error',
    accentBar: 'bg-error',
    eyebrow: 'text-error',
    dot: 'status-error',
  },
  pending: {
    card: 'border-base-300 bg-base-100/90 hover:border-base-content/30',
    accentBar: 'bg-base-300',
    eyebrow: 'text-base-content/55',
    dot: 'status-neutral',
  },
}

const EDGE_TONE_STROKE: Record<DagTone, string> = {
  done: 'text-success/75',
  active: 'text-primary',
  waiting: 'text-info/75',
  blocked: 'text-error/80',
  pending: 'text-base-content/25',
}

interface DagGraphProps {
  nodes: readonly DagNodeItem[]
  edges: readonly DagEdgeItem[]
  selectedId?: string | null
  nodeWidth?: number
  nodeHeight?: number
  emptyText?: string
  onSelect?: (id: string) => void
}

export const DagGraph = memo(function DagGraph({
  nodes,
  edges,
  selectedId,
  nodeWidth = 176,
  nodeHeight = 76,
  emptyText = '暂无图节点',
  onSelect,
}: DagGraphProps) {
  const markerPrefix = useId().replace(/:/g, '')
  const layout = useMemo(
    () => computeDagLayout(nodes, edges, nodeWidth, nodeHeight),
    [nodes, edges, nodeWidth, nodeHeight]
  )

  if (nodes.length === 0) {
    return (
      <div className="flex h-48 items-center justify-center rounded-box border border-dashed border-base-300 bg-base-200/40 text-xs text-base-content/55">
        {emptyText}
      </div>
    )
  }

  return (
    <div
      className="relative overflow-auto rounded-box border border-base-300 bg-base-200/45"
      style={{
        backgroundImage:
          'radial-gradient(color-mix(in oklab, var(--color-base-content) 14%, transparent) 1px, transparent 1px)',
        backgroundSize: '18px 18px',
      }}
    >
      <div className="relative" style={{ width: layout.width, height: layout.height }}>
        <svg
          className="pointer-events-none absolute inset-0"
          width={layout.width}
          height={layout.height}
          aria-hidden="true"
        >
          <defs>
            {(['done', 'active', 'waiting', 'blocked', 'pending'] as const).map(tone => (
              <marker
                key={tone}
                id={`${markerPrefix}-arrow-${tone}`}
                viewBox="0 0 10 10"
                refX="8.5"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
                className={EDGE_TONE_STROKE[tone]}
              >
                <path d="M 0 1.5 L 10 5 L 0 8.5 z" fill="currentColor" />
              </marker>
            ))}
          </defs>

          {edges.map((edge, idx) => {
            const fromNode = layout.byId.get(edge.from)
            const toNode = layout.byId.get(edge.to)
            if (!fromNode || !toNode) {
              return null
            }
            const tone: DagTone =
              edge.tone ??
              (toNode.item.tone === 'active'
                ? 'active'
                : fromNode.item.tone === 'done' && toNode.item.tone === 'done'
                  ? 'done'
                  : toNode.item.tone === 'blocked'
                    ? 'blocked'
                    : toNode.item.tone === 'waiting'
                      ? 'waiting'
                      : 'pending')

            const startX = fromNode.x + nodeWidth
            const startY = fromNode.y + nodeHeight / 2
            const endX = toNode.x - 2
            const endY = toNode.y + nodeHeight / 2
            const dx = Math.max(24, (endX - startX) * 0.5)
            const pathD =
              endX >= startX
                ? `M ${startX} ${startY} C ${startX + dx} ${startY}, ${endX - dx} ${endY}, ${endX} ${endY}`
                : `M ${startX} ${startY} C ${startX + 44} ${startY + 42}, ${endX - 44} ${endY + 42}, ${endX} ${endY}`

            const labelX = (startX + endX) / 2
            const labelY = (startY + endY) / 2 - 6

            return (
              <g key={`${edge.from}->${edge.to}-${idx}`} className={EDGE_TONE_STROKE[tone]}>
                <path
                  d={pathD}
                  fill="none"
                  stroke="currentColor"
                  strokeWidth={tone === 'active' ? 1.8 : 1.4}
                  strokeDasharray={tone === 'active' || tone === 'waiting' ? '5 4' : undefined}
                  markerEnd={`url(#${markerPrefix}-arrow-${tone})`}
                />
                {edge.label ? (
                  <text
                    x={labelX}
                    y={labelY}
                    textAnchor="middle"
                    fontSize="10"
                    fill="currentColor"
                    className="font-mono"
                  >
                    {edge.label}
                  </text>
                ) : null}
              </g>
            )
          })}
        </svg>

        {layout.nodes.map(({ item, x, y }) => {
          const style = NODE_TONE_CLASSES[item.tone]
          const isSelected = selectedId === item.id
          return (
            <button
              key={item.id}
              type="button"
              style={{ left: x, top: y, width: nodeWidth, height: nodeHeight }}
              className={`absolute flex cursor-pointer flex-col justify-between overflow-hidden rounded-box border pl-2.5 pr-2.5 py-2 text-left shadow-xs transition-all ${style.card} ${
                isSelected ? 'ring-2 ring-primary ring-offset-1 ring-offset-base-100' : ''
              }`}
              onClick={() => onSelect?.(item.id)}
            >
              <span
                className={`absolute inset-y-0 left-0 w-1 ${style.accentBar}`}
                aria-hidden="true"
              />
              <div className="flex items-center justify-between gap-1.5">
                <span className={`truncate font-mono text-[11px] font-semibold ${style.eyebrow}`}>
                  {item.eyebrow}
                </span>
                {item.tag ? (
                  <span className="shrink-0 font-mono text-[10px] uppercase text-base-content/45">
                    {item.tag}
                  </span>
                ) : null}
              </div>

              <div className="truncate text-xs font-medium text-base-content" title={item.title}>
                {item.title}
              </div>

              <div className="flex items-center justify-between gap-1.5 text-[11px]">
                <span className="flex min-w-0 items-center gap-1 font-mono text-base-content/60">
                  <span className={`status status-xs shrink-0 ${style.dot}`} aria-hidden="true" />
                  <span className="truncate">{item.meta ?? item.tone}</span>
                </span>
                {item.badge ? (
                  <span className="badge badge-xs badge-soft badge-warning shrink-0 font-mono text-[10px]">
                    {item.badge}
                  </span>
                ) : null}
              </div>
            </button>
          )
        })}
      </div>
    </div>
  )
})
