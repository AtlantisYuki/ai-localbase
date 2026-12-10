import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type {
  AppConfig,
  ChatConfig,
  DocumentItem,
  EmbeddingConfig,
  KnowledgeBase,
  KnowledgeBaseHealthResponse,
  OperationLogEntry,
  OperationLogFilters,
  OperationLogListResponse,
} from '../../App'
import {
  fetchWikiProgress,
  testChatModel,
  testEmbeddingModel,
  updateWikiQueue,
  wikiRequest,
  type TestModelResponse,
  type WikiLibraryProgress,
  type WikiQueueSettings,
} from '../../services/api'
import AppIcon, { type AppIconName } from '../common/AppIcon'

export type SettingsTab = 'models' | 'learning' | 'mcp' | 'maintenance'

interface SettingsPanelProps {
  config: AppConfig
  initialTab?: SettingsTab
  knowledgeBases?: KnowledgeBase[]
  onFetchKnowledgeBaseHealth?: (knowledgeBaseId: string) => Promise<KnowledgeBaseHealthResponse>
  onReindexDocument?: (knowledgeBaseId: string, documentId: string) => Promise<DocumentItem>
  operationLogs?: OperationLogListResponse
  operationLogFilters?: OperationLogFilters
  isOperationLogLoading?: boolean
  operationLogError?: string | null
  onOperationLogFiltersChange?: (filters: OperationLogFilters) => void
  onRefreshOperationLogs?: () => void
  onClose: () => void
  onSaveConfig: (value: AppConfig) => Promise<AppConfig>
  onQueueChanged?: () => void
}

const settingsNavItems: Array<{
  id: SettingsTab
  label: string
  description: string
  icon: AppIconName
}> = [
  { id: 'models', label: '模型服务', description: '聊天与向量模型', icon: 'brain' },
  { id: 'learning', label: '学习引擎', description: '并发、超时与自动开关', icon: 'zap' },
  { id: 'mcp', label: '外部接入', description: 'MCP 客户端配置', icon: 'key' },
  { id: 'maintenance', label: '维护与日志', description: '索引修复与操作记录', icon: 'file' },
]

const mcpClientConfigExample = `{
  "mcpServers": {
    "ai_localbase": {
      "url": "http://127.0.0.1:4173/mcp",
      "headers": {
        "Authorization": "Bearer <你的访问令牌>"
      }
    }
  }
}`

export const getSettingsConfigFingerprint = (config: AppConfig): string =>
  JSON.stringify({
    wiki: { modelTimeoutSeconds: config.wiki.modelTimeoutSeconds },
    chat: {
      provider: config.chat.provider,
      baseUrl: config.chat.baseUrl.trim(),
      model: config.chat.model.trim(),
      apiKey: config.chat.apiKey,
      temperature: Number(config.chat.temperature.toFixed(2)),
      useDefaultTemperature: config.chat.useDefaultTemperature === true,
      contextMessageLimit: config.chat.contextMessageLimit,
    },
    embedding: {
      provider: config.embedding.provider,
      baseUrl: config.embedding.baseUrl.trim(),
      model: config.embedding.model.trim(),
      apiKey: config.embedding.apiKey,
    },
  })

export const hasSettingsConfigChanges = (baseline: AppConfig, draft: AppConfig): boolean =>
  getSettingsConfigFingerprint(baseline) !== getSettingsConfigFingerprint(draft)

export const validateSettingsConfig = (config: AppConfig): string | null => {
  const timeout = config.wiki.modelTimeoutSeconds
  if (!Number.isInteger(timeout) || timeout < 30 || timeout > 1800) {
    return '单次模型思考超时必须是 30 到 1800 之间的整数秒。'
  }
  return null
}

const operationLabel = (operation: string) => {
  if (operation === 'upload_file') return '上传文件'
  if (operation === 'index_document') return '建立搜索索引'
  if (operation === 'rebuild_index') return '重建搜索索引'
  if (operation === 'wiki_ingest') return 'AI 知识学习'
  if (operation === 'wiki_lint') return '内容深度检查'
  if (operation === 'wiki_capture') return '对话回答沉淀'
  return operation || '-'
}

const operationStatusLabel = (status: string) => {
  if (status === 'success' || status === 'succeeded') return '成功'
  if (status === 'needs_split') return '内容过大'
  if (status === 'partial' || status === 'partial_success') return '部分完成'
  if (status === 'failed') return '失败'
  return status || '-'
}

const sourceLabel = (source: string) => {
  if (source === 'wiki') return '后台学习'
  if (source === 'web') return '网页端'
  if (source === 'mcp') return 'MCP'
  if (source === 'admin_rebuild') return '索引重建'
  return source || '-'
}

const formatLogTime = (value: string) => {
  if (!value) return '-'
  return new Date(value).toLocaleString('zh-CN', {
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  })
}

const formatLogMeta = (log: OperationLogEntry) => {
  const parts: string[] = []
  const indexedDocuments = log.metadata?.indexedDocuments
  const skippedFileCount = log.metadata?.skippedFileCount
  const chunkCount = log.metadata?.chunkCount
  if (typeof indexedDocuments === 'number') parts.push(`索引 ${indexedDocuments} 份`)
  if (typeof skippedFileCount === 'number' && skippedFileCount > 0) parts.push(`跳过 ${skippedFileCount} 份`)
  if (typeof chunkCount === 'number') parts.push(`分块 ${chunkCount}`)
  if (log.durationMs > 0) parts.push(`${log.durationMs}ms`)
  return parts.join(' · ')
}

/** 四分类设置中心（固定 228px 左侧导航 + 宽敞单栏卡片区，与 Demo 视觉完全统一）。 */
const SettingsPanel = ({
  config,
  initialTab = 'models',
  knowledgeBases = [],
  onFetchKnowledgeBaseHealth,
  onReindexDocument,
  operationLogs,
  operationLogFilters,
  isOperationLogLoading = false,
  operationLogError = null,
  onOperationLogFiltersChange,
  onRefreshOperationLogs,
  onSaveConfig,
  onQueueChanged,
}: SettingsPanelProps) => {
  const [activeTab, setActiveTab] = useState<SettingsTab>(initialTab)
  const [baselineConfig, setBaselineConfig] = useState(config)
  const [draftConfig, setDraftConfig] = useState(config)
  const [isSaving, setIsSaving] = useState(false)
  const [saveNotice, setSaveNotice] = useState<{ type: 'success' | 'error'; text: string } | null>(null)
  const [showCopySuccessHint, setShowCopySuccessHint] = useState(false)
  const [chatProbe, setChatProbe] = useState<TestModelResponse | null>(null)
  const [embeddingProbe, setEmbeddingProbe] = useState<TestModelResponse | null>(null)
  const [isProbingChat, setIsProbingChat] = useState(false)
  const [isProbingEmbedding, setIsProbingEmbedding] = useState(false)

  const [queueState, setQueueState] = useState<WikiQueueSettings | null>(null)
  const [concurrencyInput, setConcurrencyInput] = useState<string>('')
  const [libraryStates, setLibraryStates] = useState<WikiLibraryProgress[]>([])
  const [learningLoading, setLearningLoading] = useState(false)
  const [learningBusy, setLearningBusy] = useState(false)
  const [learningMsg, setLearningMsg] = useState<{ type: 'success' | 'error'; text: string } | null>(null)

  const [healthMap, setHealthMap] = useState<Record<string, KnowledgeBaseHealthResponse>>({})
  const [checkingHealthId, setCheckingHealthId] = useState<string | null>(null)
  const [rebuildingKbId, setRebuildingKbId] = useState<string | null>(null)
  const [maintenanceNotice, setMaintenanceNotice] = useState<{ type: 'success' | 'error'; text: string } | null>(null)

  const saveNoticeTimerRef = useRef<number | null>(null)
  const copySuccessTimerRef = useRef<number | null>(null)
  const refreshOperationLogsRef = useRef(onRefreshOperationLogs)
  refreshOperationLogsRef.current = onRefreshOperationLogs
  const isDirty = useMemo(
    () => hasSettingsConfigChanges(baselineConfig, draftConfig),
    [baselineConfig, draftConfig],
  )
  const activeNavItem = settingsNavItems.find((item) => item.id === activeTab) ?? settingsNavItems[0]

  useEffect(() => {
    setActiveTab(initialTab)
  }, [initialTab])

  useEffect(() => {
    if (isDirty || isSaving) return
    setBaselineConfig(config)
    setDraftConfig(config)
  }, [config, isDirty, isSaving])

  useEffect(() => () => {
    if (saveNoticeTimerRef.current) window.clearTimeout(saveNoticeTimerRef.current)
    if (copySuccessTimerRef.current) window.clearTimeout(copySuccessTimerRef.current)
  }, [])

  const loadLearningEngineState = useCallback(async (signal?: AbortSignal) => {
    setLearningLoading(true)
    try {
      const progress = await fetchWikiProgress(new URLSearchParams({ limit: '1' }), signal)
      if (signal?.aborted) return
      setQueueState(progress.queue)
      setConcurrencyInput(String(progress.queue.concurrency))
      setLibraryStates(progress.items)
    } catch (reason) {
      if (!signal?.aborted) {
        setLearningMsg({ type: 'error', text: reason instanceof Error ? reason.message : '读取学习引擎状态失败' })
      }
    } finally {
      if (!signal?.aborted) setLearningLoading(false)
    }
  }, [])

  useEffect(() => {
    if (activeTab !== 'learning') return
    const controller = new AbortController()
    void loadLearningEngineState(controller.signal)
    return () => controller.abort()
  }, [activeTab, loadLearningEngineState])

  useEffect(() => {
    if (activeTab === 'maintenance') {
      refreshOperationLogsRef.current?.()
    }
  }, [activeTab])

  const showSaveNotice = (type: 'success' | 'error', text: string) => {
    setSaveNotice({ type, text })
    if (saveNoticeTimerRef.current) window.clearTimeout(saveNoticeTimerRef.current)
    saveNoticeTimerRef.current = window.setTimeout(() => {
      setSaveNotice(null)
      saveNoticeTimerRef.current = null
    }, 2600)
  }

  const updateChatConfig = <K extends keyof ChatConfig>(key: K, value: ChatConfig[K]) => {
    setSaveNotice(null)
    setDraftConfig((current) => ({ ...current, chat: { ...current.chat, [key]: value } }))
  }

  const updateEmbeddingConfig = <K extends keyof EmbeddingConfig>(key: K, value: EmbeddingConfig[K]) => {
    setSaveNotice(null)
    setDraftConfig((current) => ({ ...current, embedding: { ...current.embedding, [key]: value } }))
  }

  const handleSave = async () => {
    if (!isDirty || isSaving) return
    const validationError = validateSettingsConfig(draftConfig)
    if (validationError) {
      showSaveNotice('error', validationError)
      return
    }
    setIsSaving(true)
    try {
      const savedConfig = await onSaveConfig(draftConfig)
      setBaselineConfig(savedConfig)
      setDraftConfig(savedConfig)
      showSaveNotice('success', '设置已保存生效')
    } catch (error) {
      showSaveNotice('error', `保存失败：${error instanceof Error ? error.message : '未知错误'}`)
    } finally {
      setIsSaving(false)
    }
  }

  const handleDiscard = () => {
    setDraftConfig(baselineConfig)
    setSaveNotice(null)
  }

  const handleCopyMCPExample = async () => {
    try {
      await navigator.clipboard.writeText(mcpClientConfigExample)
      setShowCopySuccessHint(true)
      if (copySuccessTimerRef.current) window.clearTimeout(copySuccessTimerRef.current)
      copySuccessTimerRef.current = window.setTimeout(() => {
        setShowCopySuccessHint(false)
        copySuccessTimerRef.current = null
      }, 1800)
      showSaveNotice('success', 'MCP 客户端配置已复制')
    } catch (error) {
      showSaveNotice('error', `复制失败：${error instanceof Error ? error.message : '权限不足'}`)
    }
  }

  const handleToggleQueuePaused = async () => {
    if (!queueState || learningBusy) return
    setLearningBusy(true)
    setLearningMsg(null)
    try {
      const next = await updateWikiQueue({ paused: !queueState.paused })
      setQueueState(next)
      setLearningMsg({
        type: 'success',
        text: next.paused ? '已暂停后台学习（进行中的任务会自然收尾）。' : '后台学习已恢复运行。',
      })
      onQueueChanged?.()
    } catch (reason) {
      setLearningMsg({ type: 'error', text: reason instanceof Error ? reason.message : '切换失败' })
    } finally {
      setLearningBusy(false)
    }
  }

  const handleSaveConcurrency = async () => {
    const parsed = Number(concurrencyInput)
    if (!Number.isInteger(parsed) || parsed < 1 || parsed > 20) {
      setLearningMsg({ type: 'error', text: '同时处理任务数必须是 1 到 20 之间的整数。' })
      return
    }
    setLearningBusy(true)
    setLearningMsg(null)
    try {
      const next = await updateWikiQueue({ concurrency: parsed })
      setQueueState(next)
      setConcurrencyInput(String(next.concurrency))
      setLearningMsg({ type: 'success', text: `同时处理上限已更新为 ${next.concurrency} 个任务。` })
      onQueueChanged?.()
    } catch (reason) {
      setLearningMsg({ type: 'error', text: reason instanceof Error ? reason.message : '保存并发数失败' })
    } finally {
      setLearningBusy(false)
    }
  }

  const handleToggleLibraryAutoLearn = async (kbId: string, enabled: boolean) => {
    if (learningBusy) return
    setLearningBusy(true)
    setLearningMsg(null)
    try {
      await wikiRequest(kbId, '', 'PUT', { enabled })
      setLibraryStates((current) =>
        current.map((item) => (item.knowledgeBaseId === kbId ? { ...item, enabled } : item)),
      )
      setLearningMsg({ type: 'success', text: enabled ? '已开启该库新文件自动学习。' : '已关闭该库新文件自动学习。' })
      onQueueChanged?.()
    } catch (reason) {
      setLearningMsg({ type: 'error', text: reason instanceof Error ? reason.message : '更新开关失败' })
    } finally {
      setLearningBusy(false)
    }
  }

  const handleCheckKbHealth = async (kbId: string) => {
    if (!onFetchKnowledgeBaseHealth) return
    setCheckingHealthId(kbId)
    setMaintenanceNotice(null)
    try {
      const result = await onFetchKnowledgeBaseHealth(kbId)
      setHealthMap((current) => ({ ...current, [kbId]: result }))
    } catch (reason) {
      setMaintenanceNotice({ type: 'error', text: reason instanceof Error ? reason.message : '检查索引健康失败' })
    } finally {
      setCheckingHealthId(null)
    }
  }

  const handleRebuildKbIndex = async (kb: KnowledgeBase) => {
    if (!onReindexDocument || rebuildingKbId) return
    const docs = kb.documents.filter((doc) => doc.kind !== 'wiki')
    if (docs.length === 0) return
    setRebuildingKbId(kb.id)
    setMaintenanceNotice(null)
    let failed = 0
    try {
      for (const doc of docs) {
        try {
          const updated = await onReindexDocument(kb.id, doc.id)
          if (updated.status === 'failed' || updated.indexError) failed += 1
        } catch {
          failed += 1
        }
      }
      if (onFetchKnowledgeBaseHealth) {
        const refreshed = await onFetchKnowledgeBaseHealth(kb.id)
        setHealthMap((current) => ({ ...current, [kb.id]: refreshed }))
      }
      setMaintenanceNotice({
        type: failed > 0 ? 'error' : 'success',
        text: failed > 0
          ? `「${kb.name}」索引重建完成，其中 ${failed} 份失败。`
          : `「${kb.name}」全部 ${docs.length} 份文件索引重建成功。`,
      })
    } finally {
      setRebuildingKbId(null)
    }
  }

  const showSaveAction = activeTab === 'models' || activeTab === 'learning'

  return (
    <section className="v2-workspace app-workspace" aria-labelledby="settings-workspace-title">
      <aside className="v2-sublist" aria-label="设置分类">
        <div className="v2-sublist-head">
          <h2 id="settings-workspace-title">设置</h2>
        </div>
        <nav className="v2-sublist-body v2-settings-nav" aria-label="设置分类">
          {settingsNavItems.map((item) => (
            <button
              key={item.id}
              type="button"
              className={`v2-settings-nav-item${activeTab === item.id ? ' is-active' : ''}`}
              aria-current={activeTab === item.id ? 'page' : undefined}
              onClick={() => setActiveTab(item.id)}
            >
              <AppIcon name={item.icon} size={16} />
              <div>
                <span>{item.label}</span>
                <small>{item.description}</small>
              </div>
            </button>
          ))}
        </nav>
      </aside>

      <main className="v2-main-pane">
        <header className="v2-pane-header">
          <div className="v2-pane-title-wrap">
            <h1>{activeNavItem.label}</h1>
            <span className="v2-pane-subtitle">{activeNavItem.description}</span>
          </div>
          {showSaveAction && (
            <div className="v2-pane-actions">
              {isDirty && (
                <button type="button" className="v2-btn" disabled={isSaving} onClick={handleDiscard}>
                  放弃更改
                </button>
              )}
              <button
                type="button"
                className="v2-btn v2-btn-primary"
                disabled={!isDirty || isSaving}
                onClick={() => void handleSave()}
              >
                {isSaving ? '保存中…' : isDirty ? '保存更改' : '已保存'}
              </button>
            </div>
          )}
        </header>

        <div className="v2-pane-scroll">
          <div className="v2-settings-section">
            {saveNotice && (
              <p className={`v2-inline-msg ${saveNotice.type === 'error' ? 'is-error' : 'is-success'}`} role="status">
                {saveNotice.text}
              </p>
            )}

            {/* ==================== 1. 模型服务 ==================== */}
            {activeTab === 'models' && (
              <>
                <section className="v2-s-card" aria-label="聊天模型配置">
                  <div className="v2-s-card-head">
                    <div>
                      <h3>聊天与思考模型</h3>
                      <p>同时负责日常问答与后台 AI 知识提炼。</p>
                    </div>
                    <span className="v2-pill is-accent">{draftConfig.chat.model || '未配置'}</span>
                  </div>

                  <div className="v2-form-grid">
                    <div className="v2-field">
                      <label htmlFor="chat-provider">服务类型</label>
                      <select
                        id="chat-provider"
                        className="v2-select"
                        value={draftConfig.chat.provider}
                        onChange={(event) => updateChatConfig('provider', event.target.value as ChatConfig['provider'])}
                      >
                        <option value="ollama">Ollama（本地）</option>
                        <option value="openai-compatible">OpenAI 兼容接口</option>
                      </select>
                    </div>
                    <div className="v2-field">
                      <label htmlFor="chat-model">模型名称</label>
                      <input id="chat-model" className="v2-input" value={draftConfig.chat.model} onChange={(event) => updateChatConfig('model', event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label htmlFor="chat-base-url">接口地址（Base URL）</label>
                      <input id="chat-base-url" className="v2-input" value={draftConfig.chat.baseUrl} onChange={(event) => updateChatConfig('baseUrl', event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label htmlFor="chat-api-key">API Key</label>
                      <input id="chat-api-key" className="v2-input" type="password" placeholder="选填" value={draftConfig.chat.apiKey} onChange={(event) => updateChatConfig('apiKey', event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label htmlFor="chat-temperature">
                        温度（{draftConfig.chat.useDefaultTemperature ? '模型默认' : draftConfig.chat.temperature.toFixed(1)}）
                      </label>
                      <input
                        id="chat-temperature"
                        type="range"
                        min="0"
                        max="1"
                        step="0.1"
                        disabled={draftConfig.chat.useDefaultTemperature}
                        value={draftConfig.chat.temperature}
                        onChange={(event) => updateChatConfig('temperature', Number(event.target.value))}
                      />
                    </div>
                    <div className="v2-field">
                      <label htmlFor="chat-context-limit">携带上下文条数（1–100）</label>
                      <input
                        id="chat-context-limit"
                        className="v2-input"
                        type="number"
                        min="1"
                        max="100"
                        value={draftConfig.chat.contextMessageLimit}
                        onChange={(event) => updateChatConfig('contextMessageLimit', Number(event.target.value))}
                      />
                    </div>
                  </div>

                  <label className="v2-checkbox-line">
                    <input
                      type="checkbox"
                      className="v2-check"
                      checked={draftConfig.chat.useDefaultTemperature === true}
                      onChange={(event) => updateChatConfig('useDefaultTemperature', event.target.checked)}
                    />
                    <span>使用模型默认温度（部分推理模型不支持自定义温度时勾选）</span>
                  </label>

                  <div className="v2-toolbar-group">
                    <button
                      type="button"
                      className="v2-btn v2-btn-sm"
                      disabled={isProbingChat}
                      onClick={() => {
                        setIsProbingChat(true)
                        void testChatModel(draftConfig.chat)
                          .then(setChatProbe)
                          .catch((err: unknown) => setChatProbe({ success: false, errorMessage: err instanceof Error ? err.message : '探测失败' }))
                          .finally(() => setIsProbingChat(false))
                      }}
                    >
                      {isProbingChat ? '测试中…' : '测试聊天模型'}
                    </button>
                    {chatProbe && (
                      <small className={chatProbe.success ? 'v2-text-success' : 'v2-text-danger'}>
                        {chatProbe.success ? `连接正常，耗时 ${chatProbe.latencyMs ?? 0}ms` : `连接失败：${chatProbe.errorMessage}`}
                      </small>
                    )}
                  </div>
                </section>

                <section className="v2-s-card" aria-label="Embedding 模型配置">
                  <div className="v2-s-card-head">
                    <div>
                      <h3>向量搜索模型（Embedding）</h3>
                      <p>负责将文档切段并建立本地语义检索索引。</p>
                    </div>
                    <span className="v2-pill is-neutral">{draftConfig.embedding.model || '未配置'}</span>
                  </div>

                  <div className="v2-form-grid">
                    <div className="v2-field">
                      <label htmlFor="embedding-provider">服务类型</label>
                      <select
                        id="embedding-provider"
                        className="v2-select"
                        value={draftConfig.embedding.provider}
                        onChange={(event) => updateEmbeddingConfig('provider', event.target.value as EmbeddingConfig['provider'])}
                      >
                        <option value="ollama">Ollama（本地）</option>
                        <option value="openai-compatible">OpenAI 兼容接口</option>
                      </select>
                    </div>
                    <div className="v2-field">
                      <label htmlFor="embedding-model">模型名称</label>
                      <input id="embedding-model" className="v2-input" value={draftConfig.embedding.model} onChange={(event) => updateEmbeddingConfig('model', event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label htmlFor="embedding-base-url">接口地址（Base URL）</label>
                      <input id="embedding-base-url" className="v2-input" value={draftConfig.embedding.baseUrl} onChange={(event) => updateEmbeddingConfig('baseUrl', event.target.value)} />
                    </div>
                    <div className="v2-field">
                      <label htmlFor="embedding-api-key">API Key</label>
                      <input id="embedding-api-key" className="v2-input" type="password" placeholder="选填" value={draftConfig.embedding.apiKey} onChange={(event) => updateEmbeddingConfig('apiKey', event.target.value)} />
                    </div>
                  </div>

                  <div className="v2-toolbar-group">
                    <button
                      type="button"
                      className="v2-btn v2-btn-sm"
                      disabled={isProbingEmbedding}
                      onClick={() => {
                        setIsProbingEmbedding(true)
                        void testEmbeddingModel(draftConfig.embedding)
                          .then(setEmbeddingProbe)
                          .catch((err: unknown) => setEmbeddingProbe({ success: false, errorMessage: err instanceof Error ? err.message : '探测失败' }))
                          .finally(() => setIsProbingEmbedding(false))
                      }}
                    >
                      {isProbingEmbedding ? '测试中…' : '测试向量模型'}
                    </button>
                    {embeddingProbe && (
                      <small className={embeddingProbe.success ? 'v2-text-success' : 'v2-text-danger'}>
                        {embeddingProbe.success ? `连接正常，输出 ${embeddingProbe.vectorSize ?? 0} 维` : `连接失败：${embeddingProbe.errorMessage}`}
                      </small>
                    )}
                  </div>
                </section>
              </>
            )}

            {/* ==================== 2. 学习引擎 ==================== */}
            {activeTab === 'learning' && (
              <>
                {learningMsg && (
                  <p className={`v2-inline-msg ${learningMsg.type === 'error' ? 'is-error' : 'is-success'}`} role="status">
                    {learningMsg.text}
                  </p>
                )}

                <section className="v2-s-card" aria-label="后台学习运行控制">
                  <div className="v2-s-card-head">
                    <div>
                      <h3>后台学习运行控制</h3>
                      <p>控制全站后台学习总开关、并发速度与单次模型思考超时。</p>
                    </div>
                    {queueState && (
                      <span className={`v2-pill ${queueState.paused ? 'is-warning' : 'is-success'}`}>
                        {queueState.paused ? '已暂停' : '运行中'}
                      </span>
                    )}
                  </div>

                  <div className="v2-s-row">
                    <div className="v2-s-row-info">
                      <strong>后台学习总开关</strong>
                      <small>暂停后不再领取新任务，进行中的任务自然收尾（修改立即生效）。</small>
                    </div>
                    <label className="v2-switch">
                      <input
                        type="checkbox"
                        role="switch"
                        checked={queueState ? !queueState.paused : true}
                        disabled={!queueState || learningBusy || learningLoading}
                        onChange={() => void handleToggleQueuePaused()}
                      />
                      <span className="v2-switch-track" />
                    </label>
                  </div>

                  <div className="v2-s-row">
                    <div className="v2-s-row-info">
                      <strong>同时处理任务数（1–20）</strong>
                      <small>跨库并发上限；同库内部自动按日期先后依次学习，防止覆盖错乱。</small>
                    </div>
                    <div className="v2-toolbar-group">
                      <input
                        className="v2-input"
                        aria-label="同时处理任务数"
                        type="number"
                        min={1}
                        max={20}
                        step={1}
                        style={{ width: 78 }}
                        disabled={!queueState || learningBusy}
                        value={concurrencyInput}
                        onChange={(event) => setConcurrencyInput(event.target.value)}
                      />
                      <button
                        type="button"
                        className="v2-btn v2-btn-sm v2-btn-primary"
                        disabled={!queueState || learningBusy || concurrencyInput === String(queueState.concurrency)}
                        onClick={() => void handleSaveConcurrency()}
                      >
                        应用
                      </button>
                    </div>
                  </div>

                  <div className="v2-s-row">
                    <div className="v2-s-row-info">
                      <strong>单次模型思考超时（秒）</strong>
                      <small>长文档或慢推理模型建议设为 300 秒（范围 30–1800，修改后点右上角「保存更改」）。</small>
                    </div>
                    <input
                      id="wiki-model-timeout"
                      className="v2-input"
                      aria-label="单次模型思考超时"
                      type="number"
                      min={30}
                      max={1800}
                      step={1}
                      style={{ width: 96 }}
                      value={Number.isNaN(draftConfig.wiki.modelTimeoutSeconds) ? '' : draftConfig.wiki.modelTimeoutSeconds}
                      onChange={(event) => {
                        setSaveNotice(null)
                        setDraftConfig((current) => ({ ...current, wiki: { modelTimeoutSeconds: event.target.valueAsNumber } }))
                      }}
                    />
                  </div>
                </section>

                <section className="v2-s-card" aria-label="各知识库自动学习">
                  <div className="v2-s-card-head">
                    <div>
                      <h3>各知识库自动学习</h3>
                      <p>控制每个知识库上传新文件后，是否自动由 AI 提炼要点与主题总结。</p>
                    </div>
                  </div>

                  {learningLoading && libraryStates.length === 0 ? (
                    <p className="v2-muted">正在读取知识库列表…</p>
                  ) : libraryStates.length === 0 ? (
                    <p className="v2-muted">暂无知识库。</p>
                  ) : (
                    libraryStates.map((item) => (
                      <div className="v2-s-row" key={item.knowledgeBaseId}>
                        <div className="v2-s-row-info">
                          <strong>{item.name}</strong>
                          <small>{item.pageCount} 篇主题总结 · {item.pendingCount > 0 ? `${item.pendingCount} 份待学习` : '全部已同步'}</small>
                        </div>
                        <label className="v2-switch">
                          <input
                            type="checkbox"
                            role="switch"
                            checked={item.enabled}
                            disabled={learningBusy}
                            onChange={(event) => void handleToggleLibraryAutoLearn(item.knowledgeBaseId, event.target.checked)}
                          />
                          <span className="v2-switch-track" />
                        </label>
                      </div>
                    ))
                  )}
                </section>
              </>
            )}

            {/* ==================== 3. 外部接入 ==================== */}
            {activeTab === 'mcp' && (
              <section className="v2-s-card">
                <div className="v2-s-card-head">
                  <div>
                    <h3>MCP 外部客户端接入</h3>
                    <p>标准 JSON-RPC over HTTP，复制配置即可接入 Codex、Claude Code、Antigravity 等开发工具。</p>
                  </div>
                  <button type="button" className="v2-btn v2-btn-sm v2-btn-soft" onClick={() => void handleCopyMCPExample()}>
                    {showCopySuccessHint ? '已复制' : '复制配置'}
                  </button>
                </div>
                <div className="v2-toolbar-group">
                  <span className="v2-tag">POST /mcp</span>
                  <span className="v2-tag">Bearer Token</span>
                  <span className="v2-tag">JSON-RPC over HTTP</span>
                </div>
                <pre className="v2-code-block"><code>{mcpClientConfigExample}</code></pre>
              </section>
            )}

            {/* ==================== 4. 维护与日志 ==================== */}
            {activeTab === 'maintenance' && (
              <>
                {maintenanceNotice && (
                  <p className={`v2-inline-msg ${maintenanceNotice.type === 'error' ? 'is-error' : 'is-success'}`} role="status">
                    {maintenanceNotice.text}
                  </p>
                )}

                <section className="v2-s-card" aria-label="搜索索引健康检查">
                  <div className="v2-s-card-head">
                    <div>
                      <h3>搜索索引健康与修复</h3>
                      <p>仅当搜索搜不到已上传文件时才需要重建搜索索引。</p>
                    </div>
                  </div>
                  {knowledgeBases.length === 0 ? (
                    <p className="v2-muted">暂无知识库。</p>
                  ) : (
                    knowledgeBases.map((kb) => {
                      const health = healthMap[kb.id]
                      const fileCount = kb.documents.filter((doc) => doc.kind !== 'wiki').length
                      return (
                        <div className="v2-s-row" key={kb.id}>
                          <div className="v2-s-row-info">
                            <strong>{kb.name}</strong>
                            <small>
                              {fileCount} 份原始文件
                              {health ? ` · 索引健康 ${health.score} 分（${health.metrics.vectorCount} 条向量）` : ''}
                            </small>
                          </div>
                          <div className="v2-toolbar-group">
                            {onFetchKnowledgeBaseHealth && (
                              <button
                                type="button"
                                className="v2-btn v2-btn-sm"
                                disabled={checkingHealthId === kb.id || rebuildingKbId !== null}
                                onClick={() => void handleCheckKbHealth(kb.id)}
                              >
                                {checkingHealthId === kb.id ? '检查中…' : '检查健康'}
                              </button>
                            )}
                            {onReindexDocument && (
                              <button
                                type="button"
                                className="v2-btn v2-btn-sm v2-btn-ghost"
                                disabled={rebuildingKbId !== null || fileCount === 0}
                                onClick={() => void handleRebuildKbIndex(kb)}
                              >
                                {rebuildingKbId === kb.id ? '重建中…' : '重建索引'}
                              </button>
                            )}
                          </div>
                        </div>
                      )
                    })
                  )}
                </section>

                <section className="v2-s-card" aria-label="系统操作日志">
                  <div className="v2-s-card-head">
                    <div>
                      <h3>系统操作日志</h3>
                      <p>记录文件上传、索引重建与后台学习流水，用于排查异常。</p>
                    </div>
                    {onRefreshOperationLogs && (
                      <button type="button" className="v2-btn v2-btn-sm" disabled={isOperationLogLoading} onClick={onRefreshOperationLogs}>
                        {isOperationLogLoading ? '刷新中…' : '刷新'}
                      </button>
                    )}
                  </div>

                  {operationLogFilters && onOperationLogFiltersChange && (
                    <div className="v2-log-filters">
                      <select
                        className="v2-select"
                        aria-label="按知识库筛选日志"
                        value={operationLogFilters.knowledgeBaseId}
                        onChange={(event) => onOperationLogFiltersChange({ ...operationLogFilters, knowledgeBaseId: event.target.value })}
                      >
                        <option value="">全部知识库</option>
                        {knowledgeBases.map((kb) => (
                          <option key={kb.id} value={kb.id}>{kb.name}</option>
                        ))}
                      </select>
                      <select
                        className="v2-select"
                        aria-label="按操作筛选日志"
                        value={operationLogFilters.operation}
                        onChange={(event) => onOperationLogFiltersChange({ ...operationLogFilters, operation: event.target.value })}
                      >
                        <option value="">全部操作</option>
                        <option value="upload_file">上传文件</option>
                        <option value="index_document">建立搜索索引</option>
                        <option value="rebuild_index">重建搜索索引</option>
                        <option value="wiki_ingest">AI 知识学习</option>
                        <option value="wiki_lint">内容深度检查</option>
                        <option value="wiki_capture">对话回答沉淀</option>
                      </select>
                      <select
                        className="v2-select"
                        aria-label="按结果筛选日志"
                        value={operationLogFilters.status}
                        onChange={(event) => onOperationLogFiltersChange({ ...operationLogFilters, status: event.target.value })}
                      >
                        <option value="">全部结果</option>
                        <option value="success">成功</option>
                        <option value="succeeded">已完成</option>
                        <option value="failed">失败</option>
                        <option value="partial">部分完成</option>
                      </select>
                      <select
                        className="v2-select"
                        aria-label="按来源筛选日志"
                        value={operationLogFilters.source}
                        onChange={(event) => onOperationLogFiltersChange({ ...operationLogFilters, source: event.target.value })}
                      >
                        <option value="">全部来源</option>
                        <option value="web">网页端</option>
                        <option value="mcp">MCP</option>
                        <option value="wiki">后台学习</option>
                        <option value="admin_rebuild">索引重建</option>
                      </select>
                    </div>
                  )}

                  {operationLogError && <p className="v2-inline-msg is-error" role="alert">{operationLogError}</p>}

                  <div className="v2-log-list">
                    {isOperationLogLoading && (!operationLogs || operationLogs.items.length === 0) ? (
                      <p className="v2-muted">正在读取操作日志…</p>
                    ) : !operationLogs || operationLogs.items.length === 0 ? (
                      <p className="v2-muted">暂无符合条件的操作记录。</p>
                    ) : (
                      operationLogs.items.map((log) => {
                        const isFail = log.status === 'failed'
                        return (
                          <div key={log.id} className="v2-s-row">
                            <div className="v2-s-row-info">
                              <strong>
                                {operationLabel(log.operation)}
                                {log.documentName ? ` · ${log.documentName}` : ''}
                              </strong>
                              <small>
                                {formatLogTime(log.createdAt)} · {sourceLabel(log.source)}
                                {(log.knowledgeBaseName || log.knowledgeBaseId) ? ` · ${log.knowledgeBaseName || log.knowledgeBaseId}` : ''}
                                {formatLogMeta(log) ? ` · ${formatLogMeta(log)}` : ''}
                              </small>
                              {(log.error || log.message) && (
                                <small className={isFail ? 'v2-text-danger' : undefined}>
                                  {log.error || log.message}
                                </small>
                              )}
                            </div>
                            <span className={`v2-pill ${isFail ? 'is-danger' : 'is-success'}`}>
                              {operationStatusLabel(log.status)}
                            </span>
                          </div>
                        )
                      })
                    )}
                  </div>
                </section>
              </>
            )}
          </div>
        </div>
      </main>
    </section>
  )
}

export default SettingsPanel
