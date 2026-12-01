import { memo, useMemo } from 'react'
import type { ProgressState, WorkItemDepProgress, WorkItemProgress } from '../types/overview'
import { workItemKey } from '../utils/format'
import { DagGraph, type DagEdgeItem, type DagNodeItem, type DagTone } from './DagGraph'

function workItemTone(state: ProgressState): DagTone {
  switch (state) {
    case 'done':
      return 'done'
    case 'running':
      return 'active'
    case 'waiting':
      return 'waiting'
    case 'blocked':
      return 'blocked'
    case 'merge_pending':
      return 'warning'
    default:
      return 'pending'
  }
}

function dependencyTone(dep: WorkItemDepProgress, defaultTone: DagTone): DagTone {
  if (dep.satisfied) return 'done'
  if (dep.failed) return 'blocked'
  if (dep.status === 'merge_pending') return 'warning'
  return defaultTone
}

const STATE_LABEL: Record<ProgressState, string> = {
  running: '执行中',
  waiting: '等待依赖',
  blocked: '已阻塞',
  merge_pending: '待合入',
  paused: '已暂停',
  idle: '待开始',
  done: '已完成',
  cancelled: '已终止',
}

interface WorkItemDepGraphProps {
  items: readonly WorkItemProgress[]
  allItems: readonly WorkItemProgress[]
  onInspect: (item: WorkItemProgress) => void
}

export const WorkItemDepGraph = memo(function WorkItemDepGraph({
  items,
  allItems,
  onInspect,
}: WorkItemDepGraphProps) {
  const { nodes, edges, itemByKey, hasCrossDeps } = useMemo(() => {
    const allByKey = new Map<string, WorkItemProgress>()
    for (const item of allItems) {
      allByKey.set(workItemKey(item.workspacePath, item.id), item)
    }

    // Collect directed edges across visible items (and pull in referenced upstream items for context).
    const upstreamKeys = new Set<string>()
    const rawEdges: DagEdgeItem[] = []
    const edgeSet = new Set<string>()

    for (const item of items) {
      if (!item.dependsOn || item.dependsOn.length === 0) {
        continue
      }
      const toKey = workItemKey(item.workspacePath, item.id)
      for (const dep of item.dependsOn) {
        const fromKey = workItemKey(dep.workspacePath, dep.workItemId)
        const edgeSig = `${fromKey}->${toKey}`
        if (edgeSet.has(edgeSig)) continue
        edgeSet.add(edgeSig)
        upstreamKeys.add(fromKey)
        rawEdges.push({
          from: fromKey,
          to: toKey,
          label: dep.require === 'pushed' ? '需推送' : '完成后',
          tone: dependencyTone(dep, 'waiting'),
        })
      }
    }

    const crossDeps = rawEdges.length > 0
    const displayMap = new Map<string, DagNodeItem>()
    const resolvedItemMap = new Map<string, WorkItemProgress>()

    const toDagNode = (item: WorkItemProgress): DagNodeItem => ({
      id: workItemKey(item.workspacePath, item.id),
      eyebrow: item.projectLabel,
      tag: `${item.doneNodes}/${item.totalNodes}`,
      title: item.title,
      meta:
        item.state === 'done' && item.commit?.pushed
          ? '已推送 ✓'
          : item.state === 'done' && item.canPush
            ? '待推送'
            : STATE_LABEL[item.state],
      tone: workItemTone(item.state),
      badge: item.integration && item.state !== 'merge_pending' ? '合入阻塞' : undefined,
    })

    for (const item of items) {
      const key = workItemKey(item.workspacePath, item.id)
      displayMap.set(key, toDagNode(item))
      resolvedItemMap.set(key, item)
    }

    if (crossDeps) {
      for (const key of upstreamKeys) {
        if (displayMap.has(key)) continue
        const found = allByKey.get(key)
        if (found) {
          displayMap.set(key, toDagNode(found))
          resolvedItemMap.set(key, found)
        }
      }
      // Also include any missing upstream placeholders so edges remain visible.
      for (const item of items) {
        for (const dep of item.dependsOn ?? []) {
          const fromKey = workItemKey(dep.workspacePath, dep.workItemId)
          if (!displayMap.has(fromKey)) {
            const status = dep.status === 'merge_pending' ? STATE_LABEL.merge_pending : dep.status
            displayMap.set(fromKey, {
              id: fromKey,
              eyebrow: dep.projectLabel,
              tag: status,
              title: dep.title || dep.workItemId,
              meta: dep.reason || status,
              tone: dependencyTone(dep, 'pending'),
            })
          }
        }
      }
    }

    return {
      nodes: Array.from(displayMap.values()),
      edges: rawEdges,
      itemByKey: resolvedItemMap,
      hasCrossDeps: crossDeps,
    }
  }, [items, allItems])

  return (
    <div className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2 text-xs text-base-content/65">
        <span>
          {hasCrossDeps
            ? `展示 ${edges.length} 条工单依赖链路（点击任意工单查看内部节点 DAG 与实时日志）`
            : '当前筛选下尚无跨工单依赖连线；建单时声明 depends_on 后将自动连成有向图（点击卡片可查看工单内 DAG）'}
        </span>
        <div className="flex flex-wrap items-center gap-3 text-[11px]">
          <span className="inline-flex items-center gap-1">
            <span className="status status-xs status-success" />
            已完成
          </span>
          <span className="inline-flex items-center gap-1">
            <span className="status status-xs status-primary" />
            执行中
          </span>
          <span className="inline-flex items-center gap-1">
            <span className="status status-xs status-info" />
            等待依赖
          </span>
          <span className="inline-flex items-center gap-1">
            <span className="status status-xs status-error" />
            阻塞
          </span>
          <span className="inline-flex items-center gap-1">
            <span className="status status-xs status-warning" />
            待合入
          </span>
        </div>
      </div>

      <DagGraph
        nodes={nodes}
        edges={edges}
        nodeWidth={216}
        nodeHeight={82}
        emptyText="当前筛选条件下暂无工单"
        onSelect={key => {
          const found = itemByKey.get(key)
          if (found) {
            onInspect(found)
          }
        }}
      />
    </div>
  )
})
