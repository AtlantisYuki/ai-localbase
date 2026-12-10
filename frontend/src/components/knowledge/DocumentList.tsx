import type { DocumentItem, KnowledgeBaseDocumentHealth } from '../../App'
import type { WikiJob } from '../../services/api'
import AppIcon from '../common/AppIcon'
import { formatFriendlyTaskError, formatTaskSubprogress } from '../common/BackgroundTaskDrawer'
import { getDocumentPage } from './documentListPagination'

interface DocumentListProps {
  documents: DocumentItem[]
  filteredDocuments: DocumentItem[]
  page: number
  knowledgeBaseId: string
  activeDocumentId: string | null
  isBrowsingActiveKnowledgeBase: boolean
  healthByDocumentId: Map<string, KnowledgeBaseDocumentHealth>
  /** 各文档的 AI 学习状态（pending/succeeded/skipped/queued/running/failed）。 */
  compileStates?: Record<string, string>
  /** 文档 ID 到最近失败任务的映射，用于在文件行内直接展示失败原因与重试入口。 */
  failedJobByDocId?: Map<string, WikiJob>
  /** 文档 ID 到运行中/排队任务的映射，用于在文件行内实时展示「子任务：X/Y」。 */
  activeJobByDocId?: Map<string, WikiJob>
  documentDetailLoadingId: string | null
  reindexingDocumentId: string | null
  selectedIds: string[]
  batchBusy: boolean
  onToggleSelection: (id: string) => void
  onToggleSelectAllVisible?: (ids: string[], checked: boolean) => void
  onSelectDocument: (knowledgeBaseId: string, documentId: string | null) => void
  onOpenDocumentDetail: (knowledgeBaseId: string, documentId: string) => void
  onReindexDocument: (knowledgeBaseId: string, documentId: string) => void
  onRetryDocumentLearning?: (job: WikiJob) => void
  onRemoveDocument: (knowledgeBaseId: string, documentId: string) => void
  onPageChange: (page: number) => void
}

interface UnifiedDocStatus {
  text: string
  tone: 'success' | 'info' | 'accent' | 'danger' | 'warning' | 'neutral'
  pulse?: boolean
}

/** 将底层的搜索索引状态与 AI 学习状态合并为单个用户一眼能看懂的综合状态。 */
export function resolveUnifiedDocStatus(
  doc: DocumentItem,
  health: KnowledgeBaseDocumentHealth | undefined,
  learnState: string | undefined,
): UnifiedDocStatus {
  if (doc.status === 'processing') {
    return { text: '建立索引中…', tone: 'info', pulse: true }
  }
  if (doc.status === 'failed' || doc.indexError || health?.needsReindex) {
    return { text: '搜索索引异常', tone: 'warning' }
  }
  if (learnState === 'running') return { text: 'AI 学习中…', tone: 'info', pulse: true }
  if (learnState === 'queued') return { text: '排队学习中', tone: 'info', pulse: true }
  if (learnState === 'failed') return { text: '学习失败', tone: 'danger' }
  if (learnState === 'succeeded') return { text: '已学完', tone: 'success' }
  if (learnState === 'skipped') return { text: '仅原文搜索', tone: 'neutral' }
  if (learnState === 'pending') return { text: '待 AI 学习', tone: 'accent' }
  return { text: '可搜索', tone: 'success' }
}

/** 清爽表格风原始文件列表：复选框 + 文件名/元信息 + 单一状态胶囊 + 右对齐操作。 */
const DocumentList = ({
  documents,
  filteredDocuments,
  page,
  knowledgeBaseId,
  activeDocumentId,
  isBrowsingActiveKnowledgeBase,
  healthByDocumentId,
  compileStates,
  failedJobByDocId,
  activeJobByDocId,
  documentDetailLoadingId,
  reindexingDocumentId,
  selectedIds,
  batchBusy,
  onToggleSelection,
  onToggleSelectAllVisible,
  onSelectDocument,
  onOpenDocumentDetail,
  onReindexDocument,
  onRetryDocumentLearning,
  onRemoveDocument,
  onPageChange,
}: DocumentListProps) => {
  const visibleDocumentPage = getDocumentPage(filteredDocuments, page, 50)
  const visibleIds = visibleDocumentPage.items.map((doc) => doc.id)
  const allVisibleSelected =
    visibleIds.length > 0 && visibleIds.every((id) => selectedIds.includes(id))

  if (documents.length === 0) {
    return (
      <div className="v2-empty-card">
        <AppIcon name="file" size={28} />
        <strong>这个知识库还是空的</strong>
        <p>点击上方「上传文件」或直接把 Markdown / PDF / Excel 拖到这里即可。</p>
      </div>
    )
  }

  if (filteredDocuments.length === 0) {
    return (
      <div className="v2-empty-card">
        <AppIcon name="search" size={26} />
        <strong>没有符合当前筛选条件的文件</strong>
        <p>可以清空关键词或切换状态筛选试试。</p>
      </div>
    )
  }

  return (
    <div className="v2-file-table">
      <div className="v2-file-table-head">
        <div>
          {onToggleSelectAllVisible && (
            <input
              type="checkbox"
              className="v2-check"
              aria-label="全选当前页文件"
              checked={allVisibleSelected}
              disabled={batchBusy}
              onChange={(event) => onToggleSelectAllVisible(visibleIds, event.target.checked)}
            />
          )}
        </div>
        <div>文件名称</div>
        <div>学习状态</div>
        <div className="is-right">操作</div>
      </div>

      {visibleDocumentPage.items.map((doc) => {
        const health = healthByDocumentId.get(doc.id)
        const learnState = compileStates?.[doc.id]
        const unified = resolveUnifiedDocStatus(doc, health, learnState)
        const failedJob = failedJobByDocId?.get(doc.id)
        const activeJob = activeJobByDocId?.get(doc.id)
        const activeSubprogress = (learnState === 'running' || learnState === 'queued') && activeJob
          ? formatTaskSubprogress(activeJob)
          : null
        const needsReindex = Boolean(health?.needsReindex || doc.indexError || doc.status === 'failed')
        const issueMessage = doc.indexError
          || health?.recommendation
          || (learnState === 'failed' && failedJob?.error ? formatFriendlyTaskError(failedJob.error) : '')
        const isActive = isBrowsingActiveKnowledgeBase && activeDocumentId === doc.id

        return (
          <div
            key={doc.id}
            className={`v2-file-row${learnState === 'failed' || needsReindex ? ' is-failed' : ''}${isActive ? ' is-selected' : ''}`}
          >
            <div>
              <input
                type="checkbox"
                className="v2-check"
                aria-label={`选择 ${doc.name}`}
                checked={selectedIds.includes(doc.id)}
                disabled={batchBusy}
                onChange={() => onToggleSelection(doc.id)}
              />
            </div>

            <div className="v2-file-main">
              <div className="v2-file-title-row">
                <button
                  type="button"
                  className="v2-file-name"
                  onClick={() => onOpenDocumentDetail(knowledgeBaseId, doc.id)}
                  title={doc.name}
                >
                  {doc.name}
                </button>
              </div>
              <div className="v2-file-meta">
                <span>{new Date(doc.uploadedAt).toLocaleDateString('zh-CN')}</span>
                <span>·</span>
                <span>{doc.sizeLabel}</span>
                <span>·</span>
                <span>{health?.chunkCount ?? doc.chunkCount ?? 0} 段</span>
                {isActive && <span className="v2-file-active-tag">当前对话范围</span>}
              </div>
              {issueMessage && <div className="v2-file-err">{issueMessage}</div>}
            </div>

            <div className="v2-file-status">
              <span className={`v2-pill is-${unified.tone}`} title={activeSubprogress?.detail}>
                {unified.pulse && <span className="v2-pulse-dot" aria-hidden="true" />}
                {activeSubprogress ? `${unified.text.replace(/…$/, '')} · ${activeSubprogress.label}` : unified.text}
              </span>
            </div>

            <div className="v2-file-ops">
              {learnState === 'failed' && failedJob && onRetryDocumentLearning && (
                <button
                  type="button"
                  className="v2-btn v2-btn-sm v2-btn-danger-soft"
                  disabled={batchBusy}
                  onClick={() => onRetryDocumentLearning(failedJob)}
                  title="重新让 AI 学习这份文件"
                >
                  重试学习
                </button>
              )}
              {needsReindex && (
                <button
                  type="button"
                  className="v2-btn v2-btn-sm"
                  disabled={batchBusy || reindexingDocumentId !== null}
                  onClick={() => onReindexDocument(knowledgeBaseId, doc.id)}
                  title="修复这份文件的搜索索引"
                >
                  {reindexingDocumentId === doc.id ? '修复中…' : '修复索引'}
                </button>
              )}
              <button
                type="button"
                className="v2-btn v2-btn-sm v2-btn-ghost"
                disabled={documentDetailLoadingId === doc.id}
                onClick={() => onOpenDocumentDetail(knowledgeBaseId, doc.id)}
                title="查看文件原文与分段"
              >
                {documentDetailLoadingId === doc.id ? '…' : '查看'}
              </button>
              <button
                type="button"
                className="v2-btn v2-btn-sm v2-btn-ghost v2-hover-only"
                onClick={() => onSelectDocument(knowledgeBaseId, doc.id)}
                title="仅围绕这份文件提问"
                aria-label={`围绕 ${doc.name} 提问`}
              >
                <AppIcon name="message" size={13} />
              </button>
              <button
                type="button"
                className="v2-btn v2-btn-sm v2-btn-ghost v2-hover-only"
                aria-label={`删除 ${doc.name}`}
                disabled={batchBusy}
                onClick={() => onRemoveDocument(knowledgeBaseId, doc.id)}
                title="删除文件"
              >
                <AppIcon name="x" size={14} />
              </button>
            </div>
          </div>
        )
      })}

      {filteredDocuments.length > 50 && (
        <div className="v2-file-pagination" aria-label="文件分页">
          <span>共 {filteredDocuments.length} 份文件</span>
          <div className="v2-toolbar-group">
            <button
              type="button"
              className="v2-btn v2-btn-sm"
              disabled={visibleDocumentPage.page === 1}
              onClick={() => onPageChange(Math.max(1, visibleDocumentPage.page - 1))}
            >
              上一页
            </button>
            <strong>第 {visibleDocumentPage.page} / {visibleDocumentPage.pageCount} 页</strong>
            <button
              type="button"
              className="v2-btn v2-btn-sm"
              disabled={visibleDocumentPage.page === visibleDocumentPage.pageCount}
              onClick={() => onPageChange(Math.min(visibleDocumentPage.pageCount, visibleDocumentPage.page + 1))}
            >
              下一页
            </button>
          </div>
        </div>
      )}
    </div>
  )
}

export default DocumentList
