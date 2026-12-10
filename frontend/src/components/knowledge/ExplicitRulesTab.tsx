import { useCallback, useEffect, useRef, useState, type FormEvent } from 'react'
import type { DocumentItem } from '../../App'
import {
  archiveExplicitRule,
  fetchExplicitRules,
  upsertExplicitRule,
  type ExplicitRule,
} from '../../services/api'
import AppIcon from '../common/AppIcon'

interface ExplicitRulesTabProps {
  knowledgeBaseId: string
  sourceDocuments: DocumentItem[]
  focusRuleId?: string | null
  onChanged?: () => void
  formatTime: (value: string) => string
}

type FormMode = 'create' | 'edit' | 'supersede'

const MAX_RULE_TITLE = 120
const MAX_RULE_BODY = 600
const MAX_ACTIVE_RULES = 50

function todayISO(): string {
  return new Date().toISOString().slice(0, 10)
}

/** 管理当前知识库的权威规则：支持新增、编辑、新版本替代与停用。 */
export default function ExplicitRulesTab({
  knowledgeBaseId,
  sourceDocuments,
  focusRuleId,
  onChanged,
  formatTime,
}: ExplicitRulesTabProps) {
  const [status, setStatus] = useState<'active' | 'archived' | 'all'>('active')
  const [moduleFilter, setModuleFilter] = useState('')
  const [query, setQuery] = useState('')
  const [debouncedModuleFilter, setDebouncedModuleFilter] = useState('')
  const [debouncedQuery, setDebouncedQuery] = useState('')
  const [rules, setRules] = useState<ExplicitRule[]>([])
  const [loading, setLoading] = useState(false)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')

  const [formOpen, setFormOpen] = useState(false)
  const [formMode, setFormMode] = useState<FormMode>('create')
  const [editingId, setEditingId] = useState('')
  const [supersedesId, setSupersedesId] = useState('')
  const [moduleValue, setModuleValue] = useState('')
  const [titleValue, setTitleValue] = useState('')
  const [ruleValue, setRuleValue] = useState('')
  const [priorityValue, setPriorityValue] = useState(0)
  const [effectiveDateValue, setEffectiveDateValue] = useState(todayISO())
  const [selectedSourceDocIds, setSelectedSourceDocIds] = useState<string[]>([])

  const [archivingRuleId, setArchivingRuleId] = useState<string | null>(null)
  const [archiveReason, setArchiveReason] = useState('')

  const requestSeq = useRef(0)

  useEffect(() => {
    if (!moduleFilter.trim() && !query.trim()) {
      setDebouncedModuleFilter('')
      setDebouncedQuery('')
      return
    }
    const timer = window.setTimeout(() => {
      setDebouncedModuleFilter(moduleFilter.trim())
      setDebouncedQuery(query.trim())
    }, 250)
    return () => window.clearTimeout(timer)
  }, [moduleFilter, query])

  const loadRules = useCallback(async (signal?: AbortSignal) => {
    const seq = ++requestSeq.current
    setLoading(true)
    setError('')
    try {
      const response = await fetchExplicitRules(
        knowledgeBaseId,
        { status, module: debouncedModuleFilter, query: debouncedQuery },
        signal,
      )
      if (seq === requestSeq.current && !signal?.aborted) {
        setRules(response.items ?? [])
      }
    } catch (reason) {
      if (seq === requestSeq.current && !signal?.aborted) {
        setError(reason instanceof Error ? reason.message : '读取权威规则失败')
      }
    } finally {
      if (seq === requestSeq.current && !signal?.aborted) {
        setLoading(false)
      }
    }
  }, [knowledgeBaseId, status, debouncedModuleFilter, debouncedQuery])

  useEffect(() => {
    const controller = new AbortController()
    void loadRules(controller.signal)
    return () => controller.abort()
  }, [loadRules])

  useEffect(() => {
    if (focusRuleId) {
      setStatus('all')
      setQuery(focusRuleId)
      setDebouncedQuery(focusRuleId)
    }
  }, [focusRuleId])

  function openCreateForm() {
    setFormMode('create')
    setEditingId('')
    setSupersedesId('')
    setModuleValue('')
    setTitleValue('')
    setRuleValue('')
    setPriorityValue(0)
    setEffectiveDateValue(todayISO())
    setSelectedSourceDocIds([])
    setError('')
    setNotice('')
    setFormOpen(true)
  }

  function openEditForm(rule: ExplicitRule) {
    setFormMode('edit')
    setEditingId(rule.id)
    setSupersedesId(rule.supersedesId ?? '')
    setModuleValue(rule.module ?? '')
    setTitleValue(rule.title)
    setRuleValue(rule.rule)
    setPriorityValue(rule.priority ?? 0)
    setEffectiveDateValue(rule.effectiveDate || todayISO())
    setSelectedSourceDocIds(rule.sourceDocIds ?? [])
    setError('')
    setNotice('')
    setFormOpen(true)
  }

  function openSupersedeForm(oldRule: ExplicitRule) {
    setFormMode('supersede')
    setEditingId('')
    setSupersedesId(oldRule.id)
    setModuleValue(oldRule.module ?? '')
    setTitleValue(oldRule.title)
    setRuleValue(oldRule.rule)
    setPriorityValue(oldRule.priority ?? 0)
    setEffectiveDateValue(todayISO())
    setSelectedSourceDocIds(oldRule.sourceDocIds ?? [])
    setError('')
    setNotice('')
    setFormOpen(true)
  }

  function toggleSourceDoc(docId: string) {
    setSelectedSourceDocIds((current) =>
      current.includes(docId) ? current.filter((item) => item !== docId) : [...current, docId],
    )
  }

  async function handleSubmit(event: FormEvent) {
    event.preventDefault()
    const trimmedTitle = titleValue.trim()
    const trimmedRule = ruleValue.trim()
    if (!trimmedTitle || !trimmedRule) {
      setError('请填写规则标题和规则正文。')
      return
    }
    setBusy(true)
    setError('')
    setNotice('')
    try {
      const response = await upsertExplicitRule(knowledgeBaseId, {
        id: formMode === 'edit' ? editingId : undefined,
        module: moduleValue.trim(),
        title: trimmedTitle,
        rule: trimmedRule,
        priority: Number.isFinite(priorityValue) ? priorityValue : 0,
        effectiveDate: effectiveDateValue.trim() || undefined,
        sourceDocIds: selectedSourceDocIds,
        confirmedBy: 'web',
        supersedesId: formMode === 'supersede' ? supersedesId : undefined,
      })
      setFormOpen(false)
      await loadRules()
      onChanged?.()
      if (formMode === 'supersede') {
        setNotice(`已启用新规则 ${response.rule.id}，并自动停用旧规则 ${supersedesId}。`)
      } else if (formMode === 'edit') {
        setNotice(`已更新权威规则「${response.rule.title}」。`)
      } else {
        setNotice(`已新增权威规则「${response.rule.title}」。`)
      }
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '保存权威规则失败')
    } finally {
      setBusy(false)
    }
  }

  async function handleConfirmArchive(rule: ExplicitRule) {
    const trimmedReason = archiveReason.trim()
    if (!trimmedReason) {
      setError('停用规则请填写简单原因。')
      return
    }
    setBusy(true)
    setError('')
    setNotice('')
    try {
      await archiveExplicitRule(knowledgeBaseId, rule.id, trimmedReason)
      setArchivingRuleId(null)
      setArchiveReason('')
      await loadRules()
      onChanged?.()
      setNotice(`已停用权威规则「${rule.title}」。`)
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '停用失败')
    } finally {
      setBusy(false)
    }
  }

  const ruleRuneCount = Array.from(ruleValue.trim()).length
  const titleRuneCount = Array.from(titleValue.trim()).length
  const docNameById = new Map(sourceDocuments.map((doc) => [doc.id, doc.name]))

  return (
    <section className="v2-section-stack" aria-label="权威规则管理">
      <div className="v2-toolbar">
        <div>
          <strong className="v2-section-title">权威规则（最高优先级）</strong>
          <p className="v2-section-desc">
            AI 回答命中本库时会强制优先遵守，后台学习不会自动改写；若新文件与这里冲突会自动拦截等你确认（上限 {MAX_ACTIVE_RULES} 条）。
          </p>
        </div>
        <button type="button" className="v2-btn v2-btn-primary" disabled={busy} onClick={openCreateForm}>
          <AppIcon name="plus" size={15} />
          新增规则
        </button>
      </div>

      <div className="v2-toolbar">
        <div className="v2-toolbar-group">
          <select
            className="v2-select"
            aria-label="规则状态"
            value={status}
            onChange={(event) => setStatus(event.target.value as 'active' | 'archived' | 'all')}
          >
            <option value="active">生效中</option>
            <option value="archived">已停用</option>
            <option value="all">全部</option>
          </select>
          <div className="v2-search-box" style={{ width: 170 }}>
            <AppIcon name="search" size={14} />
            <input
              className="v2-input"
              aria-label="按模块筛选规则"
              placeholder="按模块筛选…"
              value={moduleFilter}
              onChange={(event) => setModuleFilter(event.target.value)}
            />
          </div>
          <div className="v2-search-box" style={{ width: 220 }}>
            <AppIcon name="search" size={14} />
            <input
              className="v2-input"
              aria-label="搜索权威规则"
              placeholder="搜索标题、正文…"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
            />
          </div>
        </div>
        <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" disabled={loading || busy} onClick={() => void loadRules()} aria-label="刷新规则">
          <AppIcon name="refresh" size={14} />
        </button>
      </div>

      {error && <p className="v2-inline-msg is-error" role="alert">{error}</p>}
      {notice && <p className="v2-inline-msg is-success" role="status">{notice}</p>}

      {formOpen && (
        <form className="v2-card" onSubmit={(event) => void handleSubmit(event)}>
          <div className="v2-toolbar">
            <strong>
              {formMode === 'create' && '新增权威规则'}
              {formMode === 'edit' && `编辑规则 · ${editingId}`}
              {formMode === 'supersede' && `用新版本替代旧规则 · ${supersedesId}`}
            </strong>
            <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => setFormOpen(false)}>取消</button>
          </div>
          {formMode === 'supersede' && (
            <p className="v2-muted">提交后将启用一条新规则，并自动把旧规则 {supersedesId} 标记为已停用，保留历史追溯。</p>
          )}
          <div className="v2-form-grid">
            <div className="v2-field">
              <label>所属模块</label>
              <input className="v2-input" maxLength={80} placeholder="例如：对外接口、费率计算" value={moduleValue} onChange={(event) => setModuleValue(event.target.value)} />
            </div>
            <div className="v2-field">
              <label>规则标题（{titleRuneCount}/{MAX_RULE_TITLE}）*</label>
              <input className="v2-input" required placeholder="简短明确的规则名称" value={titleValue} onChange={(event) => setTitleValue(event.target.value)} />
            </div>
            <div className="v2-field">
              <label>生效日期</label>
              <input className="v2-input" type="date" value={effectiveDateValue} onChange={(event) => setEffectiveDateValue(event.target.value)} />
            </div>
            <div className="v2-field">
              <label>优先级权重（越大越靠前）</label>
              <input className="v2-input" type="number" value={priorityValue} onChange={(event) => setPriorityValue(Number(event.target.value))} />
            </div>
          </div>
          <div className="v2-field">
            <label>规则正文（{ruleRuneCount}/{MAX_RULE_BODY}）*</label>
            <textarea
              className="v2-textarea"
              required
              rows={4}
              placeholder="用明确短句写清现行规则、边界条件与禁止事项…"
              value={ruleValue}
              onChange={(event) => setRuleValue(event.target.value)}
            />
          </div>
          {sourceDocuments.length > 0 && (
            <details className="v2-source-picker">
              <summary>关联原始文件（已选 {selectedSourceDocIds.length} 份，可选）</summary>
              <div className="v2-source-options">
                {sourceDocuments.map((doc) => (
                  <label key={doc.id}>
                    <input
                      type="checkbox"
                      className="v2-check"
                      checked={selectedSourceDocIds.includes(doc.id)}
                      onChange={() => toggleSourceDoc(doc.id)}
                    />
                    <span>{doc.name}</span>
                  </label>
                ))}
              </div>
            </details>
          )}
          <div className="v2-toolbar-group">
            <button type="submit" className="v2-btn v2-btn-primary" disabled={busy}>
              {busy ? '保存中…' : formMode === 'supersede' ? '确认替代并生效' : '保存规则'}
            </button>
            <button type="button" className="v2-btn" disabled={busy} onClick={() => setFormOpen(false)}>取消</button>
          </div>
        </form>
      )}

      {loading && !rules.length && <p className="v2-muted" role="status">正在读取权威规则…</p>}

      <div className="v2-card-stack">
        {rules.map((rule) => {
          const isHighlighted = Boolean(focusRuleId && focusRuleId === rule.id)
          const isArchiving = archivingRuleId === rule.id
          return (
            <article
              key={rule.id}
              className={`v2-card is-rule${isHighlighted ? ' is-highlighted' : ''}`}
            >
              <div className="v2-card-head">
                <div className="v2-card-title">
                  <span className={`v2-pill is-${rule.status === 'active' ? 'success' : 'neutral'}`}>
                    {rule.status === 'active' ? '生效中' : '已停用'}
                  </span>
                  {rule.module && <span className="v2-tag">{rule.module}</span>}
                  <strong>{rule.title}</strong>
                </div>
                <div className="v2-toolbar-group v2-card-date">
                  {rule.effectiveDate && <span>生效 {rule.effectiveDate}</span>}
                  {typeof rule.priority === 'number' && rule.priority !== 0 && <span>权重 {rule.priority}</span>}
                </div>
              </div>
              <p className="v2-card-body">{rule.rule}</p>
              <div className="v2-card-foot">
                <div className="v2-toolbar-group v2-muted">
                  {rule.sourceDocIds && rule.sourceDocIds.length > 0 && (
                    <span>关联文件：{rule.sourceDocIds.map((docId) => docNameById.get(docId) ?? docId).join('、')}</span>
                  )}
                  <span>更新于 {formatTime(rule.updatedAt)}</span>
                </div>
                <div className="v2-toolbar-group">
                  {rule.status === 'active' ? (
                    <>
                      <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" disabled={busy} onClick={() => openEditForm(rule)}>编辑</button>
                      <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" disabled={busy} onClick={() => openSupersedeForm(rule)}>新版本替代</button>
                      <button
                        type="button"
                        className="v2-btn v2-btn-sm v2-btn-ghost"
                        disabled={busy}
                        onClick={() => {
                          setArchivingRuleId(isArchiving ? null : rule.id)
                          setArchiveReason('')
                        }}
                      >
                        停用
                      </button>
                    </>
                  ) : (
                    <button type="button" className="v2-btn v2-btn-sm" disabled={busy} onClick={() => openEditForm(rule)}>重新启用</button>
                  )}
                </div>
              </div>
              {rule.archiveReason && <p className="v2-muted">停用说明：{rule.archiveReason}</p>}
              {isArchiving && (
                <div className="v2-inline-box">
                  <div className="v2-field">
                    <label>停用原因 *</label>
                    <input
                      className="v2-input"
                      placeholder="说明为什么停用这条规则…"
                      value={archiveReason}
                      onChange={(event) => setArchiveReason(event.target.value)}
                    />
                  </div>
                  <div className="v2-toolbar-group">
                    <button type="button" className="v2-btn v2-btn-sm v2-btn-primary" disabled={busy} onClick={() => void handleConfirmArchive(rule)}>
                      确认停用
                    </button>
                    <button type="button" className="v2-btn v2-btn-sm" disabled={busy} onClick={() => setArchivingRuleId(null)}>取消</button>
                  </div>
                </div>
              )}
            </article>
          )
        })}
      </div>

      {!loading && rules.length === 0 && (
        <div className="v2-empty-card">
          <AppIcon name="key" size={28} />
          <strong>还没有权威规则</strong>
          <p>
            把不容出错的现行口径、计算公式与接口规范写在这里，AI 回答时将始终优先遵守；也可以在「AI 知识 → 要点清单」中一键设为权威规则。
          </p>
          <button type="button" className="v2-btn v2-btn-primary" onClick={openCreateForm}>
            <AppIcon name="plus" size={14} />
            新增第一条规则
          </button>
        </div>
      )}
    </section>
  )
}
