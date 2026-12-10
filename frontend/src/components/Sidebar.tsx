import { useCallback, useEffect, useMemo, useState } from 'react'
import type {
  AppConfig,
  Conversation,
  DirectoryUploadTask,
  DocumentDetailResponse,
  DocumentItem,
  KnowledgeBase,
  KnowledgeScope,
  KnowledgeBaseFileUploadState,
  KnowledgeBaseHealthResponse,
  OperationLogFilters,
  OperationLogListResponse,
} from '../App'
import { fetchWikiProgress, type WikiChange } from '../services/api'
import AppIcon from './common/AppIcon'
import BackgroundTaskDrawer from './common/BackgroundTaskDrawer'
import ThemeToggle from './common/ThemeToggle'
import KnowledgePanel from './knowledge/KnowledgePanel'
import SettingsPanel, { type SettingsTab } from './settings/SettingsPanel'

interface SidebarProps {
  isOpen: boolean
  onToggle: () => void
  knowledgeBases: KnowledgeBase[]
  selectedKnowledgeBaseId: string | null
  selectedDocumentId: string | null
  activeKnowledgeBaseId: string | null
  /** 普通聊天与全库检索不能仅凭空知识库 ID 区分。 */
  activeKnowledgeScope: KnowledgeScope
  activeDocumentId: string | null
  onSelectKnowledgeBase: (knowledgeBaseId: string) => void
  onSelectDocument: (knowledgeBaseId: string, documentId: string | null) => void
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
  conversations: Conversation[]
  activeConversationId: string | null
  onSelectConversation: (conversationId: string) => void
  onCreateConversation: () => void
  onRenameConversation: (conversationId: string, title: string) => void
  onDeleteConversation: (conversationId: string) => void
  config: AppConfig
  isSettingsOpen: boolean
  isKnowledgePanelOpen: boolean
  onToggleSettings: () => void
  onToggleKnowledgePanel: () => void
  onSaveConfig: (value: AppConfig) => Promise<AppConfig>
  operationLogs: OperationLogListResponse
  operationLogFilters: OperationLogFilters
  isOperationLogLoading: boolean
  operationLogError: string | null
  onOperationLogFiltersChange: (filters: OperationLogFilters) => void
  onRefreshOperationLogs: () => void
}

const formatDateTime = (value: string) =>
  new Date(value).toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  })

type WorkspaceId = 'chat' | 'knowledge' | 'settings'

const workspaceItems = [
  { id: 'chat', label: '对话', icon: 'message' },
  { id: 'knowledge', label: '知识库', icon: 'database' },
  { id: 'settings', label: '设置', icon: 'settings' },
] as const

interface TaskSummaryBadge {
  active: number
  failed: number
  paused: boolean
}

/** 固定 68px 左侧主导航 + 228px 对话列表 + 右侧滑出式后台任务抽屉。 */
const Sidebar = ({
  isOpen,
  onToggle,
  knowledgeBases,
  selectedKnowledgeBaseId,
  activeKnowledgeBaseId,
  activeKnowledgeScope,
  activeDocumentId,
  onSelectKnowledgeBase,
  onSelectDocument,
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
  conversations,
  activeConversationId,
  onSelectConversation,
  onCreateConversation,
  onRenameConversation,
  onDeleteConversation,
  config,
  isSettingsOpen,
  isKnowledgePanelOpen,
  onToggleSettings,
  onToggleKnowledgePanel,
  onSaveConfig,
  operationLogs,
  operationLogFilters,
  isOperationLogLoading,
  operationLogError,
  onOperationLogFiltersChange,
  onRefreshOperationLogs,
}: SidebarProps) => {
  const [initialLocation] = useState(() => new URLSearchParams(window.location.hash.slice(1)))
  const [collapsedKnowledgeBases, setCollapsedKnowledgeBases] = useState<Record<string, boolean>>({})
  const [menuConversationId, setMenuConversationId] = useState<string | null>(null)
  const [editingConversationId, setEditingConversationId] = useState<string | null>(null)
  const [editingTitle, setEditingTitle] = useState('')
  const [isComposingTitle, setIsComposingTitle] = useState(false)
  const [conversationFilter, setConversationFilter] = useState('')
  const [settingsInitialTab, setSettingsInitialTab] = useState<SettingsTab>('models')
  const [taskDrawerOpen, setTaskDrawerOpen] = useState(
    () => initialLocation.get('workspace') === 'progress',
  )
  const [taskDrawerKbId, setTaskDrawerKbId] = useState<string>(() =>
    initialLocation.get('workspace') === 'progress' ? initialLocation.get('library') ?? '' : '',
  )
  const [taskSummary, setTaskSummary] = useState<TaskSummaryBadge>({ active: 0, failed: 0, paused: false })
  const [taskRefreshNonce, setTaskRefreshNonce] = useState(0)
  const [wikiTarget, setWikiTarget] = useState<Pick<WikiChange, 'knowledgeBaseId' | 'pageId' | 'revision'> | null>(() => {
    const knowledgeBaseId = initialLocation.get('library')
    const pageId = initialLocation.get('page')
    const revision = Number(initialLocation.get('revision'))
    return knowledgeBaseId && pageId && Number.isInteger(revision) && revision >= 0 ? { knowledgeBaseId, pageId, revision } : null
  })
  const [hashInitialized, setHashInitialized] = useState(false)

  // 兼容旧版 #workspace=wiki / #workspace=knowledge / #workspace=progress 深链接。
  useEffect(() => {
    if (hashInitialized) return
    setHashInitialized(true)
    const workspace = initialLocation.get('workspace')
    const library = initialLocation.get('library')
    if (workspace === 'wiki' || workspace === 'knowledge' || workspace === 'progress') {
      if (library) {
        onSelectKnowledgeBase(library)
      }
      if (!isKnowledgePanelOpen) {
        onToggleKnowledgePanel()
      }
    }
  }, [hashInitialized, initialLocation, isKnowledgePanelOpen, onSelectKnowledgeBase, onToggleKnowledgePanel])

  useEffect(() => {
    const params = new URLSearchParams(window.location.hash.slice(1))
    for (const key of ['workspace', 'view', 'library', 'page', 'revision', 'historyLibrary', 'historyOffset']) {
      params.delete(key)
    }
    if (isKnowledgePanelOpen) {
      params.set('workspace', 'knowledge')
      if (selectedKnowledgeBaseId) {
        params.set('library', selectedKnowledgeBaseId)
      }
      if (wikiTarget) {
        params.set('library', wikiTarget.knowledgeBaseId)
        params.set('page', wikiTarget.pageId)
        params.set('revision', String(wikiTarget.revision))
      }
    }
    const hash = params.toString()
    window.history.replaceState(null, '', `${window.location.pathname}${window.location.search}${hash ? '#' + hash : ''}`)
  }, [isKnowledgePanelOpen, selectedKnowledgeBaseId, wikiTarget])

  // 轻量轮询全站后台学习状态，仅驱动左下角任务按钮角标。
  const refreshTaskSummary = useCallback(async (signal?: AbortSignal) => {
    try {
      const result = await fetchWikiProgress(new URLSearchParams({ limit: '1' }), signal)
      if (signal?.aborted) return
      let active = 0
      let failed = 0
      for (const item of result.items) {
        active += (item.counts.running ?? 0) + (item.counts.queued ?? 0)
        failed += (item.counts.failed ?? 0) + (item.counts.partial ?? 0) + (item.counts.needs_split ?? 0)
      }
      setTaskSummary({ active, failed, paused: Boolean(result.queue.paused) })
    } catch {
      // 鉴权前或网络瞬断时静默跳过，不干扰主界面。
    }
  }, [])

  useEffect(() => {
    const controller = new AbortController()
    void refreshTaskSummary(controller.signal)
    const timer = window.setInterval(() => {
      void refreshTaskSummary(controller.signal)
    }, 15000)
    return () => {
      controller.abort()
      window.clearInterval(timer)
    }
  }, [refreshTaskSummary, taskRefreshNonce])

  let activeWorkspace: WorkspaceId = 'chat'
  if (isSettingsOpen) {
    activeWorkspace = 'settings'
  } else if (isKnowledgePanelOpen) {
    activeWorkspace = 'knowledge'
  }

  const sortedKnowledgeBases = useMemo(() => knowledgeBases, [knowledgeBases])
  const filteredConversations = useMemo(() => {
    const query = conversationFilter.trim().toLowerCase()
    if (!query) return conversations
    return conversations.filter((conversation) => conversation.title.toLowerCase().includes(query))
  }, [conversationFilter, conversations])

  const toggleKnowledgeBaseCollapse = (knowledgeBaseId: string) => {
    setCollapsedKnowledgeBases((current) => ({
      ...current,
      [knowledgeBaseId]: !current[knowledgeBaseId],
    }))
  }

  const handleWorkspaceChange = (workspace: WorkspaceId) => {
    setWikiTarget(null)
    if (workspace === 'chat') {
      if (isSettingsOpen) onToggleSettings()
      if (isKnowledgePanelOpen) onToggleKnowledgePanel()
      return
    }
    if (workspace === 'knowledge') {
      if (isSettingsOpen) onToggleSettings()
      if (!isKnowledgePanelOpen) onToggleKnowledgePanel()
      return
    }
    if (isKnowledgePanelOpen) onToggleKnowledgePanel()
    if (!isSettingsOpen) onToggleSettings()
  }

  const openSettingsAtTab = (tab: SettingsTab) => {
    setSettingsInitialTab(tab)
    if (isKnowledgePanelOpen) onToggleKnowledgePanel()
    if (!isSettingsOpen) onToggleSettings()
  }

  const openTaskDrawer = (knowledgeBaseId = '') => {
    setTaskDrawerKbId(knowledgeBaseId)
    setTaskDrawerOpen(true)
  }

  const finishRename = (conversation: Conversation) => {
    if (isComposingTitle) return
    const nextTitle = editingTitle.trim()
    setEditingConversationId(null)
    if (nextTitle && nextTitle !== conversation.title.trim()) {
      onRenameConversation(conversation.id, nextTitle)
    }
  }

  const taskStateClass = taskSummary.failed > 0
    ? 'is-task-danger'
    : taskSummary.active > 0
      ? 'is-task-running'
      : taskSummary.paused
        ? 'is-task-paused'
        : ''

  const taskBadgeCount = taskSummary.failed > 0 ? taskSummary.failed : taskSummary.active
  const taskBadgeClass = taskSummary.failed > 0 ? 'is-danger' : 'is-info'
  const taskShortLabel = taskSummary.failed > 0
    ? '失败'
    : taskSummary.active > 0
      ? '学习中'
      : taskSummary.paused
        ? '已暂停'
        : '任务'

  return (
    <>
      {/* 固定 68px 左侧主导航栏（彻底隔离旧样式，绝不错位飞起） */}
      <aside className="v2-rail" aria-label="主导航">
        <div className="v2-rail-brand" title="AI LocalBase">
          <AppIcon name="database" size={19} />
          <span className="sr-only">AI LocalBase</span>
        </div>

        <nav className="v2-rail-nav" aria-label="工作区">
          {workspaceItems.map((item) => (
            <button
              key={item.id}
              type="button"
              className={`v2-rail-btn${activeWorkspace === item.id ? ' is-active' : ''}`}
              aria-current={activeWorkspace === item.id ? 'page' : undefined}
              onClick={() => handleWorkspaceChange(item.id)}
            >
              <span className="v2-rail-icon-wrap">
                <AppIcon name={item.icon} size={19} />
              </span>
              <span className="v2-rail-label">{item.label}</span>
            </button>
          ))}
        </nav>

        <div className="v2-rail-footer">
          {activeWorkspace === 'chat' && (
            <button
              type="button"
              className="v2-rail-btn"
              onClick={onToggle}
              aria-label={isOpen ? '收起对话列表' : '展开对话列表'}
              title={isOpen ? '收起对话列表' : '展开对话列表'}
            >
              <span className="v2-rail-icon-wrap">
                <AppIcon name={isOpen ? 'panelClose' : 'panelOpen'} size={18} />
              </span>
              <span className="v2-rail-label">{isOpen ? '收起' : '列表'}</span>
            </button>
          )}

          <button
            type="button"
            className={`v2-rail-btn ${taskStateClass}`}
            onClick={() => openTaskDrawer('')}
            aria-label={`查看后台学习任务：${taskShortLabel}`}
            title={`后台学习任务（${taskShortLabel}${taskBadgeCount > 0 ? ` ${taskBadgeCount}` : ''}）`}
          >
            <span className="v2-rail-icon-wrap">
              <AppIcon name="clock" size={19} />
              {taskBadgeCount > 0 && (
                <em className={`v2-rail-badge ${taskBadgeClass}`}>
                  {taskBadgeCount > 99 ? '99+' : taskBadgeCount}
                </em>
              )}
            </span>
            <span className="v2-rail-label">{taskShortLabel}</span>
          </button>

          <ThemeToggle variant="rail" />
        </div>
      </aside>

      {/* 对话工作区专属 228px 左侧会话历史栏 */}
      {activeWorkspace === 'chat' && isOpen && (
        <aside className="v2-chat-sublist" aria-label="对话列表">
          <div className="v2-sublist-head">
            <h2>对话</h2>
            <button
              type="button"
              className="v2-btn v2-btn-sm v2-btn-soft"
              onClick={onCreateConversation}
              aria-label="新建对话"
            >
              + 新对话
            </button>
          </div>

          <div className="v2-sublist-search">
            <div className="v2-search-box">
              <AppIcon name="search" size={14} />
              <input
                type="search"
                className="v2-input"
                placeholder="搜索对话…"
                aria-label="搜索对话"
                value={conversationFilter}
                onChange={(event) => setConversationFilter(event.target.value)}
              />
            </div>
          </div>

          <div className="v2-sublist-body" onClick={() => setMenuConversationId(null)}>
            {filteredConversations.length === 0 ? (
              <div className="v2-sublist-empty">没有找到匹配的对话</div>
            ) : (
              filteredConversations.map((conversation) => {
                const isActive = conversation.id === activeConversationId
                const isEditing = editingConversationId === conversation.id
                const isMenuOpen = menuConversationId === conversation.id

                return (
                  <div
                    key={conversation.id}
                    className={`v2-chat-item${isActive ? ' is-active' : ''}${isMenuOpen ? ' is-menu-open' : ''}`}
                  >
                    {isEditing ? (
                      <input
                        className="v2-input v2-chat-rename"
                        value={editingTitle}
                        autoFocus
                        onChange={(event) => setEditingTitle(event.target.value)}
                        onCompositionStart={() => setIsComposingTitle(true)}
                        onCompositionEnd={() => setIsComposingTitle(false)}
                        onBlur={() => finishRename(conversation)}
                        onKeyDown={(event) => {
                          if (event.key === 'Enter' && !isComposingTitle) {
                            event.preventDefault()
                            finishRename(conversation)
                          }
                          if (event.key === 'Escape') {
                            setEditingConversationId(null)
                          }
                        }}
                      />
                    ) : (
                      <button
                        type="button"
                        className="v2-chat-item-btn"
                        onClick={() => {
                          setMenuConversationId(null)
                          onSelectConversation(conversation.id)
                        }}
                      >
                        <span className="v2-chat-item-title">{conversation.title}</span>
                        <span className="v2-chat-item-time">{formatDateTime(conversation.updatedAt)}</span>
                      </button>
                    )}

                    {!isEditing && (
                      <div className="v2-menu-wrap">
                        <button
                          type="button"
                          className="v2-chat-more-btn"
                          aria-label="对话操作"
                          onClick={(event) => {
                            event.stopPropagation()
                            setEditingConversationId(null)
                            setMenuConversationId((current) =>
                              current === conversation.id ? null : conversation.id,
                            )
                          }}
                        >
                          <AppIcon name="more" size={14} />
                        </button>

                        {isMenuOpen && (
                          <div className="v2-dropdown is-open" style={{ width: 136 }} onClick={(event) => event.stopPropagation()}>
                            <button
                              type="button"
                              className="v2-dropdown-item"
                              onClick={() => {
                                setMenuConversationId(null)
                                setEditingConversationId(conversation.id)
                                setEditingTitle(conversation.title)
                                setIsComposingTitle(false)
                              }}
                            >
                              <span>重命名</span>
                            </button>
                            <button
                              type="button"
                              className="v2-dropdown-item is-danger"
                              onClick={() => {
                                const confirmed = window.confirm(`确定删除对话“${conversation.title}”吗？`)
                                setMenuConversationId(null)
                                setEditingConversationId(null)
                                if (confirmed) onDeleteConversation(conversation.id)
                              }}
                            >
                              <span>删除对话</span>
                            </button>
                          </div>
                        )}
                      </div>
                    )}
                  </div>
                )
              })
            )}
          </div>
        </aside>
      )}

      {isSettingsOpen && (
        <SettingsPanel
          config={config}
          initialTab={settingsInitialTab}
          knowledgeBases={sortedKnowledgeBases}
          onFetchKnowledgeBaseHealth={onFetchKnowledgeBaseHealth}
          onReindexDocument={onReindexDocument}
          operationLogs={operationLogs}
          operationLogFilters={operationLogFilters}
          isOperationLogLoading={isOperationLogLoading}
          operationLogError={operationLogError}
          onOperationLogFiltersChange={onOperationLogFiltersChange}
          onRefreshOperationLogs={onRefreshOperationLogs}
          onClose={onToggleSettings}
          onSaveConfig={onSaveConfig}
          onQueueChanged={() => setTaskRefreshNonce((n) => n + 1)}
        />
      )}

      <KnowledgePanel
        open={isKnowledgePanelOpen}
        knowledgeBases={sortedKnowledgeBases}
        collapsedKnowledgeBases={collapsedKnowledgeBases}
        onToggleCollapse={toggleKnowledgeBaseCollapse}
        selectedKnowledgeBaseId={selectedKnowledgeBaseId}
        activeKnowledgeBaseId={activeKnowledgeBaseId}
        activeKnowledgeScope={activeKnowledgeScope}
        activeDocumentId={activeDocumentId}
        onSelectKnowledgeBase={onSelectKnowledgeBase}
        onSelectDocument={onSelectDocument}
        onAskInChat={(kbId) => {
          onSelectDocument(kbId, null)
          handleWorkspaceChange('chat')
        }}
        onCreateKnowledgeBase={onCreateKnowledgeBase}
        onDeleteKnowledgeBase={onDeleteKnowledgeBase}
        onExportKnowledgeBase={onExportKnowledgeBase}
        onUploadFiles={onUploadFiles}
        onUploadDirectory={onUploadDirectory}
        directoryUploadTask={directoryUploadTask}
        knowledgeBaseFileUploadStates={knowledgeBaseFileUploadStates}
        exportingKnowledgeBaseId={exportingKnowledgeBaseId}
        onCancelDirectoryUpload={onCancelDirectoryUpload}
        onContinueDirectoryUpload={onContinueDirectoryUpload}
        onRemoveDocument={onRemoveDocument}
        onFetchKnowledgeBaseHealth={onFetchKnowledgeBaseHealth}
        onFetchDocumentDetail={onFetchDocumentDetail}
        onReindexDocument={onReindexDocument}
        onClose={onToggleKnowledgePanel}
        initialWikiTarget={wikiTarget}
        onNavigateWikiPage={(kbId, pageId, revision) => {
          setWikiTarget(pageId ? { knowledgeBaseId: kbId, pageId, revision } : null)
        }}
        onOpenTaskDrawer={openTaskDrawer}
        onTasksChanged={() => setTaskRefreshNonce((n) => n + 1)}
        taskRefreshNonce={taskRefreshNonce}
      />

      <BackgroundTaskDrawer
        open={taskDrawerOpen}
        initialKnowledgeBaseId={taskDrawerKbId}
        knowledgeBases={sortedKnowledgeBases}
        onClose={() => setTaskDrawerOpen(false)}
        onOpenLearningSettings={() => openSettingsAtTab('learning')}
        onSelectKnowledgeBase={(kbId) => {
          onSelectKnowledgeBase(kbId)
          handleWorkspaceChange('knowledge')
        }}
        onTasksChanged={() => setTaskRefreshNonce((n) => n + 1)}
      />
    </>
  )
}

export default Sidebar
