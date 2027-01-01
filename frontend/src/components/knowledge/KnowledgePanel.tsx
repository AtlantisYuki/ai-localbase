import React, { ChangeEvent, useCallback, useDeferredValue, useEffect, useMemo, useRef, useState } from 'react'
import {
  DirectoryUploadTask,
  DocumentDetailResponse,
  DocumentItem,
  KnowledgeBase,
  KnowledgeScope,
  KnowledgeBaseFileUploadState,
  KnowledgeBaseHealthResponse,
} from '../../App'
import AppIcon from '../common/AppIcon'
import DocumentDetailDialog from './DocumentDetailDialog'
import DocumentList from './DocumentList'
import ExplicitRulesTab from './ExplicitRulesTab'
import KnowledgeConflictsTab from './KnowledgeConflictsTab'
import KnowledgeWikiPagesTab from './KnowledgeWikiPagesTab'
import WikiFactsTab from './WikiFactsTab'
import { formatWikiTime, wikiStatusLabel } from './WikiPanel'
import { getDocumentPage } from './documentListPagination'
import {
  debugKnowledgeBaseRetrieval,
  downloadWiki,
  wikiRequest,
  type RetrievalDebugResponse,
  type WikiBatchResult,
  type WikiJob,
  type WikiOverview,
  type WikiRetryBatchResult,
} from '../../services/api'

interface KnowledgePanelProps {
  open: boolean
  knowledgeBases: KnowledgeBase[]
  collapsedKnowledgeBases: Record<string, boolean>
  onToggleCollapse: (knowledgeBaseId: string) => void
  selectedKnowledgeBaseId: string | null
  activeKnowledgeBaseId: string | null
  /** 会话真实检索范围；浏览资料本身不改变此状态。 */
  activeKnowledgeScope: KnowledgeScope
  activeDocumentId: string | null
  onSelectKnowledgeBase: (knowledgeBaseId: string) => void
  onSelectDocument: (knowledgeBaseId: string, documentId: string | null) => void
  /** 直接带着本库跳回「对话」开始提问。 */
  onAskInChat?: (knowledgeBaseId: string) => void
  onCreateKnowledgeBase: (name: string, description: string) => void
  onDeleteKnowledgeBase: (knowledgeBaseId: string) => void
  onExportKnowledgeBase: (knowledgeBaseId: string) => void
  onUploadFiles: (knowledgeBaseId: string, files: FileList | null) => void
  onUploadDirectory: (knowledgeBaseId: string, files: FileList | null) => void
  directoryUploadTask: DirectoryUploadTask
  knowledgeBaseFileUploadStates: Record<string, KnowledgeBaseFileUploadState>
  exportingKnowledgeBaseId: string | null
  onCancelDirectoryUpload: () => void
  onContinueDirectoryUpload: () => void
  onRemoveDocument: (knowledgeBaseId: string, documentId: string) => void
  onFetchKnowledgeBaseHealth: (knowledgeBaseId: string) => Promise<KnowledgeBaseHealthResponse>
  onFetchDocumentDetail: (
    knowledgeBaseId: string,
    documentId: string,
  ) => Promise<DocumentDetailResponse>
  onReindexDocument: (knowledgeBaseId: string, documentId: string) => Promise<DocumentItem>
  onClose: () => void
  /** 从外部深链接直接定位到某篇主题总结。 */
  initialWikiTarget?: { knowledgeBaseId: string; pageId: string; revision: number } | null
  /** 同步正在阅读的主题总结到 URL。 */
  onNavigateWikiPage?: (knowledgeBaseId: string, pageId: string | null, revision: number) => void
  /** 打开全局滑出式「后台学习任务」抽屉。 */
  onOpenTaskDrawer?: (knowledgeBaseId?: string) => void
  /** 触发任务/开关变动后通知全局刷新角标。 */
  onTasksChanged?: () => void
  /** 外部任务抽屉或设置变动后自增，用于刷新本库概览。 */
  taskRefreshNonce?: number
}

type KnowledgeWorkspaceTab = 'files' | 'knowledge' | 'rules'
type KnowledgeSubView = 'facts' | 'pages' | 'conflicts'
type LearnStatusFilter = '' | 'pending' | 'failed' | 'running' | 'succeeded' | 'skipped'
type DocumentSort = 'uploadedAt:desc' | 'uploadedAt:asc' | 'name:asc' | 'name:desc' | 'size:desc' | 'size:asc'

const friendlyFactStatusLabel = (status: string): string => {
  const map: Record<string, string> = {
    active: '生效中',
    conflict: '有冲突',
    superseded: '已被新版取代',
    archived: '已停用',
    fresh: '最新',
    stale: '来源有更新',
    'missing-source': '来源已删除',
  }
  return map[status] ?? wikiStatusLabel(status)
}

/** 知识库工作台：左 228px 固定目录 + 右 85% 宽敞三标签详情区（原始文件 / AI 知识 / 权威规则）。 */
const KnowledgePanel: React.FC<KnowledgePanelProps> = ({
  open,
  knowledgeBases,
  selectedKnowledgeBaseId,
  activeKnowledgeBaseId,
  activeDocumentId,
  onSelectKnowledgeBase,
  onSelectDocument,
  onAskInChat,
  onCreateKnowledgeBase,
  onDeleteKnowledgeBase,
  onExportKnowledgeBase,
  onUploadFiles,
  onUploadDirectory,
  directoryUploadTask,
  knowledgeBaseFileUploadStates,
  exportingKnowledgeBaseId,
  onCancelDirectoryUpload,
  onContinueDirectoryUpload,
  onRemoveDocument,
  onFetchKnowledgeBaseHealth,
  onFetchDocumentDetail,
  onReindexDocument,
  initialWikiTarget,
  onNavigateWikiPage,
  onOpenTaskDrawer,
  onTasksChanged,
  taskRefreshNonce = 0,
}) => {
  const [activeTab, setActiveTab] = useState<KnowledgeWorkspaceTab>('files')
  const [knowledgeSubView, setKnowledgeSubView] = useState<KnowledgeSubView>('facts')
  const [focusRuleId, setFocusRuleId] = useState<string | null>(null)
  const [focusFactId, setFocusFactId] = useState<string | null>(null)
  const [focusPageTarget, setFocusPageTarget] = useState<{ pageId: string; revision: number } | null>(null)

  const [moreMenuOpen, setMoreMenuOpen] = useState(false)
  const [showCreateModal, setShowCreateModal] = useState(false)
  const [newName, setNewName] = useState('')
  const [newDescription, setNewDescription] = useState('')
  const [knowledgeBaseQuery, setKnowledgeBaseQuery] = useState('')
  const [documentQuery, setDocumentQuery] = useState('')
  const deferredDocumentQuery = useDeferredValue(documentQuery)
  const [learnFilter, setLearnFilter] = useState<LearnStatusFilter>('')
  const [documentSort, setDocumentSort] = useState<DocumentSort>('uploadedAt:desc')
  const [documentPage, setDocumentPage] = useState(1)

  const [showSearchModal, setShowSearchModal] = useState(false)
  const [searchQuery, setSearchQuery] = useState('')
  const [searchResult, setSearchResult] = useState<RetrievalDebugResponse | null>(null)
  const [searchError, setSearchError] = useState<string | null>(null)
  const [isSearching, setIsSearching] = useState(false)

  const [knowledgeHealth, setKnowledgeHealth] = useState<KnowledgeBaseHealthResponse | null>(null)
  const [documentDetail, setDocumentDetail] = useState<DocumentDetailResponse | null>(null)
  const [documentDetailError, setDocumentDetailError] = useState<string | null>(null)
  const [documentDetailLoadingId, setDocumentDetailLoadingId] = useState<string | null>(null)
  const [reindexingDocumentId, setReindexingDocumentId] = useState<string | null>(null)
  const [selectedDocIds, setSelectedDocIds] = useState<string[]>([])
  const [batchIndexBusy, setBatchIndexBusy] = useState(false)
  const [batchIndexResult, setBatchIndexResult] = useState<string[]>([])
  const [batchProgress, setBatchProgress] = useState<{
    total: number
    completed: number
    failed: number
    current: string
    stopped: boolean
  } | null>(null)

  const [wikiOverview, setWikiOverview] = useState<WikiOverview | null>(null)
  const [wikiBusy, setWikiBusy] = useState(false)
  const [wikiError, setWikiError] = useState('')
  const [wikiNotice, setWikiNotice] = useState('')
  const [compileBatchResult, setCompileBatchResult] = useState<WikiBatchResult | null>(null)

  const batchStop = useRef(false)
  const indexLock = useRef(false)
  const currentLibraryId = useRef(selectedKnowledgeBaseId)
  const libraryGeneration = useRef(0)
  const wikiGeneration = useRef(0)
  if (currentLibraryId.current !== selectedKnowledgeBaseId) {
    currentLibraryId.current = selectedKnowledgeBaseId
    libraryGeneration.current += 1
  }

  const [reindexFeedback, setReindexFeedback] = useState<{
    knowledgeBaseId: string
    message: string
    failed: boolean
  } | null>(null)
  const [deleteConfirmId, setDeleteConfirmId] = useState<string | null>(null)
  const [showUploadTaskDetails, setShowUploadTaskDetails] = useState(false)
  const [showFailedItems, setShowFailedItems] = useState(false)
  const [showSkippedItems, setShowSkippedItems] = useState(false)
  const directoryInputRefs = useRef<Record<string, HTMLInputElement | null>>({})
  const fetchKnowledgeHealthRef = useRef(onFetchKnowledgeBaseHealth)

  // 点击页面空白关闭右上角「···」菜单
  useEffect(() => {
    if (!moreMenuOpen) return
    const close = () => {
      setMoreMenuOpen(false)
      setDeleteConfirmId(null)
    }
    window.addEventListener('click', close)
    return () => window.removeEventListener('click', close)
  }, [moreMenuOpen])

  const handleFileChange = (knowledgeBaseId: string, event: ChangeEvent<HTMLInputElement>) => {
    onUploadFiles(knowledgeBaseId, event.target.files)
    event.target.value = ''
  }

  const handleDirectoryChange = (knowledgeBaseId: string, event: ChangeEvent<HTMLInputElement>) => {
    onUploadDirectory(knowledgeBaseId, event.target.files)
    event.target.value = ''
  }

  const registerDirectoryInput = (knowledgeBaseId: string, element: HTMLInputElement | null) => {
    directoryInputRefs.current[knowledgeBaseId] = element
    if (element) {
      element.setAttribute('webkitdirectory', '')
      element.setAttribute('directory', '')
    }
  }

  const handleOpenCreate = () => {
    setNewName('')
    setNewDescription('')
    setShowCreateModal(true)
  }

  const handleConfirmCreate = () => {
    const trimmedName = newName.trim()
    if (!trimmedName) return
    onCreateKnowledgeBase(trimmedName, newDescription.trim())
    setShowCreateModal(false)
    setNewName('')
    setNewDescription('')
  }

  const handleCancelCreate = () => {
    setShowCreateModal(false)
    setNewName('')
    setNewDescription('')
  }

  const selectedKnowledgeBase = useMemo(
    () => knowledgeBases.find((kb) => kb.id === selectedKnowledgeBaseId) ?? null,
    [knowledgeBases, selectedKnowledgeBaseId],
  )

  const sourceDocuments = useMemo(
    () => (selectedKnowledgeBase?.documents ?? []).filter((doc) => doc.kind !== 'wiki'),
    [selectedKnowledgeBase],
  )

  const canLearn = Boolean(wikiOverview?.enabled && wikiOverview?.autoCompileReady)
  const pendingCount = wikiOverview?.pendingCount ?? 0
  const wikiRunning = wikiOverview?.jobs.some((job) => job.status === 'queued' || job.status === 'running') ?? false

  const failedJobByDocId = useMemo(() => {
    const map = new Map<string, WikiJob>()
    const jobs = wikiOverview?.jobs ?? []
    const docIdByName = new Map(sourceDocuments.map((doc) => [doc.name, doc.id]))
    for (const job of jobs) {
      if (job.status !== 'failed' && job.status !== 'needs_split' && job.status !== 'partial') continue
      for (const docId of job.documentIds ?? []) {
        if (!map.has(docId)) map.set(docId, job)
      }
      for (const name of job.sourceNames ?? []) {
        const docId = docIdByName.get(name)
        if (docId && !map.has(docId)) map.set(docId, job)
      }
    }
    return map
  }, [wikiOverview, sourceDocuments])

  const activeJobByDocId = useMemo(() => {
    const map = new Map<string, WikiJob>()
    const jobs = wikiOverview?.jobs ?? []
    const docIdByName = new Map(sourceDocuments.map((doc) => [doc.name, doc.id]))
    for (const job of jobs) {
      if (job.status !== 'running' && job.status !== 'queued') continue
      for (const docId of job.documentIds ?? []) {
        if (!map.has(docId)) map.set(docId, job)
      }
      for (const name of job.sourceNames ?? []) {
        const docId = docIdByName.get(name)
        if (docId && !map.has(docId)) map.set(docId, job)
      }
    }
    return map
  }, [wikiOverview, sourceDocuments])

  const failedJobCount = useMemo(
    () =>
      (wikiOverview?.jobs ?? []).filter(
        (job) => job.status === 'failed' || job.status === 'needs_split' || job.status === 'partial',
      ).length,
    [wikiOverview],
  )

  const learnStats = useMemo(() => {
    let pending = 0
    let failed = 0
    let running = 0
    let succeeded = 0
    let skipped = 0
    const pendingIds: string[] = []
    for (const doc of sourceDocuments) {
      const state = wikiOverview?.sourceStates?.[doc.id]
      if (state === 'succeeded') succeeded += 1
      else if (state === 'skipped') skipped += 1
      else if (state === 'running' || state === 'queued') running += 1
      else if (state === 'failed') {
        failed += 1
        pendingIds.push(doc.id)
      } else if (state === 'pending') {
        pending += 1
        pendingIds.push(doc.id)
      }
    }
    return { pending, failed, running, succeeded, skipped, pendingIds }
  }, [sourceDocuments, wikiOverview])

  const normalizedKnowledgeBaseQuery = knowledgeBaseQuery.trim().toLowerCase()
  const filteredKnowledgeBases = useMemo(() => {
    if (!normalizedKnowledgeBaseQuery) return knowledgeBases
    return knowledgeBases.filter((kb) => {
      const baseText = `${kb.name} ${kb.description}`.toLowerCase()
      if (baseText.includes(normalizedKnowledgeBaseQuery)) return true
      return kb.documents.some((doc) =>
        `${doc.name} ${doc.contentPreview ?? ''}`.toLowerCase().includes(normalizedKnowledgeBaseQuery),
      )
    })
  }, [knowledgeBases, normalizedKnowledgeBaseQuery])

  const normalizedDocumentQuery = deferredDocumentQuery.trim().toLowerCase()
  const filteredAndSortedDocuments = useMemo(() => {
    let filtered = sourceDocuments
    if (normalizedDocumentQuery) {
      filtered = filtered.filter((doc) =>
        `${doc.name} ${doc.contentPreview ?? ''}`.toLowerCase().includes(normalizedDocumentQuery),
      )
    }
    if (learnFilter) {
      filtered = filtered.filter((doc) => {
        const state = wikiOverview?.sourceStates?.[doc.id]
        if (learnFilter === 'running') return state === 'running' || state === 'queued'
        return state === learnFilter
      })
    }
    const [field, order] = documentSort.split(':') as ['uploadedAt' | 'name' | 'size', 'asc' | 'desc']
    return [...filtered].sort((left, right) => {
      let comparison = 0
      if (field === 'name') comparison = left.name.localeCompare(right.name, 'zh-CN')
      if (field === 'size') comparison = left.size - right.size
      if (field === 'uploadedAt') {
        comparison = new Date(left.uploadedAt).getTime() - new Date(right.uploadedAt).getTime()
      }
      return order === 'asc' ? comparison : -comparison
    })
  }, [learnFilter, documentSort, normalizedDocumentQuery, sourceDocuments, wikiOverview])

  const visibleDocumentPage = useMemo(
    () => getDocumentPage(filteredAndSortedDocuments, documentPage),
    [documentPage, filteredAndSortedDocuments],
  )
  const healthByDocumentId = useMemo(
    () => new Map(knowledgeHealth?.documents.map((doc) => [doc.documentId, doc]) ?? []),
    [knowledgeHealth],
  )
  const isBrowsingActiveKnowledgeBase =
    selectedKnowledgeBase?.id !== null && selectedKnowledgeBase?.id === activeKnowledgeBaseId

  const uploadProgressPercent =
    directoryUploadTask.eligibleFiles > 0
      ? Math.round((directoryUploadTask.processedFiles / directoryUploadTask.eligibleFiles) * 100)
      : 0
  const isTaskVisible = directoryUploadTask.status !== 'idle'
  const canCancelUpload =
    directoryUploadTask.status === 'uploading' || directoryUploadTask.status === 'canceling'
  const canContinueUpload =
    (directoryUploadTask.status === 'canceled' || directoryUploadTask.status === 'partial-failed') &&
    directoryUploadTask.pendingFiles > 0
  const isTaskActive =
    directoryUploadTask.status === 'scanning' ||
    directoryUploadTask.status === 'uploading' ||
    directoryUploadTask.status === 'canceling'

  const refreshWikiOverview = useCallback(async (kbId: string) => {
    const seq = ++wikiGeneration.current
    try {
      const next = await wikiRequest<WikiOverview>(kbId)
      if (seq === wikiGeneration.current && currentLibraryId.current === kbId) {
        setWikiOverview(next)
      }
    } catch (reason) {
      if (seq === wikiGeneration.current && currentLibraryId.current === kbId) {
        setWikiError(reason instanceof Error ? reason.message : '读取知识库学习状态失败')
      }
    }
  }, [])

  useEffect(() => {
    if (!open || !selectedKnowledgeBaseId) {
      setWikiOverview(null)
      return
    }
    void refreshWikiOverview(selectedKnowledgeBaseId)
  }, [open, selectedKnowledgeBaseId, selectedKnowledgeBase?.documents, taskRefreshNonce, refreshWikiOverview])

  useEffect(() => {
    if (!open || !selectedKnowledgeBaseId || !wikiRunning) return
    let stopped = false
    let timer: ReturnType<typeof setTimeout>
    const poll = async () => {
      await refreshWikiOverview(selectedKnowledgeBaseId)
      if (!stopped) {
        timer = setTimeout(() => void poll(), 2500)
      }
    }
    timer = setTimeout(() => void poll(), 2500)
    return () => {
      stopped = true
      clearTimeout(timer)
    }
  }, [open, selectedKnowledgeBaseId, wikiRunning, refreshWikiOverview])

  useEffect(() => {
    if (initialWikiTarget && initialWikiTarget.knowledgeBaseId === selectedKnowledgeBaseId) {
      setActiveTab('knowledge')
      setKnowledgeSubView('pages')
      setFocusPageTarget({ pageId: initialWikiTarget.pageId, revision: initialWikiTarget.revision })
    }
  }, [initialWikiTarget, selectedKnowledgeBaseId])

  const refreshKnowledgeHealth = async (knowledgeBaseId: string) => {
    if (currentLibraryId.current !== knowledgeBaseId) return
    const generation = libraryGeneration.current
    try {
      const health = await onFetchKnowledgeBaseHealth(knowledgeBaseId)
      if (libraryGeneration.current === generation && currentLibraryId.current === knowledgeBaseId) {
        setKnowledgeHealth(health)
      }
    } catch {
      if (libraryGeneration.current === generation && currentLibraryId.current === knowledgeBaseId) {
        setKnowledgeHealth(null)
      }
    }
  }

  const runWikiAction = async (action: () => Promise<unknown>, successMessage = '') => {
    if (!selectedKnowledgeBaseId) return
    setWikiBusy(true)
    setWikiError('')
    setWikiNotice('')
    try {
      await action()
      await refreshWikiOverview(selectedKnowledgeBaseId)
      onTasksChanged?.()
      if (successMessage) setWikiNotice(successMessage)
    } catch (reason) {
      setWikiError(reason instanceof Error ? reason.message : '操作失败')
    } finally {
      setWikiBusy(false)
    }
  }

  const startLearnBatch = async (documentIds: string[]) => {
    if (!selectedKnowledgeBaseId) return
    setCompileBatchResult(null)
    const result = await wikiRequest<WikiBatchResult>(selectedKnowledgeBaseId, '/ingest-batch', 'POST', { documentIds })
    setCompileBatchResult(result)
    setSelectedDocIds(result.items.filter((item) => item.error).map((item) => item.documentId))
  }

  const handleLearnAllPending = () => {
    void runWikiAction(() => startLearnBatch([]), '已提交全部待处理文件，AI 正在后台学习中。')
  }

  const handleRetryAllFailed = () => {
    if (!selectedKnowledgeBaseId) return
    void runWikiAction(async () => {
      const result = await wikiRequest<WikiRetryBatchResult>(selectedKnowledgeBaseId, '/retry-failed', 'POST')
      if (result.submitted > 0) {
        setWikiNotice(`已重新提交 ${result.submitted} 个失败任务进入后台学习。`)
      } else {
        setWikiNotice('当前没有可重试的失败任务。')
      }
    })
  }

  const handleRetrySingleJob = (job: WikiJob) => {
    if (!selectedKnowledgeBaseId) return
    void runWikiAction(
      () => wikiRequest(selectedKnowledgeBaseId, `/jobs/${encodeURIComponent(job.id)}/retry`, 'POST'),
      '已重新提交学习任务，可在左下角「任务」查看进度。',
    )
  }

  const handleStartCheck = (semantic: boolean) => {
    if (!selectedKnowledgeBaseId) return
    const randomBytes = crypto.getRandomValues(new Uint8Array(16))
    const requestKey = Array.from(randomBytes, (byte) => byte.toString(16).padStart(2, '0')).join('')
    void runWikiAction(
      () => wikiRequest(selectedKnowledgeBaseId, '/jobs', 'POST', { kind: 'lint', semantic, documentIds: [], requestKey }),
      semantic ? 'AI 深度查矛盾任务已提交，结果将出现在「AI 知识 → 待确认」。' : '快速一致性扫描已提交。',
    )
  }

  const handleOpenDocumentDetail = async (knowledgeBaseId: string, documentId: string) => {
    setDocumentDetail(null)
    setDocumentDetailError(null)
    setDocumentDetailLoadingId(documentId)
    try {
      setDocumentDetail(await onFetchDocumentDetail(knowledgeBaseId, documentId))
    } catch (error) {
      setDocumentDetailError(error instanceof Error ? error.message : '文件详情加载失败')
    } finally {
      setDocumentDetailLoadingId(null)
    }
  }

  const handleDropFiles = (knowledgeBaseId: string, event: React.DragEvent<HTMLDivElement>) => {
    event.preventDefault()
    if (event.dataTransfer.files?.length) {
      onUploadFiles(knowledgeBaseId, event.dataTransfer.files)
    }
  }

  const handleRunSearch = async (knowledgeBaseId: string) => {
    const query = searchQuery.trim()
    if (!query || isSearching) return
    const generation = libraryGeneration.current
    setIsSearching(true)
    setSearchError(null)
    try {
      const result = await debugKnowledgeBaseRetrieval(knowledgeBaseId, query)
      if (libraryGeneration.current === generation) setSearchResult(result)
    } catch (error) {
      if (libraryGeneration.current === generation) {
        setSearchResult(null)
        setSearchError(error instanceof Error ? error.message : '搜索失败')
      }
    } finally {
      if (libraryGeneration.current === generation) setIsSearching(false)
    }
  }

  const handleReindexDocument = async (knowledgeBaseId: string, documentId: string) => {
    if (indexLock.current) return
    const generation = libraryGeneration.current
    indexLock.current = true
    setReindexingDocumentId(documentId)
    setReindexFeedback(null)
    try {
      const document = await onReindexDocument(knowledgeBaseId, documentId)
      if (document.status === 'failed' || document.indexError) {
        throw new Error(document.indexError || '搜索索引修复失败')
      }
      if (libraryGeneration.current !== generation) return
      setSearchResult(null)
      setReindexFeedback({
        knowledgeBaseId,
        message: `《${document.name}》搜索索引已修复。`,
        failed: false,
      })
      await refreshKnowledgeHealth(knowledgeBaseId)
      if (libraryGeneration.current === generation && documentDetail?.document.id === documentId) {
        try {
          const detail = await onFetchDocumentDetail(knowledgeBaseId, documentId)
          if (libraryGeneration.current === generation) setDocumentDetail(detail)
        } catch (error) {
          if (libraryGeneration.current === generation) {
            setDocumentDetailError(error instanceof Error ? error.message : '文件详情刷新失败')
          }
        }
      }
    } catch (error) {
      setReindexFeedback({
        knowledgeBaseId,
        message: `修复索引失败：${error instanceof Error ? error.message : '未知错误'}`,
        failed: true,
      })
    } finally {
      indexLock.current = false
      setReindexingDocumentId(null)
    }
  }

  useEffect(() => {
    fetchKnowledgeHealthRef.current = onFetchKnowledgeBaseHealth
  }, [onFetchKnowledgeBaseHealth])

  useEffect(() => {
    if (!open || !selectedKnowledgeBaseId) {
      setKnowledgeHealth(null)
      return
    }
    let canceled = false
    void fetchKnowledgeHealthRef.current(selectedKnowledgeBaseId)
      .then((health) => {
        if (!canceled) setKnowledgeHealth(health)
      })
      .catch(() => {
        if (!canceled) setKnowledgeHealth(null)
      })
    return () => {
      canceled = true
    }
  }, [open, selectedKnowledgeBaseId, selectedKnowledgeBase?.documents])

  useEffect(() => {
    if (isTaskActive) setShowUploadTaskDetails(true)
  }, [isTaskActive])

  useEffect(() => {
    setShowFailedItems(false)
    setShowSkippedItems(false)
  }, [directoryUploadTask.knowledgeBaseId, directoryUploadTask.status])

  useEffect(() => {
    setDocumentQuery('')
    setLearnFilter('')
    setDocumentPage(1)
    setDocumentDetail(null)
    setDocumentDetailError(null)
    setSelectedDocIds([])
    setBatchIndexResult([])
    setBatchProgress(null)
    setSearchResult(null)
    setSearchError(null)
    setIsSearching(false)
    setWikiError('')
    setWikiNotice('')
    setCompileBatchResult(null)
    setDeleteConfirmId(null)
    setMoreMenuOpen(false)
    setFocusRuleId(null)
    setFocusFactId(null)
    setFocusPageTarget(null)
  }, [selectedKnowledgeBaseId])

  useEffect(() => {
    setDocumentPage(1)
  }, [deferredDocumentQuery, learnFilter, documentSort])

  useEffect(() => {
    if (documentPage !== visibleDocumentPage.page) {
      setDocumentPage(visibleDocumentPage.page)
    }
  }, [documentPage, visibleDocumentPage.page])

  if (!open) return null

  const factsConflictCount = wikiOverview?.counts.factsConflict ?? 0
  const openIssuesCount = wikiOverview?.counts.issues ?? 0
  const attentionCount = factsConflictCount + openIssuesCount
  const explicitRulesCount = wikiOverview?.counts.explicitRules ?? 0
  // 与要点清单口径一致：来源已更新但仍生效的要点也计入。
  const factsActiveCount = (wikiOverview?.counts.factsActive ?? 0) + (wikiOverview?.counts.factsStale ?? 0)
  const wikiPagesCount = wikiOverview?.counts.pages ?? 0
  const totalFailedAttention = Math.max(failedJobCount, learnStats.failed)

  return (
    <>
      <section className="v2-workspace app-workspace" aria-labelledby="knowledge-panel-title">
        {/* 固定 228px 左侧知识库目录栏 */}
        <aside className="v2-sublist" aria-label="知识库目录">
          <div className="v2-sublist-head">
            <h2 id="knowledge-panel-title">知识库</h2>
            <button
              type="button"
              className="v2-btn v2-btn-sm v2-btn-soft"
              aria-label="新建知识库"
              onClick={handleOpenCreate}
            >
              + 新建
            </button>
          </div>

          <div className="v2-sublist-search">
            <div className="v2-search-box">
              <AppIcon name="search" size={14} />
              <input
                type="text"
                className="v2-input"
                aria-label="筛选知识库"
                value={knowledgeBaseQuery}
                onChange={(event) => setKnowledgeBaseQuery(event.target.value)}
                placeholder="筛选知识库…"
              />
            </div>
          </div>

          <div className="v2-sublist-body">
            {filteredKnowledgeBases.length === 0 ? (
              <div className="v2-sublist-empty">未找到匹配的知识库</div>
            ) : (
              filteredKnowledgeBases.map((kb) => {
                const isSelected = selectedKnowledgeBaseId === kb.id
                const fileUploadState = knowledgeBaseFileUploadStates[kb.id]
                const docCount = kb.documents.filter((doc) => doc.kind !== 'wiki').length
                return (
                  <button
                    key={kb.id}
                    type="button"
                    className={`v2-kb-item${isSelected ? ' is-active' : ''}`}
                    onClick={() => onSelectKnowledgeBase(kb.id)}
                  >
                    <div className="v2-kb-item-top">
                      <span className="v2-kb-item-name">{kb.name}</span>
                      <span className="v2-kb-item-count">{docCount}</span>
                    </div>
                    {kb.description && <p className="v2-kb-item-desc">{kb.description}</p>}
                    {fileUploadState && (
                      <div className="v2-kb-item-flags">
                        <span className="v2-mini-flag is-info">
                          ● 上传中 {fileUploadState.completedFiles}/{fileUploadState.totalFiles}
                        </span>
                      </div>
                    )}
                  </button>
                )
              })
            )}
          </div>
        </aside>

        {/* 宽敞右侧详情区（占满剩余 85% 空间） */}
        <main className="v2-main-pane">
          {selectedKnowledgeBase ? (
            <>
              <header className="v2-pane-header">
                <div className="v2-pane-title-wrap">
                  <h1>{selectedKnowledgeBase.name}</h1>
                  <span className="v2-pane-subtitle">
                    {sourceDocuments.length} 份文件 · {factsActiveCount} 条 AI 要点 · {wikiPagesCount} 篇主题总结
                    {wikiOverview && !wikiOverview.enabled ? ' · 自动学习已关' : ''}
                  </span>
                </div>

                <div className="v2-pane-actions">
                  <button
                    type="button"
                    className="v2-btn v2-btn-primary"
                    onClick={() => {
                      if (onAskInChat) onAskInChat(selectedKnowledgeBase.id)
                      else onSelectDocument(selectedKnowledgeBase.id, null)
                    }}
                  >
                    <AppIcon name="message" size={14} />
                    <span>去提问</span>
                  </button>

                  <button
                    type="button"
                    className="v2-btn"
                    onClick={() => setShowSearchModal(true)}
                  >
                    <AppIcon name="search" size={14} />
                    <span>搜一下</span>
                  </button>

                  <div className="v2-menu-wrap">
                    <button
                      type="button"
                      className="v2-btn v2-btn-icon"
                      aria-label="更多知识库操作"
                      aria-expanded={moreMenuOpen}
                      title="更多操作"
                      onClick={(event) => {
                        event.stopPropagation()
                        setMoreMenuOpen((prev) => !prev)
                      }}
                    >
                      <AppIcon name="more" size={16} />
                    </button>

                    {moreMenuOpen && (
                      <div className="v2-dropdown is-open" onClick={(event) => event.stopPropagation()}>
                        {wikiOverview && (
                          <button
                            type="button"
                            className="v2-dropdown-item"
                            disabled={wikiBusy}
                            onClick={() => {
                              setMoreMenuOpen(false)
                              void runWikiAction(
                                () => wikiRequest(selectedKnowledgeBase.id, '', 'PUT', { enabled: !wikiOverview.enabled }),
                                !wikiOverview.enabled ? '已开启本库新文件自动学习。' : '已关闭本库新文件自动学习。',
                              )
                            }}
                          >
                            <span>新文件自动学习</span>
                            <span className={`v2-pill ${wikiOverview.enabled ? 'is-success' : 'is-neutral'}`}>
                              {wikiOverview.enabled ? '已开' : '已关'}
                            </span>
                          </button>
                        )}
                        <button
                          type="button"
                          className="v2-dropdown-item"
                          disabled={wikiBusy || !wikiOverview?.enabled}
                          onClick={() => {
                            setMoreMenuOpen(false)
                            handleStartCheck(false)
                          }}
                        >
                          <span>快速扫描内容一致性</span>
                        </button>
                        <button
                          type="button"
                          className="v2-dropdown-item"
                          disabled={wikiBusy || !wikiOverview?.enabled}
                          onClick={() => {
                            setMoreMenuOpen(false)
                            handleStartCheck(true)
                          }}
                        >
                          <span>AI 深度查矛盾</span>
                        </button>
                        <button
                          type="button"
                          className="v2-dropdown-item"
                          disabled={batchIndexBusy || reindexingDocumentId !== null || sourceDocuments.length === 0}
                          onClick={() => {
                            setMoreMenuOpen(false)
                            void rebuildSelected(sourceDocuments.map((doc) => doc.id))
                          }}
                        >
                          <span>重建本库搜索索引</span>
                        </button>
                        <div className="v2-dropdown-sep" />
                        <button
                          type="button"
                          className="v2-dropdown-item"
                          onClick={() => {
                            setMoreMenuOpen(false)
                            onExportKnowledgeBase(selectedKnowledgeBase.id)
                          }}
                          disabled={exportingKnowledgeBaseId === selectedKnowledgeBase.id}
                        >
                          <span>{exportingKnowledgeBaseId === selectedKnowledgeBase.id ? '导出中…' : '导出知识库备份'}</span>
                        </button>
                        <button
                          type="button"
                          className="v2-dropdown-item"
                          disabled={wikiBusy}
                          onClick={() => {
                            setMoreMenuOpen(false)
                            void runWikiAction(() => downloadWiki(selectedKnowledgeBase.id))
                          }}
                        >
                          <span>导出总结 Markdown</span>
                        </button>
                        <div className="v2-dropdown-sep" />
                        {deleteConfirmId === selectedKnowledgeBase.id ? (
                          <div className="v2-dropdown-confirm">
                            <span>确认删除「{selectedKnowledgeBase.name}」？</span>
                            <div className="v2-toolbar-group">
                              <button
                                type="button"
                                className="v2-btn v2-btn-sm v2-btn-danger-soft"
                                onClick={() => {
                                  onDeleteKnowledgeBase(selectedKnowledgeBase.id)
                                  setDeleteConfirmId(null)
                                  setMoreMenuOpen(false)
                                }}
                              >
                                确认删除
                              </button>
                              <button type="button" className="v2-btn v2-btn-sm" onClick={() => setDeleteConfirmId(null)}>
                                取消
                              </button>
                            </div>
                          </div>
                        ) : (
                          <button
                            type="button"
                            className="v2-dropdown-item is-danger"
                            onClick={() => setDeleteConfirmId(selectedKnowledgeBase.id)}
                          >
                            <span>删除知识库</span>
                          </button>
                        )}
                      </div>
                    )}
                  </div>
                </div>
              </header>

              {/* 三标签底线导航 */}
              <nav className="v2-tab-bar" role="tablist" aria-label="知识库功能页签">
                <button
                  type="button"
                  role="tab"
                  aria-selected={activeTab === 'files'}
                  className={`v2-tab-btn${activeTab === 'files' ? ' is-active' : ''}`}
                  onClick={() => setActiveTab('files')}
                >
                  <span>原始文件</span>
                  <span className="v2-tab-count">{sourceDocuments.length}</span>
                  {totalFailedAttention > 0 && <span className="v2-tab-dot" title="有学习失败的文件" />}
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={activeTab === 'knowledge'}
                  className={`v2-tab-btn${activeTab === 'knowledge' ? ' is-active' : ''}`}
                  onClick={() => {
                    setFocusFactId(null)
                    setActiveTab('knowledge')
                  }}
                >
                  <span>AI 知识</span>
                  <span className="v2-tab-count">{factsActiveCount + wikiPagesCount}</span>
                  {attentionCount > 0 && <span className="v2-tab-dot" title="存在待确认矛盾" />}
                </button>
                <button
                  type="button"
                  role="tab"
                  aria-selected={activeTab === 'rules'}
                  className={`v2-tab-btn${activeTab === 'rules' ? ' is-active' : ''}`}
                  onClick={() => {
                    setFocusRuleId(null)
                    setActiveTab('rules')
                  }}
                >
                  <span>权威规则</span>
                  <span className="v2-tab-count">{explicitRulesCount}</span>
                </button>
              </nav>

              <div className="v2-pane-scroll">
                <div className="v2-pane-inner">
                  {/* 主动式状态与异常横幅（无异常时完全不占空间） */}
                  {totalFailedAttention > 0 && (
                    <div className="v2-alert-strip is-danger" role="alert">
                      <div className="v2-alert-strip-left">
                        <strong>{totalFailedAttention} 份文件 AI 学习失败</strong>
                        <span>点击一键重试，系统会从上次已完成的分段继续。</span>
                      </div>
                      <div className="v2-alert-strip-right">
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm v2-btn-danger-soft"
                          disabled={wikiBusy}
                          onClick={handleRetryAllFailed}
                        >
                          一键全部重试
                        </button>
                        {onOpenTaskDrawer && (
                          <button
                            type="button"
                            className="v2-btn v2-btn-sm v2-btn-ghost"
                            onClick={() => onOpenTaskDrawer(selectedKnowledgeBase.id)}
                          >
                            查看详情
                          </button>
                        )}
                      </div>
                    </div>
                  )}

                  {attentionCount > 0 && !(activeTab === 'knowledge' && knowledgeSubView === 'conflicts') && (
                    <div className="v2-alert-strip is-warning" role="status">
                      <div className="v2-alert-strip-left">
                        <strong>发现 {attentionCount} 条新旧口径冲突或待确认项</strong>
                        <span>已暂停自动覆盖，确认后立即生效。</span>
                      </div>
                      <div className="v2-alert-strip-right">
                        <button
                          type="button"
                          className="v2-btn v2-btn-sm"
                          onClick={() => {
                            setActiveTab('knowledge')
                            setKnowledgeSubView('conflicts')
                          }}
                        >
                          去确认
                        </button>
                      </div>
                    </div>
                  )}

                  {wikiRunning && (
                    <div className="v2-alert-strip is-info" role="status">
                      <div className="v2-alert-strip-left">
                        <span className="v2-pulse-dot" aria-hidden="true" />
                        <span>AI 正在后台学习本库资料，完成后要点与主题总结将自动更新。</span>
                      </div>
                      {onOpenTaskDrawer && (
                        <div className="v2-alert-strip-right">
                          <button
                            type="button"
                            className="v2-btn v2-btn-sm"
                            onClick={() => onOpenTaskDrawer(selectedKnowledgeBase.id)}
                          >
                            查看进度
                          </button>
                        </div>
                      )}
                    </div>
                  )}

                  {wikiError && <p className="v2-inline-msg is-error" role="alert">{wikiError}</p>}
                  {wikiNotice && <p className="v2-inline-msg is-success" role="status">{wikiNotice}</p>}
                  {reindexFeedback?.knowledgeBaseId === selectedKnowledgeBase.id && (
                    <p
                      className={`v2-inline-msg ${reindexFeedback.failed ? 'is-error' : 'is-success'}`}
                      role={reindexFeedback.failed ? 'alert' : 'status'}
                    >
                      {reindexFeedback.message}
                    </p>
                  )}

                  {compileBatchResult && (
                    <div className="v2-card" role="status">
                      <div className="v2-toolbar">
                        <strong>已提交 {compileBatchResult.items.length} 份文件进入后台学习</strong>
                        <div className="v2-toolbar-group">
                          {onOpenTaskDrawer && (
                            <button type="button" className="v2-btn v2-btn-sm" onClick={() => onOpenTaskDrawer(selectedKnowledgeBase.id)}>
                              查看后台任务
                            </button>
                          )}
                          <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => setCompileBatchResult(null)}>
                            关闭
                          </button>
                        </div>
                      </div>
                      <ul className="v2-plain-list">
                        {compileBatchResult.items.map((item) => (
                          <li key={item.documentId}>{item.name}：{item.error || wikiStatusLabel(item.status)}</li>
                        ))}
                      </ul>
                    </div>
                  )}

                  {/* ==================== Tab 1: 原始文件 ==================== */}
                  {activeTab === 'files' && (
                    <>
                      <div className="v2-toolbar">
                        <div className="v2-toolbar-group">
                          <label
                            className={`v2-btn v2-btn-primary${knowledgeBaseFileUploadStates[selectedKnowledgeBase.id] ? ' is-disabled' : ''}`}
                            aria-disabled={Boolean(knowledgeBaseFileUploadStates[selectedKnowledgeBase.id])}
                          >
                            <AppIcon name="upload" size={14} />
                            <span>
                              {knowledgeBaseFileUploadStates[selectedKnowledgeBase.id]
                                ? `上传中 ${knowledgeBaseFileUploadStates[selectedKnowledgeBase.id]?.completedFiles ?? 0}/${knowledgeBaseFileUploadStates[selectedKnowledgeBase.id]?.totalFiles ?? 0}`
                                : '+ 上传文件'}
                            </span>
                            <input
                              type="file"
                              multiple
                              accept=".txt,.md,.pdf,.csv,.xlsx"
                              className="hidden-input"
                              disabled={Boolean(knowledgeBaseFileUploadStates[selectedKnowledgeBase.id])}
                              onChange={(event) => handleFileChange(selectedKnowledgeBase.id, event)}
                            />
                          </label>

                          <label className="v2-btn" title="批量上传整个文件夹">
                            <AppIcon name="folderPlus" size={14} />
                            <span>上传文件夹</span>
                            <input
                              ref={(element) => registerDirectoryInput(selectedKnowledgeBase.id, element)}
                              type="file"
                              multiple
                              className="hidden-input"
                              onChange={(event) => handleDirectoryChange(selectedKnowledgeBase.id, event)}
                            />
                          </label>

                          {pendingCount > 0 && (
                            <button
                              type="button"
                              className="v2-btn v2-btn-soft"
                              disabled={wikiBusy || !canLearn}
                              title={!canLearn ? '请先在「设置 → 模型服务」配置聊天模型并开启本库自动学习' : '让 AI 自动提炼全部待处理文件的要点与主题总结'}
                              onClick={handleLearnAllPending}
                            >
                              <AppIcon name="sparkles" size={14} />
                              让 AI 学习待处理（{pendingCount}）
                            </button>
                          )}
                        </div>

                        <div className="v2-toolbar-group">
                          <div className="v2-search-box" style={{ width: 210 }}>
                            <AppIcon name="search" size={14} />
                            <input
                              type="text"
                              className="v2-input"
                              aria-label="搜索文件"
                              value={documentQuery}
                              onChange={(event) => setDocumentQuery(event.target.value)}
                              placeholder="搜索文件名…"
                            />
                          </div>
                          <select
                            className="v2-select"
                            aria-label="按学习状态筛选"
                            value={learnFilter}
                            onChange={(event) => setLearnFilter(event.target.value as LearnStatusFilter)}
                          >
                            <option value="">全部状态（{sourceDocuments.length}）</option>
                            <option value="failed">学习失败（{learnStats.failed}）</option>
                            <option value="pending">待 AI 学习（{learnStats.pending}）</option>
                            <option value="running">AI 学习中（{learnStats.running}）</option>
                            <option value="succeeded">已学完（{learnStats.succeeded}）</option>
                            <option value="skipped">仅原文搜索（{learnStats.skipped}）</option>
                          </select>
                          <select
                            className="v2-select"
                            aria-label="文件排序"
                            value={documentSort}
                            onChange={(event) => setDocumentSort(event.target.value as DocumentSort)}
                          >
                            <option value="uploadedAt:desc">最近上传</option>
                            <option value="uploadedAt:asc">最早上传</option>
                            <option value="name:asc">名称 A-Z</option>
                            <option value="name:desc">名称 Z-A</option>
                            <option value="size:desc">文件较大</option>
                            <option value="size:asc">文件较小</option>
                          </select>
                        </div>
                      </div>

                      {wikiOverview && !canLearn && sourceDocuments.length > 0 && (
                        <div className="v2-inline-msg is-neutral">
                          {!wikiOverview.enabled
                            ? '本库已关闭新文件自动学习，上传的文件仅用于原文搜索；可在右上角「···」随时开启。'
                            : '尚未配置聊天模型，暂无法由 AI 自动提炼要点；原始文件仍可正常搜索。'}
                        </div>
                      )}

                      {batchProgress && (
                        <div className="v2-alert-strip is-info" role="status" aria-live="polite">
                          <div className="v2-alert-strip-left">
                            <span>
                              搜索索引重建：{batchProgress.completed}/{batchProgress.total}（成功 {batchProgress.completed - batchProgress.failed}，失败 {batchProgress.failed}）
                              {batchIndexBusy && batchProgress.current ? ` · ${batchProgress.current}` : ''}
                            </span>
                          </div>
                          {batchIndexBusy && (
                            <button
                              type="button"
                              className="v2-btn v2-btn-sm"
                              onClick={() => {
                                batchStop.current = true
                                setBatchProgress((old) => (old ? { ...old, stopped: true } : old))
                              }}
                            >
                              停止
                            </button>
                          )}
                        </div>
                      )}

                      {batchIndexResult.length > 0 && (
                        <ul className="v2-plain-list" role="status">
                          {batchIndexResult.map((result, index) => <li key={index}>{result}</li>)}
                        </ul>
                      )}

                      {isTaskVisible && directoryUploadTask.knowledgeBaseId === selectedKnowledgeBase.id && (
                        <div className="v2-card">
                          <div className="v2-toolbar">
                            <div className="v2-toolbar-group">
                              <span className="v2-pill is-info">
                                {directoryUploadTask.status === 'scanning' && '扫描中'}
                                {directoryUploadTask.status === 'uploading' && '上传中'}
                                {directoryUploadTask.status === 'canceling' && '取消中'}
                                {directoryUploadTask.status === 'canceled' && '已取消'}
                                {directoryUploadTask.status === 'done' && '已完成'}
                                {directoryUploadTask.status === 'partial-failed' && '部分完成'}
                                {directoryUploadTask.status === 'failed' && '失败'}
                              </span>
                              <strong>文件夹上传</strong>
                              <span className="v2-muted">
                                {directoryUploadTask.processedFiles}/{directoryUploadTask.eligibleFiles} · 成功 {directoryUploadTask.successFiles} · 失败 {directoryUploadTask.failedFiles} · 跳过 {directoryUploadTask.skippedFiles}
                              </span>
                            </div>
                            <div className="v2-toolbar-group">
                              <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => setShowUploadTaskDetails((prev) => !prev)}>
                                {showUploadTaskDetails ? '收起' : '详情'}
                              </button>
                              {canContinueUpload && (
                                <button type="button" className="v2-btn v2-btn-sm" onClick={onContinueDirectoryUpload}>继续上传</button>
                              )}
                              {canCancelUpload && (
                                <button
                                  type="button"
                                  className="v2-btn v2-btn-sm v2-btn-danger-soft"
                                  onClick={onCancelDirectoryUpload}
                                  disabled={directoryUploadTask.status === 'canceling'}
                                >
                                  取消上传
                                </button>
                              )}
                            </div>
                          </div>
                          {showUploadTaskDetails && (
                            <div className="v2-upload-details">
                              <div className="v2-progress-bar">
                                <div className="v2-progress-fill" style={{ width: `${uploadProgressPercent}%` }} />
                              </div>
                              {directoryUploadTask.currentFilePath && (
                                <small className="v2-muted">当前：{directoryUploadTask.currentFilePath}</small>
                              )}
                              {directoryUploadTask.summaryMessage && (
                                <small className="v2-muted">{directoryUploadTask.summaryMessage}</small>
                              )}
                              {directoryUploadTask.failedItems.length > 0 && (
                                <div>
                                  <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => setShowFailedItems((prev) => !prev)}>
                                    {showFailedItems ? '隐藏失败文件' : `查看失败文件（${directoryUploadTask.failedItems.length}）`}
                                  </button>
                                  {showFailedItems && (
                                    <ul className="v2-plain-list">
                                      {directoryUploadTask.failedItems.map((item) => (
                                        <li key={`${item.path}-${item.reason}`}>{item.path}：{item.reason}</li>
                                      ))}
                                    </ul>
                                  )}
                                </div>
                              )}
                              {directoryUploadTask.skippedItems.length > 0 && (
                                <div>
                                  <button type="button" className="v2-btn v2-btn-sm v2-btn-ghost" onClick={() => setShowSkippedItems((prev) => !prev)}>
                                    {showSkippedItems ? '隐藏已跳过文件' : `查看已跳过文件（${directoryUploadTask.skippedItems.length}）`}
                                  </button>
                                  {showSkippedItems && (
                                    <ul className="v2-plain-list">
                                      {directoryUploadTask.skippedItems.map((item) => (
                                        <li key={`${item.path}-${item.reason}`}>{item.path}：{item.reason}</li>
                                      ))}
                                    </ul>
                                  )}
                                </div>
                              )}
                            </div>
                          )}
                        </div>
                      )}

                      {selectedDocIds.length > 0 && (
                        <div className="v2-selection-bar" role="region" aria-label="已选文件批量操作">
                          <span>已勾选 <strong>{selectedDocIds.length}</strong> 份文件</span>
                          <div className="v2-toolbar-group">
                            <button
                              type="button"
                              className="v2-btn v2-btn-primary v2-btn-sm"
                              disabled={wikiBusy || !canLearn}
                              onClick={() =>
                                void runWikiAction(
                                  () => startLearnBatch(selectedDocIds),
                                  '已提交所选文件进入后台学习。',
                                )
                              }
                            >
                              <AppIcon name="sparkles" size={13} />
                              让 AI 学习所选（{selectedDocIds.length}）
                            </button>
                            <button
                              type="button"
                              className="v2-btn v2-btn-sm"
                              disabled={batchIndexBusy || reindexingDocumentId !== null}
                              onClick={() => void rebuildSelected(selectedDocIds)}
                            >
                              修复搜索索引
                            </button>
                            <button
                              type="button"
                              className="v2-btn v2-btn-sm v2-btn-ghost"
                              disabled={batchIndexBusy || wikiBusy}
                              onClick={() => setSelectedDocIds([])}
                            >
                              取消勾选
                            </button>
                          </div>
                        </div>
                      )}

                      <div
                        onDragOver={(event) => event.preventDefault()}
                        onDrop={(event) => handleDropFiles(selectedKnowledgeBase.id, event)}
                      >
                        <DocumentList
                          selectedIds={selectedDocIds}
                          batchBusy={batchIndexBusy || wikiBusy}
                          onToggleSelection={(id) =>
                            setSelectedDocIds((old) =>
                              old.includes(id) ? old.filter((item) => item !== id) : [...old, id],
                            )
                          }
                          onToggleSelectAllVisible={(ids, checked) => {
                            setSelectedDocIds((old) => {
                              if (checked) return [...new Set([...old, ...ids])]
                              return old.filter((id) => !ids.includes(id))
                            })
                          }}
                          documents={sourceDocuments}
                          filteredDocuments={filteredAndSortedDocuments}
                          page={documentPage}
                          knowledgeBaseId={selectedKnowledgeBase.id}
                          activeDocumentId={activeDocumentId}
                          isBrowsingActiveKnowledgeBase={isBrowsingActiveKnowledgeBase}
                          healthByDocumentId={healthByDocumentId}
                          compileStates={wikiOverview?.sourceStates}
                          failedJobByDocId={failedJobByDocId}
                          activeJobByDocId={activeJobByDocId}
                          documentDetailLoadingId={documentDetailLoadingId}
                          reindexingDocumentId={reindexingDocumentId}
                          onSelectDocument={(kbId, docId) => {
                            onSelectDocument(kbId, docId)
                            if (onAskInChat) onAskInChat(kbId)
                          }}
                          onOpenDocumentDetail={(kbId, docId) => void handleOpenDocumentDetail(kbId, docId)}
                          onReindexDocument={(kbId, docId) => void handleReindexDocument(kbId, docId)}
                          onRetryDocumentLearning={handleRetrySingleJob}
                          onRemoveDocument={onRemoveDocument}
                          onPageChange={setDocumentPage}
                        />
                      </div>
                    </>
                  )}

                  {/* ==================== Tab 2: AI 知识 ==================== */}
                  {activeTab === 'knowledge' && (
                    <>
                      <div className="v2-toolbar">
                        <div className="v2-segmented" role="tablist" aria-label="AI 知识视图切换">
                          <button
                            type="button"
                            role="tab"
                            aria-selected={knowledgeSubView === 'facts'}
                            className={knowledgeSubView === 'facts' ? 'is-active' : ''}
                            onClick={() => setKnowledgeSubView('facts')}
                          >
                            <span>要点清单</span>
                            <span className="v2-seg-cnt">{factsActiveCount}</span>
                          </button>
                          <button
                            type="button"
                            role="tab"
                            aria-selected={knowledgeSubView === 'pages'}
                            className={knowledgeSubView === 'pages' ? 'is-active' : ''}
                            onClick={() => setKnowledgeSubView('pages')}
                          >
                            <span>主题总结</span>
                            <span className="v2-seg-cnt">{wikiPagesCount}</span>
                          </button>
                          <button
                            type="button"
                            role="tab"
                            aria-selected={knowledgeSubView === 'conflicts'}
                            className={knowledgeSubView === 'conflicts' ? 'is-active' : ''}
                            onClick={() => setKnowledgeSubView('conflicts')}
                          >
                            <span>待确认</span>
                            <span className={`v2-seg-cnt${attentionCount > 0 ? ' is-danger' : ''}`}>{attentionCount}</span>
                          </button>
                        </div>
                      </div>

                      {knowledgeSubView === 'facts' && (
                        <WikiFactsTab
                          key={selectedKnowledgeBase.id}
                          knowledgeBaseId={selectedKnowledgeBase.id}
                          focusFactId={focusFactId}
                          pendingCount={pendingCount}
                          canCompile={canLearn}
                          compileBusy={wikiBusy}
                          onCompileAll={handleLearnAllPending}
                          onOpenSources={() => setActiveTab('files')}
                          onOpenJobs={onOpenTaskDrawer ? () => onOpenTaskDrawer(selectedKnowledgeBase.id) : undefined}
                          onChanged={() => void refreshWikiOverview(selectedKnowledgeBase.id)}
                          onOpenRule={(ruleId) => {
                            setFocusRuleId(ruleId)
                            setActiveTab('rules')
                          }}
                          statusLabel={friendlyFactStatusLabel}
                          formatTime={formatWikiTime}
                        />
                      )}

                      {knowledgeSubView === 'pages' && (
                        <KnowledgeWikiPagesTab
                          key={selectedKnowledgeBase.id}
                          knowledgeBaseId={selectedKnowledgeBase.id}
                          focusPageId={focusPageTarget?.pageId ?? null}
                          focusRevision={focusPageTarget?.revision ?? 0}
                          pendingCount={pendingCount}
                          canCompile={canLearn}
                          compileBusy={wikiBusy}
                          onCompileAll={handleLearnAllPending}
                          onOpenDocs={() => setActiveTab('files')}
                          onNavigatePage={(pageId, revision) => {
                            setFocusPageTarget(pageId ? { pageId, revision } : null)
                            onNavigateWikiPage?.(selectedKnowledgeBase.id, pageId, revision)
                          }}
                          onChanged={() => void refreshWikiOverview(selectedKnowledgeBase.id)}
                        />
                      )}

                      {knowledgeSubView === 'conflicts' && (
                        <KnowledgeConflictsTab
                          key={selectedKnowledgeBase.id}
                          knowledgeBaseId={selectedKnowledgeBase.id}
                          enabled={Boolean(wikiOverview?.enabled)}
                          busy={wikiBusy}
                          onRunDeepCheck={handleStartCheck}
                          onOpenPage={(pageId) => {
                            setFocusPageTarget({ pageId, revision: 0 })
                            setKnowledgeSubView('pages')
                          }}
                          onOpenFact={(factId) => {
                            setFocusFactId(factId)
                            setKnowledgeSubView('facts')
                          }}
                          onOpenRule={(ruleId) => {
                            setFocusRuleId(ruleId)
                            setActiveTab('rules')
                          }}
                          onChanged={() => void refreshWikiOverview(selectedKnowledgeBase.id)}
                        />
                      )}
                    </>
                  )}

                  {/* ==================== Tab 3: 权威规则 ==================== */}
                  {activeTab === 'rules' && (
                    <ExplicitRulesTab
                      key={selectedKnowledgeBase.id}
                      knowledgeBaseId={selectedKnowledgeBase.id}
                      sourceDocuments={sourceDocuments}
                      focusRuleId={focusRuleId}
                      onChanged={() => void refreshWikiOverview(selectedKnowledgeBase.id)}
                      formatTime={formatWikiTime}
                    />
                  )}
                </div>
              </div>
            </>
          ) : (
            <div className="v2-empty-workspace">
              <AppIcon name="database" size={32} />
              <strong>请选择一个知识库</strong>
              <p>在左侧选择或新建知识库，即可管理文件、查看 AI 提炼的知识与设置权威规则。</p>
            </div>
          )}
        </main>
      </section>

      {/* 「搜一下」弹窗 */}
      {showSearchModal && selectedKnowledgeBase && (
        <div className="v2-overlay is-modal" onClick={() => setShowSearchModal(false)}>
          <div className="v2-modal-box" onClick={(event) => event.stopPropagation()}>
            <div className="v2-modal-head">
              <h3>在「{selectedKnowledgeBase.name}」里搜一下</h3>
              <button type="button" className="v2-btn v2-btn-ghost v2-btn-icon-sm" onClick={() => setShowSearchModal(false)} aria-label="关闭搜索窗口">
                <AppIcon name="x" size={16} />
              </button>
            </div>
            <div className="v2-modal-body">
              <div className="v2-search-modal-bar">
                <input
                  type="text"
                  className="v2-input"
                  value={searchQuery}
                  onChange={(event) => setSearchQuery(event.target.value)}
                  placeholder="输入真实问题，看看 AI 回答时会优先参考哪些内容…"
                  autoFocus
                  onKeyDown={(event) => {
                    if (event.key === 'Enter') void handleRunSearch(selectedKnowledgeBase.id)
                  }}
                />
                <button
                  type="button"
                  className="v2-btn v2-btn-primary"
                  disabled={isSearching || !searchQuery.trim()}
                  onClick={() => void handleRunSearch(selectedKnowledgeBase.id)}
                >
                  {isSearching ? '搜索中…' : '搜索'}
                </button>
              </div>

              {searchError && <p className="v2-inline-msg is-error" role="alert">{searchError}</p>}

              {searchResult && (
                <div className="v2-card-stack">
                  <small className="v2-muted">共命中 {searchResult.count} 条参考片段</small>
                  {searchResult.chunks.length === 0 ? (
                    <p className="v2-muted" style={{ textAlign: 'center', padding: '20px 0' }}>没有找到相关内容，换个关键词试试。</p>
                  ) : (
                    searchResult.chunks.slice(0, 8).map((chunk) => (
                      <article key={chunk.chunkId} className="v2-card v2-card-compact">
                        <div className="v2-card-head">
                          <strong>{chunk.documentName}</strong>
                          <span className="v2-pill is-info">{(chunk.score * 100).toFixed(0)}% 相关</span>
                        </div>
                        <p className="v2-card-body v2-muted-body">
                          {chunk.text.slice(0, 220)}{chunk.text.length > 220 ? '…' : ''}
                        </p>
                      </article>
                    ))
                  )}
                </div>
              )}
            </div>
          </div>
        </div>
      )}

      {/* 新建知识库弹窗 */}
      {showCreateModal && (
        <div className="v2-overlay is-modal" onClick={handleCancelCreate}>
          <div className="v2-modal-box v2-modal-sm" onClick={(e) => e.stopPropagation()}>
            <div className="v2-modal-head">
              <h3>新建知识库</h3>
              <button type="button" className="v2-btn v2-btn-ghost v2-btn-icon-sm" onClick={handleCancelCreate} aria-label="关闭新建知识库窗口">
                <AppIcon name="x" size={16} />
              </button>
            </div>
            <div className="v2-modal-body">
              <div className="v2-field">
                <label>知识库名称 *</label>
                <input
                  className="v2-input"
                  type="text"
                  placeholder="例如：产品手册、研发规范…"
                  value={newName}
                  onChange={(e) => setNewName(e.target.value)}
                  onKeyDown={(e) => e.key === 'Enter' && handleConfirmCreate()}
                  autoFocus
                  maxLength={50}
                />
              </div>
              <div className="v2-field">
                <label>简介（可选）</label>
                <textarea
                  className="v2-textarea"
                  placeholder="简要说明这个知识库放什么资料…"
                  value={newDescription}
                  onChange={(e) => setNewDescription(e.target.value)}
                  rows={3}
                  maxLength={200}
                />
              </div>
              <div className="v2-modal-foot">
                <button type="button" className="v2-btn" onClick={handleCancelCreate}>取消</button>
                <button
                  type="button"
                  className="v2-btn v2-btn-primary"
                  onClick={handleConfirmCreate}
                  disabled={!newName.trim()}
                >
                  创建知识库
                </button>
              </div>
            </div>
          </div>
        </div>
      )}

      <DocumentDetailDialog
        detail={documentDetail}
        error={documentDetailError}
        loading={documentDetailLoadingId !== null && documentDetail === null}
        reindexing={Boolean(documentDetail && reindexingDocumentId === documentDetail.document.id)}
        reindexMessage={
          documentDetail && reindexFeedback?.knowledgeBaseId === selectedKnowledgeBaseId
            ? reindexFeedback.message
            : null
        }
        onReindex={() => {
          if (documentDetail) {
            void handleReindexDocument(documentDetail.knowledgeBaseId, documentDetail.document.id)
          }
        }}
        onClose={() => {
          setDocumentDetail(null)
          setDocumentDetailError(null)
          setDocumentDetailLoadingId(null)
        }}
      />
    </>
  )

  async function rebuildSelected(documentIds: string[]) {
    if (!selectedKnowledgeBaseId || indexLock.current || !documentIds.length) return
    const libraryId = selectedKnowledgeBaseId
    const generation = libraryGeneration.current
    const ids = [...new Set(documentIds)]
    const names = new Map(selectedKnowledgeBase?.documents.map((doc) => [doc.id, doc.name]))
    indexLock.current = true
    batchStop.current = false
    setBatchIndexBusy(true)
    setBatchIndexResult([])
    setSearchResult(null)
    setBatchProgress({ total: ids.length, completed: 0, failed: 0, current: '', stopped: false })
    const failures: string[] = []
    let completed = 0
    try {
      for (const id of ids) {
        if (libraryGeneration.current !== generation || batchStop.current) break
        setReindexingDocumentId(id)
        const name = names.get(id) ?? id
        setBatchProgress((old) => (old ? { ...old, current: name } : old))
        try {
          const document = await onReindexDocument(libraryId, id)
          if (document.status === 'failed' || document.indexError) {
            throw new Error(document.indexError || '索引修复失败')
          }
          if (libraryGeneration.current === generation) {
            setBatchIndexResult((old) => [...old, `${name}：索引已修复（${document.chunkCount ?? 0} 段）`])
          }
        } catch (reason) {
          failures.push(id)
          if (libraryGeneration.current === generation) {
            setBatchIndexResult((old) => [...old, `${name}：失败，${reason instanceof Error ? reason.message : '未知错误'}`])
          }
        }
        completed += 1
        if (libraryGeneration.current === generation) {
          setBatchProgress({
            total: ids.length,
            completed,
            failed: failures.length,
            current: '',
            stopped: batchStop.current && completed < ids.length,
          })
        }
      }
      if (libraryGeneration.current === generation) {
        setSelectedDocIds([...failures, ...ids.slice(completed)])
        await refreshKnowledgeHealth(libraryId)
      }
    } finally {
      indexLock.current = false
      setBatchIndexBusy(false)
      setReindexingDocumentId(null)
    }
  }
}

export default KnowledgePanel
