import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import {
  fetchExplicitRules,
  fetchWikiFactDetail,
  fetchWikiFacts,
  updateWikiFact,
  wikiRequest,
  type ExplicitRule,
  type WikiFact,
  type WikiIssue,
  type WikiList,
} from '../../services/api'
import AppIcon from '../common/AppIcon'

interface KnowledgeConflictsTabProps {
  knowledgeBaseId: string
  enabled: boolean
  busy: boolean
  onRunDeepCheck: (semantic: boolean) => void
  onOpenPage: (pageId: string) => void
  onOpenFact: (factId: string) => void
  onOpenRule: (ruleId: string) => void
  onChanged?: () => void
}

const issueTypeLabel = (type: string): string => {
  const map: Record<string, string> = {
    'explicit-rule-conflict': '与权威规则冲突',
    'suspected-contradiction': '新旧口径存在矛盾',
    'stale-source': '原始文件已更新',
    'missing-source': '原始文件已删除',
    'broken-link': '关联链接失效',
    'duplicate-title': '总结标题重复',
    'unsupported-claim': '缺少原文佐证',
  }
  return map[type] ?? type
}

const factStatusMeta = (status: string): { label: string; tone: string } => {
  if (status === 'active') return { label: '当前生效中', tone: 'success' }
  if (status === 'conflict') return { label: '冲突待确认', tone: 'danger' }
  if (status === 'superseded') return { label: '已被新版取代', tone: 'warning' }
  if (status === 'archived') return { label: '已停用', tone: 'neutral' }
  return { label: status, tone: 'neutral' }
}

/** 统一「待确认」裁决面板：并排展示涉事要点/规则正文，按钮直接挂在对应方案卡片内，一键完成生效+淘汰+关闭提醒。 */
export default function KnowledgeConflictsTab({
  knowledgeBaseId,
  enabled,
  busy,
  onRunDeepCheck,
  onOpenPage,
  onOpenFact,
  onOpenRule,
  onChanged,
}: KnowledgeConflictsTabProps) {
  const [conflictFacts, setConflictFacts] = useState<WikiFact[]>([])
  const [issues, setIssues] = useState<WikiList<WikiIssue>>({ items: [], total: 0, nextCursor: '' })
  const [factMap, setFactMap] = useState<Record<string, WikiFact>>({})
  const [ruleMap, setRuleMap] = useState<Record<string, ExplicitRule>>({})
  const [issueStatus, setIssueStatus] = useState<'open' | 'resolved' | 'dismissed'>('open')
  const [loading, setLoading] = useState(false)
  const [actionBusy, setActionBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const seqRef = useRef(0)

  const loadAll = useCallback(async (signal?: AbortSignal) => {
    const seq = ++seqRef.current
    setLoading(true)
    setError('')
    try {
      const [factsRes, issuesRes, rulesRes] = await Promise.all([
        fetchWikiFacts(knowledgeBaseId, { status: 'conflict', limit: 50 }, signal),
        wikiRequest<WikiList<WikiIssue>>(
          knowledgeBaseId,
          `/issues?${new URLSearchParams({ status: issueStatus })}`,
          'GET',
          undefined,
          signal,
        ),
        fetchExplicitRules(knowledgeBaseId, { status: 'all' }, signal).catch(() => ({ items: [] as ExplicitRule[] })),
      ])
      if (seq !== seqRef.current || signal?.aborted) return

      const conflictItems = factsRes.items ?? []
      const nextFactMap: Record<string, WikiFact> = {}
      for (const fact of conflictItems) {
        nextFactMap[fact.id] = fact
      }

      const nextRuleMap: Record<string, ExplicitRule> = {}
      for (const rule of rulesRes.items ?? []) {
        nextRuleMap[rule.id] = rule
      }

      // 收集所有问题引用的要点 ID，补齐尚未拿到的要点正文（如当前生效中的旧要点）。
      const missingFactIds = new Set<string>()
      for (const issue of issuesRes.items ?? []) {
        for (const fid of issue.factIds ?? []) {
          if (!nextFactMap[fid]) missingFactIds.add(fid)
        }
      }
      if (missingFactIds.size > 0) {
        const fetched = await Promise.all(
          [...missingFactIds].map(async (fid) => {
            try {
              const detail = await fetchWikiFactDetail(knowledgeBaseId, fid, signal)
              return detail.fact
            } catch {
              return null
            }
          }),
        )
        if (seq !== seqRef.current || signal?.aborted) return
        for (const fact of fetched) {
          if (fact) nextFactMap[fact.id] = fact
        }
      }

      setConflictFacts(conflictItems)
      setIssues(issuesRes)
      setFactMap(nextFactMap)
      setRuleMap(nextRuleMap)
    } catch (reason) {
      if (seq === seqRef.current && !signal?.aborted) {
        setError(reason instanceof Error ? reason.message : '读取待确认项失败')
      }
    } finally {
      if (seq === seqRef.current && !signal?.aborted) {
        setLoading(false)
      }
    }
  }, [knowledgeBaseId, issueStatus])

  useEffect(() => {
    const controller = new AbortController()
    void loadAll(controller.signal)
    return () => controller.abort()
  }, [loadAll])

  /** 已在「待确认」问题卡片里并排展示的冲突要点，不再重复单列，避免用户看到两张重复卡片。 */
  const coveredConflictFactIds = useMemo(() => {
    const ids = new Set<string>()
    if (issueStatus !== 'open') return ids
    for (const issue of issues.items) {
      for (const fid of issue.factIds ?? []) {
        ids.add(fid)
      }
    }
    return ids
  }, [issues.items, issueStatus])

  const standaloneConflictFacts = useMemo(
    () => (issueStatus === 'open' ? conflictFacts.filter((fact) => !coveredConflictFactIds.has(fact.id)) : []),
    [conflictFacts, coveredConflictFactIds, issueStatus],
  )

  /** 独立冲突要点裁决：明确指定生效或停用该条要点。 */
  async function handleResolveStandaloneFact(fact: WikiFact, nextStatus: 'active' | 'archived') {
    setActionBusy(true)
    setError('')
    setNotice('')
    try {
      await updateWikiFact(knowledgeBaseId, fact.id, {
        status: nextStatus,
        reason: nextStatus === 'active'
          ? `人工确认采纳 ${fact.id}（${fact.entity} · ${fact.attribute}）为生效要点`
          : `人工确认停用冲突要点 ${fact.id}（${fact.entity} · ${fact.attribute}）`,
      })
      setNotice(
        nextStatus === 'active'
          ? `已采纳 ${fact.id}（${fact.entity} · ${fact.attribute}）并生效。`
          : `已停用 ${fact.id}（${fact.entity} · ${fact.attribute}），原规则不受影响。`,
      )
      await loadAll()
      onChanged?.()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '处理冲突要点失败')
    } finally {
      setActionBusy(false)
    }
  }

  /** 多要点矛盾一键裁决：胜出要点设为 active，其余落败要点设为 superseded（移出检索），并自动将提醒标为已处理。 */
  async function handlePickWinningFact(issue: WikiIssue, winner: WikiFact, losers: WikiFact[]) {
    setActionBusy(true)
    setError('')
    setNotice('')
    try {
      const loserLabel = losers.map((item) => item.id).join('、')
      const summaryReason = losers.length > 0
        ? `人工裁决：以 ${winner.id} 为准，淘汰 ${loserLabel}`
        : `人工裁决：确认保留 ${winner.id} 生效`

      if (winner.status !== 'active') {
        await updateWikiFact(knowledgeBaseId, winner.id, {
          status: 'active',
          reason: summaryReason,
        })
      }
      for (const loser of losers) {
        if (loser.status !== 'superseded' && loser.status !== 'archived') {
          await updateWikiFact(knowledgeBaseId, loser.id, {
            status: 'superseded',
            reason: `已被人工裁决采纳的 ${winner.id} 取代`,
          })
        }
      }
      await wikiRequest(knowledgeBaseId, `/issues/${encodeURIComponent(issue.id)}`, 'PATCH', {
        status: 'resolved',
        reason: summaryReason,
      })
      setNotice(
        losers.length > 0
          ? `裁决完成：已保留 ${winner.id} 生效，淘汰 ${loserLabel}（已移出搜索），并关闭提醒。`
          : `裁决完成：已确认 ${winner.id} 生效并关闭提醒。`,
      )
      await loadAll()
      onChanged?.()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '执行一键裁决失败')
    } finally {
      setActionBusy(false)
    }
  }

  /** 单要点问题直接淘汰该要点并关闭提醒。 */
  async function handleRetireFactAndClose(issue: WikiIssue, fact: WikiFact) {
    setActionBusy(true)
    setError('')
    setNotice('')
    try {
      const reason = `人工裁决：停用/淘汰过时要点 ${fact.id}`
      if (fact.status !== 'superseded' && fact.status !== 'archived') {
        await updateWikiFact(knowledgeBaseId, fact.id, {
          status: 'superseded',
          reason,
        })
      }
      await wikiRequest(knowledgeBaseId, `/issues/${encodeURIComponent(issue.id)}`, 'PATCH', {
        status: 'resolved',
        reason,
      })
      setNotice(`已淘汰 ${fact.id}（已移出搜索），并关闭提醒。`)
      await loadAll()
      onChanged?.()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '淘汰要点失败')
    } finally {
      setActionBusy(false)
    }
  }

  async function handleResolveIssue(issue: WikiIssue, nextStatus: 'resolved' | 'dismissed' | 'open', customReason?: string) {
    setActionBusy(true)
    setError('')
    setNotice('')
    try {
      const defaultReason = customReason
        ?? (nextStatus === 'resolved'
          ? '已人工确认并处理'
          : nextStatus === 'dismissed'
            ? '已人工确认无需处理'
            : '重新打开待确认')
      await wikiRequest(knowledgeBaseId, `/issues/${encodeURIComponent(issue.id)}`, 'PATCH', {
        status: nextStatus,
        reason: defaultReason,
      })
      await loadAll()
      onChanged?.()
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '更新状态失败')
    } finally {
      setActionBusy(false)
    }
  }

  const totalDisplayed = standaloneConflictFacts.length + issues.items.length

  return (
    <section className="v2-section-stack" aria-label="待确认矛盾与异常">
      <div className="v2-toolbar">
        <div className="v2-chip-row" role="tablist" aria-label="处理状态筛选">
          {([
            ['open', '待确认'],
            ['resolved', '已处理'],
            ['dismissed', '已忽略'],
          ] as const).map(([val, label]) => (
            <button
              key={val}
              type="button"
              role="tab"
              aria-selected={issueStatus === val}
              className={`v2-filter-chip${issueStatus === val ? ' is-active' : ''}`}
              onClick={() => setIssueStatus(val)}
            >
              {label}
            </button>
          ))}
        </div>

        <div className="v2-toolbar-group">
          <button
            type="button"
            className="v2-btn v2-btn-sm"
            disabled={busy || actionBusy || !enabled}
            onClick={() => onRunDeepCheck(false)}
          >
            快速扫描
          </button>
          <button
            type="button"
            className="v2-btn v2-btn-sm v2-btn-soft"
            disabled={busy || actionBusy || !enabled}
            onClick={() => onRunDeepCheck(true)}
          >
            <AppIcon name="sparkles" size={13} />
            AI 深度查矛盾
          </button>
          <button
            type="button"
            className="v2-btn v2-btn-sm v2-btn-ghost"
            disabled={loading || actionBusy}
            onClick={() => void loadAll()}
            aria-label="刷新待确认列表"
          >
            <AppIcon name="refresh" size={14} />
          </button>
        </div>
      </div>

      {error && <p className="v2-inline-msg is-error" role="alert">{error}</p>}
      {notice && <p className="v2-inline-msg is-success" role="status">{notice}</p>}

      {/* 1. 独立冲突要点（未挂在具体矛盾提醒下的冲突项），带关联权威规则并排对比 */}
      {standaloneConflictFacts.length > 0 && (
        <div className="v2-card-stack">
          {standaloneConflictFacts.map((fact) => {
            const linkedRule = fact.conflictRuleId ? ruleMap[fact.conflictRuleId] : undefined
            const srcDocs = [...new Set((fact.sourceRefs ?? []).map((ref) => ref.documentId))]
            return (
              <article key={fact.id} className="v2-card is-conflict">
                <div className="v2-card-head">
                  <div className="v2-card-title">
                    <span className="v2-pill is-danger">待确认要点</span>
                    <span className="v2-tag">{fact.entity}</span>
                    <strong>{fact.attribute}</strong>
                    <code className="v2-code-id">{fact.id}</code>
                  </div>
                  {fact.effectiveDate && <span className="v2-card-date">生效 {fact.effectiveDate}</span>}
                </div>

                {linkedRule ? (
                  <div className="v2-compare-grid">
                    <div className="v2-compare-col is-protected">
                      <div className="v2-compare-head">
                        <span className="v2-pill is-accent">现行权威规则（受保护）</span>
                        <code className="v2-code-id">{linkedRule.id}</code>
                      </div>
                      <strong>{linkedRule.title}</strong>
                      <p>{linkedRule.rule}</p>
                      <div className="v2-compare-actions">
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm"
                          disabled={actionBusy}
                          onClick={() => void handleResolveStandaloneFact(fact, 'archived')}
                        >
                          维持现行规则（停用 {fact.id}）
                        </button>
                      </div>
                    </div>

                    <div className="v2-compare-col">
                      <div className="v2-compare-head">
                        <span className="v2-pill is-danger">新文件待确认要点</span>
                        <code className="v2-code-id">{fact.id}</code>
                      </div>
                      <strong>{fact.entity} · {fact.attribute}</strong>
                      <p>{fact.statement}</p>
                      {srcDocs.length > 0 && <small className="v2-muted">来源文档：{srcDocs.join('、')}</small>}
                      <div className="v2-compare-actions">
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm v2-btn-primary"
                          disabled={actionBusy}
                          onClick={() => void handleResolveStandaloneFact(fact, 'active')}
                        >
                          采纳新要点（{fact.id}）生效
                        </button>
                      </div>
                    </div>
                  </div>
                ) : (
                  <>
                    <p className="v2-card-body">{fact.statement}</p>
                    {fact.resolutionNote && <p className="v2-muted">{fact.resolutionNote}</p>}
                    <div className="v2-card-foot">
                      <span className="v2-muted">
                        要点编号 {fact.id}{srcDocs.length > 0 ? ` · 来源 ${srcDocs.join('、')}` : ''}
                      </span>
                      <div className="v2-toolbar-group">
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm v2-btn-primary"
                          disabled={actionBusy}
                          onClick={() => void handleResolveStandaloneFact(fact, 'active')}
                        >
                          采纳 {fact.id} 并生效
                        </button>
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm"
                          disabled={actionBusy}
                          onClick={() => void handleResolveStandaloneFact(fact, 'archived')}
                        >
                          停用 {fact.id}
                        </button>
                        <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => onOpenFact(fact.id)}>
                          查看原文出处
                        </button>
                      </div>
                    </div>
                  </>
                )}
              </article>
            )
          })}
        </div>
      )}

      {/* 2. 矛盾与异常裁决卡片：直接并排呈现涉事要点内容与对应裁决按钮 */}
      {issues.items.length > 0 && (
        <div className="v2-card-stack">
          {issues.items.map((issue) => {
            const linkedFacts = (issue.factIds ?? [])
              .map((fid) => factMap[fid])
              .filter((item): item is WikiFact => Boolean(item))
            const linkedRules = (issue.ruleIds ?? [])
              .map((rid) => ruleMap[rid])
              .filter((item): item is ExplicitRule => Boolean(item))
            const isMultiFactCompare = linkedFacts.length >= 2

            return (
              <article
                key={issue.id}
                className={`v2-card${issue.severity === 'high' || issue.type === 'explicit-rule-conflict' || isMultiFactCompare ? ' is-conflict' : ''}`}
              >
                <div className="v2-card-head">
                  <div className="v2-card-title">
                    <span className={`v2-pill is-${issue.severity === 'high' || issue.type === 'explicit-rule-conflict' ? 'danger' : 'warning'}`}>
                      {issueTypeLabel(issue.type)}
                    </span>
                    {linkedFacts.length > 0 && (
                      <strong>{linkedFacts[0].entity} · {linkedFacts[0].attribute}</strong>
                    )}
                  </div>
                </div>

                <p className="v2-card-body">{issue.reason}</p>

                {/* 多要点并排对比：每个方案卡片内自带「以此条为准」按钮，绝不会搞混对象 */}
                {linkedFacts.length > 0 && (
                  <div className={isMultiFactCompare ? 'v2-compare-grid' : 'v2-card-stack'}>
                    {linkedFacts.map((fact, idx) => {
                      const st = factStatusMeta(fact.status)
                      const otherFacts = linkedFacts.filter((other) => other.id !== fact.id)
                      const srcDocs = [...new Set((fact.sourceRefs ?? []).map((ref) => ref.documentId))]
                      const optionLabel = isMultiFactCompare ? `方案 ${String.fromCharCode(65 + idx)}` : '关联要点'

                      return (
                        <div
                          key={fact.id}
                          className={`v2-compare-col${fact.status === 'active' ? ' is-protected' : ''}`}
                        >
                          <div className="v2-compare-head">
                            <span className={`v2-pill is-${st.tone}`}>
                              {optionLabel} · {st.label}
                            </span>
                            <code className="v2-code-id">{fact.id}</code>
                            {fact.effectiveDate && <span className="v2-card-date">{fact.effectiveDate}</span>}
                          </div>
                          <strong>{fact.entity} · {fact.attribute}</strong>
                          <p>{fact.statement}</p>
                          {srcDocs.length > 0 && (
                            <small className="v2-muted">来源文档：{srcDocs.join('、')}</small>
                          )}

                          {issue.status === 'open' && (
                            <div className="v2-compare-actions">
                              {isMultiFactCompare ? (
                                <button
                                  type="button"
                                  className="v2-btn v2-btn-sm v2-btn-primary"
                                  disabled={actionBusy}
                                  onClick={() => void handlePickWinningFact(issue, fact, otherFacts)}
                                >
                                  以 {fact.id} 为准（淘汰 {otherFacts.map((o) => o.id).join('、')}）
                                </button>
                              ) : (
                                <>
                                  <button
                                    type="button"
                                    className="v2-btn v2-btn-sm v2-btn-primary"
                                    disabled={actionBusy}
                                    onClick={() => void handlePickWinningFact(issue, fact, [])}
                                  >
                                    保留 {fact.id} 生效并关闭
                                  </button>
                                  {fact.status !== 'superseded' && fact.status !== 'archived' && (
                                    <button
                                      type="button"
                                      className="v2-btn v2-btn-sm v2-btn-danger-soft"
                                      disabled={actionBusy}
                                      onClick={() => void handleRetireFactAndClose(issue, fact)}
                                    >
                                      淘汰 {fact.id} 并关闭
                                    </button>
                                  )}
                                </>
                              )}
                              <button
                                type="button"
                                className="v2-btn v2-btn-sm v2-btn-ghost"
                                onClick={() => onOpenFact(fact.id)}
                              >
                                查看出处
                              </button>
                            </div>
                          )}
                        </div>
                      )
                    })}
                  </div>
                )}

                {linkedRules.length > 0 && (
                  <div className="v2-card-stack">
                    {linkedRules.map((rule) => (
                      <div key={rule.id} className="v2-compare-col is-protected">
                        <div className="v2-compare-head">
                          <span className="v2-pill is-accent">关联权威规则</span>
                          <code className="v2-code-id">{rule.id}</code>
                        </div>
                        <strong>{rule.title}</strong>
                        <p>{rule.rule}</p>
                      </div>
                    ))}
                  </div>
                )}

                <div className="v2-card-foot">
                  <div className="v2-toolbar-group">
                    {(issue.pageIds ?? []).map((id) => (
                      <button key={id} type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => onOpenPage(id)}>
                        查看总结（{id}）
                      </button>
                    ))}
                    {(issue.ruleIds ?? []).map((id) => (
                      <button key={id} type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => onOpenRule(id)}>
                        查看规则（{id}）
                      </button>
                    ))}
                  </div>
                  <div className="v2-toolbar-group">
                    {issue.status === 'open' ? (
                      <>
                        {isMultiFactCompare ? (
                          <button
                            type="button"
                            className="v2-btn v2-btn-sm"
                            disabled={actionBusy}
                            onClick={() => void handleResolveIssue(issue, 'resolved', '人工确认两条并存，仅关闭提醒')}
                          >
                            两条并存（仅关提醒）
                          </button>
                        ) : (
                          <button
                            type="button"
                            className="v2-btn v2-btn-sm"
                            disabled={actionBusy}
                            onClick={() => void handleResolveIssue(issue, 'resolved')}
                          >
                            仅标记已处理
                          </button>
                        )}
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm v2-btn-ghost"
                          disabled={actionBusy}
                          onClick={() => void handleResolveIssue(issue, 'dismissed')}
                        >
                          忽略
                        </button>
                      </>
                    ) : (
                      <button
                        type="button"
                        className="v2-btn v2-btn-sm"
                        disabled={actionBusy}
                        onClick={() => void handleResolveIssue(issue, 'open')}
                      >
                        重新打开待确认
                      </button>
                    )}
                  </div>
                </div>
              </article>
            )
          })}
        </div>
      )}

      {!loading && totalDisplayed === 0 && (
        <div className="v2-empty-card">
          <AppIcon name="check" size={28} />
          <strong>{issueStatus === 'open' ? '太棒了，当前没有待确认的矛盾' : '暂无记录'}</strong>
          <p>
            {issueStatus === 'open'
              ? '如果新上传的文档与历史结论或权威规则打架，系统会自动拦下并出现在这里。'
              : '切换筛选查看其他状态的记录。'}
          </p>
        </div>
      )}
    </section>
  )
}
