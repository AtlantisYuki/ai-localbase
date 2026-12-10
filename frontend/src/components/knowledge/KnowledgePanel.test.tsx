import { describe, expect, it } from 'vitest'
import { renderToStaticMarkup } from 'react-dom/server'
import BackgroundTaskDrawer, {
  formatFriendlyTaskError,
  formatFriendlyTaskStage,
  formatTaskSubprogress,
} from '../common/BackgroundTaskDrawer'
import DocumentList, { resolveUnifiedDocStatus } from './DocumentList'
import KnowledgeConflictsTab from './KnowledgeConflictsTab'
import KnowledgePanel from './KnowledgePanel'
import type { DocumentItem, KnowledgeBase } from '../../App'
import type { WikiJob } from '../../services/api'

const sampleDocs: DocumentItem[] = [
  {
    id: 'doc-1',
    kind: 'source',
    name: '20261106-api-开放接口-knowledge.md',
    size: 2048,
    sizeLabel: '2.0 KB',
    uploadedAt: '2026-11-06T08:00:00Z',
    status: 'indexed',
    chunkCount: 4,
  },
  {
    id: 'doc-2',
    kind: 'source',
    name: '20261106-api-开放接口-002-施工文档.md',
    size: 1024,
    sizeLabel: '1.0 KB',
    uploadedAt: '2026-11-06T08:05:00Z',
    status: 'indexed',
    chunkCount: 2,
  },
  {
    id: 'doc-3',
    kind: 'source',
    name: '20261106-api-编号规范-knowledge.md',
    size: 1536,
    sizeLabel: '1.5 KB',
    uploadedAt: '2026-11-06T08:10:00Z',
    status: 'indexed',
    chunkCount: 3,
  },
]

const sampleKb: KnowledgeBase = {
  id: 'kb-20',
  name: '产品研发库',
  description: '产品接口与计费规则文档',
  documents: sampleDocs,
  createdAt: '2026-07-06T02:01:53Z',
}

const sampleFailedJob: WikiJob = {
  id: 'job-err-1',
  knowledgeBaseId: 'kb-20',
  kind: 'ingest',
  status: 'failed',
  stage: 'plan',
  attempt: 1,
  error: '模型响应超时：context deadline exceeded',
  documentIds: ['doc-1'],
  sourceNames: ['20261106-api-开放接口-knowledge.md'],
  totalSegments: 3,
  processedSegments: 3,
  totalPages: 0,
  checkedPages: 0,
  updatedAt: '2026-11-06T09:00:00Z',
}

describe('易用性重构后的知识库工作台与后台任务抽屉', () => {
  it('展示三标签架构（原始文件 / AI 知识 / 权威规则）与去提问/搜一下入口，清除旧版晦涩运维入口', () => {
    const html = renderToStaticMarkup(
      <KnowledgePanel
        open
        knowledgeBases={[sampleKb]}
        collapsedKnowledgeBases={{}}
        onToggleCollapse={() => {}}
        selectedKnowledgeBaseId="kb-20"
        activeKnowledgeBaseId={null}
        activeKnowledgeScope="none"
        activeDocumentId={null}
        onSelectKnowledgeBase={() => {}}
        onSelectDocument={() => {}}
        onAskInChat={() => {}}
        onCreateKnowledgeBase={() => {}}
        onDeleteKnowledgeBase={() => {}}
        onExportKnowledgeBase={() => {}}
        onUploadFiles={() => {}}
        onUploadDirectory={() => {}}
        directoryUploadTask={{
          knowledgeBaseId: null,
          status: 'idle',
          totalFiles: 0,
          eligibleFiles: 0,
          skippedFiles: 0,
          successFiles: 0,
          failedFiles: 0,
          pendingFiles: 0,
          processedFiles: 0,
          currentFileName: '',
          currentFilePath: '',
          failedItems: [],
          skippedItems: [],
          summaryMessage: '',
        }}
        knowledgeBaseFileUploadStates={{}}
        exportingKnowledgeBaseId={null}
        onCancelDirectoryUpload={() => {}}
        onContinueDirectoryUpload={() => {}}
        onRemoveDocument={() => {}}
        onFetchKnowledgeBaseHealth={async () => {
          throw new Error('not called in SSR')
        }}
        onFetchDocumentDetail={async () => {
          throw new Error('not called in SSR')
        }}
        onReindexDocument={async () => sampleDocs[0]}
        onClose={() => {}}
        onOpenTaskDrawer={() => {}}
      />,
    )

    expect(html).toContain('原始文件')
    expect(html).toContain('AI 知识')
    expect(html).toContain('权威规则')
    expect(html).toContain('去提问')
    expect(html).toContain('搜一下')
    expect(html).toContain('上传文件夹')
    expect(html).not.toContain('全站编译队列')
    expect(html).not.toContain('全库发布历史')
    expect(html).not.toContain('系统操作日志')
    expect(html).not.toContain('任务与体检')
    expect(html).not.toContain('向量维护')
  })

  it('将底层索引与 AI 学习合并为单一清晰状态，失败行直接提供人话原因与重试学习按钮', () => {
    expect(resolveUnifiedDocStatus(sampleDocs[0], undefined, 'succeeded').text).toBe('已学完')
    expect(resolveUnifiedDocStatus(sampleDocs[0], undefined, 'pending').text).toBe('待 AI 学习')
    expect(resolveUnifiedDocStatus(sampleDocs[0], undefined, 'failed').text).toBe('学习失败')
    expect(resolveUnifiedDocStatus(sampleDocs[0], undefined, 'skipped').text).toBe('仅原文搜索')

    const html = renderToStaticMarkup(
      <DocumentList
        documents={sampleDocs}
        filteredDocuments={sampleDocs}
        page={1}
        knowledgeBaseId="kb-20"
        activeDocumentId={null}
        isBrowsingActiveKnowledgeBase={false}
        healthByDocumentId={new Map()}
        compileStates={{
          'doc-1': 'failed',
          'doc-2': 'skipped',
          'doc-3': 'succeeded',
        }}
        failedJobByDocId={new Map([['doc-1', sampleFailedJob]])}
        documentDetailLoadingId={null}
        reindexingDocumentId={null}
        selectedIds={[]}
        batchBusy={false}
        onToggleSelection={() => {}}
        onSelectDocument={() => {}}
        onOpenDocumentDetail={() => {}}
        onReindexDocument={() => {}}
        onRetryDocumentLearning={() => {}}
        onRemoveDocument={() => {}}
        onPageChange={() => {}}
      />,
    )

    expect(html).toContain('学习失败')
    expect(html).toContain('重试学习')
    expect(html).toContain('模型思考超时')
    expect(html).toContain('仅原文搜索')
    expect(html).toContain('已学完')
    expect(html).not.toContain('已按 v4 编译')
    expect(html).not.toContain('过程稿跳过')
  })

  it('渲染统一「待确认」面板与滑出式「后台学习任务」抽屉，翻译常见错误与阶段为大白话', () => {
    const thinkingMsg = formatFriendlyTaskError('context deadline exceeded')
    expect(thinkingMsg).toContain('模型思考超时')
    expect(thinkingMsg).toContain('1800 秒')
    expect(thinkingMsg).not.toContain('调至 300 秒')

    const dialMsg = formatFriendlyTaskError(
      'configured chat model failed: 模型响应超时，请检查模型服务或调整对应请求时限：dial tcp 192.0.2.1:8443: i/o timeout',
    )
    expect(dialMsg).toContain('网络连接超时或中断')
    expect(dialMsg).not.toContain('调至 300 秒')

    expect(formatFriendlyTaskError('Failed to fetch')).toContain('无法连接本地服务')
    expect(formatFriendlyTaskError('interrupted')).toContain('服务重启')
    expect(formatFriendlyTaskStage(sampleFailedJob)).toBe('正在归并结论与更新总结')

    const extractProgress = formatTaskSubprogress({
      ...sampleFailedJob,
      status: 'running',
      stage: 'extract',
      totalSegments: 15,
      processedSegments: 11,
      totalBatches: 0,
      processedBatches: 0,
    })
    expect(extractProgress?.label).toBe('子任务：12/15')

    const planProgress = formatTaskSubprogress({
      ...sampleFailedJob,
      status: 'running',
      stage: 'plan',
      totalSegments: 15,
      processedSegments: 15,
      totalBatches: 12,
      processedBatches: 7,
    })
    expect(planProgress?.label).toBe('子任务：8/12')
    expect(planProgress?.detail).toContain('已完成 7/12 批')

    const conflictsHtml = renderToStaticMarkup(
      <KnowledgeConflictsTab
        knowledgeBaseId="kb-20"
        enabled
        busy={false}
        onRunDeepCheck={() => {}}
        onOpenPage={() => {}}
        onOpenFact={() => {}}
        onOpenRule={() => {}}
      />,
    )
    expect(conflictsHtml).toContain('待确认')
    expect(conflictsHtml).toContain('快速扫描')
    expect(conflictsHtml).toContain('AI 深度查矛盾')

    const drawerHtml = renderToStaticMarkup(
      <BackgroundTaskDrawer
        open
        knowledgeBases={[sampleKb]}
        onClose={() => {}}
        onOpenLearningSettings={() => {}}
      />,
    )
    expect(drawerHtml).toContain('后台学习任务')
    expect(drawerHtml).toContain('调整速度与超时')
    expect(drawerHtml).toContain('进行中')
    expect(drawerHtml).toContain('失败')
  })
})
