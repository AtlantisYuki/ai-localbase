import { useCallback, useEffect, useRef, useState } from 'react'
import { wikiRequest, type WikiIssue, type WikiJob, type WikiList, type WikiOverview } from '../../services/api'
import AppIcon from '../common/AppIcon'
import { wikiAutomationMessage, WikiJobList, wikiStatusLabel } from './WikiPanel'

interface KnowledgeTasksTabProps {
  knowledgeBaseId: string
  overview: WikiOverview | null
  busy: boolean
  canCompile: boolean
  pendingCount: number
  onToggleEnabled: (enabled: boolean) => void
  onCompileAll: () => void
  onRetryJob: (job: WikiJob) => void
  onStartLint: (semantic: boolean) => void
  onOpenDocs: () => void
  onOpenGlobalProgress: () => void
  onOpenPage: (pageId: string) => void
  onOpenFact: (factId: string) => void
  onOpenRule: (ruleId: string) => void
  onChanged?: () => void
}

/** 合并当前库的编译任务、自动编译开关与内容体检，减少多页面跳转。 */
export default function KnowledgeTasksTab({
  knowledgeBaseId,
  overview,
  busy,
  canCompile,
  pendingCount,
  onToggleEnabled,
  onCompileAll,
  onRetryJob,
  onStartLint,
  onOpenDocs,
  onOpenGlobalProgress,
  onOpenPage,
  onOpenFact,
  onOpenRule,
  onChanged,
}: KnowledgeTasksTabProps) {
  const [subTab, setSubTab] = useState<'jobs' | 'issues'>('jobs')
  const [issueStatus, setIssueStatus] = useState('open')
  const [issueCursor, setIssueCursor] = useState('')
  const [issues, setIssues] = useState<WikiList<WikiIssue>>({ items: [], total: 0, nextCursor: '' })
  const [issuesLoading, setIssuesLoading] = useState(false)
  const [issueError, setIssueError] = useState('')
  const [issueBusy, setIssueBusy] = useState(false)
  const seqRef = useRef(0)

  const loadIssues = useCallback(async (signal?: AbortSignal) => {
    const seq = ++seqRef.current
    setIssuesLoading(true)
    setIssueError('')
    try {
      const params = new URLSearchParams({ status: issueStatus, cursor: issueCursor })
      const data = await wikiRequest<WikiList<WikiIssue>>(knowledgeBaseId, `/issues?${params}`, 'GET', undefined, signal)
      if (seq === seqRef.current && !signal?.aborted) {
        setIssues(data)
      }
    } catch (reason) {
      if (seq === seqRef.current && !signal?.aborted) {
        setIssueError(reason instanceof Error ? reason.message : '读取体检问题失败')
      }
    } finally {
      if (seq === seqRef.current && !signal?.aborted) {
        setIssuesLoading(false)
      }
    }
  }, [knowledgeBaseId, issueStatus, issueCursor])

  useEffect(() => {
    const controller = new AbortController()
    void loadIssues(controller.signal)
    return () => controller.abort()
  }, [loadIssues])

  async function handleUpdateIssue(issue: WikiIssue, nextStatus: string) {
    const reason = window.prompt('请填写处理理由')?.trim()
    if (!reason) return
    setIssueBusy(true)
    setIssueError('')
    try {
      await wikiRequest(knowledgeBaseId, `/issues/${encodeURIComponent(issue.id)}`, 'PATCH', { status: nextStatus, reason })
      await loadIssues()
      onChanged?.()
    } catch (err) {
      setIssueError(err instanceof Error ? err.message : '更新问题状态失败')
    } finally {
      setIssueBusy(false)
    }
  }

  const running = overview?.jobs.some((job) => job.status === 'queued' || job.status === 'running') ?? false
  const openIssuesCount = overview?.counts.issues ?? 0

  return (
    <section className="wiki-memory-section" aria-label="编译任务与内容体检">
      <div className="kb-auto-compile-bar">
        <div className="kb-auto-compile-left">
          <label className="wiki-switch">
            <span><AppIcon name="sparkles" size={16} />新文档自动编译</span>
            <input
              type="checkbox"
              role="switch"
              checked={overview?.enabled ?? false}
              disabled={busy || !overview}
              onChange={(event) => onToggleEnabled(event.target.checked)}
            />
          </label>
          <p>{wikiAutomationMessage(overview)}</p>
        </div>
        <div className="wiki-compile-bar-actions">
          {pendingCount > 0 && (
            <button
              type="button"
              className="wiki-primary"
              disabled={busy || !canCompile}
              onClick={onCompileAll}
            >
              <AppIcon name="sparkles" size={15} />
              一键编译待处理（{pendingCount} 份）
            </button>
          )}
          <button type="button" onClick={onOpenGlobalProgress}>
            <AppIcon name="clock" size={15} />
            全站队列与并发设置
          </button>
        </div>
      </div>

      <div className="kb-subtab-bar" role="tablist" aria-label="任务与体检切换">
        <button
          type="button"
          role="tab"
          aria-selected={subTab === 'jobs'}
          className={subTab === 'jobs' ? 'is-active' : ''}
          onClick={() => setSubTab('jobs')}
        >
          <AppIcon name="clock" size={15} />
          <span>编译任务</span>
          <strong>{overview?.jobs.length ?? 0}</strong>
          {running && <i className="wiki-live-dot" aria-label="有正在执行的任务" />}
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={subTab === 'issues'}
          className={subTab === 'issues' ? 'is-active' : ''}
          onClick={() => setSubTab('issues')}
        >
          <AppIcon name="check" size={15} />
          <span>内容体检</span>
          <strong>{openIssuesCount}</strong>
          {openIssuesCount > 0 && <i className="wiki-conflict-dot" aria-label="有待处理体检问题" />}
        </button>
      </div>

      {subTab === 'jobs' ? (
        <>
          {running && <p className="wiki-muted">正在自动刷新任务进度（每 2 秒）…</p>}
          {overview && overview.jobs.length > 0 ? (
            <WikiJobList
              jobs={overview.jobs}
              enabled={overview.enabled}
              busy={busy}
              onRetry={onRetryJob}
            />
          ) : overview ? (
            <div className="wiki-simple-empty">
              <AppIcon name="clock" size={30} />
              <h3>还没有编译任务</h3>
              <p>前往「文档与编译」上传文档或一键编译已有文档，执行进度会实时显示在这里。</p>
              <div className="wiki-empty-actions">
                <button type="button" onClick={onOpenDocs}>前往「文档与编译」</button>
              </div>
            </div>
          ) : (
            <p className="wiki-loading" role="status">正在读取任务记录…</p>
          )}
        </>
      ) : (
        <>
          <div className="wiki-toolbar">
            <button
              type="button"
              disabled={busy || !overview?.enabled}
              onClick={() => onStartLint(false)}
            >
              检查结构
            </button>
            <button
              type="button"
              className="wiki-primary"
              disabled={busy || !overview?.enabled}
              onClick={() => onStartLint(true)}
            >
              检查结构与语义
            </button>
            <select
              aria-label="问题状态"
              value={issueStatus}
              onChange={(event) => {
                setIssueStatus(event.target.value)
                setIssueCursor('')
              }}
            >
              {['open', 'resolved', 'dismissed', ''].map((value) => (
                <option key={value} value={value}>
                  {value ? wikiStatusLabel(value) : '全部问题'}
                </option>
              ))}
            </select>
            <button type="button" disabled={issuesLoading} onClick={() => void loadIssues()}>
              <AppIcon name="refresh" size={15} />
              刷新
            </button>
          </div>
          {!overview?.enabled && <p className="wiki-muted">请先开启上方的“新文档自动编译”，再运行内容体检。</p>}
          {issueError && <p className="wiki-error wiki-inline-feedback" role="alert">{issueError}</p>}
          {issuesLoading && !issues.items.length && <p className="wiki-loading" role="status">正在读取体检问题…</p>}
          {issues.items.map((issue) => (
            <article className="wiki-issue" key={issue.id}>
              <div className="wiki-memory-card-title">
                <span
                  className="wiki-status-pill"
                  data-status={issue.severity === 'high' || issue.type === 'explicit-rule-conflict' ? 'conflict' : issue.status}
                >
                  {wikiStatusLabel(issue.type)}
                </span>
                <strong>{wikiStatusLabel(issue.status)}</strong>
              </div>
              <p>{issue.reason}</p>
              <div className="wiki-toolbar">
                {(issue.pageIds ?? []).map((id) => (
                  <button key={id} type="button" onClick={() => onOpenPage(id)}>查看关联页 {id}</button>
                ))}
                {(issue.factIds ?? []).map((id) => (
                  <button key={id} type="button" onClick={() => onOpenFact(id)}>查看关联事实 {id}</button>
                ))}
                {(issue.ruleIds ?? []).map((id) => (
                  <button key={id} type="button" onClick={() => onOpenRule(id)}>查看关联硬口径 {id}</button>
                ))}
                {issue.status === 'open' ? (
                  <>
                    <button type="button" disabled={issueBusy} onClick={() => void handleUpdateIssue(issue, 'resolved')}>标记解决</button>
                    <button type="button" disabled={issueBusy} onClick={() => void handleUpdateIssue(issue, 'dismissed')}>忽略</button>
                  </>
                ) : (
                  <button type="button" disabled={issueBusy} onClick={() => void handleUpdateIssue(issue, 'open')}>重新打开</button>
                )}
              </div>
            </article>
          ))}
          {!issuesLoading && issues.items.length === 0 && (
            <div className="wiki-simple-empty">
              <AppIcon name="check" size={30} />
              <h3>暂无符合条件的体检问题</h3>
              <p>检查失效链接、过期来源以及与 L1 顶层硬口径的冲突。</p>
            </div>
          )}
          {(issueCursor || issues.nextCursor) && (
            <div className="wiki-pagination">
              {issueCursor && <button type="button" onClick={() => setIssueCursor('')}>问题首页</button>}
              {issues.nextCursor && <button type="button" onClick={() => setIssueCursor(issues.nextCursor)}>下一页问题</button>}
            </div>
          )}
        </>
      )}
    </section>
  )
}
