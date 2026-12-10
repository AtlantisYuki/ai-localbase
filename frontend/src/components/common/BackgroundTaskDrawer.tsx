import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { KnowledgeBase } from '../../App'
import {
  fetchWikiProgress,
  updateWikiQueue,
  wikiRequest,
  type WikiJob,
  type WikiProgressResponse,
  type WikiRetryBatchResult,
} from '../../services/api'
import { formatWikiTime } from '../knowledge/WikiPanel'
import AppIcon from './AppIcon'

interface BackgroundTaskDrawerProps {
  open: boolean
  initialKnowledgeBaseId?: string
  knowledgeBases: KnowledgeBase[]
  onClose: () => void
  onOpenLearningSettings: () => void
  onSelectKnowledgeBase?: (knowledgeBaseId: string) => void
  onTasksChanged?: () => void
}

type DrawerFilter = 'active' | 'failed' | 'all'

/** 把底层模型或队列报错转成用户容易理解的一句话说明。 */
export function formatFriendlyTaskError(raw?: string): string {
  const text = (raw ?? '').trim()
  if (!text) return ''
  if (
    text.includes('Failed to fetch') ||
    text.includes('NetworkError') ||
    text.includes('Load failed')
  ) {
    return '无法连接本地服务，请稍后重试或刷新页面。'
  }
  if (
    text.includes('dial tcp') ||
    text.includes('TLS handshake timeout') ||
    text.includes('i/o timeout') ||
    text.includes('EOF') ||
    text.includes('connection refused') ||
    text.includes('connection reset') ||
    text.includes('模型服务网络连接')
  ) {
    return '模型服务网络连接超时或中断：并非思考超时，请确认模型服务在线后重试。'
  }
  if (text.includes('context deadline exceeded') || text.includes('模型响应超时')) {
    return '模型思考超时：可点击重试，或前往「设置 → 学习引擎」适当调大单次超时（最高支持 1800 秒）。'
  }
  if (text.includes('超过自动整理容量')) {
    return '本次处理内容过大：请重试（系统已自动按相关性裁剪上下文）。'
  }
  if (text === 'interrupted') {
    return '服务重启时任务中断，点击重试即可从已完成进度继续。'
  }
  if (text.includes('quote is not an exact excerpt')) {
    return '模型返回引文未通过核验，点击重试即可重新生成。'
  }
  return text.length > 140 ? `${text.slice(0, 140)}…` : text
}

/** 任务阶段的人话描述。 */
export function formatFriendlyTaskStage(job: WikiJob): string {
  if (job.status === 'queued') return '等待开始'
  if (job.status === 'succeeded') return '已完成'
  if (job.status === 'canceled') return '已取消'
  if (job.kind === 'lint') {
    return job.stage === 'semantic' ? '正在做深度语义检查' : '正在检查知识一致性'
  }
  if (job.stage === 'extract') {
    return job.totalSegments > 0
      ? `正在提炼要点（${job.processedSegments}/${job.totalSegments} 段）`
      : '正在分段提炼要点'
  }
  if (job.stage === 'plan') return '正在归并结论与更新总结'
  if (job.stage === 'validate' || job.stage === 'publish') return '正在校验并保存结果'
  if (job.stage === 'index') return '正在更新搜索索引'
  return '正在准备文档'
}

export interface TaskSubprogress {
  /** 面向用户的明确子任务计数，如「子任务：12/15」。 */
  label: string
  /** 补充说明当前环节。 */
  detail: string
  /** 进度条百分比（0–100）。 */
  percent: number
}

/** 计算当前任务的细粒度子任务进度（分段提炼 / 多批归并 / 体检页数）。 */
export function formatTaskSubprogress(job: WikiJob): TaskSubprogress | null {
  if (job.kind === 'lint') {
    if (job.totalPages > 0) {
      const done = Math.min(job.checkedPages, job.totalPages)
      const percent = job.status === 'succeeded' ? 100 : Math.round((done / job.totalPages) * 100)
      return {
        label: `子任务：${done}/${job.totalPages}`,
        detail: '已检查主题页',
        percent,
      }
    }
    return null
  }

  const totalSeg = job.totalSegments ?? 0
  const doneSeg = job.processedSegments ?? 0
  const totalBatches = job.totalBatches ?? 0
  const doneBatches = job.processedBatches ?? 0

  if (job.stage === 'extract' && totalSeg > 0) {
    const current = job.status === 'running' ? Math.min(totalSeg, doneSeg + 1) : Math.min(totalSeg, doneSeg)
    const percent = Math.min(99, Math.max(doneSeg > 0 ? Math.round((doneSeg / totalSeg) * 100) : 4, 0))
    return {
      label: `子任务：${current}/${totalSeg}`,
      detail: `分段提炼（已完成 ${doneSeg}/${totalSeg} 段）`,
      percent,
    }
  }

  if (job.stage === 'plan') {
    if (totalBatches > 0) {
      const current = job.status === 'running' ? Math.min(totalBatches, doneBatches + 1) : Math.min(totalBatches, doneBatches)
      const percent = job.status === 'succeeded'
        ? 100
        : Math.min(95, Math.max(5, Math.round(((doneBatches + (job.status === 'running' ? 0.35 : 0)) / totalBatches) * 100)))
      return {
        label: `子任务：${current}/${totalBatches}`,
        detail: `归并批次（已完成 ${doneBatches}/${totalBatches} 批）`,
        percent,
      }
    }
    if (totalSeg > 0) {
      const done = Math.min(doneSeg, totalSeg)
      return {
        label: `子任务：${done}/${totalSeg}`,
        detail: job.status === 'running' ? '正在归并全部段落结论' : `已提炼 ${done}/${totalSeg} 段`,
        percent: job.status === 'succeeded' ? 100 : 85,
      }
    }
  }

  const total = totalBatches > 0 ? totalBatches : totalSeg
  if (total > 0) {
    if (job.status === 'succeeded') {
      return { label: `子任务：${total}/${total}`, detail: '全部完成', percent: 100 }
    }
    if (job.stage === 'validate' || job.stage === 'publish' || job.stage === 'index') {
      return { label: `子任务：${total}/${total}`, detail: '正在保存并建立搜索索引', percent: 96 }
    }
    if (job.status === 'queued') {
      return { label: `子任务：0/${total}`, detail: '等待开始', percent: 0 }
    }
  }
  return null
}

/** 任务标题：优先显示文件名，体检任务显示清晰动作名。 */
export function formatTaskTitle(job: WikiJob): string {
  if (job.kind === 'lint') return '知识深度检查'
  if (job.kind === 'capture') return '对话回答沉淀'
  const names = (job.sourceNames ?? []).filter(Boolean)
  if (names.length === 1) return names[0]
  if (names.length > 1) return `${names[0]} 等 ${names.length} 份文件`
  return `学习任务 ${job.id}`
}

/** 全局滑出式「后台学习任务」抽屉：不离开当前页面即可看全站进度、一键重试失败、暂停或跳转参数设置。 */
export default function BackgroundTaskDrawer({
  open,
  initialKnowledgeBaseId = '',
  knowledgeBases,
  onClose,
  onOpenLearningSettings,
  onSelectKnowledgeBase,
  onTasksChanged,
}: BackgroundTaskDrawerProps) {
  const [filter, setFilter] = useState<DrawerFilter>('all')
  const [selectedKbId, setSelectedKbId] = useState(initialKnowledgeBaseId)
  const [offset, setOffset] = useState(0)
  const [data, setData] = useState<WikiProgressResponse | null>(null)
  const [loading, setLoading] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const seqRef = useRef(0)
  const hasDataRef = useRef(false)
  hasDataRef.current = data !== null

  useEffect(() => {
    if (open) {
      setSelectedKbId(initialKnowledgeBaseId)
      setOffset(0)
      setError('')
      setNotice('')
    }
  }, [open, initialKnowledgeBaseId])

  const kbNameMap = useMemo(() => {
    const map = new Map<string, string>()
    for (const kb of knowledgeBases) map.set(kb.id, kb.name)
    for (const item of data?.items ?? []) {
      if (!map.has(item.knowledgeBaseId)) map.set(item.knowledgeBaseId, item.name)
    }
    return map
  }, [knowledgeBases, data])

  const statusQuery = filter === 'active' ? 'active' : filter === 'failed' ? 'attention' : ''

  const loadProgress = useCallback(async (signal?: AbortSignal, silent = false) => {
    const seq = ++seqRef.current
    if (!silent) setLoading(true)
    try {
      const params = new URLSearchParams({
        knowledgeBaseId: selectedKbId || '__all__',
        status: statusQuery,
        offset: String(offset),
        limit: '20',
      })
      const result = await fetchWikiProgress(params, signal)
      if (seq === seqRef.current && !signal?.aborted) {
        setData(result)
        setError('')
      }
    } catch (reason) {
      if (seq === seqRef.current && !signal?.aborted) {
        if (!silent || !hasDataRef.current) {
          const rawMessage = reason instanceof Error ? reason.message : '读取后台任务失败'
          setError(formatFriendlyTaskError(rawMessage) || rawMessage)
        }
      }
    } finally {
      if (seq === seqRef.current && !signal?.aborted) setLoading(false)
    }
  }, [selectedKbId, statusQuery, offset])

  useEffect(() => {
    if (!open) return
    const controller = new AbortController()
    void loadProgress(controller.signal)
    return () => controller.abort()
  }, [open, loadProgress])

  const totals = useMemo(() => {
    let running = 0
    let queued = 0
    let failed = 0
    for (const item of data?.items ?? []) {
      if (selectedKbId && item.knowledgeBaseId !== selectedKbId) continue
      running += item.counts.running ?? 0
      queued += item.counts.queued ?? 0
      failed += (item.counts.failed ?? 0) + (item.counts.partial ?? 0) + (item.counts.needs_split ?? 0)
    }
    return { running, queued, active: running + queued, failed }
  }, [data, selectedKbId])

  useEffect(() => {
    if (!open || totals.active === 0) return
    const controller = new AbortController()
    const timer = window.setTimeout(() => {
      void loadProgress(controller.signal, true)
    }, 4000)
    return () => {
      window.clearTimeout(timer)
      controller.abort()
    }
  }, [open, totals.active, loadProgress, data])

  const visibleJobs = data?.jobs.items ?? []

  async function handleTogglePause() {
    if (!data || busy) return
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const nextPaused = !data.queue.paused
      const updated = await updateWikiQueue({ paused: nextPaused })
      setData((current) => (current ? { ...current, queue: updated } : current))
      setNotice(nextPaused ? '后台学习已暂停（进行中的任务会自然收尾）。' : '后台学习已恢复。')
      onTasksChanged?.()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '更新后台状态失败')
    } finally {
      setBusy(false)
    }
  }

  async function handleRetrySingle(job: WikiJob) {
    const kbId = job.knowledgeBaseId || selectedKbId
    if (!kbId || busy) return
    setBusy(true)
    setError('')
    setNotice('')
    try {
      await wikiRequest(kbId, `/jobs/${encodeURIComponent(job.id)}/retry`, 'POST')
      setNotice(`已重新提交「${formatTaskTitle(job)}」。`)
      await loadProgress(undefined, true)
      onTasksChanged?.()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '重试任务失败')
    } finally {
      setBusy(false)
    }
  }

  async function handleRetryAllFailed() {
    if (!data || busy) return
    const targetKbIds = selectedKbId
      ? [selectedKbId]
      : data.items
        .filter((item) => (item.counts.failed ?? 0) + (item.counts.partial ?? 0) + (item.counts.needs_split ?? 0) > 0)
        .map((item) => item.knowledgeBaseId)
    if (targetKbIds.length === 0) return

    setBusy(true)
    setError('')
    setNotice('')
    let submitted = 0
    const errors: string[] = []
    try {
      for (const kbId of targetKbIds) {
        try {
          const result = await wikiRequest<WikiRetryBatchResult>(kbId, '/retry-failed', 'POST')
          submitted += result.submitted
          if (result.failures.length > 0) {
            errors.push(`${kbNameMap.get(kbId) ?? kbId} 有 ${result.failures.length} 个未能重试`)
          }
        } catch (reason) {
          errors.push(`${kbNameMap.get(kbId) ?? kbId}：${reason instanceof Error ? reason.message : '请求失败'}`)
        }
      }
      if (submitted > 0) setNotice(`已重新提交 ${submitted} 个失败任务进入后台学习。`)
      if (errors.length > 0) setError(errors.join('；'))
      await loadProgress(undefined, true)
      onTasksChanged?.()
    } finally {
      setBusy(false)
    }
  }

  if (!open) return null

  return (
    <div className="v2-overlay is-drawer" role="presentation" onClick={onClose}>
      <aside
        className="v2-drawer"
        role="dialog"
        aria-modal="true"
        aria-label="后台学习任务"
        onClick={(event) => event.stopPropagation()}
      >
        <header className="v2-drawer-head">
          <div>
            <h2>后台学习任务</h2>
            <p>
              {data ? (
                data.queue.paused
                  ? `已暂停 · 并发上限 ${data.queue.concurrency}`
                  : `${totals.active} 个学习中 · ${totals.failed} 个失败 · 并发上限 ${data.queue.concurrency}`
              ) : '正在读取后台状态…'}
            </p>
          </div>
          <button type="button" className="v2-btn v2-btn-ghost v2-btn-icon-sm" aria-label="关闭后台任务抽屉" onClick={onClose}>
            <AppIcon name="x" size={16} />
          </button>
        </header>

        <div className="v2-drawer-bar">
          <button
            type="button"
            className={`v2-btn v2-btn-sm ${data?.queue.paused ? 'v2-btn-primary' : ''}`}
            disabled={!data || busy}
            onClick={() => void handleTogglePause()}
          >
            {data?.queue.paused ? '恢复后台学习' : '暂停后台学习'}
          </button>
          <button
            type="button"
            className="v2-btn v2-btn-sm"
            onClick={() => {
              onClose()
              onOpenLearningSettings()
            }}
          >
            调整速度与超时
          </button>
          <button
            type="button"
            className="v2-btn v2-btn-sm v2-btn-ghost"
            style={{ marginLeft: 'auto' }}
            disabled={loading || busy}
            onClick={() => void loadProgress()}
            aria-label="刷新任务列表"
          >
            <AppIcon name="refresh" size={14} />
          </button>
        </div>

        <div className="v2-drawer-bar is-surface">
          <div className="v2-segmented" role="tablist" aria-label="按任务状态筛选">
            <button
              type="button"
              role="tab"
              aria-selected={filter === 'all'}
              className={filter === 'all' ? 'is-active' : ''}
              onClick={() => { setFilter('all'); setOffset(0) }}
            >
              全部
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={filter === 'active'}
              className={filter === 'active' ? 'is-active' : ''}
              onClick={() => { setFilter('active'); setOffset(0) }}
            >
              进行中{totals.active > 0 ? ` (${totals.active})` : ''}
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={filter === 'failed'}
              className={filter === 'failed' ? 'is-active' : ''}
              onClick={() => { setFilter('failed'); setOffset(0) }}
            >
              失败{totals.failed > 0 ? ` (${totals.failed})` : ''}
            </button>
          </div>

          <select
            className="v2-select v2-select-sm"
            aria-label="按知识库筛选任务"
            value={selectedKbId}
            onChange={(event) => {
              setSelectedKbId(event.target.value)
              setOffset(0)
            }}
          >
            <option value="">全部知识库</option>
            {knowledgeBases.map((kb) => (
              <option key={kb.id} value={kb.id}>{kb.name}</option>
            ))}
          </select>
        </div>

        {totals.failed > 0 && (
          <div className="v2-drawer-alert">
            <span>当前范围有 <strong>{totals.failed}</strong> 个失败任务</span>
            <button
              type="button"
              className="v2-btn v2-btn-sm v2-btn-danger-soft"
              disabled={busy}
              onClick={() => void handleRetryAllFailed()}
            >
              {busy ? '提交中…' : '一键全部重试'}
            </button>
          </div>
        )}

        {error && <p className="v2-inline-msg is-error v2-drawer-msg" role="alert">{error}</p>}
        {notice && <p className="v2-inline-msg is-success v2-drawer-msg" role="status">{notice}</p>}

        <div className="v2-drawer-body">
          {loading && !data ? (
            <p className="v2-muted" style={{ textAlign: 'center', padding: '32px 0' }}>正在读取任务列表…</p>
          ) : visibleJobs.length === 0 ? (
            <div className="v2-empty-card" style={{ border: 0 }}>
              <AppIcon name="check" size={26} />
              <strong>
                {filter === 'active'
                  ? '当前没有正在学习的任务'
                  : filter === 'failed'
                    ? '当前没有失败任务'
                    : '暂无后台任务记录'}
              </strong>
              <p>上传新文件后，AI 学习进度会实时出现在这里。</p>
            </div>
          ) : (
            visibleJobs.map((job) => {
              const kbId = job.knowledgeBaseId || selectedKbId
              const kbName = kbId ? (kbNameMap.get(kbId) ?? kbId) : ''
              const isFailed = job.status === 'failed' || job.status === 'needs_split' || job.status === 'partial'
              const isRunning = job.status === 'running' || job.status === 'queued'
              const subprogress = formatTaskSubprogress(job)
              return (
                <article key={job.id} className={`v2-task-item${isFailed ? ' is-failed' : isRunning ? ' is-active' : ''}`}>
                  <div className="v2-task-top">
                    <span className="v2-task-title" title={formatTaskTitle(job)}>{formatTaskTitle(job)}</span>
                    <span className={`v2-pill is-${isFailed ? 'danger' : isRunning ? 'info' : job.status === 'succeeded' ? 'success' : 'neutral'}`}>
                      {isRunning && <span className="v2-pulse-dot" aria-hidden="true" />}
                      {job.status === 'running' ? '学习中' : job.status === 'queued' ? '排队中' : job.status === 'succeeded' ? '已完成' : isFailed ? '失败' : '已结束'}
                    </span>
                  </div>
                  <div className="v2-task-meta">
                    {kbName && (
                      <button
                        type="button"
                        className="v2-tag v2-tag-btn"
                        onClick={() => {
                          if (kbId && onSelectKnowledgeBase) {
                            onSelectKnowledgeBase(kbId)
                            onClose()
                          }
                        }}
                      >
                        {kbName}
                      </button>
                    )}
                    <span>{formatFriendlyTaskStage(job)}</span>
                    <time>{formatWikiTime(job.updatedAt)}</time>
                  </div>
                  {subprogress && (isRunning || isFailed) && (
                    <div className="v2-task-progress-wrap">
                      <div className="v2-task-progress-head">
                        <strong className="v2-task-subcount">{subprogress.label}</strong>
                        <span className="v2-task-subdetail">{subprogress.detail}</span>
                        <span className="v2-task-pct">{subprogress.percent}%</span>
                      </div>
                      <div className="v2-progress-bar">
                        <div
                          className={`v2-progress-fill${isFailed ? ' is-failed' : ''}`}
                          style={{ width: `${subprogress.percent}%` }}
                        />
                      </div>
                    </div>
                  )}
                  {job.error && <p className="v2-task-err">{formatFriendlyTaskError(job.error)}</p>}
                  {isFailed && kbId && (
                    <div className="v2-task-actions">
                      <button
                        type="button"
                        className="v2-btn v2-btn-sm"
                        disabled={busy}
                        onClick={() => void handleRetrySingle(job)}
                      >
                        重试
                      </button>
                    </div>
                  )}
                </article>
              )
            })
          )}
        </div>

        {data && (offset > 0 || data.jobs.nextCursor) && (
          <footer className="v2-drawer-foot">
            <span>第 {Math.floor(offset / 20) + 1} 页 · 共 {data.jobs.total} 条</span>
            <div className="v2-toolbar-group">
              <button type="button" className="v2-btn v2-btn-sm" disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - 20))}>
                上一页
              </button>
              <button type="button" className="v2-btn v2-btn-sm" disabled={!data.jobs.nextCursor} onClick={() => setOffset(Number(data.jobs.nextCursor))}>
                下一页
              </button>
            </div>
          </footer>
        )}
      </aside>
    </div>
  )
}
