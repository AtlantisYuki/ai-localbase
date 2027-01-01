import { useCallback, useEffect, useRef, useState, type FormEvent } from 'react'
import {
  fetchExplicitRules,
  fetchWikiFactDetail,
  fetchWikiFacts,
  promoteWikiFact,
  updateWikiFact,
  wikiRequest,
  type ExplicitRule,
  type WikiFact,
  type WikiFactDetailResponse,
  type WikiSourceContent,
  type WikiSourceRef,
} from '../../services/api'
import AppIcon from '../common/AppIcon'

interface WikiFactsTabProps {
  knowledgeBaseId: string
  focusFactId?: string | null
  pendingCount?: number
  canCompile?: boolean
  compileBusy?: boolean
  onCompileAll?: () => void
  onOpenSources?: () => void
  onOpenJobs?: () => void
  onChanged?: () => void
  onOpenRule?: (ruleId: string) => void
  statusLabel: (value: string) => string
  formatTime: (value: string) => string
}

const FACT_STATUS_OPTIONS = [
  { value: 'active', label: '生效中' },
  { value: 'conflict', label: '有冲突' },
  { value: 'superseded', label: '已被新版取代' },
  { value: 'archived', label: '已停用' },
  { value: 'all', label: '全部' },
] as const

/** AI 要点清单：查看结构化结论、追踪版本演进、处理冲突并一键设为权威规则。 */
export default function WikiFactsTab({
  knowledgeBaseId,
  focusFactId,
  pendingCount = 0,
  canCompile = false,
  compileBusy = false,
  onCompileAll,
  onOpenSources,
  onOpenJobs,
  onChanged,
  onOpenRule,
  statusLabel,
  formatTime,
}: WikiFactsTabProps) {
  const [status, setStatus] = useState<string>('active')
  const [entityFilter, setEntityFilter] = useState('')
  const [query, setQuery] = useState('')
  const [debouncedEntityFilter, setDebouncedEntityFilter] = useState('')
  const [debouncedQuery, setDebouncedQuery] = useState('')
  const [cursor, setCursor] = useState('')
  const [facts, setFacts] = useState<WikiFact[]>([])
  const [total, setTotal] = useState(0)
  const [nextCursor, setNextCursor] = useState('')
  const [summary, setSummary] = useState<Record<string, number>>({})
  const [loading, setLoading] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')

  const [selectedDetailId, setSelectedDetailId] = useState<string | null>(null)
  const [detail, setDetail] = useState<WikiFactDetailResponse | null>(null)
  const [detailLoading, setDetailLoading] = useState(false)
  const [sourcePreview, setSourcePreview] = useState<WikiSourceContent | null>(null)

  const [editingFact, setEditingFact] = useState<WikiFact | null>(null)
  const [editStatus, setEditStatus] = useState('active')
  const [editEntity, setEditEntity] = useState('')
  const [editAttribute, setEditAttribute] = useState('')
  const [editStatement, setEditStatement] = useState('')
  const [editEffectiveDate, setEditEffectiveDate] = useState('')
  const [editReason, setEditReason] = useState('')

  const [promotingFact, setPromotingFact] = useState<WikiFact | null>(null)
  const [promoteModule, setPromoteModule] = useState('')
  const [promoteTitle, setPromoteTitle] = useState('')
  const [promotePriority, setPromotePriority] = useState(0)
  const [promoteSupersedesId, setPromoteSupersedesId] = useState('')
  const [activeExplicitRules, setActiveExplicitRules] = useState<ExplicitRule[]>([])

  const listSeq = useRef(0)
  const detailSeq = useRef(0)

  useEffect(() => {
    if (!entityFilter.trim() && !query.trim()) {
      setDebouncedEntityFilter('')
      setDebouncedQuery('')
      return
    }
    const timer = window.setTimeout(() => {
      setDebouncedEntityFilter(entityFilter.trim())
      setDebouncedQuery(query.trim())
    }, 250)
    return () => window.clearTimeout(timer)
  }, [entityFilter, query])

  const loadFacts = useCallback(async (signal?: AbortSignal) => {
    const seq = ++listSeq.current
    setLoading(true)
    setError('')
    try {
      const response = await fetchWikiFacts(
        knowledgeBaseId,
        { status, entity: debouncedEntityFilter, query: debouncedQuery, cursor, limit: 20 },
        signal,
      )
      if (seq === listSeq.current && !signal?.aborted) {
        setFacts(response.items ?? [])
        setTotal(response.total ?? 0)
        setNextCursor(response.nextCursor ?? '')
        setSummary(response.summary ?? {})
      }
    } catch (reason) {
      if (seq === listSeq.current && !signal?.aborted) {
        setError(reason instanceof Error ? reason.message : '读取 AI 要点失败')
      }
    } finally {
      if (seq === listSeq.current && !signal?.aborted) {
        setLoading(false)
      }
    }
  }, [knowledgeBaseId, status, debouncedEntityFilter, debouncedQuery, cursor])

  useEffect(() => {
    const controller = new AbortController()
    void loadFacts(controller.signal)
    return () => controller.abort()
  }, [loadFacts])

  const openDetail = useCallback(async (factId: string) => {
    const seq = ++detailSeq.current
    setSelectedDetailId(factId)
    setDetail(null)
    setSourcePreview(null)
    setDetailLoading(true)
    setError('')
    try {
      const response = await fetchWikiFactDetail(knowledgeBaseId, factId)
      if (seq === detailSeq.current) setDetail(response)
    } catch (reason) {
      if (seq === detailSeq.current) {
        setError(reason instanceof Error ? reason.message : '读取要点出处失败')
      }
    } finally {
      if (seq === detailSeq.current) setDetailLoading(false)
    }
  }, [knowledgeBaseId])

  useEffect(() => {
    if (focusFactId) {
      setStatus('all')
      setQuery(focusFactId)
      setDebouncedQuery(focusFactId)
      setCursor('')
      void openDetail(focusFactId)
    }
  }, [focusFactId, openDetail])

  function startEdit(fact: WikiFact) {
    setPromotingFact(null)
    setEditingFact(fact)
    setEditStatus(fact.status)
    setEditEntity(fact.entity)
    setEditAttribute(fact.attribute)
    setEditStatement(fact.statement)
    setEditEffectiveDate(fact.effectiveDate ?? '')
    setEditReason('')
    setError('')
    setNotice('')
  }

  async function startPromote(fact: WikiFact) {
    setEditingFact(null)
    setPromotingFact(fact)
    setPromoteModule(fact.entity)
    setPromoteTitle(fact.attribute)
    setPromotePriority(0)
    setPromoteSupersedesId('')
    setError('')
    setNotice('')
    try {
      const rulesResp = await fetchExplicitRules(knowledgeBaseId, { status: 'active' })
      setActiveExplicitRules(rulesResp.items ?? [])
    } catch {
      setActiveExplicitRules([])
    }
  }

  async function handleSaveEdit(event: FormEvent) {
    event.preventDefault()
    if (!editingFact) return
    const trimmedReason = editReason.trim()
    if (!trimmedReason) {
      setError('修改要点或状态请填写简短说明。')
      return
    }
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const result = await updateWikiFact(knowledgeBaseId, editingFact.id, {
        status: editStatus,
        reason: trimmedReason,
        entity: editEntity.trim(),
        attribute: editAttribute.trim(),
        statement: editStatement.trim(),
        effectiveDate: editEffectiveDate.trim() || undefined,
      })
      setEditingFact(null)
      await loadFacts()
      if (selectedDetailId === result.fact.id) await openDetail(result.fact.id)
      onChanged?.()
      setNotice(`已更新要点（当前状态：${statusLabel(result.fact.status)}），搜索结果已同步。`)
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '更新要点失败')
    } finally {
      setBusy(false)
    }
  }

  async function handleConfirmPromote(event: FormEvent) {
    event.preventDefault()
    if (!promotingFact) return
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const result = await promoteWikiFact(knowledgeBaseId, promotingFact.id, {
        module: promoteModule.trim() || undefined,
        title: promoteTitle.trim() || undefined,
        priority: Number.isFinite(promotePriority) ? promotePriority : 0,
        confirmedBy: 'web-promotion',
        supersedesId: promoteSupersedesId || undefined,
      })
      setPromotingFact(null)
      await loadFacts()
      onChanged?.()
      setNotice(`已将要点升格为权威规则「${result.rule.title}」，原要点已自动归档避免重复占坑。`)
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '设为权威规则失败')
    } finally {
      setBusy(false)
    }
  }

  async function loadSourceRef(ref: WikiSourceRef) {
    setBusy(true)
    setError('')
    try {
      const content = await wikiRequest<WikiSourceContent>(
        knowledgeBaseId,
        `/sources/${encodeURIComponent(ref.documentId)}/revisions/${encodeURIComponent(ref.checksum)}`,
      )
      setSourcePreview(content)
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '读取原文快照失败')
    } finally {
      setBusy(false)
    }
  }

  // 现行列表同时展示待更新的要点，数量需与列表一致。
  const activeCount = (summary.active ?? 0) + (summary.factsStale ?? 0)
  const allCount =
    activeCount +
    (summary.conflict ?? 0) +
    (summary.superseded ?? 0) +
    (summary.archived ?? 0)

  const pillTone = (factStatus: string) => {
    if (factStatus === 'active') return 'success'
    if (factStatus === 'conflict') return 'danger'
    if (factStatus === 'superseded') return 'warning'
    return 'neutral'
  }

  return (
    <section className="v2-section-stack" aria-label="AI 要点清单">
      <div className="v2-toolbar">
        <div>
          <strong className="v2-section-title">AI 要点清单</strong>
          <p className="v2-section-desc">
            AI 从原始文件中自动提炼的结构化结论；文件更新时只替换发生变化的单条要点，不影响其他未变内容。
          </p>
        </div>
        <div className="v2-toolbar-group">
          {pendingCount > 0 && onCompileAll && (
            <button
              type="button"
              className="v2-btn v2-btn-primary"
              disabled={compileBusy || !canCompile}
              onClick={onCompileAll}
            >
              <AppIcon name="sparkles" size={14} />
              让 AI 学习待处理文件（{pendingCount} 份）
            </button>
          )}
          <span className="v2-pill is-neutral">共 {total} 条</span>
        </div>
      </div>

      <div className="v2-toolbar">
        <div className="v2-chip-row" role="tablist" aria-label="要点状态筛选">
          {FACT_STATUS_OPTIONS.map((option) => {
            const count =
              option.value === 'all' ? allCount : option.value === 'active' ? activeCount : (summary[option.value] ?? 0)
            return (
              <button
                key={option.value}
                type="button"
                role="tab"
                aria-selected={status === option.value}
                className={`v2-filter-chip${status === option.value ? ' is-active' : ''}`}
                onClick={() => {
                  setStatus(option.value)
                  setCursor('')
                }}
              >
                <span>{option.label}</span>
                <span>{count}</span>
              </button>
            )
          })}
        </div>

        <div className="v2-toolbar-group">
          <div className="v2-search-box" style={{ width: 170 }}>
            <AppIcon name="search" size={14} />
            <input
              aria-label="按模块筛选要点"
              className="v2-input"
              placeholder="按模块筛选…"
              value={entityFilter}
              onChange={(event) => {
                setEntityFilter(event.target.value)
                setCursor('')
              }}
            />
          </div>
          <div className="v2-search-box" style={{ width: 200 }}>
            <AppIcon name="search" size={14} />
            <input
              aria-label="搜索要点"
              className="v2-input"
              placeholder="搜索关键词或结论…"
              value={query}
              onChange={(event) => {
                setQuery(event.target.value)
                setCursor('')
              }}
            />
          </div>
          <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" disabled={loading || busy} onClick={() => void loadFacts()} aria-label="刷新要点">
            <AppIcon name="refresh" size={14} />
          </button>
        </div>
      </div>

      {error && <p className="v2-inline-msg is-error" role="alert">{error}</p>}
      {notice && <p className="v2-inline-msg is-success" role="status">{notice}</p>}
      {loading && !facts.length && <p className="v2-muted" role="status">正在读取 AI 要点…</p>}

      <div className="v2-card-stack">
        {facts.map((fact) => {
          const isDetailOpen = selectedDetailId === fact.id
          const isEditing = editingFact?.id === fact.id
          const isPromoting = promotingFact?.id === fact.id
          const isHighlighted = Boolean(focusFactId && focusFactId === fact.id)
          const canPromote = fact.status === 'active' && fact.freshness === 'fresh'

          return (
            <article
              key={fact.id}
              className={`v2-card${fact.status === 'conflict' ? ' is-conflict' : ''}${isHighlighted ? ' is-highlighted' : ''}`}
            >
              <div className="v2-card-head">
                <div className="v2-card-title">
                  <span className={`v2-pill is-${pillTone(fact.status)}`}>
                    {statusLabel(fact.status)}
                  </span>
                  {fact.freshness !== 'fresh' && (
                    <span className="v2-pill is-warning">
                      {statusLabel(fact.freshness)}
                    </span>
                  )}
                  <span className="v2-tag">{fact.entity}</span>
                  <strong>{fact.attribute}</strong>
                </div>
                {fact.effectiveDate && <span className="v2-card-date">生效 {fact.effectiveDate}</span>}
              </div>

              <p className="v2-card-body">{fact.statement}</p>

              {fact.conflictRuleId && (
                <div className="v2-alert-strip is-danger">
                  <div className="v2-alert-strip-left">
                    <span>与权威规则 <code>{fact.conflictRuleId}</code> 存在冲突，已暂停自动覆盖。</span>
                  </div>
                  {onOpenRule && (
                    <button type="button" className="v2-btn v2-btn-sm" onClick={() => onOpenRule(fact.conflictRuleId!)}>
                      查看该规则
                    </button>
                  )}
                </div>
              )}

              <div className="v2-card-foot">
                <div className="v2-toolbar-group v2-muted">
                  {fact.supersedesId && (
                    <button type="button" className="v2-link-btn" onClick={() => void openDetail(fact.supersedesId!)}>
                      取代旧版 {fact.supersedesId}
                    </button>
                  )}
                  {fact.supersededBy && (
                    <button type="button" className="v2-link-btn" onClick={() => void openDetail(fact.supersededBy!)}>
                      已被 {fact.supersededBy} 取代{fact.supersededAt ? `（${fact.supersededAt}）` : ''}
                    </button>
                  )}
                  {fact.promotedRuleId && (
                    onOpenRule ? (
                      <button type="button" className="v2-link-btn" onClick={() => onOpenRule(fact.promotedRuleId!)}>
                        已升格为权威规则 {fact.promotedRuleId}
                      </button>
                    ) : (
                      <span>已升格为权威规则 {fact.promotedRuleId}</span>
                    )
                  )}
                  <span>更新于 {formatTime(fact.updatedAt)}</span>
                </div>
                <div className="v2-toolbar-group">
                  <button
                    type="button"
                    className="v2-btn v2-btn-sm v2-btn-ghost"
                    disabled={busy}
                    onClick={() => {
                      if (isDetailOpen) {
                        setSelectedDetailId(null)
                        setDetail(null)
                        setSourcePreview(null)
                      } else {
                        void openDetail(fact.id)
                      }
                    }}
                  >
                    {isDetailOpen ? '收起出处' : '出处与演进'}
                  </button>
                  <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" disabled={busy} onClick={() => startEdit(fact)}>
                    {fact.status === 'conflict' ? '确认处理' : '编辑状态'}
                  </button>
                  {canPromote && (
                    <button
                      type="button"
                      className="v2-btn v2-btn-sm v2-btn-soft"
                      disabled={busy}
                      onClick={() => void startPromote(fact)}
                    >
                      设为权威规则
                    </button>
                  )}
                </div>
              </div>

              {fact.resolutionNote && <p className="v2-muted">处理说明：{fact.resolutionNote}</p>}

              {isEditing && (
                <form className="v2-inline-box" onSubmit={(event) => void handleSaveEdit(event)}>
                  <h4>{fact.status === 'conflict' ? '确认如何处理该冲突要点' : '编辑要点内容与状态'}</h4>
                  <div className="v2-form-grid">
                    <div className="v2-field">
                      <label>状态</label>
                      <select className="v2-select" value={editStatus} onChange={(event) => setEditStatus(event.target.value)}>
                        <option value="active">生效中（回答时参考）</option>
                        <option value="conflict">有冲突（暂不参与回答）</option>
                        <option value="superseded">已被新版取代（移出回答）</option>
                        <option value="archived">已停用（移出回答）</option>
                      </select>
                    </div>
                    <div className="v2-field">
                      <label>生效日期</label>
                      <input className="v2-input" type="date" value={editEffectiveDate} onChange={(event) => setEditEffectiveDate(event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label>模块 / 对象</label>
                      <input className="v2-input" value={editEntity} onChange={(event) => setEditEntity(event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label>要点项</label>
                      <input className="v2-input" value={editAttribute} onChange={(event) => setEditAttribute(event.target.value)} />
                    </div>
                  </div>
                  <div className="v2-field">
                    <label>结论正文</label>
                    <textarea className="v2-textarea" rows={3} value={editStatement} onChange={(event) => setEditStatement(event.target.value)} />
                  </div>
                  <div className="v2-field">
                    <label>修改说明 *</label>
                    <input className="v2-input" required placeholder="简单记录确认、修改或停用原因…" value={editReason} onChange={(event) => setEditReason(event.target.value)} />
                  </div>
                  <div className="v2-toolbar-group">
                    <button type="submit" className="v2-btn v2-btn-sm v2-btn-primary" disabled={busy}>
                      {busy ? '保存中…' : '保存更改'}
                    </button>
                    <button type="button" className="v2-btn v2-btn-sm" disabled={busy} onClick={() => setEditingFact(null)}>取消</button>
                  </div>
                </form>
              )}

              {isPromoting && (
                <form className="v2-inline-box" onSubmit={(event) => void handleConfirmPromote(event)}>
                  <h4>设为本库权威规则</h4>
                  <p className="v2-muted">设为权威规则后，AI 回答本库问题时将始终优先遵守，后台学习不会自动改写。</p>
                  <div className="v2-form-grid">
                    <div className="v2-field">
                      <label>所属模块</label>
                      <input className="v2-input" value={promoteModule} onChange={(event) => setPromoteModule(event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label>规则标题</label>
                      <input className="v2-input" value={promoteTitle} onChange={(event) => setPromoteTitle(event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label>优先级权重</label>
                      <input className="v2-input" type="number" value={promotePriority} onChange={(event) => setPromotePriority(Number(event.target.value))} />
                    </div>
                    <div className="v2-field">
                      <label>可选：替代某条旧规则</label>
                      <select className="v2-select" value={promoteSupersedesId} onChange={(event) => setPromoteSupersedesId(event.target.value)}>
                        <option value="">不替代，作为新规则加入</option>
                        {activeExplicitRules.map((rule) => (
                          <option key={rule.id} value={rule.id}>{rule.title}</option>
                        ))}
                      </select>
                    </div>
                  </div>
                  <div className="v2-toolbar-group">
                    <button type="submit" className="v2-btn v2-btn-sm v2-btn-primary" disabled={busy}>
                      {busy ? '保存中…' : '确认设为权威规则'}
                    </button>
                    <button type="button" className="v2-btn v2-btn-sm" disabled={busy} onClick={() => setPromotingFact(null)}>取消</button>
                  </div>
                </form>
              )}

              {isDetailOpen && (
                <div className="v2-inline-box">
                  {detailLoading && <p className="v2-muted">正在加载版本演进与原文摘录…</p>}
                  {detail && detail.fact.id === fact.id && (
                    <>
                      {detail.conflictRule && (
                        <div className="v2-compare-grid">
                          <div className="v2-compare-col is-protected">
                            <small>现行权威规则（受保护）</small>
                            <strong>{detail.conflictRule.title}</strong>
                            <p>{detail.conflictRule.rule}</p>
                          </div>
                          <div className="v2-compare-col">
                            <small>新文件提炼出的要点（待确认）</small>
                            <strong>{detail.fact.entity} · {detail.fact.attribute}</strong>
                            <p>{detail.fact.statement}</p>
                          </div>
                        </div>
                      )}

                      {(detail.supersedes || detail.supersededBy) && (
                        <div className="v2-lineage-list">
                          <strong>版本演进记录</strong>
                          {detail.supersedes && (
                            <div className="v2-lineage-row">
                              <span className="v2-pill is-neutral">旧版本</span>
                              <span>{detail.supersedes.statement}</span>
                              <small>{detail.supersedes.effectiveDate || '—'}</small>
                            </div>
                          )}
                          <div className="v2-lineage-row is-current">
                            <span className="v2-pill is-info">当前查看</span>
                            <span>{detail.fact.statement}</span>
                            <small>{detail.fact.effectiveDate || '—'}</small>
                          </div>
                          {detail.supersededBy && (
                            <div className="v2-lineage-row">
                              <span className="v2-pill is-success">更新版本</span>
                              <span>{detail.supersededBy.statement}</span>
                              <small>{detail.supersededBy.effectiveDate || '—'}</small>
                            </div>
                          )}
                        </div>
                      )}

                      <div className="v2-evidence-list">
                        <strong>原文佐证摘录</strong>
                        {(detail.fact.sourceRefs ?? []).map((ref, idx) => {
                          const missing = detail.missingSources.includes(ref.documentId)
                          return (
                            <div key={`${ref.documentId}-${idx}`} className="v2-evidence-item">
                              <blockquote>{ref.quote}</blockquote>
                              <button
                                type="button"
                                className="v2-btn v2-btn-sm"
                                disabled={busy || missing}
                                onClick={() => void loadSourceRef(ref)}
                              >
                                {missing ? '原始文件已删除' : '查看原文快照'}
                              </button>
                            </div>
                          )
                        })}
                        {sourcePreview && (
                          <div className="v2-snapshot-box">
                            <div className="v2-toolbar">
                              <strong>{sourcePreview.name}</strong>
                              <button type="button" className="v2-btn v2-btn-sm" onClick={() => setSourcePreview(null)}>关闭快照</button>
                            </div>
                            <pre>{sourcePreview.content}</pre>
                          </div>
                        )}
                      </div>
                    </>
                  )}
                </div>
              )}
            </article>
          )
        })}
      </div>

      {!loading && facts.length === 0 && (
        <div className="v2-empty-card">
          <AppIcon name="zap" size={28} />
          <strong>暂无符合条件的 AI 要点</strong>
          <p>
            {pendingCount > 0
              ? `本库有 ${pendingCount} 份原始文件尚未学习，点击下方按钮即可自动提炼要点与版本演进。`
              : '上传原始文件并让 AI 学习后，提炼出的结构化要点会自动出现在这里。'}
          </p>
          {(onCompileAll || onOpenSources || onOpenJobs) && (
            <div className="v2-toolbar-group">
              {pendingCount > 0 && onCompileAll && (
                <button
                  type="button"
                  className="v2-btn v2-btn-primary"
                  disabled={compileBusy || !canCompile}
                  onClick={onCompileAll}
                >
                  <AppIcon name="sparkles" size={14} />
                  让 AI 学习待处理文件（{pendingCount} 份）
                </button>
              )}
              {onOpenSources && (
                <button type="button" className="v2-btn" onClick={onOpenSources}>
                  去「原始文件」挑选
                </button>
              )}
              {onOpenJobs && (
                <button type="button" className="v2-btn v2-btn-ghost" onClick={onOpenJobs}>
                  查看后台任务
                </button>
              )}
            </div>
          )}
        </div>
      )}

      {(cursor || nextCursor) && (
        <div className="v2-toolbar-group">
          {cursor && <button type="button" className="v2-btn v2-btn-sm" onClick={() => setCursor('')}>回到首页</button>}
          {nextCursor && <button type="button" className="v2-btn v2-btn-sm" onClick={() => setCursor(nextCursor)}>下一页</button>}
        </div>
      )}
    </section>
  )
}
