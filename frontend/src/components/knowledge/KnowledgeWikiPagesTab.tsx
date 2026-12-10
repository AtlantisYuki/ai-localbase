import { useCallback, useEffect, useRef, useState } from 'react'
import { downloadWiki, wikiRequest, type WikiList, type WikiPage } from '../../services/api'
import AppIcon from '../common/AppIcon'
import { formatWikiTime, WikiPageViewer, wikiStatusLabel } from './WikiPanel'

interface KnowledgeWikiPagesTabProps {
  knowledgeBaseId: string
  focusPageId?: string | null
  focusRevision?: number
  pendingCount: number
  canCompile: boolean
  compileBusy: boolean
  onCompileAll: () => void
  onOpenDocs: () => void
  onNavigatePage?: (pageId: string | null, revision: number) => void
  onChanged?: () => void
}

/** 主题总结卡片网格与阅读器：单篇自带「历史版本」回溯与在线编辑。 */
export default function KnowledgeWikiPagesTab({
  knowledgeBaseId,
  focusPageId = null,
  focusRevision = 0,
  pendingCount,
  canCompile,
  compileBusy,
  onCompileAll,
  onOpenDocs,
  onNavigatePage,
  onChanged,
}: KnowledgeWikiPagesTabProps) {
  const [pages, setPages] = useState<WikiList<WikiPage>>({ items: [], total: 0, nextCursor: '' })
  const [query, setQuery] = useState('')
  const [debouncedQuery, setDebouncedQuery] = useState('')
  const [pageType, setPageType] = useState('')
  const [freshness, setFreshness] = useState('')
  const [cursor, setCursor] = useState('')
  const [pageId, setPageId] = useState<string | null>(focusPageId)
  const [revision, setRevision] = useState(focusRevision)
  const [loading, setLoading] = useState(false)
  const [exporting, setExporting] = useState(false)
  const [error, setError] = useState('')
  const seqRef = useRef(0)

  useEffect(() => {
    if (focusPageId) {
      setPageId(focusPageId)
      setRevision(focusRevision)
    }
  }, [focusPageId, focusRevision])

  useEffect(() => {
    const trimmed = query.trim()
    if (!trimmed) {
      setDebouncedQuery('')
      return
    }
    const timer = window.setTimeout(() => setDebouncedQuery(trimmed), 250)
    return () => window.clearTimeout(timer)
  }, [query])

  const loadPages = useCallback(async (signal?: AbortSignal) => {
    const seq = ++seqRef.current
    setLoading(true)
    setError('')
    try {
      const params = new URLSearchParams({ query: debouncedQuery, pageType, freshness, cursor })
      const data = await wikiRequest<WikiList<WikiPage>>(knowledgeBaseId, `/pages?${params}`, 'GET', undefined, signal)
      if (seq === seqRef.current && !signal?.aborted) {
        setPages(data)
      }
    } catch (reason) {
      if (seq === seqRef.current && !signal?.aborted) {
        setError(reason instanceof Error ? reason.message : '读取主题总结失败')
      }
    } finally {
      if (seq === seqRef.current && !signal?.aborted) {
        setLoading(false)
      }
    }
  }, [knowledgeBaseId, debouncedQuery, pageType, freshness, cursor])

  useEffect(() => {
    const controller = new AbortController()
    void loadPages(controller.signal)
    return () => controller.abort()
  }, [loadPages])

  function openPage(id: string | null, rev = 0) {
    setPageId(id)
    setRevision(rev)
    onNavigatePage?.(id, rev)
  }

  async function handleExportMarkdown() {
    setExporting(true)
    setError('')
    try {
      await downloadWiki(knowledgeBaseId)
    } catch (reason) {
      setError(reason instanceof Error ? reason.message : '导出 Markdown 失败')
    } finally {
      setExporting(false)
    }
  }

  if (pageId) {
    return (
      <div className="v2-reader-wrap">
        <WikiPageViewer
          key={`${pageId}-${revision}`}
          knowledgeBaseId={knowledgeBaseId}
          pageId={pageId}
          initialRevision={revision}
          showHistory
          onClose={() => openPage(null, 0)}
          onSaved={() => {
            void loadPages()
            onChanged?.()
          }}
        />
      </div>
    )
  }

  return (
    <section className="v2-section-stack" aria-label="AI 主题总结列表">
      <div className="v2-toolbar">
        <div className="v2-toolbar-group">
          <div className="v2-search-box" style={{ width: 240 }}>
            <AppIcon name="search" size={14} />
            <input
              aria-label="搜索主题总结"
              className="v2-input"
              placeholder="搜索总结标题或内容…"
              value={query}
              onChange={(event) => {
                setQuery(event.target.value)
                setCursor('')
              }}
            />
          </div>
          <select
            aria-label="按主题类型筛选"
            className="v2-select"
            value={pageType}
            onChange={(event) => {
              setPageType(event.target.value)
              setCursor('')
            }}
          >
            <option value="">全部类型</option>
            <option value="overview">总览</option>
            <option value="topic">专题</option>
            <option value="entity">实体 / 模块</option>
            <option value="decision">决策</option>
            <option value="comparison">对比</option>
            <option value="synthesis">综合沉淀</option>
          </select>
          <select
            aria-label="按内容时效筛选"
            className="v2-select"
            value={freshness}
            onChange={(event) => {
              setFreshness(event.target.value)
              setCursor('')
            }}
          >
            <option value="">全部时效</option>
            <option value="fresh">最新</option>
            <option value="stale">原文有更新</option>
            <option value="missing-source">原文已删除</option>
          </select>
        </div>

        <div className="v2-toolbar-group">
          {pages.total > 0 && (
            <button
              type="button"
              className="v2-btn v2-btn-sm"
              disabled={exporting}
              onClick={() => void handleExportMarkdown()}
            >
              <AppIcon name="download" size={13} />
              {exporting ? '导出中…' : '导出 Markdown'}
            </button>
          )}
          <button
            type="button"
            className="v2-btn v2-btn-sm v2-btn-ghost"
            disabled={loading}
            onClick={() => void loadPages()}
            aria-label="刷新主题总结"
          >
            <AppIcon name="refresh" size={14} />
          </button>
        </div>
      </div>

      {error && <p className="v2-inline-msg is-error" role="alert">{error}</p>}
      {loading && !pages.items.length && <p className="v2-muted" role="status">正在读取主题总结…</p>}

      {pages.items.length > 0 && (
        <div className="v2-summary-grid">
          {pages.items.map((page) => {
            const uniqueSources = new Set((page.wiki.sourceRefs ?? []).map((ref) => ref.documentId)).size
            return (
              <button
                key={page.id}
                type="button"
                className="v2-summary-card"
                onClick={() => openPage(page.id, 0)}
              >
                <div className="v2-card-head">
                  <div className="v2-toolbar-group">
                    <span className="v2-pill is-accent">第 {page.wiki.revision} 版</span>
                    {page.wiki.freshness && page.wiki.freshness !== 'fresh' && (
                      <span className="v2-pill is-warning">{wikiStatusLabel(page.wiki.freshness)}</span>
                    )}
                  </div>
                  <span className="v2-card-date">{formatWikiTime(page.wiki.updatedAt)}</span>
                </div>
                <h3>{page.name}</h3>
                <p>
                  综合 {uniqueSources} 份原始文件 · {wikiStatusLabel(page.wiki.pageType)}
                </p>
                <div className="v2-summary-card-meta">
                  <span>点击阅读与查看历史版本</span>
                  <span>→</span>
                </div>
              </button>
            )
          })}
        </div>
      )}

      {!loading && pages.items.length === 0 && (
        <div className="v2-empty-card">
          <AppIcon name="book" size={28} />
          <strong>还没有主题总结</strong>
          <p>
            {pendingCount > 0
              ? `本库有 ${pendingCount} 份文件待 AI 学习，学习完成后会自动生成按主题归类的总结文章。`
              : '上传原始文件并让 AI 学习后，这里会自动沉淀结构化的主题总结。'}
          </p>
          <div className="v2-toolbar-group">
            {pendingCount > 0 && (
              <button
                type="button"
                className="v2-btn v2-btn-primary"
                disabled={compileBusy || !canCompile}
                onClick={onCompileAll}
              >
                <AppIcon name="sparkles" size={14} />
                让 AI 学习待处理文件（{pendingCount}）
              </button>
            )}
            <button type="button" className="v2-btn" onClick={onOpenDocs}>
              去「原始文件」上传或挑选
            </button>
          </div>
        </div>
      )}

      {(cursor || pages.nextCursor) && (
        <div className="v2-toolbar-group">
          {cursor && <button type="button" className="v2-btn v2-btn-sm" onClick={() => setCursor('')}>回到首页</button>}
          {pages.nextCursor && <button type="button" className="v2-btn v2-btn-sm" onClick={() => setCursor(pages.nextCursor)}>下一页</button>}
        </div>
      )}
    </section>
  )
}
