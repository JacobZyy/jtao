import { memo, useId, useMemo } from 'react'

export type DagTone = 'done' | 'active' | 'waiting' | 'blocked' | 'warning' | 'pending'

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

interface RoutedEdge {
  edge: DagEdgeItem
  index: number
  tone: DagTone
  pathD: string
  labelX: number
  labelY: number
}

interface LayoutResult {
  nodes: PositionedNode[]
  byId: Map<string, PositionedNode>
  routedEdges: RoutedEdge[]
  width: number
  height: number
}

const PAD_X = 28
const PAD_Y = 24
const COL_GAP = 64
const ROW_GAP = 22
const CORRIDOR_MARGIN = 18
const CORRIDOR_LANE_GAP = 12
const OBSTACLE_PADDING_Y = 10
const PORT_STEP_PX = 16
const MAX_PORT_SPAN_RATIO = 0.56

function segmentHitsNode(
  x1: number,
  y1: number,
  x2: number,
  y2: number,
  node: PositionedNode,
  nodeWidth: number,
  nodeHeight: number
): boolean {
  const dx = x2 - x1
  if (Math.abs(dx) < 1) {
    return false
  }
  const leftX = Math.max(x1, node.x - 6)
  const rightX = Math.min(x2, node.x + nodeWidth + 6)
  if (rightX <= leftX) {
    return false
  }
  const yAtLeft = y1 + ((leftX - x1) / dx) * (y2 - y1)
  const yAtRight = y1 + ((rightX - x1) / dx) * (y2 - y1)
  const segMinY = Math.min(yAtLeft, yAtRight)
  const segMaxY = Math.max(yAtLeft, yAtRight)
  const boxTop = node.y - OBSTACLE_PADDING_Y
  const boxBottom = node.y + nodeHeight + OBSTACLE_PADDING_Y
  return segMaxY >= boxTop && segMinY <= boxBottom
}

function allocateCorridorLane(
  intervals: Array<{ start: number; end: number; lane: number }>,
  start: number,
  end: number
): number {
  const used = new Set<number>()
  for (const item of intervals) {
    if (start < item.end && end > item.start) {
      used.add(item.lane)
    }
  }
  let lane = 0
  while (used.has(lane)) {
    lane += 1
  }
  intervals.push({ start, end, lane })
  return lane
}

function distributePortY(nodeY: number, nodeHeight: number, index: number, total: number): number {
  const center = nodeY + nodeHeight / 2
  if (total <= 1) {
    return center
  }
  const maxSpan = Math.min((total - 1) * PORT_STEP_PX, nodeHeight * MAX_PORT_SPAN_RATIO)
  const step = maxSpan / (total - 1)
  return center - maxSpan / 2 + index * step
}

function buildRoundedPolylinePath(rawPoints: ReadonlyArray<{ x: number; y: number }>, radius = 12): string {
  // Collapse consecutive duplicate points and collinear intermediate points.
  const pts: Array<{ x: number; y: number }> = []
  for (const p of rawPoints) {
    const prev = pts[pts.length - 1]
    if (prev && Math.abs(prev.x - p.x) < 0.5 && Math.abs(prev.y - p.y) < 0.5) {
      continue
    }
    pts.push(p)
  }
  const simplified: Array<{ x: number; y: number }> = []
  for (const p of pts) {
    while (simplified.length >= 2) {
      const a = simplified[simplified.length - 2]
      const b = simplified[simplified.length - 1]
      const sameX = Math.abs(a.x - b.x) < 0.5 && Math.abs(b.x - p.x) < 0.5
      const sameY = Math.abs(a.y - b.y) < 0.5 && Math.abs(b.y - p.y) < 0.5
      if (sameX || sameY) {
        simplified.pop()
      } else {
        break
      }
    }
    simplified.push(p)
  }

  if (simplified.length === 0) {
    return ''
  }
  if (simplified.length === 1) {
    return `M ${simplified[0].x} ${simplified[0].y}`
  }

  let d = `M ${simplified[0].x.toFixed(1)} ${simplified[0].y.toFixed(1)}`
  for (let i = 1; i < simplified.length - 1; i++) {
    const prev = simplified[i - 1]
    const curr = simplified[i]
    const next = simplified[i + 1]

    const v1x = curr.x - prev.x
    const v1y = curr.y - prev.y
    const v2x = next.x - curr.x
    const v2y = next.y - curr.y
    const len1 = Math.hypot(v1x, v1y)
    const len2 = Math.hypot(v2x, v2y)
    if (len1 < 0.5 || len2 < 0.5) {
      continue
    }

    const r = Math.min(radius, len1 / 2, len2 / 2)
    const p1x = curr.x - (v1x / len1) * r
    const p1y = curr.y - (v1y / len1) * r
    const p2x = curr.x + (v2x / len2) * r
    const p2y = curr.y + (v2y / len2) * r

    d += ` L ${p1x.toFixed(1)} ${p1y.toFixed(1)} Q ${curr.x.toFixed(1)} ${curr.y.toFixed(1)}, ${p2x.toFixed(1)} ${p2y.toFixed(1)}`
  }

  const last = simplified[simplified.length - 1]
  d += ` L ${last.x.toFixed(1)} ${last.y.toFixed(1)}`
  return d
}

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
  const baseHeight = Math.max(180, contentHeight + PAD_Y * 2)
  const totalWidth = Math.max(
    360,
    (maxLayer + 1) * nodeWidth + maxLayer * COL_GAP + PAD_X * 2
  )

  const positioned: PositionedNode[] = []
  const byId = new Map<string, PositionedNode>()
  const nodesByLayer = new Map<number, PositionedNode[]>()

  for (let layer = 0; layer <= maxLayer; layer++) {
    const bucket = columns.get(layer) ?? []
    const colHeight = bucket.length * nodeHeight + Math.max(0, bucket.length - 1) * ROW_GAP
    const startY = Math.round((baseHeight - colHeight) / 2)
    const x = PAD_X + layer * (nodeWidth + COL_GAP)
    const layerNodes: PositionedNode[] = []
    bucket.forEach((item, idx) => {
      const y = startY + idx * (nodeHeight + ROW_GAP)
      const entry: PositionedNode = { item, x, y, layer }
      positioned.push(entry)
      byId.set(item.id, entry)
      layerNodes.push(entry)
    })
    nodesByLayer.set(layer, layerNodes)
  }

  // Plan edge routing: detect obstacle collisions on long-span / back edges and assign non-overlapping corridors.
  interface EdgePlan {
    edge: DagEdgeItem
    index: number
    fromNode: PositionedNode
    toNode: PositionedNode
    tone: DagTone
    corridorSide: 'none' | 'top' | 'bottom'
    corridorY: number
    lane: number
  }

  const topIntervals: Array<{ start: number; end: number; lane: number }> = []
  const bottomIntervals: Array<{ start: number; end: number; lane: number }> = []
  const plans: EdgePlan[] = []

  const globalBottom = positioned.reduce((acc, n) => Math.max(acc, n.y + nodeHeight), baseHeight - PAD_Y)

  edges.forEach((edge, index) => {
    const fromNode = byId.get(edge.from)
    const toNode = byId.get(edge.to)
    if (!fromNode || !toNode || edge.from === edge.to) {
      return
    }
    const targetTone = toNode.item.tone
    const tone = edge.tone ?? (targetTone === 'done' && fromNode.item.tone !== 'done' ? 'pending' : targetTone)

    const fromCy = fromNode.y + nodeHeight / 2
    const toCy = toNode.y + nodeHeight / 2

    let corridorSide: 'none' | 'top' | 'bottom' = 'none'
    let corridorY = 0
    let lane = 0

    if (toNode.layer > fromNode.layer + 1) {
      const intermediates: PositionedNode[] = []
      for (let l = fromNode.layer + 1; l < toNode.layer; l++) {
        for (const n of nodesByLayer.get(l) ?? []) {
          intermediates.push(n)
        }
      }
      const hasCollision = intermediates.some(mid =>
        segmentHitsNode(fromNode.x + nodeWidth, fromCy, toNode.x - 2, toCy, mid, nodeWidth, nodeHeight)
      )
      if (hasCollision && intermediates.length > 0) {
        let minTop = Number.POSITIVE_INFINITY
        let maxBottom = Number.NEGATIVE_INFINITY
        for (const mid of intermediates) {
          minTop = Math.min(minTop, mid.y)
          maxBottom = Math.max(maxBottom, mid.y + nodeHeight)
        }
        const baseTop = minTop - CORRIDOR_MARGIN
        const baseBottom = maxBottom + CORRIDOR_MARGIN
        const distTop = Math.abs(fromCy - baseTop) + Math.abs(toCy - baseTop)
        const distBottom = Math.abs(fromCy - baseBottom) + Math.abs(toCy - baseBottom)
        if (distTop < distBottom) {
          corridorSide = 'top'
          lane = allocateCorridorLane(topIntervals, fromNode.layer, toNode.layer)
          corridorY = baseTop - lane * CORRIDOR_LANE_GAP
        } else {
          corridorSide = 'bottom'
          lane = allocateCorridorLane(bottomIntervals, fromNode.layer, toNode.layer)
          corridorY = baseBottom + lane * CORRIDOR_LANE_GAP
        }
      }
    } else if (toNode.layer <= fromNode.layer) {
      corridorSide = 'bottom'
      const spanStart = Math.min(fromNode.layer, toNode.layer)
      const spanEnd = Math.max(fromNode.layer, toNode.layer) + 1
      lane = allocateCorridorLane(bottomIntervals, spanStart, spanEnd)
      corridorY = globalBottom + CORRIDOR_MARGIN + lane * CORRIDOR_LANE_GAP
    }

    plans.push({ edge, index, fromNode, toNode, tone, corridorSide, corridorY, lane })
  })

  // Expand canvas vertically if any routed corridor extends above PAD_Y or below baseHeight - PAD_Y.
  let minY = PAD_Y
  let maxY = baseHeight - PAD_Y
  for (const plan of plans) {
    if (plan.corridorSide !== 'none') {
      minY = Math.min(minY, plan.corridorY)
      maxY = Math.max(maxY, plan.corridorY)
    }
  }
  const shiftY = minY < PAD_Y ? Math.ceil(PAD_Y - minY) : 0
  if (shiftY > 0) {
    for (const node of positioned) {
      node.y += shiftY
    }
    for (const plan of plans) {
      if (plan.corridorSide !== 'none') {
        plan.corridorY += shiftY
      }
    }
  }
  const totalHeight = Math.max(baseHeight + shiftY, Math.ceil(maxY + shiftY + PAD_Y))

  // Spread outgoing and incoming anchor ports cleanly so arrows never collide on the same midpoint.
  const outgoingByNode = new Map<string, EdgePlan[]>()
  const incomingByNode = new Map<string, EdgePlan[]>()
  for (const plan of plans) {
    const outList = outgoingByNode.get(plan.fromNode.item.id) ?? []
    outList.push(plan)
    outgoingByNode.set(plan.fromNode.item.id, outList)

    const inList = incomingByNode.get(plan.toNode.item.id) ?? []
    inList.push(plan)
    incomingByNode.set(plan.toNode.item.id, inList)
  }

  const outPortIndex = new Map<EdgePlan, { idx: number; total: number }>()
  for (const list of outgoingByNode.values()) {
    list.sort((a, b) => {
      const aTargetY = a.corridorSide !== 'none' ? a.corridorY : a.toNode.y + nodeHeight / 2
      const bTargetY = b.corridorSide !== 'none' ? b.corridorY : b.toNode.y + nodeHeight / 2
      if (aTargetY !== bTargetY) {
        return aTargetY - bTargetY
      }
      return a.toNode.layer - b.toNode.layer
    })
    list.forEach((p, idx) => outPortIndex.set(p, { idx, total: list.length }))
  }

  const inPortIndex = new Map<EdgePlan, { idx: number; total: number }>()
  for (const list of incomingByNode.values()) {
    list.sort((a, b) => {
      const aSourceY = a.corridorSide !== 'none' ? a.corridorY : a.fromNode.y + nodeHeight / 2
      const bSourceY = b.corridorSide !== 'none' ? b.corridorY : b.fromNode.y + nodeHeight / 2
      if (aSourceY !== bSourceY) {
        return aSourceY - bSourceY
      }
      return a.fromNode.layer - b.fromNode.layer
    })
    list.forEach((p, idx) => inPortIndex.set(p, { idx, total: list.length }))
  }

  const routedEdges: RoutedEdge[] = plans.map(plan => {
    const outInfo = outPortIndex.get(plan) ?? { idx: 0, total: 1 }
    const inInfo = inPortIndex.get(plan) ?? { idx: 0, total: 1 }

    const startX = plan.fromNode.x + nodeWidth
    const startY = distributePortY(plan.fromNode.y, nodeHeight, outInfo.idx, outInfo.total)
    const endX = plan.toNode.x - 1.5
    const endY = distributePortY(plan.toNode.y, nodeHeight, inInfo.idx, inInfo.total)

    if (plan.corridorSide === 'none') {
      const dx = Math.max(24, (endX - startX) * 0.48)
      const pathD = `M ${startX.toFixed(1)} ${startY.toFixed(1)} C ${(startX + dx).toFixed(1)} ${startY.toFixed(1)}, ${(endX - dx).toFixed(1)} ${endY.toFixed(1)}, ${endX.toFixed(1)} ${endY.toFixed(1)}`
      return {
        edge: plan.edge,
        index: plan.index,
        tone: plan.tone,
        pathD,
        labelX: (startX + endX) / 2,
        labelY: (startY + endY) / 2 - 6,
      }
    }

    const laneShift = Math.min(plan.lane * 6, 14)
    const exitX = startX + Math.min(26, COL_GAP * 0.42) + laneShift
    const enterX = plan.toNode.x - Math.min(28, COL_GAP * 0.44) - laneShift
    const pathD = buildRoundedPolylinePath(
      [
        { x: startX, y: startY },
        { x: exitX, y: startY },
        { x: exitX, y: plan.corridorY },
        { x: enterX, y: plan.corridorY },
        { x: enterX, y: endY },
        { x: endX, y: endY },
      ],
      12
    )

    return {
      edge: plan.edge,
      index: plan.index,
      tone: plan.tone,
      pathD,
      labelX: (exitX + enterX) / 2,
      labelY: plan.corridorY - 6,
    }
  })

  return { nodes: positioned, byId, routedEdges, width: totalWidth, height: totalHeight }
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
  warning: {
    card: 'border-warning/55 bg-base-100 hover:border-warning',
    accentBar: 'bg-warning',
    eyebrow: 'text-warning',
    dot: 'status-warning',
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
  warning: 'text-warning/80',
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
            {Object.entries(EDGE_TONE_STROKE).map(([tone, stroke]) => (
              <marker
                key={tone}
                id={`${markerPrefix}-arrow-${tone}`}
                viewBox="0 0 10 10"
                refX="9"
                refY="5"
                markerWidth="6.5"
                markerHeight="6.5"
                orient="auto-start-reverse"
                className={stroke}
              >
                <path d="M 1 1.5 L 9.5 5 L 1 8.5 L 2.8 5 z" fill="currentColor" />
              </marker>
            ))}
          </defs>

          {layout.routedEdges.map(({ edge, index, tone, pathD, labelX, labelY }) => (
            <g key={`${edge.from}->${edge.to}-${index}`} className={EDGE_TONE_STROKE[tone]}>
              <path
                d={pathD}
                fill="none"
                stroke="currentColor"
                strokeWidth={tone === 'active' ? 1.8 : 1.4}
                strokeLinecap="round"
                strokeLinejoin="round"
                strokeDasharray={tone === 'active' || tone === 'waiting' || tone === 'warning' ? '5 4' : undefined}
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
          ))}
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
