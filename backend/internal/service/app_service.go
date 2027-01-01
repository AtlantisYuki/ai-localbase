package service

import (
	"context"
	"fmt"
	"hash/fnv"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

const (
	ragSearchTopKDocument          = 6
	ragSearchCandidateTopKDocument = 12
	ragSearchTopKKnowledgeBase     = 10
	ragSearchCandidateTopKAllDocs  = 32
	ragMaxChunksPerDocument        = 2
	ragMaxWikiChunksInAuto         = 2
	ragWikiCandidateCapInAuto      = 12
	ragMaxFactChunksInAuto         = 3
	ragFactCandidateCapInAuto      = 12

	RetrievalScopeAuto   = "auto"
	RetrievalScopeSource = "source"
	RetrievalScopeWiki   = "wiki"
	RetrievalScopeFact   = "fact"

	rerankVectorWeight  = 0.72
	rerankKeywordWeight = 0.28
	mmrLambda           = 0.75

	lowConfidenceTopScoreThreshold = 0.22
	lowConfidenceAvgScoreThreshold = 0.18

	// wikiModelConcurrency 是旧配置缺省时的全站任务并发数，同库仍串行。
	wikiModelConcurrency = 5
)

type AppService struct {
	// 快照与落盘必须处于同一串行区间，防止旧快照晚于新快照发布。
	stateSaveMu   sync.Mutex
	documentLocks sync.Map
	// 数据或配置变化后推进版本，使尚在 TTL 内的旧检索条目立即不可复用。
	retrievalRevision  atomic.Uint64
	state              *model.AppState
	store              *AppStateStore
	chatHistory        ChatHistoryStore
	operationLogs      OperationLogStore
	qdrant             *QdrantService
	rag                *RagService
	staging            *UploadStagingService
	jobsMu             sync.Mutex
	jobsWorkers        sync.WaitGroup
	jobsClosed         bool
	indexPublishGuards sync.Map
	jobs               map[string]*indexJobState
	serverConfig       model.ServerConfig
	reranker           SemanticReranker
	queryRewriter      QueryRewriter
	semanticCache      *SemanticCache
	contextCompressor  ContextCompressor
	// Wiki 执行队列由单一进程维护，持久任务仍存入库状态。
	wikiRunMu   sync.Mutex
	wikiRunning map[string]bool
	wikiClosed  bool
	wikiWorkers sync.WaitGroup
	// ponytail: 限额只覆盖当前进程，多实例部署时需重新评估跨实例调度。
	wikiActiveJobs   int           // 已领取且尚未结束的任务数量，由wikiRunMu保护。
	wikiQueueChanged chan struct{} // 配置变更或释放名额时广播，等待者重新检查条件。
	wikiStop         chan struct{} // 关闭时广播，未领取任务继续保持queued供重启恢复。
}

// KnowledgeBaseExportKnowledgeBase 描述导出包中的知识库元数据，避免暴露内部文档路径。
type KnowledgeBaseExportKnowledgeBase struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	CreatedAt   string `json:"createdAt"`
}

// KnowledgeBaseExportDocument 描述单个文档在导出包中的状态。
type KnowledgeBaseExportDocument struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	UploadedAt  string `json:"uploadedAt"`
	Status      string `json:"status"`
	Size        int64  `json:"size"`
	SizeLabel   string `json:"sizeLabel"`
	ArchivePath string `json:"archivePath"`
	Exported    bool   `json:"exported"`
	Reason      string `json:"reason"`
}

// KnowledgeBaseExportManifest 描述 zip 中 manifest.json 的结构。
type KnowledgeBaseExportManifest struct {
	KnowledgeBase KnowledgeBaseExportKnowledgeBase `json:"knowledgeBase"`
	ExportedAt    string                           `json:"exportedAt"`
	Documents     []KnowledgeBaseExportDocument    `json:"documents"`
}

// KnowledgeBaseExportFile 记录 zip 内相对路径与宿主机归档文件路径的映射。
type KnowledgeBaseExportFile struct {
	ArchivePath string
	SourcePath  string
}

// SemanticReranker 语义重排器接口
// Rerank 对候选 chunks 按与 query 的语义相关度重新排序
// 返回排序后的 chunks（score 已更新）
type SemanticReranker interface {
	Rerank(ctx context.Context, query string, chunks []RetrievedChunk) ([]RetrievedChunk, error)
}

// ContextCompressor 上下文压缩器接口
// Compress 将多个 chunks 压缩为简洁的上下文文本
// 保留与 query 最相关的信息，去除冗余
type ContextCompressor interface {
	Compress(ctx context.Context, query string, chunks []RetrievedChunk) (string, error)
}

// LLMContextCompressor 基于 LLM 的上下文压缩器
type LLMContextCompressor struct {
	llmSvc    *LLMService
	maxTokens int
	enabled   bool
	configFn  func() model.ChatModelConfig
}

// NewLLMContextCompressor 创建 LLM 上下文压缩器
func NewLLMContextCompressor(llmSvc *LLMService, maxTokens int) *LLMContextCompressor {
	if maxTokens <= 0 {
		maxTokens = 800
	}
	return &LLMContextCompressor{llmSvc: llmSvc, maxTokens: maxTokens, enabled: true}
}

// SetChatConfigProvider 注入 Chat 配置提供函数
func (c *LLMContextCompressor) SetChatConfigProvider(provider func() model.ChatModelConfig) {
	if c == nil {
		return
	}
	c.configFn = provider
}

// Compress 使用 LLM 压缩上下文
// 只在 chunks 总字符数（按 Unicode rune 计数）超过阈值（默认 2000 字符）时才压缩，
// 并要求保留 [DocumentName#Index] 来源标签及关键数字、日期、术语以便后续引用校验。
func (c *LLMContextCompressor) Compress(ctx context.Context, query string, chunks []RetrievedChunk) (string, error) {
	if c == nil || !c.enabled {
		return "", nil
	}
	if c.llmSvc == nil {
		return "", fmt.Errorf("llm service is nil")
	}
	if chunksTotalChars(chunks) <= 2000 {
		return "", nil
	}
	chunkText := buildChunkText(chunks)
	prompt := fmt.Sprintf(
		"请从以下文档中提取与问题最相关的信息，简洁总结（不超过%d个token）。\n"+
			"要求：\n"+
			"1. 保留每条相关片段原有的 [DocumentName#Index] 来源标签，不要删除或改写来源标签。\n"+
			"2. 原样保留关键数字、日期、专有名词和核心术语，不要随意改写或省略，以便后续引用校验。\n"+
			"问题：%s\n文档：%s",
		c.maxTokens, query, chunkText,
	)
	request := model.ChatCompletionRequest{
		Messages: []model.ChatMessage{{Role: "user", Content: prompt}},
	}
	if c.configFn != nil {
		request.Config = c.configFn()
	}
	resp, err := c.llmSvc.Chat(request)
	if err != nil {
		return "", err
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("empty llm response")
	}
	return strings.TrimSpace(resp.Choices[0].Message.Content), nil
}

type rerankChatConfigContextKey struct{}

func withRerankChatConfig(ctx context.Context, cfg model.ChatModelConfig) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, rerankChatConfigContextKey{}, cfg)
}

func rerankChatConfigFromContext(ctx context.Context) (model.ChatModelConfig, bool) {
	if ctx == nil {
		return model.ChatModelConfig{}, false
	}
	cfg, ok := ctx.Value(rerankChatConfigContextKey{}).(model.ChatModelConfig)
	return cfg, ok
}

func clampUnitScore(score float64) float64 {
	if math.IsNaN(score) || math.IsInf(score, -1) || score < 0 {
		return 0
	}
	if math.IsInf(score, 1) || score > 1 {
		return 1
	}
	return score
}

// EmbeddingReranker 基于 embedding cosine similarity 的重排器
// 这是一个轻量级实现：计算 query embedding 与每个 chunk embedding 的 cosine similarity
// 不依赖外部模型服务，直接复用现有 EmbedTexts 能力
type EmbeddingReranker struct {
	ragSvc          *RagService
	embeddingConfig func() model.EmbeddingModelConfig
	vectorSize      func() int
	embed           func(ctx context.Context, cfg model.EmbeddingModelConfig, texts []string, vectorSize int) ([][]float64, error)
}

// NewEmbeddingReranker 创建基于 embedding 的重排器
func NewEmbeddingReranker(ragSvc *RagService) *EmbeddingReranker {
	return &EmbeddingReranker{ragSvc: ragSvc}
}

// SetEmbeddingConfigProvider 注入 embedding 配置提供函数
func (r *EmbeddingReranker) SetEmbeddingConfigProvider(provider func() model.EmbeddingModelConfig) {
	r.embeddingConfig = provider
}

// SetVectorSizeProvider 注入向量维度提供函数
func (r *EmbeddingReranker) SetVectorSizeProvider(provider func() int) {
	r.vectorSize = provider
}

// Rerank 使用 embedding cosine similarity 重排
func (r *EmbeddingReranker) Rerank(ctx context.Context, query string, chunks []RetrievedChunk) ([]RetrievedChunk, error) {
	if len(chunks) == 0 {
		return nil, nil
	}
	if r == nil {
		return nil, fmt.Errorf("embedding reranker is nil")
	}

	cfg := model.EmbeddingModelConfig{}
	if r.embeddingConfig != nil {
		cfg = r.embeddingConfig()
	}
	vectorSize := 0
	if r.vectorSize != nil {
		vectorSize = r.vectorSize()
	}

	embed := r.embed
	if embed == nil {
		if r.ragSvc == nil {
			return nil, fmt.Errorf("rag service is nil")
		}
		embed = r.ragSvc.EmbedTexts
	}

	queryVectors, err := embed(ctx, cfg, []string{query}, vectorSize)
	if err != nil {
		return nil, fmt.Errorf("embed query: %w", err)
	}
	if len(queryVectors) == 0 {
		return nil, fmt.Errorf("empty query embedding")
	}

	texts := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		texts = append(texts, chunk.EmbeddingText())
	}
	chunkVectors, err := embed(ctx, cfg, texts, vectorSize)
	if err != nil {
		return nil, fmt.Errorf("embed chunks: %w", err)
	}
	if len(chunkVectors) != len(chunks) {
		return nil, fmt.Errorf("embedding size mismatch: %d != %d", len(chunkVectors), len(chunks))
	}

	queryVec := float64ToFloat32(queryVectors[0])
	ranked := make([]RetrievedChunk, len(chunks))
	copy(ranked, chunks)
	for i := range ranked {
		chunkVec := float64ToFloat32(chunkVectors[i])
		similarity := cosineSimilarity(queryVec, chunkVec)
		ranked[i].Score = clampUnitScore(float64(similarity))
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Score == ranked[j].Score {
			if ranked[i].DocumentID == ranked[j].DocumentID {
				return ranked[i].Index < ranked[j].Index
			}
			return ranked[i].DocumentID < ranked[j].DocumentID
		}
		return ranked[i].Score > ranked[j].Score
	})
	return ranked, nil
}

// LLMReranker 基于 LLM 打分的重排器
// 对每个 (query, chunk) 对，让 LLM 打 0-10 的相关度分数并归一化到 [0, 1]
// 精度更高但延迟更大，适合 topK 较小的场景（≤5个候选）
type LLMReranker struct {
	llmSvc     *LLMService
	chatConfig func() model.ChatModelConfig
}

// NewLLMReranker 创建基于 LLM 的重排器
func NewLLMReranker(llmSvc *LLMService) *LLMReranker {
	return &LLMReranker{llmSvc: llmSvc}
}

// SetChatConfigProvider 注入 Chat 配置提供函数
func (r *LLMReranker) SetChatConfigProvider(provider func() model.ChatModelConfig) {
	r.chatConfig = provider
}

// RerankWithChatConfig 使用显式传入的请求级聊天配置执行 LLM 重排。
func (r *LLMReranker) RerankWithChatConfig(ctx context.Context, query string, chunks []RetrievedChunk, chatConfig model.ChatModelConfig) ([]RetrievedChunk, error) {
	return r.Rerank(withRerankChatConfig(ctx, chatConfig), query, chunks)
}

// Rerank 使用 LLM 对每个候选打分
func (r *LLMReranker) Rerank(ctx context.Context, query string, chunks []RetrievedChunk) ([]RetrievedChunk, error) {
	if len(chunks) == 0 {
		return nil, nil
	}
	if r == nil || r.llmSvc == nil {
		return nil, fmt.Errorf("llm service is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	config := model.ChatModelConfig{}
	if reqCfg, ok := rerankChatConfigFromContext(ctx); ok && strings.TrimSpace(reqCfg.Model) != "" {
		config = reqCfg
	} else if r.chatConfig != nil {
		config = r.chatConfig()
	}
	if strings.TrimSpace(config.Model) == "" {
		return nil, fmt.Errorf("chat model config is empty")
	}

	scores := make([]float64, len(chunks))
	for i, chunk := range chunks {
		scores[i] = clampUnitScore(chunk.Score)
	}
	errs := make([]error, len(chunks))
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup

	for i, chunk := range chunks {
		wg.Add(1)
		go func(idx int, text string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}
			if err := ctx.Err(); err != nil {
				errs[idx] = err
				return
			}

			prompt := fmt.Sprintf("请评估以下文档与问题的相关度，返回0-10的整数分数。\n问题：%s\n文档：%s\n分数：", query, text)
			resp, err := r.llmSvc.ChatStrict(ctx, model.ChatCompletionRequest{
				Messages: []model.ChatMessage{{Role: "user", Content: prompt}},
				Config:   config,
			})
			if err != nil {
				errs[idx] = err
				return
			}
			if len(resp.Choices) == 0 {
				errs[idx] = fmt.Errorf("empty llm response")
				return
			}
			rawScore, err := parseLLMScore(resp.Choices[0].Message.Content)
			if err != nil {
				errs[idx] = err
				return
			}
			scores[idx] = clampUnitScore(rawScore / 10.0)
		}(i, chunk.Text)
	}

	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	failedCount := 0
	var firstErr error
	for i, err := range errs {
		if err != nil {
			failedCount++
			if firstErr == nil {
				firstErr = err
			}
			log.Printf("llm rerank chunk %d (%s) failed, retaining pre-rerank score %.4f: %v", i, chunks[i].DocumentID, scores[i], err)
		}
	}
	if failedCount == len(chunks) {
		return nil, fmt.Errorf("all llm rerank candidates failed: %w", firstErr)
	}

	ranked := make([]RetrievedChunk, len(chunks))
	copy(ranked, chunks)
	for i := range ranked {
		ranked[i].Score = scores[i]
	}

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Score == ranked[j].Score {
			if ranked[i].DocumentID == ranked[j].DocumentID {
				return ranked[i].Index < ranked[j].Index
			}
			return ranked[i].DocumentID < ranked[j].DocumentID
		}
		return ranked[i].Score > ranked[j].Score
	})
	return ranked, nil
}

// NewAppService 组装文档与模型服务，加载保存的状态并恢复可排队的Wiki任务。
// 每个服务实例独立持有Wiki任务名额；状态加载或启动持久化错误沿用日志报告，返回已初始化服务。
func NewAppService(qdrant *QdrantService, store *AppStateStore, chatHistory ChatHistoryStore, serverConfig model.ServerConfig) *AppService {
	stagingDir := strings.TrimSpace(serverConfig.StagingDir)
	if stagingDir == "" {
		stagingDir = "data/staging"
	}
	service := &AppService{
		state:            defaultAppState(serverConfig),
		store:            store,
		chatHistory:      chatHistory,
		qdrant:           qdrant,
		rag:              NewRagService(),
		staging:          NewUploadStagingService(stagingDir),
		jobs:             map[string]*indexJobState{},
		serverConfig:     serverConfig,
		wikiQueueChanged: make(chan struct{}),
		wikiStop:         make(chan struct{}),
	}
	service.rag.SetQdrantService(qdrant)
	if strings.TrimSpace(serverConfig.OperationLogFile) != "" {
		operationLogs, err := NewSQLiteOperationLogStore(serverConfig.OperationLogFile)
		if err != nil {
			log.Printf("failed to initialize sqlite operation log store: %v", err)
		} else {
			service.operationLogs = operationLogs
		}
	}

	if serverConfig.EnableSemanticReranker {
		service.reranker = NewEmbeddingReranker(service.rag)
		if embeddingReranker, ok := service.reranker.(*EmbeddingReranker); ok {
			embeddingReranker.SetEmbeddingConfigProvider(service.currentEmbeddingConfig)
			embeddingReranker.SetVectorSizeProvider(service.qdrantVectorSize)
		}
	}

	if serverConfig.EnableSemanticCache {
		service.semanticCache = NewSemanticCache(0, 0, 0)
	}

	if serverConfig.EnableQueryRewrite || serverConfig.EnableContextCompression {
		llmService := NewLLMService()
		if serverConfig.EnableQueryRewrite {
			service.SetQueryRewriter(NewLLMQueryRewriter(llmService, 3))
		}
		if serverConfig.EnableContextCompression {
			service.SetContextCompressor(NewLLMContextCompressor(llmService, 800))
		}
	}

	if store != nil {
		if loadedState, err := store.Load(); err != nil {
			log.Printf("failed to load app state: %v", err)
		} else if loadedState != nil {
			service.state = &model.AppState{
				Config:         loadedState.Config,
				KnowledgeBases: loadedState.KnowledgeBases,
			}
			if service.state.KnowledgeBases == nil {
				service.state.KnowledgeBases = map[string]model.KnowledgeBase{}
			}
		}
	}

	if len(service.state.KnowledgeBases) == 0 {
		// 空库仍保留用户设置，只补齐原有的默认知识库。
		service.state.KnowledgeBases = defaultAppState(serverConfig).KnowledgeBases
	}
	// 旧状态未保存 Wiki 超时时补齐默认值，并随启动快照持久化。
	if service.state.Config.Wiki.ModelTimeoutSeconds == 0 {
		service.state.Config.Wiki.ModelTimeoutSeconds = model.DefaultWikiModelTimeoutSeconds
	}
	if service.state.Config.Wiki.Queue.Concurrency == 0 {
		service.state.Config.Wiki.Queue.Concurrency = wikiModelConcurrency
	}
	syncIDCounterFromState(service.state)

	for kbID := range service.state.KnowledgeBases {
		// 仅为未设置的旧库补默认值，保留用户显式关闭的状态。
		kb := service.state.KnowledgeBases[kbID]
		if kb.Wiki == nil {
			kb.Wiki = &model.WikiState{Enabled: true, RulesVersion: defaultWikiRulesVersion, PendingSources: map[string]string{}}
			service.state.KnowledgeBases[kbID] = kb
		}
		if err := service.ensureKnowledgeBaseCollection(kbID); err != nil {
			log.Printf("failed to ensure qdrant collection for knowledge base %s: %v", kbID, err)
		}
	}
	if err := service.saveState(); err != nil {
		log.Printf("failed to persist app state during startup: %v", err)
	}
	log.Printf("wiki task concurrency limit=%d paused=%t", service.state.Config.Wiki.Queue.Concurrency, service.state.Config.Wiki.Queue.Paused)
	service.recoverIndexGenerations()
	service.recoverWikiJobs()
	service.recoverIndexJobs()

	return service
}

// Close 停止接收Wiki任务并唤醒等待者，等待当前请求退出后关闭操作日志。
// 当前模型请求沿用任务超时结束；重复关闭不重复关闭通知channel，日志关闭错误直接返回。
func (s *AppService) Close() error {
	if s != nil {
		s.jobsMu.Lock()
		s.jobsClosed = true
		s.jobsMu.Unlock()
		s.jobsWorkers.Wait()
		s.wikiRunMu.Lock()
		s.wikiClosed = true
		if s.wikiStop != nil {
			select {
			case <-s.wikiStop:
			default:
				close(s.wikiStop)
			}
		}
		s.wikiRunMu.Unlock()
		s.wikiWorkers.Wait()
	}
	if s == nil || s.operationLogs == nil {
		return nil
	}
	return s.operationLogs.Close()
}

// syncIDCounterFromState 会读取当前持久化状态中的知识库和文档编号，保证后续 NextID 不会回退撞号。
func syncIDCounterFromState(state *model.AppState) {
	if state == nil {
		return
	}

	for kbID, kb := range state.KnowledgeBases {
		util.ObserveID(kbID)
		util.ObserveID(kb.ID)
		for _, document := range kb.Documents {
			util.ObserveID(document.ID)
		}
		for _, rule := range kb.ExplicitRules {
			util.ObserveID(rule.ID)
		}
		// 未发布页面的任务 ID 与原子事实 ID 也要参与恢复，防止重启后编号碰撞。
		if kb.Wiki != nil {
			for _, job := range kb.Wiki.Jobs {
				util.ObserveID(job.ID)
			}
			for _, fact := range kb.Wiki.Facts {
				util.ObserveID(fact.ID)
			}
		}
	}
}

func (s *AppService) saveState() error {
	if s == nil {
		return nil
	}
	// 所有状态变更统一经过此处；内存模式也必须使语义缓存失效。
	s.retrievalRevision.Add(1)
	if s.store == nil {
		return nil
	}
	s.stateSaveMu.Lock()
	defer s.stateSaveMu.Unlock()

	s.state.Mu.RLock()
	state := persistentAppState{
		Config:         s.state.Config,
		KnowledgeBases: cloneKnowledgeBases(s.state.KnowledgeBases),
	}
	s.state.Mu.RUnlock()

	return s.store.Save(state)
}

func cloneKnowledgeBases(source map[string]model.KnowledgeBase) map[string]model.KnowledgeBase {
	if source == nil {
		return map[string]model.KnowledgeBase{}
	}

	cloned := make(map[string]model.KnowledgeBase, len(source))
	for id, kb := range source {
		documents := make([]model.Document, len(kb.Documents))
		copy(documents, kb.Documents)
		// Wiki 的复合字段必须深拷贝，防止候选快照修改尚未发布的内存状态。
		for i := range documents {
			documents[i].SourceRevisions = append([]model.SourceRevision(nil), documents[i].SourceRevisions...)
			if documents[i].Wiki != nil {
				page := *documents[i].Wiki
				page.Aliases = append([]string(nil), page.Aliases...)
				page.SourceRefs = append([]model.WikiSourceRef(nil), page.SourceRefs...)
				page.Links = append([]string(nil), page.Links...)
				page.History = append([]model.WikiRevision(nil), page.History...)
				for j := range page.History {
					page.History[j].SourceRefs = append([]model.WikiSourceRef(nil), page.History[j].SourceRefs...)
					page.History[j].Links = append([]string(nil), page.History[j].Links...)
				}
				documents[i].Wiki = &page
			}
		}
		if len(kb.ExplicitRules) > 0 {
			rules := make([]model.ExplicitRule, len(kb.ExplicitRules))
			copy(rules, kb.ExplicitRules)
			for i := range rules {
				rules[i].SourceDocIDs = append([]string(nil), rules[i].SourceDocIDs...)
			}
			kb.ExplicitRules = rules
		} else if kb.ExplicitRules != nil {
			kb.ExplicitRules = []model.ExplicitRule{}
		}
		if kb.Wiki != nil {
			wiki := *kb.Wiki
			wiki.PendingSources = maps.Clone(wiki.PendingSources)
			wiki.Jobs = append([]model.WikiJob(nil), wiki.Jobs...)
			for i := range wiki.Jobs {
				wiki.Jobs[i].DocumentIDs = append([]string(nil), wiki.Jobs[i].DocumentIDs...)
				wiki.Jobs[i].ChangedPageIDs = append([]string(nil), wiki.Jobs[i].ChangedPageIDs...)
				wiki.Jobs[i].ChangedFactIDs = append([]string(nil), wiki.Jobs[i].ChangedFactIDs...)
				wiki.Jobs[i].SourceVersions = maps.Clone(wiki.Jobs[i].SourceVersions)
				wiki.Jobs[i].BaseRevisions = maps.Clone(wiki.Jobs[i].BaseRevisions)
				wiki.Jobs[i].Extracts = maps.Clone(wiki.Jobs[i].Extracts)
			}
			wiki.Issues = append([]model.WikiIssue(nil), wiki.Issues...)
			for i := range wiki.Issues {
				wiki.Issues[i].PageIDs = append([]string(nil), wiki.Issues[i].PageIDs...)
				wiki.Issues[i].FactIDs = append([]string(nil), wiki.Issues[i].FactIDs...)
				wiki.Issues[i].RuleIDs = append([]string(nil), wiki.Issues[i].RuleIDs...)
				wiki.Issues[i].SourceRefs = append([]model.WikiSourceRef(nil), wiki.Issues[i].SourceRefs...)
			}
			if len(wiki.Facts) > 0 {
				wiki.Facts = append([]model.WikiFact(nil), wiki.Facts...)
				for i := range wiki.Facts {
					wiki.Facts[i].SourceRefs = append([]model.WikiSourceRef(nil), wiki.Facts[i].SourceRefs...)
				}
			}
			kb.Wiki = &wiki
		}
		kb.Documents = documents
		cloned[id] = kb
	}

	return cloned
}

func defaultAppState(serverConfig model.ServerConfig) *model.AppState {
	now := time.Now().UTC().Format(time.RFC3339)
	kbID := util.NextID("kb")
	ollamaBaseURL := serverConfig.OllamaBaseURL
	if ollamaBaseURL == "" {
		ollamaBaseURL = "http://localhost:11434"
	}
	return &model.AppState{
		Config: model.AppConfig{
			Wiki: model.WikiConfig{ModelTimeoutSeconds: model.DefaultWikiModelTimeoutSeconds, Queue: model.WikiQueueSettings{Concurrency: wikiModelConcurrency}},
			Chat: model.ChatConfig{
				Provider:            "ollama",
				BaseURL:             ollamaBaseURL,
				Model:               "qwen3.5:0.8b",
				APIKey:              "",
				Temperature:         0.7,
				ContextMessageLimit: 12,
			},
			Embedding: model.EmbeddingConfig{
				Provider: "ollama",
				BaseURL:  ollamaBaseURL,
				Model:    "nomic-embed-text",
				APIKey:   "",
			},
		},
		KnowledgeBases: map[string]model.KnowledgeBase{
			kbID: {
				ID:          kbID,
				Name:        "默认知识库",
				Description: "用于存放本地上传文档的默认知识库",
				Documents:   []model.Document{},
				CreatedAt:   now,
			},
		},
	}
}

func (s *AppService) GetHealthConfigMap(serverConfig model.ServerConfig) map[string]string {
	s.state.Mu.RLock()
	kbCount := len(s.state.KnowledgeBases)
	s.state.Mu.RUnlock()

	qdrantStatus := "disabled"
	if s.qdrant != nil && s.qdrant.IsEnabled() {
		qdrantStatus = "enabled"
	}

	return map[string]string{
		"port":               serverConfig.Port,
		"upload_dir":         serverConfig.UploadDir,
		"state_file":         serverConfig.StateFile,
		"knowledge_bases":    fmt.Sprintf("%d", kbCount),
		"qdrant_url":         serverConfig.QdrantURL,
		"qdrant_status":      qdrantStatus,
		"qdrant_vector_size": fmt.Sprintf("%d", serverConfig.QdrantVectorSize),
		"qdrant_distance":    serverConfig.QdrantDistance,
	}
}

func (s *AppService) GetConfig() model.AppConfig {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	cfg := s.state.Config
	if cfg.Chat.ContextMessageLimit <= 0 {
		cfg.Chat.ContextMessageLimit = 12
	}
	if cfg.Wiki.ModelTimeoutSeconds == 0 {
		cfg.Wiki.ModelTimeoutSeconds = model.DefaultWikiModelTimeoutSeconds
	}
	return cfg
}

func IsSensitiveStructuredFileExtension(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".csv", ".xlsx":
		return true
	default:
		return false
	}
}

func IsLocalOllamaConfig(chat model.ChatConfig, embedding model.EmbeddingConfig) bool {
	return strings.EqualFold(strings.TrimSpace(chat.Provider), "ollama") && strings.EqualFold(strings.TrimSpace(embedding.Provider), "ollama")
}

func (s *AppService) hasSensitiveStructuredDocuments() bool {
	if s == nil || s.state == nil {
		return false
	}

	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()
	for _, kb := range s.state.KnowledgeBases {
		for _, document := range kb.Documents {
			if IsSensitiveStructuredFileExtension(filepath.Ext(document.Name)) {
				return true
			}
		}
	}
	return false
}

func (s *AppService) defaultBaseURL(provider string) string {
	if provider == "ollama" {
		return s.serverConfig.OllamaBaseURL
	}
	return s.serverConfig.OllamaBaseURL + "/v1"
}

// UpdateConfig 校验并持久化完整设置；旧客户端省略 Wiki 时保留已保存值。
func (s *AppService) UpdateConfig(req model.ConfigUpdateRequest) (model.AppConfig, error) {
	if req.Wiki != nil && (req.Wiki.ModelTimeoutSeconds < 30 || req.Wiki.ModelTimeoutSeconds > 1800) {
		return model.AppConfig{}, fmt.Errorf("Wiki 模型调用超时需要在 30 到 1800 秒之间")
	}
	chatProvider := strings.TrimSpace(req.Chat.Provider)
	chatBaseURL := strings.TrimSpace(req.Chat.BaseURL)
	chatModel := strings.TrimSpace(req.Chat.Model)

	if chatProvider == "" || chatModel == "" {
		return model.AppConfig{}, fmt.Errorf("chat provider and model are required")
	}
	if chatBaseURL == "" {
		chatBaseURL = s.defaultBaseURL(chatProvider)
	}
	if req.Chat.Temperature < 0 || req.Chat.Temperature > 2 {
		return model.AppConfig{}, fmt.Errorf("chat temperature must be between 0 and 2")
	}

	embedProvider := strings.TrimSpace(req.Embedding.Provider)
	embedBaseURL := strings.TrimSpace(req.Embedding.BaseURL)
	embedModel := strings.TrimSpace(req.Embedding.Model)

	if embedProvider == "" || embedModel == "" {
		return model.AppConfig{}, fmt.Errorf("embedding provider and model are required")
	}
	if embedBaseURL == "" {
		embedBaseURL = s.defaultBaseURL(embedProvider)
	}

	contextMessageLimit := req.Chat.ContextMessageLimit
	if contextMessageLimit <= 0 {
		contextMessageLimit = 12
	}
	if contextMessageLimit > 100 {
		return model.AppConfig{}, fmt.Errorf("context message limit must be between 1 and 100")
	}

	nextConfig := model.AppConfig{
		Chat: model.ChatConfig{
			Provider:              chatProvider,
			UseDefaultTemperature: req.Chat.UseDefaultTemperature,
			BaseURL:               chatBaseURL,
			Model:                 chatModel,
			APIKey:                strings.TrimSpace(req.Chat.APIKey),
			Temperature:           req.Chat.Temperature,
			ContextMessageLimit:   contextMessageLimit,
		},
		Embedding: model.EmbeddingConfig{
			Provider: embedProvider,
			BaseURL:  embedBaseURL,
			Model:    embedModel,
			APIKey:   strings.TrimSpace(req.Embedding.APIKey),
		},
	}
	if s.hasSensitiveStructuredDocuments() && !IsLocalOllamaConfig(nextConfig.Chat, nextConfig.Embedding) {
		return model.AppConfig{}, fmt.Errorf("sensitive structured documents require local ollama for both chat and embedding")
	}

	// 与队列设置共用持久化锁，保存成功前不发布新配置，避免失败回滚覆盖并发更新。
	s.stateSaveMu.Lock()
	defer s.stateSaveMu.Unlock()
	s.state.Mu.Lock()
	defer s.state.Mu.Unlock()
	previousConfig := s.state.Config
	nextConfig.Wiki = previousConfig.Wiki
	if req.Wiki != nil {
		// 常规模型设置只更新超时，不能覆盖专用接口保存的队列状态。
		nextConfig.Wiki.ModelTimeoutSeconds = req.Wiki.ModelTimeoutSeconds
	} else if nextConfig.Wiki.ModelTimeoutSeconds == 0 {
		nextConfig.Wiki.ModelTimeoutSeconds = model.DefaultWikiModelTimeoutSeconds
	}
	if s.store != nil {
		if err := s.store.Save(persistentAppState{Config: nextConfig, KnowledgeBases: s.state.KnowledgeBases}); err != nil {
			return model.AppConfig{}, err
		}
	}
	s.state.Config = nextConfig
	if previousConfig.Embedding != nextConfig.Embedding && s.rag != nil {
		s.rag.ClearEmbeddingCache()
	}
	return nextConfig, nil
}

func (s *AppService) ListKnowledgeBases() []model.KnowledgeBase {
	s.state.Mu.RLock()
	knowledgeBases := make([]model.KnowledgeBase, 0, len(s.state.KnowledgeBases))
	for _, kb := range s.state.KnowledgeBases {
		knowledgeBases = append(knowledgeBases, kb)
	}
	s.state.Mu.RUnlock()

	sort.Slice(knowledgeBases, func(i, j int) bool {
		return knowledgeBases[i].CreatedAt > knowledgeBases[j].CreatedAt
	})

	return knowledgeBases
}

// CreateKnowledgeBase 创建知识库并默认开启自动整理，未配置第三方模型时只入库原文。
func (s *AppService) CreateKnowledgeBase(req model.KnowledgeBaseInput) (model.KnowledgeBase, error) {
	if strings.TrimSpace(req.Name) == "" {
		return model.KnowledgeBase{}, fmt.Errorf("knowledge base name is required")
	}

	knowledgeBase := model.KnowledgeBase{
		ID:          util.NextID("kb"),
		Name:        strings.TrimSpace(req.Name),
		Description: strings.TrimSpace(req.Description),
		Documents:   []model.Document{},
		CreatedAt:   time.Now().UTC().Format(time.RFC3339),
		Wiki:        &model.WikiState{Enabled: true, RulesVersion: defaultWikiRulesVersion, PendingSources: map[string]string{}},
	}

	s.state.Mu.Lock()
	s.state.KnowledgeBases[knowledgeBase.ID] = knowledgeBase
	s.state.Mu.Unlock()

	if err := s.saveState(); err != nil {
		s.state.Mu.Lock()
		delete(s.state.KnowledgeBases, knowledgeBase.ID)
		s.state.Mu.Unlock()
		return model.KnowledgeBase{}, err
	}

	if err := s.ensureKnowledgeBaseCollection(knowledgeBase.ID); err != nil {
		s.state.Mu.Lock()
		delete(s.state.KnowledgeBases, knowledgeBase.ID)
		s.state.Mu.Unlock()
		if saveErr := s.saveState(); saveErr != nil {
			return model.KnowledgeBase{}, fmt.Errorf("%w; rollback state save failed: %v", err, saveErr)
		}
		return model.KnowledgeBase{}, err
	}

	return knowledgeBase, nil
}

func (s *AppService) DeleteKnowledgeBase(id string) (int, error) {
	s.state.Mu.Lock()
	if _, ok := s.state.KnowledgeBases[id]; !ok {
		s.state.Mu.Unlock()
		return 0, fmt.Errorf("knowledge base not found")
	}

	removedKnowledgeBase := s.state.KnowledgeBases[id]
	delete(s.state.KnowledgeBases, id)
	remaining := len(s.state.KnowledgeBases)
	s.state.Mu.Unlock()

	if err := s.saveState(); err != nil {
		s.state.Mu.Lock()
		s.state.KnowledgeBases[id] = removedKnowledgeBase
		s.state.Mu.Unlock()
		return remaining, err
	}

	if err := s.deleteKnowledgeBaseCollection(id); err != nil {
		return remaining, err
	}

	if err := s.removeKnowledgeBaseFiles(id, removedKnowledgeBase); err != nil {
		return remaining, err
	}

	return remaining, nil
}

// isPathWithinDir 验证目标路径严格位于指定根目录之内，防止路径穿越或误删根目录外的文件。
func isPathWithinDir(root, target string) bool {
	trimmedRoot := strings.TrimSpace(root)
	trimmedTarget := strings.TrimSpace(target)
	if trimmedRoot == "" || trimmedTarget == "" {
		return false
	}
	absRoot, err := filepath.Abs(filepath.Clean(trimmedRoot))
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(filepath.Clean(trimmedTarget))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

// isSafeKnowledgeBaseCleanupDir 确保仅删除知识库专属子目录，绝不误删 uploads 根或其共享的 md/wiki 顶层目录。
func isSafeKnowledgeBaseCleanupDir(uploadRoot, target string) bool {
	if !isPathWithinDir(uploadRoot, target) {
		return false
	}
	absRoot, err := filepath.Abs(filepath.Clean(uploadRoot))
	if err != nil {
		return false
	}
	absTarget, err := filepath.Abs(filepath.Clean(target))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return false
	}
	switch filepath.ToSlash(rel) {
	case ".", "md", "wiki":
		return false
	default:
		return true
	}
}

// removeKnowledgeBaseFiles 清理知识库对应的上传目录、Markdown 归档目录、Wiki 目录及已登记文档文件。
func (s *AppService) removeKnowledgeBaseFiles(id string, kb model.KnowledgeBase) error {
	uploadRoot := strings.TrimSpace(s.serverConfig.UploadDir)
	if uploadRoot == "" {
		return nil
	}

	dirCandidates := []string{
		util.KnowledgeBaseUploadDir(uploadRoot, id),
		filepath.Join(uploadRoot, id),
		filepath.Join(uploadRoot, "md", id),
		filepath.Join(uploadRoot, "md", util.SanitizeFilename(id)),
		filepath.Join(uploadRoot, "wiki", id),
		filepath.Join(uploadRoot, "wiki", util.SanitizeFilename(id)),
	}
	seenDirs := map[string]struct{}{}
	var firstErr error
	for _, dir := range dirCandidates {
		cleaned := filepath.Clean(dir)
		if _, exists := seenDirs[cleaned]; exists {
			continue
		}
		seenDirs[cleaned] = struct{}{}
		if !isSafeKnowledgeBaseCleanupDir(uploadRoot, cleaned) {
			continue
		}
		if err := os.RemoveAll(cleaned); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}

	seenFiles := map[string]struct{}{}
	removeTrackedFile := func(path string) {
		trimmed := strings.TrimSpace(path)
		if trimmed == "" {
			return
		}
		cleaned := filepath.Clean(trimmed)
		if _, exists := seenFiles[cleaned]; exists {
			return
		}
		seenFiles[cleaned] = struct{}{}
		if !isPathWithinDir(uploadRoot, cleaned) {
			return
		}
		if err := os.Remove(cleaned); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
	}

	for _, doc := range kb.Documents {
		removeTrackedFile(doc.Path)
		removeTrackedFile(doc.MarkdownPath)
		for _, version := range doc.SourceRevisions {
			removeTrackedFile(version.SnapshotPath)
		}
		if doc.Wiki != nil {
			for _, version := range doc.Wiki.History {
				removeTrackedFile(version.Path)
			}
		}
	}

	return firstErr
}

func (s *AppService) GetKnowledgeBaseDocuments(id string) ([]model.Document, error) {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	kb, ok := s.state.KnowledgeBases[id]
	if !ok {
		return nil, fmt.Errorf("knowledge base not found")
	}

	return kb.Documents, nil
}

// BuildKnowledgeBaseExport 组装知识库导出所需的 manifest 与归档文件清单。
func (s *AppService) BuildKnowledgeBaseExport(id string) (KnowledgeBaseExportManifest, []KnowledgeBaseExportFile, string, error) {
	s.state.Mu.RLock()
	kb, ok := s.state.KnowledgeBases[id]
	s.state.Mu.RUnlock()
	if !ok {
		return KnowledgeBaseExportManifest{}, nil, "", fmt.Errorf("knowledge base not found")
	}

	manifest := KnowledgeBaseExportManifest{
		KnowledgeBase: KnowledgeBaseExportKnowledgeBase{
			ID:          kb.ID,
			Name:        kb.Name,
			Description: kb.Description,
			CreatedAt:   kb.CreatedAt,
		},
		ExportedAt: util.NowRFC3339(),
		Documents:  make([]KnowledgeBaseExportDocument, 0, len(kb.Documents)),
	}
	files := make([]KnowledgeBaseExportFile, 0, len(kb.Documents))
	for _, document := range kb.Documents {
		entry := KnowledgeBaseExportDocument{
			ID:         document.ID,
			Name:       document.Name,
			UploadedAt: document.UploadedAt,
			Status:     document.Status,
			Size:       document.Size,
			SizeLabel:  document.SizeLabel,
		}

		switch {
		case strings.TrimSpace(document.MarkdownPath) == "":
			entry.Reason = "markdown archive not generated"
		case !markdownArchiveExists(document.MarkdownPath):
			entry.Reason = "markdown archive missing on disk"
		default:
			entry.ArchivePath = filepath.ToSlash(filepath.Join("documents", document.ID+".md"))
			entry.Exported = true
			files = append(files, KnowledgeBaseExportFile{
				ArchivePath: entry.ArchivePath,
				SourcePath:  document.MarkdownPath,
			})
		}

		manifest.Documents = append(manifest.Documents, entry)
	}

	exportName := util.SanitizeFilename(strings.TrimSpace(kb.Name))
	if exportName == "" {
		exportName = kb.ID
	}
	return manifest, files, exportName + "-export.zip", nil
}

// GetDocument 返回指定知识库中的单个文档元数据，供 MCP 文档编辑工具复用。
func (s *AppService) GetDocument(knowledgeBaseID, documentID string) (model.Document, error) {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	kb, ok := s.state.KnowledgeBases[knowledgeBaseID]
	if !ok {
		return model.Document{}, fmt.Errorf("knowledge base not found")
	}
	for _, document := range kb.Documents {
		if document.ID == documentID {
			return document, nil
		}
	}
	return model.Document{}, fmt.Errorf("document not found")
}

func (s *AppService) ResolveKnowledgeBaseID(candidate string) (string, error) {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	candidate = strings.TrimSpace(candidate)
	if candidate != "" {
		if _, ok := s.state.KnowledgeBases[candidate]; !ok {
			return "", fmt.Errorf("knowledge base not found")
		}
		return candidate, nil
	}

	for id := range s.state.KnowledgeBases {
		return id, nil
	}

	return "", fmt.Errorf("knowledge base not found")
}

type operationLogContext struct {
	CorrelationID string
	Source        string
}

func (s *AppService) IndexDocument(document model.Document) (model.Document, error) {
	return s.indexDocument(document, operationLogContext{})
}

func (s *AppService) IndexDocumentWithLog(document model.Document, source string, correlationID string) (model.Document, error) {
	return s.indexDocument(document, operationLogContext{
		CorrelationID: strings.TrimSpace(correlationID),
		Source:        strings.TrimSpace(source),
	})
}

// indexDocument 在文档锁内登记代际、提取正文并写入向量，持久发布成功后才返回文档。
// 失败保留已发布指针；候选与旧代清理失败另存恢复记录，不冒充远端清理成功。
func (s *AppService) indexDocument(document model.Document, logContext operationLogContext) (model.Document, error) {
	unlock := s.lockDocument(document.KnowledgeBaseID, document.ID)
	defer unlock()
	previous, _ := s.GetDocument(document.KnowledgeBaseID, document.ID)
	if previous.ID != "" {
		document.IndexGeneration = previous.IndexGeneration
	}
	finish, err := s.beginIndexGeneration(&document, previous.ID != "")
	if err != nil {
		return model.Document{}, err
	}
	defer finish()
	startedAt := time.Now().UTC()
	stage := "extract_text"
	content, err := util.ExtractDocumentText(document.Path)
	if err != nil {
		indexErr := fmt.Errorf("extract uploaded document text: %w", err)
		document.IndexErrorCode = classifyIndexErrorCode(indexErr)
		s.recordIndexDocumentLog(document, logContext, model.OperationStatusFailed, stage, "", startedAt, indexErr, map[string]any{
			"errorCode": document.IndexErrorCode,
		})
		return model.Document{}, indexErr
	}
	document.ContentChecksum = hashDocumentContent(content)
	if existing, duplicated := s.findDuplicateDocument(document.KnowledgeBaseID, document.ContentChecksum, document.ID); duplicated {
		indexErr := &DuplicateDocumentError{Existing: existing}
		document.IndexErrorCode = indexErrorDuplicate
		s.recordIndexDocumentLog(document, logContext, model.OperationStatusFailed, stage, "", startedAt, indexErr, map[string]any{
			"errorCode":          document.IndexErrorCode,
			"existingDocumentId": existing.ID,
		})
		return model.Document{}, indexErr
	}

	indexSucceeded := false
	createdSnapshotPath := ""
	markdownPath := ""
	defer func() {
		if !indexSucceeded {
			if markdownPath != "" {
				_ = os.Remove(markdownPath)
			}
			if createdSnapshotPath != "" {
				_ = os.Remove(createdSnapshotPath)
				_ = os.Remove(filepath.Dir(createdSnapshotPath))
			}
		}
	}()

	document, createdSnapshotPath, err = s.snapshotWikiSourceTracked(document, content)
	if err != nil {
		return model.Document{}, fmt.Errorf("snapshot wiki source: %w", err)
	}

	stage = "write_markdown_archive"
	markdownPath, err = s.writeMarkdownArchive(document, content)
	if err != nil {
		s.recordIndexDocumentLog(document, logContext, model.OperationStatusFailed, stage, "", startedAt, err, nil)
		return model.Document{}, err
	}
	document.MarkdownPath = markdownPath

	chunks := s.rag.BuildDocumentChunks(document, content)
	if len(chunks) == 0 {
		document.ContentPreview = util.BuildContentPreviewFromText(content)
		document.Status = "ready"
		document.ChunkCount = 0
		document.IndexedAt = util.NowRFC3339()
		document.IndexError = ""
		added, err := s.publishIndexedDocument(document, previous)
		if err != nil {
			return model.Document{}, err
		}
		indexSucceeded = true
		s.enqueueWikiSource(added)
		s.recordIndexDocumentLog(added, logContext, model.OperationStatusSuccess, "complete", added.Status, startedAt, nil, map[string]any{
			"chunkCount": 0,
		})
		return added, nil
	}

	stage = "embed"
	vectors, err := s.rag.EmbedTexts(context.Background(), s.currentEmbeddingConfig(), chunkEmbeddingTexts(chunks), s.qdrantVectorSize())
	if err != nil {
		document.IndexErrorCode = classifyIndexErrorCode(err)
		s.recordIndexDocumentLog(document, logContext, model.OperationStatusFailed, stage, "", startedAt, err, map[string]any{
			"chunkCount": len(chunks),
			"errorCode":  document.IndexErrorCode,
		})
		return model.Document{}, err
	}

	stage = "qdrant_upsert"
	if err := s.upsertDocumentChunks(document.KnowledgeBaseID, chunks, vectors); err != nil {
		document.IndexErrorCode = classifyIndexErrorCode(err)
		s.recordIndexDocumentLog(document, logContext, model.OperationStatusFailed, stage, "", startedAt, err, map[string]any{
			"chunkCount": len(chunks),
			"errorCode":  document.IndexErrorCode,
		})
		return model.Document{}, err
	}

	document.Status = "indexed"
	document.ContentPreview = previewFromChunks(chunks)
	document.ChunkCount = len(chunks)
	document.IndexedAt = util.NowRFC3339()
	document.IndexError = ""
	document.IndexErrorCode = ""
	added, err := s.publishIndexedDocument(document, previous)
	if err != nil {
		return model.Document{}, err
	}
	indexSucceeded = true
	s.enqueueWikiSource(added)
	s.recordIndexDocumentLog(added, logContext, model.OperationStatusSuccess, "complete", added.Status, startedAt, nil, map[string]any{
		"chunkCount": len(chunks),
	})
	return added, nil
}

func (s *AppService) recordIndexDocumentLog(document model.Document, logContext operationLogContext, status string, stage string, indexStatus string, startedAt time.Time, indexErr error, metadata map[string]any) {
	if strings.TrimSpace(logContext.Source) == "" && strings.TrimSpace(logContext.CorrelationID) == "" {
		return
	}
	finishedAt := time.Now().UTC()
	message := "文档索引完成"
	errText := ""
	if indexErr != nil {
		message = "文档索引失败"
		errText = indexErr.Error()
	}
	s.RecordOperationLog(model.OperationLogEntry{
		CorrelationID:   logContext.CorrelationID,
		Operation:       model.OperationIndexDocument,
		Source:          logContext.Source,
		Status:          status,
		KnowledgeBaseID: document.KnowledgeBaseID,
		DocumentID:      document.ID,
		DocumentName:    document.Name,
		FileSize:        document.Size,
		SizeLabel:       document.SizeLabel,
		Stage:           stage,
		IndexStatus:     indexStatus,
		Message:         message,
		Error:           errText,
		Metadata:        metadata,
		StartedAt:       startedAt.Format(time.RFC3339),
		FinishedAt:      finishedAt.Format(time.RFC3339),
		DurationMs:      finishedAt.Sub(startedAt).Milliseconds(),
		CreatedAt:       finishedAt.Format(time.RFC3339),
	})
}

// markdownArchiveRoot 返回 Markdown 归档的根目录；测试未注入 UploadDir 时回退到源文件目录。
func (s *AppService) markdownArchiveRoot(document model.Document) string {
	baseDir := strings.TrimSpace(s.serverConfig.UploadDir)
	if baseDir == "" {
		baseDir = filepath.Dir(document.Path)
	}
	return filepath.Join(baseDir, "md", document.KnowledgeBaseID)
}

// writeMarkdownArchive 将抽取后的正文同步写入 Markdown 归档，供导出与后续重建复用。
func (s *AppService) writeMarkdownArchive(document model.Document, content string) (string, error) {
	archiveDir := s.markdownArchiveRoot(document)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return "", fmt.Errorf("create markdown archive dir: %w", err)
	}

	archivePath := filepath.Join(archiveDir, document.ID+".md")
	archiveContent := strings.TrimSpace(fmt.Sprintf(
		"# %s\n\n- Knowledge Base ID: %s\n- Uploaded At: %s\n\n%s\n",
		document.Name,
		document.KnowledgeBaseID,
		document.UploadedAt,
		strings.TrimSpace(content),
	))
	if err := os.WriteFile(archivePath, []byte(archiveContent), 0o644); err != nil {
		return "", fmt.Errorf("write markdown archive: %w", err)
	}
	return archivePath, nil
}

func markdownArchiveExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	return !info.IsDir()
}

// RewriteDocumentContent 覆写现有文档文件并重建整篇索引，供 append/update 共用。
func (s *AppService) RewriteDocumentContent(knowledgeBaseID, documentID, content string) (model.Document, error) {
	unlock := s.lockDocument(knowledgeBaseID, documentID)
	defer unlock()
	return s.rewriteDocumentContent(knowledgeBaseID, documentID, content)
}

func validateDocumentTextEditable(document model.Document) error {
	target := strings.TrimSpace(document.Path)
	if target == "" {
		target = strings.TrimSpace(document.Name)
	}
	return util.ValidateTextEditableDocumentPath(target)
}

// rewriteDocumentContent 由持有文档锁的覆盖或追加入口调用，保证正文读取到发布处于同一操作中。
func (s *AppService) rewriteDocumentContent(knowledgeBaseID, documentID, content string) (model.Document, error) {
	document, err := s.GetDocument(knowledgeBaseID, documentID)
	if err != nil {
		return model.Document{}, err
	}
	if document.Wiki != nil {
		return model.Document{}, &WikiError{409, "wiki_revision_required", "wiki pages must be changed through a versioned compilation"}
	}
	if err := validateDocumentTextEditable(document); err != nil {
		return model.Document{}, err
	}
	// 先在内存中校验并提取规范正文、检查重复，再写入磁盘或记录 Wiki 来源变更。
	extracted, err := util.ExtractTextEditableDocumentContent(document.Path, content)
	if err != nil {
		return model.Document{}, err
	}
	checksum := hashDocumentContent(extracted)
	if existing, duplicated := s.findDuplicateDocument(document.KnowledgeBaseID, checksum, document.ID); duplicated {
		return model.Document{}, &DuplicateDocumentError{Existing: existing}
	}
	// 覆盖前保留旧来源版本；新正文写入后立即使依赖页失效。
	oldContent, err := util.ExtractDocumentText(document.Path)
	if err != nil {
		return model.Document{}, err
	}
	document, err = s.snapshotWikiSource(document, oldContent)
	if err != nil {
		return model.Document{}, err
	}
	if err := os.WriteFile(document.Path, []byte(content), 0o644); err != nil {
		return model.Document{}, fmt.Errorf("rewrite document file: %w", err)
	}
	document.ContentChecksum = checksum
	document, err = s.snapshotWikiSource(document, extracted)
	if err != nil {
		return model.Document{}, err
	}
	if err := s.recordWikiSourceChange(document); err != nil {
		return model.Document{}, err
	}
	// 正文已更新，后续失败必须标记新内容尚不可检索，并保留正文供用户重建。
	document.Size = int64(len([]byte(content)))
	document.SizeLabel = util.FormatFileSize(document.Size)
	document.ContentPreview = util.BuildContentPreviewFromText(extracted)

	markdownPath, err := s.writeMarkdownArchive(document, extracted)
	if err != nil {
		if persistErr := s.persistReindexError(document, err, true); persistErr != nil {
			return model.Document{}, fmt.Errorf("%w; persist rewrite error: %v", err, persistErr)
		}
		return model.Document{}, err
	}
	document.MarkdownPath = markdownPath

	document.Status = "processing"

	// 与手动重建共用失败状态契约，避免 MCP 更新失败后仍显示旧的 indexed 元数据。
	indexed, err := s.reindexExistingDocument(document, extracted)
	if err != nil {
		if persistErr := s.persistReindexError(document, err, true); persistErr != nil {
			return model.Document{}, fmt.Errorf("%w; persist rewrite error: %v", err, persistErr)
		}
		return model.Document{}, err
	}
	s.enqueueWikiSource(indexed)
	return indexed, nil
}

// AddDocument 保存原始资料；仅在启用整理且第三方模型已配置时登记待整理版本。
func (s *AppService) AddDocument(knowledgeBaseID string, document model.Document) model.Document {
	s.state.Mu.Lock()
	kb := s.state.KnowledgeBases[knowledgeBaseID]
	if kb.Wiki != nil && kb.Wiki.Enabled && document.Wiki == nil && len(document.SourceRevisions) > 0 && wikiAutoCompileReady(s.state.Config.Chat) {
		// 文档与待整理版本在同一次保存中落盘，重启可以补齐尚未排队的来源。
		kb = cloneKnowledgeBases(map[string]model.KnowledgeBase{knowledgeBaseID: kb})[knowledgeBaseID]
		if kb.Wiki.PendingSources == nil {
			kb.Wiki.PendingSources = map[string]string{}
		}
		kb.Wiki.PendingSources[document.ID] = document.ContentChecksum
	}
	kb.Documents = append([]model.Document{document}, kb.Documents...)
	s.state.KnowledgeBases[knowledgeBaseID] = kb
	s.state.Mu.Unlock()
	if err := s.saveState(); err != nil {
		log.Printf("failed to persist document state: %v", err)
	}
	if err := s.recordWikiSourceChange(document); err != nil {
		log.Printf("wiki source pending update failed for %s: %v", document.ID, err)
	}
	return document
}

// ReplaceDocument 用新的文档元数据覆盖 state 中的旧记录，避免重建索引时生成重复条目。
func (s *AppService) ReplaceDocument(knowledgeBaseID string, document model.Document) (model.Document, error) {
	err := s.commitWikiChange(knowledgeBaseID, func(kb *model.KnowledgeBase) error {
		for i := range kb.Documents {
			if kb.Documents[i].ID == document.ID {
				kb.Documents[i] = document
				return nil
			}
		}
		return fmt.Errorf("document not found")
	})
	return document, err
}

func (s *AppService) DeleteDocument(knowledgeBaseID, documentID string) (model.Document, error) {
	unlock := s.lockDocument(knowledgeBaseID, documentID)
	defer unlock()

	var removedDocument model.Document
	var invalidated []invalidatedVectorTarget

	s.stateSaveMu.Lock()
	s.state.Mu.Lock()
	if _, ok := s.state.KnowledgeBases[knowledgeBaseID]; !ok {
		s.state.Mu.Unlock()
		s.stateSaveMu.Unlock()
		return model.Document{}, fmt.Errorf("knowledge base not found")
	}

	candidate := cloneKnowledgeBases(s.state.KnowledgeBases)
	kb := candidate[knowledgeBaseID]

	removed := false
	filtered := make([]model.Document, 0, len(kb.Documents))
	for _, document := range kb.Documents {
		if document.ID == documentID {
			removed = true
			removedDocument = document
			continue
		}
		filtered = append(filtered, document)
	}
	if !removed {
		s.state.Mu.Unlock()
		s.stateSaveMu.Unlock()
		return model.Document{}, fmt.Errorf("document not found")
	}
	kb.Documents = filtered

	// 原始资料删除后，旧知识页和缓存不得继续被当作有效证据。
	if kb.Wiki != nil {
		delete(kb.Wiki.PendingSources, documentID)
		for i := range kb.Documents {
			if kb.Documents[i].Wiki == nil {
				continue
			}
			for _, ref := range kb.Documents[i].Wiki.SourceRefs {
				if ref.DocumentID == documentID {
					kb.Documents[i].Wiki.Freshness = "missing-source"
					invalidated = append(invalidated, invalidatedVectorTarget{
						TargetKind: indexTargetDocument,
						DocumentID: kb.Documents[i].ID,
						Previous:   kb.Documents[i].IndexGeneration,
					})
					kb.Documents[i].IndexGeneration = ""
					break
				}
			}
		}
		survivingSources := make(map[string]bool, len(kb.Documents))
		for _, doc := range kb.Documents {
			if doc.Wiki == nil {
				survivingSources[doc.ID] = true
			}
		}
		now := util.NowRFC3339()
		for i := range kb.Wiki.Facts {
			referenced := false
			hasSurvivingSource := false
			for _, ref := range kb.Wiki.Facts[i].SourceRefs {
				if ref.DocumentID == documentID {
					referenced = true
				}
				if survivingSources[ref.DocumentID] {
					hasSurvivingSource = true
				}
			}
			if !referenced {
				continue
			}
			kb.Wiki.Facts[i].Freshness = "missing-source"
			invalidated = append(invalidated, invalidatedVectorTarget{
				TargetKind: indexTargetFact,
				DocumentID: kb.Wiki.Facts[i].ID,
				Previous:   kb.Wiki.Facts[i].IndexGeneration,
			})
			kb.Wiki.Facts[i].IndexGeneration = ""
			if !hasSurvivingSource && kb.Wiki.Facts[i].Status != WikiFactStatusArchived {
				kb.Wiki.Facts[i].Status = WikiFactStatusArchived
				kb.Wiki.Facts[i].ResolutionNote = fmt.Sprintf("原始来源文档已全部删除（最后删除：%s），事实自动归档", documentID)
				kb.Wiki.Facts[i].UpdatedAt = now
			}
		}
		pruneOrphanWikiIssues(&kb)
	}
	candidate[knowledgeBaseID] = kb

	if s.store != nil {
		if err := s.store.Save(persistentAppState{
			Config:         s.state.Config,
			KnowledgeBases: candidate,
		}); err != nil {
			s.state.Mu.Unlock()
			s.stateSaveMu.Unlock()
			return model.Document{}, err
		}
	}
	s.state.KnowledgeBases = candidate
	s.retrievalRevision.Add(1)
	s.state.Mu.Unlock()
	s.stateSaveMu.Unlock()

	deleteIntent := indexGenerationIntent{
		KnowledgeBaseID: knowledgeBaseID,
		DocumentID:      documentID,
		TargetKind:      indexTargetDocument,
		Previous:        removedDocument.IndexGeneration,
		DeleteAll:       true,
	}
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		s.persistDeleteIntent(deleteIntent)
	} else if err := s.deleteDocumentChunks(knowledgeBaseID, documentID); err != nil {
		log.Printf("delete document vectors pending for %s: %v", documentID, err)
		s.persistDeleteIntent(deleteIntent)
	}
	s.cleanupInvalidatedVectors(knowledgeBaseID, invalidated)
	return removedDocument, nil
}

// RemoveDocumentFiles 清理文档原文件与 Markdown 归档，避免删除后残留孤儿文件。
func RemoveDocumentFiles(document model.Document) error {
	paths := []string{document.Path, document.MarkdownPath}
	for _, version := range document.SourceRevisions {
		paths = append(paths, version.SnapshotPath)
	}
	if document.Wiki != nil {
		for _, version := range document.Wiki.History {
			paths = append(paths, version.Path)
		}
	}
	for _, path := range paths {
		if strings.TrimSpace(path) == "" {
			continue
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *AppService) BuildRetrievalContext(req model.ChatCompletionRequest) (string, []map[string]string, error) {
	chunks, err := s.EvaluateRetrieve(req)
	if err != nil {
		return "", nil, err
	}

	chunks = deduplicateRetrievedChunks(chunks)
	query := latestUserMessage(req.Messages)
	contextText, sources := s.rag.BuildContext(chunks)
	for _, source := range sources {
		if source["kind"] != "source" {
			continue
		}
		kbID := strings.TrimSpace(source["knowledgeBaseId"])
		docID := strings.TrimSpace(source["documentId"])
		if kbID == "" || docID == "" {
			continue
		}
		if doc, docErr := s.GetDocument(kbID, docID); docErr == nil {
			if name := strings.TrimSpace(doc.Name); name != "" {
				source["documentName"] = name
			}
		}
	}
	// 带 Wiki 或 L2 原子事实的上下文必须保留逐条原始引文，不能被通用摘要压缩丢失。
	hasDistilled := false
	for _, chunk := range chunks {
		if chunk.Kind == "wiki" || chunk.Kind == "fact" {
			hasDistilled = true
		}
	}
	if s.contextCompressor != nil && !hasDistilled && chunksTotalChars(chunks) > 2000 {
		compressed, err := s.contextCompressor.Compress(context.Background(), query, chunks)
		if err == nil && strings.TrimSpace(compressed) != "" {
			contextText = compressed
		}
	}
	return contextText, sources, nil
}

// EvaluateRetrieve 校验请求范围后执行实际检索；普通聊天直接返回空结果，不调用嵌入。
func (s *AppService) EvaluateRetrieve(req model.ChatCompletionRequest) ([]RetrievedChunk, error) {
	if s == nil {
		return nil, fmt.Errorf("app service is nil")
	}
	var scopeErr error
	req, scopeErr = s.NormalizeKnowledgeRequest(req)
	if scopeErr != nil {
		return nil, scopeErr
	}
	if req.KnowledgeScope == KnowledgeScopeNone {
		return nil, nil
	}
	retrievalScope, err := NormalizeRetrievalScope(req.RetrievalScope)
	if err != nil {
		return nil, err
	}
	req.RetrievalScope = retrievalScope

	query := latestUserMessage(req.Messages)
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}

	var queryVector []float64
	if s.queryRewriter == nil {
		vectors, err := s.rag.EmbedTexts(context.Background(), s.resolveEmbeddingConfig(req), []string{query}, s.qdrantVectorSize())
		if err != nil || len(vectors) == 0 {
			return nil, err
		}
		queryVector = vectors[0]
	}

	chunks, err := s.retrieveRelevantChunks(req, queryVector)
	if err != nil {
		return nil, err
	}
	return s.filterWikiChunks(chunks, true), nil
}

func (s *AppService) EmbedProbe(ctx context.Context, cfg model.EmbeddingModelConfig) ([][]float64, error) {
	if s == nil || s.rag == nil {
		return nil, fmt.Errorf("rag service unavailable")
	}
	return s.rag.EmbedTexts(ctx, cfg, []string{"ping"}, s.qdrantVectorSize())
}

func (s *AppService) CurrentEmbeddingConfig() model.EmbeddingModelConfig {
	if s == nil {
		return model.EmbeddingModelConfig{}
	}
	return s.currentEmbeddingConfig()
}

func (s *AppService) CurrentChatConfig() model.ChatModelConfig {
	if s == nil {
		return model.ChatModelConfig{}
	}
	return s.currentChatConfig()
}

// BuildChatContext 生成已选范围的资料概览；此处文档列表不能作为实际召回引用。
// 无范围返回空概览，库或文档归属错误向调用方返回。
func (s *AppService) BuildChatContext(req model.ChatCompletionRequest) (string, []map[string]string, error) {
	var scopeErr error
	req, scopeErr = s.NormalizeKnowledgeRequest(req)
	if scopeErr != nil {
		return "", nil, scopeErr
	}
	if req.KnowledgeScope == KnowledgeScopeNone {
		return "", nil, nil
	}
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	if req.DocumentID != "" {
		for _, kb := range s.state.KnowledgeBases {
			for _, document := range kb.Documents {
				if document.ID == req.DocumentID {
					if document.Wiki != nil && !wikiPageUsable(kb, document, document.Wiki.Revision) {
						return "所选知识页尚未完成索引或来源已失效，不能作为回答证据。", nil, nil
					}
					return fmt.Sprintf("当前问答范围为文档《%s》，所属知识库为“%s”。文档摘要：%s", document.Name, kb.Name, document.ContentPreview), []map[string]string{{
						"knowledgeBaseId": kb.ID,
						"documentId":      document.ID,
						"documentName":    document.Name,
					}}, nil
				}
			}
		}

		return "", nil, fmt.Errorf("document not found")
	}

	if req.KnowledgeBaseID != "" {
		kb, ok := s.state.KnowledgeBases[req.KnowledgeBaseID]
		if !ok {
			return "", nil, fmt.Errorf("knowledge base not found")
		}

		sources := make([]map[string]string, 0, len(kb.Documents))
		for _, document := range kb.Documents {
			if document.Wiki != nil && !wikiPageUsable(kb, document, document.Wiki.Revision) {
				continue
			}
			sources = append(sources, map[string]string{
				"knowledgeBaseId": kb.ID,
				"documentId":      document.ID,
				"documentName":    document.Name,
			})
		}

		return fmt.Sprintf("当前问答范围为知识库“%s”，其中包含 %d 份文档。", kb.Name, len(kb.Documents)), sources, nil
	}

	if len(s.state.KnowledgeBases) == 0 {
		return "当前系统中尚未创建知识库。", nil, nil
	}

	kbNames := make([]string, 0, len(s.state.KnowledgeBases))
	for _, kb := range s.state.KnowledgeBases {
		kbNames = append(kbNames, kb.Name)
	}
	sort.Strings(kbNames)

	return "当前未限定知识库范围，系统将默认使用全部知识库作为后续检索候选。当前知识库包括：" + strings.Join(kbNames, "、"), nil, nil
}

func (s *AppService) ensureKnowledgeBaseCollection(knowledgeBaseID string) error {
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := s.qdrant.EnsureCollection(ctx, knowledgeBaseID); err != nil {
		return fmt.Errorf("ensure qdrant collection for knowledge base %s: %w", knowledgeBaseID, err)
	}

	return nil
}

func (s *AppService) deleteKnowledgeBaseCollection(knowledgeBaseID string) error {
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := s.qdrant.DeleteCollection(ctx, knowledgeBaseID); err != nil {
		return fmt.Errorf("delete qdrant collection for knowledge base %s: %w", knowledgeBaseID, err)
	}

	return nil
}

func (s *AppService) deleteDocumentChunks(knowledgeBaseID, documentID string) error {
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		return nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := s.qdrant.DeletePointsByDocumentID(ctx, knowledgeBaseID, documentID); err != nil {
		return fmt.Errorf("delete qdrant points for document %s: %w", documentID, err)
	}
	return nil
}

// reindexExistingDocument 在调用方持有文档锁时构建新代际，完整写入后替换发布指针。
// 重建失败不先删旧向量，由调用方依据正文是否变化记录可用性。
func (s *AppService) reindexExistingDocument(document model.Document, content string) (model.Document, error) {
	finish, err := s.beginIndexGeneration(&document, true)
	if err != nil {
		return model.Document{}, err
	}
	defer finish()
	chunks := s.rag.BuildDocumentChunks(document, content)
	if len(chunks) == 0 {
		document.ContentPreview = util.BuildContentPreviewFromText(content)
		document.Status = "ready"
		document.ChunkCount = 0
		document.IndexedAt = util.NowRFC3339()
		document.IndexError = ""
		document.IndexErrorCode = ""
		return s.ReplaceDocument(document.KnowledgeBaseID, document)
	}

	vectors, err := s.rag.EmbedTextsFresh(context.Background(), s.currentEmbeddingConfig(), chunkEmbeddingTexts(chunks), s.qdrantVectorSize())
	if err != nil {
		return model.Document{}, err
	}
	if err := s.upsertDocumentChunks(document.KnowledgeBaseID, chunks, vectors); err != nil {
		return model.Document{}, err
	}

	document.Status = "indexed"
	document.ContentPreview = previewFromChunks(chunks)
	document.ChunkCount = len(chunks)
	document.IndexedAt = util.NowRFC3339()
	document.IndexError = ""
	document.IndexErrorCode = ""
	return s.ReplaceDocument(document.KnowledgeBaseID, document)
}

func (s *AppService) currentEmbeddingConfig() model.EmbeddingModelConfig {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	return model.EmbeddingModelConfig{
		Provider: strings.TrimSpace(s.state.Config.Embedding.Provider),
		BaseURL:  strings.TrimSpace(s.state.Config.Embedding.BaseURL),
		Model:    strings.TrimSpace(s.state.Config.Embedding.Model),
		APIKey:   strings.TrimSpace(s.state.Config.Embedding.APIKey),
	}
}

func (s *AppService) currentChatConfig() model.ChatModelConfig {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	contextMessageLimit := s.state.Config.Chat.ContextMessageLimit
	if contextMessageLimit <= 0 {
		contextMessageLimit = 12
	}

	return model.ChatModelConfig{
		Provider:              strings.TrimSpace(s.state.Config.Chat.Provider),
		UseDefaultTemperature: s.state.Config.Chat.UseDefaultTemperature,
		BaseURL:               strings.TrimSpace(s.state.Config.Chat.BaseURL),
		Model:                 strings.TrimSpace(s.state.Config.Chat.Model),
		APIKey:                strings.TrimSpace(s.state.Config.Chat.APIKey),
		Temperature:           s.state.Config.Chat.Temperature,
		ContextMessageLimit:   contextMessageLimit,
	}
}

func (s *AppService) resolveEmbeddingConfig(req model.ChatCompletionRequest) model.EmbeddingModelConfig {
	cfg := req.Embedding
	cfg.Provider = strings.TrimSpace(cfg.Provider)
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.Provider != "" && cfg.BaseURL != "" && cfg.Model != "" {
		return cfg
	}
	return s.currentEmbeddingConfig()
}

func (s *AppService) resolveChatConfig(req model.ChatCompletionRequest) model.ChatModelConfig {
	cfg := req.Config
	cfg.Provider = strings.TrimSpace(cfg.Provider)
	cfg.BaseURL = strings.TrimSpace(cfg.BaseURL)
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	if cfg.Provider != "" && cfg.BaseURL != "" && cfg.Model != "" {
		if cfg.ContextMessageLimit <= 0 {
			cfg.ContextMessageLimit = s.currentChatConfig().ContextMessageLimit
		}
		return cfg
	}
	return s.currentChatConfig()
}

func (s *AppService) ContextMessageLimit() int {
	if s == nil {
		return 12
	}
	limit := s.currentChatConfig().ContextMessageLimit
	if limit <= 0 {
		return 12
	}
	return limit
}

// SaveConversation 拒绝矛盾检索范围，保存消息和显式范围；存储失败直接返回错误。
func (s *AppService) SaveConversation(req model.SaveConversationRequest) (*model.Conversation, error) {
	if s == nil {
		return nil, fmt.Errorf("app service is nil")
	}
	if s.chatHistory == nil {
		return nil, fmt.Errorf("chat history store is not configured")
	}
	// 拒绝矛盾范围，不将错误的全库或普通聊天标记静默转换成指定范围。
	scope, err := ResolveKnowledgeScope(req.KnowledgeScope, req.KnowledgeBaseID, req.DocumentID)
	if err != nil {
		return nil, err
	}
	req.KnowledgeScope = scope
	conversationID := strings.TrimSpace(req.ID)
	if conversationID == "" {
		return nil, fmt.Errorf("conversation id is required")
	}
	messages := cloneStoredMessages(req.Messages)
	if len(messages) == 0 {
		return nil, fmt.Errorf("conversation messages cannot be empty")
	}
	createdAt := normalizeTimestamp(messages[0].CreatedAt)
	updatedAt := normalizeTimestamp(messages[len(messages)-1].CreatedAt)
	conversation := model.Conversation{
		KnowledgeScope:  normalizeStoredKnowledgeScope(req.KnowledgeScope, req.KnowledgeBaseID, req.DocumentID),
		ID:              conversationID,
		Title:           strings.TrimSpace(req.Title),
		KnowledgeBaseID: strings.TrimSpace(req.KnowledgeBaseID),
		DocumentID:      strings.TrimSpace(req.DocumentID),
		CreatedAt:       createdAt,
		UpdatedAt:       updatedAt,
		Messages:        messages,
	}
	if conversation.Title == "" {
		conversation.Title = buildConversationTitle(messages)
	}
	if err := s.chatHistory.SaveConversation(conversation); err != nil {
		return nil, err
	}
	return &conversation, nil
}

func (s *AppService) ListOperationLogs(query model.OperationLogListQuery) (model.OperationLogListResponse, error) {
	if s == nil || s.operationLogs == nil {
		return model.OperationLogListResponse{
			Items:  []model.OperationLogEntry{},
			Total:  0,
			Limit:  query.Limit,
			Offset: query.Offset,
		}, nil
	}
	return s.operationLogs.List(query)
}

func (s *AppService) RecordOperationLog(entry model.OperationLogEntry) {
	if s == nil || s.operationLogs == nil {
		return
	}
	if strings.TrimSpace(entry.ID) == "" {
		entry.ID = util.NextID("log")
	}
	if strings.TrimSpace(entry.CorrelationID) == "" {
		entry.CorrelationID = util.NextID("op")
	}
	if entry.Metadata == nil {
		entry.Metadata = map[string]any{}
	}
	now := util.NowRFC3339()
	if strings.TrimSpace(entry.StartedAt) == "" {
		entry.StartedAt = now
	}
	if strings.TrimSpace(entry.FinishedAt) == "" {
		entry.FinishedAt = now
	}
	if strings.TrimSpace(entry.CreatedAt) == "" {
		entry.CreatedAt = entry.FinishedAt
	}
	if err := s.operationLogs.Append(entry); err != nil {
		log.Printf("failed to append operation log: %v", err)
	}
}

func (s *AppService) ListConversations() ([]model.ConversationListItem, error) {
	if s == nil {
		return nil, fmt.Errorf("app service is nil")
	}
	if s.chatHistory == nil {
		return []model.ConversationListItem{}, nil
	}
	items, err := s.chatHistory.ListConversations()
	if err != nil {
		return nil, err
	}
	sortConversationItems(items)
	return items, nil
}

func (s *AppService) GetConversation(id string) (*model.Conversation, error) {
	if s == nil {
		return nil, fmt.Errorf("app service is nil")
	}
	if s.chatHistory == nil {
		return nil, nil
	}
	return s.chatHistory.GetConversation(id)
}

func (s *AppService) DeleteConversation(id string) error {
	if s == nil {
		return fmt.Errorf("app service is nil")
	}
	if s.chatHistory == nil {
		return nil
	}
	return s.chatHistory.DeleteConversation(id)
}

func (s *AppService) EditMessage(conversationID, messageID, content string) (*model.Conversation, error) {
	conversation, err := s.requireConversation(conversationID)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return nil, fmt.Errorf("message content is required")
	}
	found := false
	for index := range conversation.Messages {
		if conversation.Messages[index].ID != messageID {
			continue
		}
		conversation.Messages[index].Content = trimmed
		found = true
		break
	}
	if !found {
		return nil, fmt.Errorf("message not found")
	}
	conversation.UpdatedAt = util.NowRFC3339()
	if err := s.chatHistory.SaveConversation(*conversation); err != nil {
		return nil, err
	}
	return conversation, nil
}

func (s *AppService) DeleteMessage(conversationID, messageID string) (*model.Conversation, error) {
	conversation, err := s.requireConversation(conversationID)
	if err != nil {
		return nil, err
	}
	keep := make([]model.StoredChatMessage, 0, len(conversation.Messages))
	removing := false
	for _, message := range conversation.Messages {
		if message.ID == messageID {
			removing = true
		}
		if removing {
			continue
		}
		keep = append(keep, message)
	}
	if !removing {
		return nil, fmt.Errorf("message not found")
	}
	if len(keep) == 0 {
		return nil, fmt.Errorf("conversation messages cannot be empty")
	}
	conversation.Messages = keep
	conversation.UpdatedAt = util.NowRFC3339()
	if err := s.chatHistory.SaveConversation(*conversation); err != nil {
		return nil, err
	}
	return conversation, nil
}

func (s *AppService) TruncateConversationFromMessage(conversationID, messageID string) (*model.Conversation, error) {
	conversation, err := s.requireConversation(conversationID)
	if err != nil {
		return nil, err
	}
	keep := make([]model.StoredChatMessage, 0, len(conversation.Messages))
	found := false
	for _, message := range conversation.Messages {
		if message.ID == messageID {
			found = true
			break
		}
		keep = append(keep, message)
	}
	if !found {
		return nil, fmt.Errorf("message not found")
	}
	if len(keep) == 0 {
		return nil, fmt.Errorf("conversation messages cannot be empty")
	}
	conversation.Messages = keep
	conversation.UpdatedAt = util.NowRFC3339()
	if err := s.chatHistory.SaveConversation(*conversation); err != nil {
		return nil, err
	}
	return conversation, nil
}

func (s *AppService) ExportConversationMarkdown(conversationID string) (string, string, error) {
	conversation, err := s.requireConversation(conversationID)
	if err != nil {
		return "", "", err
	}
	var builder strings.Builder
	title := strings.TrimSpace(conversation.Title)
	if title == "" {
		title = conversation.ID
	}
	builder.WriteString("# " + title + "\n\n")
	for _, message := range conversation.Messages {
		role := "助手"
		if message.Role == "user" {
			role = "用户"
		}
		builder.WriteString("## " + role + "\n\n")
		builder.WriteString(strings.TrimSpace(message.Content) + "\n\n")
	}
	fileName := util.SanitizeFilename(title) + ".md"
	return fileName, builder.String(), nil
}

// DebugRetrieve 使用实际聊天检索链路验证当前库，未启用向量服务时明确报错。
func (s *AppService) DebugRetrieve(req model.RetrievalDebugRequest) (model.RetrievalDebugResponse, error) {
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		return model.RetrievalDebugResponse{}, fmt.Errorf("调试召回失败：Qdrant 未启用")
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return model.RetrievalDebugResponse{}, fmt.Errorf("query is required")
	}
	chunks, err := s.EvaluateRetrieve(model.ChatCompletionRequest{
		Messages:        []model.ChatMessage{{Role: "user", Content: query}},
		KnowledgeBaseID: strings.TrimSpace(req.KnowledgeBaseID),
		DocumentID:      strings.TrimSpace(req.DocumentID),
	})
	if err != nil {
		return model.RetrievalDebugResponse{}, err
	}
	items := make([]model.RetrievalDebugChunk, 0, len(chunks))
	for index, chunk := range chunks {
		items = append(items, model.RetrievalDebugChunk{
			DocumentID:   chunk.DocumentID,
			DocumentName: chunk.DocumentName,
			ChunkID:      chunk.ID,
			Text:         chunk.Text,
			Score:        chunk.Score,
			Index:        index,
		})
	}
	return model.RetrievalDebugResponse{
		Query:  query,
		Count:  len(items),
		Chunks: items,
	}, nil
}

func (s *AppService) requireConversation(id string) (*model.Conversation, error) {
	conversation, err := s.GetConversation(id)
	if err != nil {
		return nil, err
	}
	if conversation == nil {
		return nil, fmt.Errorf("conversation not found")
	}
	return conversation, nil
}

func (s *AppService) SetReranker(reranker SemanticReranker) {
	s.reranker = reranker
}

func (s *AppService) SetQueryRewriter(rewriter QueryRewriter) {
	s.queryRewriter = rewriter
}

func (s *AppService) SetSemanticCache(cache *SemanticCache) {
	s.semanticCache = cache
}

func (s *AppService) SetContextCompressor(compressor ContextCompressor) {
	s.contextCompressor = compressor
	if setter, ok := compressor.(interface {
		SetChatConfigProvider(func() model.ChatModelConfig)
	}); ok {
		setter.SetChatConfigProvider(s.currentChatConfig)
	}
}

func (s *AppService) qdrantVectorSize() int {
	if s.qdrant != nil && s.qdrant.vectorSize > 0 {
		return s.qdrant.vectorSize
	}
	return 768
}

// upsertDocumentChunks 校验数量与维度，以分块加代际生成 point ID，等待整批向量写入完成。
func (s *AppService) upsertDocumentChunks(knowledgeBaseID string, chunks []DocumentChunk, vectors [][]float64) error {
	if s.qdrant == nil || !s.qdrant.IsEnabled() || len(chunks) == 0 {
		return nil
	}
	if len(vectors) != len(chunks) {
		return fmt.Errorf("embedding vector count mismatch: expected %d, got %d", len(chunks), len(vectors))
	}
	if _, err := normalizeEmbeddings(vectors, s.qdrantVectorSize()); err != nil {
		return err
	}
	points := make([]QdrantPoint, 0, len(chunks))
	vectorSize := s.qdrantVectorSize()
	for index, chunk := range chunks {
		if len(vectors[index]) != vectorSize {
			return fmt.Errorf("embedding dimension mismatch for chunk %s: expected %d, got %d", chunk.ID, vectorSize, len(vectors[index]))
		}
		pointKey := chunk.ID
		if chunk.IndexGeneration != "" {
			pointKey += ":" + chunk.IndexGeneration
		}
		payload := map[string]any{
			"index_generation":  chunk.IndexGeneration,
			"document_kind":     chunk.Kind,
			"wiki_revision":     chunk.WikiRevision,
			"source_checksum":   chunk.SourceChecksum,
			"knowledge_base_id": chunk.KnowledgeBaseID,
			"document_id":       chunk.DocumentID,
			"document_name":     chunk.DocumentName,
			"section":           chunk.Section,
			"chunk_id":          chunk.ID,
			"chunk_index":       chunk.Index,
			"text":              chunk.Text,
		}
		if chunk.Kind == "fact" {
			payload["fact_entity"] = chunk.FactEntity
			payload["fact_attribute"] = chunk.FactAttribute
			payload["fact_supersedes_id"] = chunk.FactSupersedesID
			payload["fact_status"] = WikiFactStatusActive
		}
		points = append(points, QdrantPoint{
			ID:           qdrantPointID(pointKey),
			Vector:       vectors[index],
			SparseVector: BuildSparseVector(chunk.EmbeddingText()),
			Payload:      payload,
		})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	err := s.qdrant.UpsertPoints(ctx, knowledgeBaseID, points)
	if isQdrantNotFound(err) && s.knowledgeBaseExists(knowledgeBaseID) {
		err = s.recreateCollectionAndUpsert(ctx, knowledgeBaseID, points)
	}
	if err != nil {
		return fmt.Errorf("upsert qdrant points: %w", err)
	}
	return nil
}

func (s *AppService) knowledgeBaseExists(knowledgeBaseID string) bool {
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()
	_, ok := s.state.KnowledgeBases[knowledgeBaseID]
	return ok
}

// recreateCollectionAndUpsert 补建丢失的集合并重试写入。
// 删除知识库时先移除状态再删集合，因此写入后须复查，避免补建动作留下孤儿集合。
func (s *AppService) recreateCollectionAndUpsert(ctx context.Context, knowledgeBaseID string, points []QdrantPoint) error {
	err := s.qdrant.EnsureCollection(ctx, knowledgeBaseID)
	if err == nil {
		err = s.qdrant.UpsertPoints(ctx, knowledgeBaseID, points)
	}
	if s.knowledgeBaseExists(knowledgeBaseID) {
		return err
	}
	if cleanupErr := s.deleteKnowledgeBaseCollection(knowledgeBaseID); cleanupErr != nil {
		return fmt.Errorf("knowledge base %s was deleted during indexing: %w", knowledgeBaseID, cleanupErr)
	}
	return fmt.Errorf("knowledge base %s was deleted during indexing", knowledgeBaseID)
}

func (s *AppService) retrieveRelevantChunks(req model.ChatCompletionRequest, queryVector []float64) ([]RetrievedChunk, error) {
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		return nil, nil
	}

	knowledgeBaseIDs, err := s.resolveRetrievalKnowledgeBaseIDs(req)
	if err != nil {
		return nil, err
	}

	query := latestUserMessage(req.Messages)
	retrievalScope, err := NormalizeRetrievalScope(req.RetrievalScope)
	if err != nil {
		return nil, err
	}
	req.RetrievalScope = retrievalScope
	singleDocument := strings.TrimSpace(req.DocumentID) != ""
	params := resolveRetrievalParams(req)
	useHybrid := s.shouldUseHybridSearch(req)
	embeddingConfig := s.resolveEmbeddingConfig(req)
	ctx := context.Background()

	// 当前问题由向量相似度匹配；只有改写需要的前序历史与对话模型配置才进入范围键并复用于查询改写。
	var rewriteHistory []string
	var rewriteChatConfig model.ChatModelConfig
	if s.queryRewriter != nil {
		rewriteHistory = priorConversationHistory(req.Messages, 3)
		rewriteChatConfig = s.resolveChatConfig(req)
	}
	useSemanticReranker := s.serverConfig.EnableSemanticReranker && s.reranker != nil

	var queryEmbedding []float32
	// 范围、排序参数、重排状态、模型及对话历史共同决定检索结果，不能只凭问题向量复用。
	cacheScope := ""
	if s.semanticCache != nil {
		cacheScope = fmt.Sprintf("%d|%q|%q|%q|%v|%t|%t|%t|%q|%q|%q|%q|%q|%q|%q",
			s.retrievalRevision.Load(), knowledgeBaseIDs, req.DocumentID, retrievalScope, params, useHybrid, useSemanticReranker, s.queryRewriter != nil,
			embeddingConfig.Provider, embeddingConfig.BaseURL, embeddingConfig.Model,
			rewriteChatConfig.Provider, rewriteChatConfig.BaseURL, rewriteChatConfig.Model, rewriteHistory)
		if len(queryVector) == 0 {
			vectors, err := s.rag.EmbedTexts(ctx, embeddingConfig, []string{query}, s.qdrantVectorSize())
			if err != nil || len(vectors) == 0 {
				return nil, err
			}
			queryVector = vectors[0]
		}
		queryEmbedding = float64ToFloat32(queryVector)
		if entry, ok := s.semanticCache.Get(queryEmbedding, cacheScope); ok {
			return entry.Chunks, nil
		}
	}

	var queries []string
	var vectors [][]float64
	if s.queryRewriter != nil {
		rewriteResult, err := s.queryRewriter.Rewrite(ctx, query, rewriteHistory, rewriteChatConfig)
		if err != nil {
			// 改写只是增强手段，失败时退回原问题检索；降级结果不写入语义缓存，避免恢复后仍被复用。
			log.Printf("query rewrite failed, fallback to original query: %v", err)
			rewriteResult = QueryRewriteResult{}
			queryEmbedding = nil
		}
		queries = deduplicateQueryVariants(rewriteResult.RewrittenQueries)
		if len(queries) == 0 {
			queries = deduplicateQueryVariants([]string{query})
		}
		if len(queries) == 0 {
			return nil, nil
		}
		if len(queries) == 1 && len(queryVector) > 0 && strings.EqualFold(queries[0], strings.TrimSpace(query)) {
			vectors = [][]float64{queryVector}
		} else {
			embedded, err := s.rag.EmbedTexts(ctx, embeddingConfig, queries, s.qdrantVectorSize())
			if err != nil {
				return nil, err
			}
			if len(embedded) != len(queries) {
				return nil, fmt.Errorf("embeddings api returned %d vectors for %d queries", len(embedded), len(queries))
			}
			vectors = embedded
		}
	} else {
		if len(queryVector) == 0 {
			embedded, err := s.rag.EmbedTexts(ctx, embeddingConfig, []string{query}, s.qdrantVectorSize())
			if err != nil || len(embedded) == 0 {
				return nil, err
			}
			queryVector = embedded[0]
			if s.semanticCache != nil {
				queryEmbedding = float64ToFloat32(queryVector)
			}
		}
		queries = []string{query}
		vectors = [][]float64{queryVector}
	}

	candidates, err := s.collectCandidatesForQueries(ctx, knowledgeBaseIDs, req, queries, vectors, params.candidateTopK, useHybrid)
	if err != nil {
		return nil, err
	}
	rerankCtx := withRerankChatConfig(ctx, s.resolveChatConfig(req))
	candidates = s.rerankCandidates(rerankCtx, candidates, query)
	selected := selectWithRetrievalPolicy(candidates, params.finalTopK, params.perDocumentLimit, retrievalScope, singleDocument)

	if !singleDocument && isLowConfidenceSelection(query, selected) {
		expandedCandidateTopK := params.candidateTopK * 2
		expandedCandidates, err := s.collectCandidatesForQueries(ctx, knowledgeBaseIDs, req, queries, vectors, expandedCandidateTopK, useHybrid)
		if err == nil {
			expandedCandidates = s.rerankCandidates(rerankCtx, expandedCandidates, query)
			expandedSelected := selectWithRetrievalPolicy(expandedCandidates, params.finalTopK, params.perDocumentLimit+1, retrievalScope, singleDocument)
			if selectionQuality(expandedSelected) > selectionQuality(selected) {
				selected = expandedSelected
			}
		}
	}

	if s.semanticCache != nil && len(queryEmbedding) > 0 {
		s.semanticCache.Set(queryEmbedding, query, selected, cacheScope)
	}
	logRetrievalMetrics(req, query, params, candidates, selected)
	return selected, nil
}

// resolveRetrievalKnowledgeBaseIDs 将明确范围展开为库 ID；none 不检索，all 才枚举全部库。
func (s *AppService) resolveRetrievalKnowledgeBaseIDs(req model.ChatCompletionRequest) ([]string, error) {
	scope, err := ResolveKnowledgeScope(req.KnowledgeScope, req.KnowledgeBaseID, req.DocumentID)
	if err != nil {
		return nil, err
	}
	if scope == KnowledgeScopeNone {
		return nil, nil
	}
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()

	if strings.TrimSpace(req.KnowledgeBaseID) != "" {
		if _, ok := s.state.KnowledgeBases[req.KnowledgeBaseID]; !ok {
			return nil, fmt.Errorf("knowledge base not found")
		}
		return []string{req.KnowledgeBaseID}, nil
	}

	if strings.TrimSpace(req.DocumentID) != "" {
		for _, kb := range s.state.KnowledgeBases {
			for _, document := range kb.Documents {
				if document.ID == req.DocumentID {
					return []string{kb.ID}, nil
				}
			}
		}
		return nil, fmt.Errorf("document not found")
	}

	ids := make([]string, 0, len(s.state.KnowledgeBases))
	for id := range s.state.KnowledgeBases {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func latestUserMessage(messages []model.ChatMessage) string {
	for index := len(messages) - 1; index >= 0; index-- {
		if strings.EqualFold(strings.TrimSpace(messages[index].Role), "user") {
			return messages[index].Content
		}
	}
	return ""
}

func priorConversationHistory(messages []model.ChatMessage, maxItems int) []string {
	for index := len(messages) - 1; index >= 0; index-- {
		if strings.EqualFold(strings.TrimSpace(messages[index].Role), "user") {
			return recentConversationHistory(messages[:index], maxItems)
		}
	}
	return nil
}

func deduplicateQueryVariants(queries []string) []string {
	unique := make([]string, 0, len(queries))
	seen := make(map[string]struct{}, len(queries))
	for _, q := range queries {
		clean := strings.TrimSpace(q)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, clean)
	}
	return unique
}

const maxConcurrentQuerySearches = 3

func (s *AppService) collectCandidatesForQueries(
	ctx context.Context,
	knowledgeBaseIDs []string,
	req model.ChatCompletionRequest,
	queries []string,
	vectors [][]float64,
	candidateTopK int,
	useHybrid bool,
) ([]RetrievedChunk, error) {
	if len(queries) == 0 || len(vectors) == 0 {
		return nil, nil
	}
	if len(queries) == 1 {
		return s.collectCandidates(knowledgeBaseIDs, req, vectors[0], candidateTopK, useHybrid, queries[0])
	}

	perQueryResults := make([][]RetrievedChunk, len(queries))
	errs := make([]error, len(queries))
	sem := make(chan struct{}, maxConcurrentQuerySearches)
	var wg sync.WaitGroup

	for i := range queries {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = ctx.Err()
				return
			}
			chunks, err := s.collectCandidates(knowledgeBaseIDs, req, vectors[idx], candidateTopK, useHybrid, queries[idx])
			if err != nil {
				errs[idx] = err
				return
			}
			perQueryResults[idx] = chunks
		}(i)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}

	return mergeCandidatesByChunkID(perQueryResults), nil
}

func mergeCandidatesByChunkID(batches [][]RetrievedChunk) []RetrievedChunk {
	dedup := make(map[string]int)
	merged := make([]RetrievedChunk, 0)
	for _, batch := range batches {
		for _, item := range batch {
			key := item.ID
			if key == "" {
				key = fmt.Sprintf("%s#%d", item.DocumentID, item.Index)
			}
			if idx, exists := dedup[key]; exists {
				merged[idx] = mergeRetrievalEvidence(merged[idx], item)
				continue
			}
			dedup[key] = len(merged)
			merged = append(merged, item)
		}
	}
	return merged
}

// mergeRetrievalEvidence 保留得分较高的一条，并合并两次命中的召回证据，避免关键词命中标记随低分项丢失。
func mergeRetrievalEvidence(current, other RetrievedChunk) RetrievedChunk {
	best := current
	if other.Score > current.Score {
		best = other
	}
	if !best.HasSparseSupport() && (current.HasSparseSupport() || other.HasSparseSupport()) {
		// 复制后再追加，避免改动原切片。
		best.RetrievalChannels = append(append([]string{}, best.RetrievalChannels...), qdrantSparseVectorName)
	}
	best.DenseScore = math.Max(current.DenseScore, other.DenseScore)
	best.RRFScore = math.Max(current.RRFScore, other.RRFScore)
	return best
}

func recentConversationHistory(messages []model.ChatMessage, maxItems int) []string {
	if maxItems <= 0 {
		return nil
	}
	collected := make([]string, 0, maxItems)
	for i := len(messages) - 1; i >= 0 && len(collected) < maxItems; i-- {
		content := strings.TrimSpace(messages[i].Content)
		if content == "" {
			continue
		}
		collected = append(collected, content)
	}
	if len(collected) == 0 {
		return nil
	}
	for i, j := 0, len(collected)-1; i < j; i, j = i+1, j-1 {
		collected[i], collected[j] = collected[j], collected[i]
	}
	return collected
}

func (s *AppService) TrimChatMessages(messages []model.ChatMessage) []model.ChatMessage {
	if len(messages) == 0 {
		return nil
	}
	limit := s.ContextMessageLimit()
	trimmed := make([]model.ChatMessage, 0, len(messages))
	systemMessages := make([]model.ChatMessage, 0)
	nonSystem := make([]model.ChatMessage, 0, len(messages))
	for _, message := range messages {
		if strings.EqualFold(strings.TrimSpace(message.Role), "system") {
			systemMessages = append(systemMessages, message)
			continue
		}
		nonSystem = append(nonSystem, message)
	}
	if len(nonSystem) > limit {
		nonSystem = nonSystem[len(nonSystem)-limit:]
	}
	trimmed = append(trimmed, systemMessages...)
	trimmed = append(trimmed, nonSystem...)
	return trimmed
}

// chunkEmbeddingTexts 返回各分块写入向量的文本（原文片段前带文档名与章节），顺序与分块一致。
func chunkEmbeddingTexts(chunks []DocumentChunk) []string {
	texts := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		texts = append(texts, chunk.EmbeddingText())
	}
	return texts
}

func previewFromChunks(chunks []DocumentChunk) string {
	if len(chunks) == 0 {
		return "暂未生成摘要"
	}
	return util.BuildContentPreviewFromText(chunks[0].Text)
}

func buildChunkText(chunks []RetrievedChunk) string {
	chunks = deduplicateRetrievedChunks(chunks)
	if len(chunks) == 0 {
		return ""
	}
	lines := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		lines = append(lines, chunk.contextLine())
	}
	return strings.Join(lines, "\n\n")
}

func deduplicateRetrievedChunks(chunks []RetrievedChunk) []RetrievedChunk {
	if len(chunks) <= 1 {
		return chunks
	}
	seen := make(map[string]struct{}, len(chunks))
	filtered := make([]RetrievedChunk, 0, len(chunks))
	for _, chunk := range chunks {
		textKey := normalizeChunkDedupText(chunk.Text)
		if textKey == "" {
			textKey = strings.ToLower(strings.TrimSpace(chunk.DocumentName))
		}
		key := strings.ToLower(strings.TrimSpace(chunk.DocumentID)) + "|" + textKey
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		filtered = append(filtered, chunk)
	}
	return filtered
}

func normalizeChunkDedupText(text string) string {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ReplaceAll(trimmed, "\r\n", "\n")
	trimmed = strings.ReplaceAll(trimmed, "\r", "\n")
	trimmed = strings.Join(strings.Fields(trimmed), " ")
	return strings.ToLower(trimmed)
}

func chunksTotalChars(chunks []RetrievedChunk) int {
	if len(chunks) == 0 {
		return 0
	}
	count := 0
	for _, chunk := range chunks {
		count += utf8.RuneCountInString(chunk.Text)
	}
	return count
}

type retrievalParams struct {
	candidateTopK    int
	finalTopK        int
	perDocumentLimit int
}

func resolveRetrievalParams(req model.ChatCompletionRequest) retrievalParams {
	var params retrievalParams
	if strings.TrimSpace(req.DocumentID) != "" {
		params = retrievalParams{
			candidateTopK:    ragSearchCandidateTopKDocument,
			finalTopK:        ragSearchTopKDocument,
			perDocumentLimit: ragSearchTopKDocument,
		}
	} else {
		params = retrievalParams{
			candidateTopK:    ragSearchCandidateTopKAllDocs,
			finalTopK:        ragSearchTopKKnowledgeBase,
			perDocumentLimit: ragMaxChunksPerDocument,
		}
	}
	if req.TopK > 0 {
		topK := minInt(req.TopK, 32)
		params.finalTopK = topK
		if strings.TrimSpace(req.DocumentID) != "" {
			params.perDocumentLimit = topK
		}
		if params.candidateTopK < topK*2 {
			params.candidateTopK = topK * 2
		}
	}
	return params
}

// NormalizeRetrievalScope 校验并归一检索范围：auto（三层配额）、source（仅一手原文）、wiki（仅知识页）、fact（仅 L2 原子事实）。
func NormalizeRetrievalScope(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", RetrievalScopeAuto:
		return RetrievalScopeAuto, nil
	case RetrievalScopeSource:
		return RetrievalScopeSource, nil
	case RetrievalScopeWiki:
		return RetrievalScopeWiki, nil
	case RetrievalScopeFact:
		return RetrievalScopeFact, nil
	default:
		return "", fmt.Errorf("invalid retrieval scope: %q (expected auto, source, wiki, or fact)", raw)
	}
}

func (s *AppService) hasIndexedWikiPages(knowledgeBaseID string) bool {
	if s == nil {
		return false
	}
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()
	kb, ok := s.state.KnowledgeBases[knowledgeBaseID]
	if !ok || kb.Wiki == nil || !kb.Wiki.Enabled {
		return false
	}
	for _, doc := range kb.Documents {
		if doc.Wiki != nil && doc.Status == "indexed" && doc.Wiki.Freshness == "fresh" {
			return true
		}
	}
	return false
}

func (s *AppService) hasIndexedWikiFacts(knowledgeBaseID string) bool {
	if s == nil {
		return false
	}
	s.state.Mu.RLock()
	defer s.state.Mu.RUnlock()
	kb, ok := s.state.KnowledgeBases[knowledgeBaseID]
	if !ok || kb.Wiki == nil || !kb.Wiki.Enabled {
		return false
	}
	for _, fact := range kb.Wiki.Facts {
		if fact.Status == WikiFactStatusActive && fact.Freshness == "fresh" && fact.IndexGeneration != "" {
			return true
		}
	}
	return false
}

func buildQdrantFilter(documentID, kindScope string) map[string]any {
	filter := map[string]any{}
	must := make([]map[string]any, 0, 2)
	mustNot := make([]map[string]any, 0, 2)
	if trimmed := strings.TrimSpace(documentID); trimmed != "" {
		must = append(must, map[string]any{
			"key":   "document_id",
			"match": map[string]any{"value": trimmed},
		})
	}
	switch kindScope {
	case RetrievalScopeWiki:
		must = append(must, map[string]any{
			"key":   "document_kind",
			"match": map[string]any{"value": "wiki"},
		})
	case RetrievalScopeFact:
		must = append(must, map[string]any{
			"key":   "document_kind",
			"match": map[string]any{"value": "fact"},
		})
	case RetrievalScopeSource:
		// 使用 must_not 排除 wiki 与 fact，以兼容历史未写入 document_kind 载荷的原文向量。
		mustNot = append(mustNot,
			map[string]any{"key": "document_kind", "match": map[string]any{"value": "wiki"}},
			map[string]any{"key": "document_kind", "match": map[string]any{"value": "fact"}},
		)
	}
	if len(must) > 0 {
		filter["must"] = must
	}
	if len(mustNot) > 0 {
		filter["must_not"] = mustNot
	}
	return filter
}

func filterChunksByRetrievalScope(chunks []RetrievedChunk, retrievalScope string) []RetrievedChunk {
	if retrievalScope == "" || retrievalScope == RetrievalScopeAuto {
		return chunks
	}
	filtered := make([]RetrievedChunk, 0, len(chunks))
	for _, chunk := range chunks {
		switch retrievalScope {
		case RetrievalScopeWiki:
			if chunk.Kind == "wiki" {
				filtered = append(filtered, chunk)
			}
		case RetrievalScopeFact:
			if chunk.Kind == "fact" {
				filtered = append(filtered, chunk)
			}
		case RetrievalScopeSource:
			if chunk.Kind != "wiki" && chunk.Kind != "fact" {
				filtered = append(filtered, chunk)
			}
		default:
			filtered = append(filtered, chunk)
		}
	}
	return filtered
}

func (s *AppService) collectCandidates(knowledgeBaseIDs []string, req model.ChatCompletionRequest, queryVector []float64, candidateTopK int, useHybrid bool, query string) ([]RetrievedChunk, error) {
	retrievalScope, err := NormalizeRetrievalScope(req.RetrievalScope)
	if err != nil {
		return nil, err
	}
	results := make([]RetrievedChunk, 0)
	seenChunkIDs := make(map[string]struct{})
	docID := strings.TrimSpace(req.DocumentID)

	appendSearchResults := func(knowledgeBaseID string, limit int, filter map[string]any) error {
		var items []SearchResult
		if useHybrid {
			log.Printf("hybrid search enabled for knowledge base %s", knowledgeBaseID)
			sparseVector := BuildSparseVector(query)
			searchResults, err := s.rag.SearchHybrid(context.Background(), s.qdrant, knowledgeBaseID, queryVector, sparseVector, limit, filter)
			if err != nil {
				return fmt.Errorf("hybrid search qdrant collection %s: %w", knowledgeBaseID, err)
			}
			items = searchResults
		} else {
			searchResults, err := s.qdrant.Search(context.Background(), knowledgeBaseID, queryVector, limit, filter)
			if err != nil {
				return fmt.Errorf("search qdrant collection %s: %w", knowledgeBaseID, err)
			}
			items = searchResults
		}

		for _, item := range items {
			chunkID := payloadString(item.Payload, "chunk_id", item.ID)
			if _, exists := seenChunkIDs[chunkID]; exists {
				continue
			}
			text := payloadString(item.Payload, "text", "")
			if strings.TrimSpace(text) == "" {
				continue
			}
			seenChunkIDs[chunkID] = struct{}{}
			results = append(results, RetrievedChunk{
				DocumentChunk: DocumentChunk{
					Kind:             payloadString(item.Payload, "document_kind", "source"),
					WikiRevision:     payloadInt(item.Payload, "wiki_revision"),
					SourceChecksum:   payloadString(item.Payload, "source_checksum", ""),
					IndexGeneration:  payloadString(item.Payload, "index_generation", ""),
					ID:               chunkID,
					KnowledgeBaseID:  payloadString(item.Payload, "knowledge_base_id", knowledgeBaseID),
					DocumentID:       payloadString(item.Payload, "document_id", ""),
					DocumentName:     payloadString(item.Payload, "document_name", "未知文档"),
					Section:          payloadString(item.Payload, "section", ""),
					Text:             text,
					Index:            payloadInt(item.Payload, "chunk_index"),
					FactEntity:       payloadString(item.Payload, "fact_entity", ""),
					FactAttribute:    payloadString(item.Payload, "fact_attribute", ""),
					FactSupersedesID: payloadString(item.Payload, "fact_supersedes_id", ""),
				},
				Score:             item.Score,
				RetrievalChannels: payloadStringSlice(item.Payload, qdrantPayloadRetrievalChannels),
				RetrievalChannel:  payloadString(item.Payload, qdrantPayloadRetrievalChannel, ""),
				DenseScore:        payloadFloat64(item.Payload, qdrantPayloadDenseScore),
				RRFScore:          payloadFloat64(item.Payload, qdrantPayloadRRFScore),
			})
		}
		return nil
	}

	for _, knowledgeBaseID := range knowledgeBaseIDs {
		hasWiki := s.hasIndexedWikiPages(knowledgeBaseID)
		hasFacts := s.hasIndexedWikiFacts(knowledgeBaseID)
		if docID == "" && retrievalScope == RetrievalScopeAuto && (hasWiki || hasFacts) {
			// auto 模式分路召回：原文、L2 原子事实与 Wiki 分路检索，避免单一类型占满候选窗口。
			if err := appendSearchResults(knowledgeBaseID, candidateTopK, buildQdrantFilter("", RetrievalScopeSource)); err != nil {
				return nil, err
			}
			if hasFacts {
				factLimit := minInt(candidateTopK, ragFactCandidateCapInAuto)
				if err := appendSearchResults(knowledgeBaseID, factLimit, buildQdrantFilter("", RetrievalScopeFact)); err != nil {
					return nil, err
				}
			}
			if hasWiki {
				wikiLimit := minInt(candidateTopK, ragWikiCandidateCapInAuto)
				if err := appendSearchResults(knowledgeBaseID, wikiLimit, buildQdrantFilter("", RetrievalScopeWiki)); err != nil {
					return nil, err
				}
			}
			continue
		}
		scopeFilter := retrievalScope
		if docID != "" {
			scopeFilter = RetrievalScopeAuto
		}
		if err := appendSearchResults(knowledgeBaseID, candidateTopK, buildQdrantFilter(docID, scopeFilter)); err != nil {
			return nil, err
		}
	}
	return filterChunksByRetrievalScope(s.filterWikiChunks(results, false), retrievalScope), nil
}

// rerankCandidates 按绝对相关度剔除无关候选，混合检索保留经稀疏或 RRF 证据支持的候选。
func (s *AppService) rerankCandidates(ctx context.Context, candidates []RetrievedChunk, query string) []RetrievedChunk {
	if len(candidates) == 0 {
		return nil
	}

	ranked := make([]RetrievedChunk, len(candidates))
	copy(ranked, candidates)

	if s != nil && s.serverConfig.EnableSemanticReranker && s.reranker != nil {
		if semanticRanked, err := s.reranker.Rerank(ctx, query, candidates); err == nil {
			ranked = semanticRanked
		} else {
			log.Printf("semantic rerank failed, fallback to hybrid rerank: %v", err)
		}
	}

	filtered := make([]RetrievedChunk, 0, len(ranked))
	for _, item := range ranked {
		keywordScore := keywordCoverage(query, item.Text)
		if math.IsNaN(item.Score) || math.IsInf(item.Score, 0) {
			continue
		}
		hasSparseSupport := item.HasSparseSupport() && (item.Score > 0 || item.RRFScore > 0)
		if !hasSparseSupport {
			// 纯稠密模式继续使用绝对余弦阈值；混合检索中仅来自稠密路且原始余弦过低的噪声同样剔除。
			denseNoise := item.RRFScore > 0 && item.DenseScore > 0 && item.DenseScore < lowConfidenceTopScoreThreshold
			if (item.Score < lowConfidenceTopScoreThreshold || denseNoise) && keywordScore < 0.2 {
				continue
			}
		}
		vectorScore := clampUnitScore(item.Score)
		item.Score = clampUnitScore(rerankVectorWeight*vectorScore + rerankKeywordWeight*keywordScore + scoreBoost(item.Text))
		filtered = append(filtered, item)
	}
	ranked = filtered

	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Score == ranked[j].Score {
			if ranked[i].DocumentID == ranked[j].DocumentID {
				return ranked[i].Index < ranked[j].Index
			}
			return ranked[i].DocumentID < ranked[j].DocumentID
		}
		return ranked[i].Score > ranked[j].Score
	})
	return ranked
}

func selectWithMMR(candidates []RetrievedChunk, finalTopK, perDocumentLimit int) []RetrievedChunk {
	if len(candidates) == 0 || finalTopK <= 0 {
		return nil
	}

	remaining := make([]RetrievedChunk, len(candidates))
	copy(remaining, candidates)
	selected := make([]RetrievedChunk, 0, minInt(finalTopK, len(candidates)))
	docSelected := make(map[string]int)

	for len(selected) < finalTopK && len(remaining) > 0 {
		bestIndex := -1
		bestScore := math.Inf(-1)
		for i := range remaining {
			candidate := remaining[i]
			if perDocumentLimit > 0 && docSelected[candidate.DocumentID] >= perDocumentLimit {
				continue
			}

			noveltyPenalty := maxTextSimilarity(candidate.Text, selected)
			mmrScore := mmrLambda*candidate.Score - (1-mmrLambda)*noveltyPenalty
			if mmrScore > bestScore {
				bestScore = mmrScore
				bestIndex = i
			}
		}

		if bestIndex < 0 {
			break
		}

		picked := remaining[bestIndex]
		selected = append(selected, picked)
		docSelected[picked.DocumentID]++
		remaining = append(remaining[:bestIndex], remaining[bestIndex+1:]...)
	}

	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Score == selected[j].Score {
			if selected[i].DocumentID == selected[j].DocumentID {
				return selected[i].Index < selected[j].Index
			}
			return selected[i].DocumentID < selected[j].DocumentID
		}
		return selected[i].Score > selected[j].Score
	})
	return selected
}

func chunkLineageKeys(chunk RetrievedChunk) []string {
	if (chunk.Kind == "wiki" || chunk.Kind == "fact") && len(chunk.SourceRefs) > 0 {
		seen := make(map[string]struct{}, len(chunk.SourceRefs))
		keys := make([]string, 0, len(chunk.SourceRefs))
		for _, ref := range chunk.SourceRefs {
			id := strings.TrimSpace(ref.DocumentID)
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			keys = append(keys, id)
		}
		if len(keys) > 0 {
			return keys
		}
	}
	if id := strings.TrimSpace(chunk.DocumentID); id != "" {
		return []string{id}
	}
	return nil
}

// selectWithRetrievalPolicy 在 auto 模式下采用“先定 L2 原子事实与 Wiki 现行配额、再补 Source 一手细节”的分阶段选择，
// 防止同源原文与多张派生 Wiki/Fact 重复占满 Top-K，也避免高相关事实条目被 MMR 过度惩罚而饿死。
func selectWithRetrievalPolicy(candidates []RetrievedChunk, finalTopK, perDocumentLimit int, retrievalScope string, singleDocument bool) []RetrievedChunk {
	if len(candidates) == 0 || finalTopK <= 0 {
		return nil
	}
	if singleDocument || retrievalScope == RetrievalScopeSource || retrievalScope == RetrievalScopeWiki || retrievalScope == RetrievalScopeFact {
		return selectWithMMR(candidates, finalTopK, perDocumentLimit)
	}

	maxWiki := minInt(ragMaxWikiChunksInAuto, finalTopK)
	if finalTopK <= 2 {
		maxWiki = 1
	}

	factPool := make([]RetrievedChunk, 0)
	wikiPool := make([]RetrievedChunk, 0)
	sourcePool := make([]RetrievedChunk, 0, len(candidates))
	topSourceScore := 0.0
	for _, candidate := range candidates {
		switch candidate.Kind {
		case "fact":
			factPool = append(factPool, candidate)
		case "wiki":
			wikiPool = append(wikiPool, candidate)
		default:
			if candidate.Score > topSourceScore {
				topSourceScore = candidate.Score
			}
			sourcePool = append(sourcePool, candidate)
		}
	}
	if len(sourcePool) == 0 {
		return selectWithMMR(candidates, finalTopK, perDocumentLimit)
	}

	selected := make([]RetrievedChunk, 0, minInt(finalTopK, len(candidates)))
	docSelected := make(map[string]int)
	lineageSelected := make(map[string]int)
	wikiLineageCovered := make(map[string]bool)
	exceedsLineageLimit := func(chunk RetrievedChunk) bool {
		if perDocumentLimit <= 0 {
			return false
		}
		for _, key := range chunkLineageKeys(chunk) {
			if lineageSelected[key] >= perDocumentLimit {
				return true
			}
		}
		return false
	}

	// 阶段 1a（存在 L2 原子事实时）：优先选入高相关活跃原子事实，并保证不挤占超过半数原文槽位。
	distilledBudget := finalTopK
	if len(factPool) > 0 {
		distilledBudget = max(2, finalTopK/2)
		if finalTopK <= 2 {
			distilledBudget = 1
		}
		maxFacts := minInt(ragMaxFactChunksInAuto, distilledBudget)
		minFactScore := topSourceScore * 0.60
		factPicked := 0
		factEntityAttrSeen := make(map[string]bool)
		for factPicked < maxFacts && len(selected) < finalTopK && len(factPool) > 0 {
			bestIndex := -1
			bestScore := math.Inf(-1)
			for i := range factPool {
				candidate := factPool[i]
				if topSourceScore > 0 && candidate.Score < minFactScore {
					continue
				}
				if docSelected[candidate.DocumentID] > 0 {
					continue
				}
				eaKey := strings.ToLower(strings.TrimSpace(candidate.FactEntity) + "::" + strings.TrimSpace(candidate.FactAttribute))
				if eaKey != "::" && factEntityAttrSeen[eaKey] {
					continue
				}
				noveltyPenalty := maxTextSimilarity(candidate.Text, selected)
				mmrScore := mmrLambda*candidate.Score - (1-mmrLambda)*noveltyPenalty
				if mmrScore > bestScore {
					bestScore = mmrScore
					bestIndex = i
				}
			}
			if bestIndex < 0 {
				break
			}
			picked := factPool[bestIndex]
			selected = append(selected, picked)
			docSelected[picked.DocumentID]++
			factPicked++
			if eaKey := strings.ToLower(strings.TrimSpace(picked.FactEntity) + "::" + strings.TrimSpace(picked.FactAttribute)); eaKey != "::" {
				factEntityAttrSeen[eaKey] = true
			}
			for _, key := range chunkLineageKeys(picked) {
				lineageSelected[key]++
			}
			factPool = append(factPool[:bestIndex], factPool[bestIndex+1:]...)
		}
	}

	// 阶段 1b：优先选入至多 maxWiki 条不同来源血缘的高相关 Wiki 现行事实页。
	minWikiScore := topSourceScore * 0.65
	wikiPicked := 0
	for wikiPicked < maxWiki && len(selected) < distilledBudget && len(selected) < finalTopK && len(wikiPool) > 0 {
		bestIndex := -1
		bestScore := math.Inf(-1)
		for i := range wikiPool {
			candidate := wikiPool[i]
			if topSourceScore > 0 && candidate.Score < minWikiScore {
				continue
			}
			if perDocumentLimit > 0 && docSelected[candidate.DocumentID] >= perDocumentLimit {
				continue
			}
			blocked := false
			for _, key := range chunkLineageKeys(candidate) {
				if wikiLineageCovered[key] {
					blocked = true
					break
				}
			}
			if blocked {
				continue
			}
			noveltyPenalty := maxTextSimilarity(candidate.Text, selected)
			mmrScore := mmrLambda*candidate.Score - (1-mmrLambda)*noveltyPenalty
			if mmrScore > bestScore {
				bestScore = mmrScore
				bestIndex = i
			}
		}
		if bestIndex < 0 {
			break
		}
		picked := wikiPool[bestIndex]
		selected = append(selected, picked)
		docSelected[picked.DocumentID]++
		wikiPicked++
		for _, key := range chunkLineageKeys(picked) {
			lineageSelected[key]++
			wikiLineageCovered[key] = true
		}
		wikiPool = append(wikiPool[:bestIndex], wikiPool[bestIndex+1:]...)
	}

	// 阶段 2：用一手原文填满剩余槽位，并与阶段 1 选中的 Fact/Wiki 共享来源血缘配额。
	// 尚无原文入选的文档不受血缘配额限制：同源事实不必减少，也不会挤掉该文档的首段原文。
	for len(selected) < finalTopK && len(sourcePool) > 0 {
		bestIndex := -1
		bestScore := math.Inf(-1)
		for i := range sourcePool {
			candidate := sourcePool[i]
			if perDocumentLimit > 0 && docSelected[candidate.DocumentID] >= perDocumentLimit {
				continue
			}
			if docSelected[candidate.DocumentID] > 0 && exceedsLineageLimit(candidate) {
				continue
			}
			noveltyPenalty := maxTextSimilarity(candidate.Text, selected)
			mmrScore := mmrLambda*candidate.Score - (1-mmrLambda)*noveltyPenalty
			if mmrScore > bestScore {
				bestScore = mmrScore
				bestIndex = i
			}
		}
		if bestIndex < 0 {
			break
		}
		picked := sourcePool[bestIndex]
		selected = append(selected, picked)
		docSelected[picked.DocumentID]++
		for _, key := range chunkLineageKeys(picked) {
			lineageSelected[key]++
		}
		sourcePool = append(sourcePool[:bestIndex], sourcePool[bestIndex+1:]...)
	}

	// 阶段 2b（有界回填）：血缘过滤后仍有空闲槽位时，按 MMR 补足剩余一手原文，单文档不超过 perDocumentLimit。
	for len(selected) < finalTopK && len(sourcePool) > 0 {
		bestIndex := -1
		bestScore := math.Inf(-1)
		for i := range sourcePool {
			candidate := sourcePool[i]
			if perDocumentLimit > 0 && docSelected[candidate.DocumentID] >= perDocumentLimit {
				continue
			}
			noveltyPenalty := maxTextSimilarity(candidate.Text, selected)
			mmrScore := mmrLambda*candidate.Score - (1-mmrLambda)*noveltyPenalty
			if mmrScore > bestScore {
				bestScore = mmrScore
				bestIndex = i
			}
		}
		if bestIndex < 0 {
			break
		}
		picked := sourcePool[bestIndex]
		selected = append(selected, picked)
		docSelected[picked.DocumentID]++
		for _, key := range chunkLineageKeys(picked) {
			lineageSelected[key]++
		}
		sourcePool = append(sourcePool[:bestIndex], sourcePool[bestIndex+1:]...)
	}

	sort.Slice(selected, func(i, j int) bool {
		if selected[i].Score == selected[j].Score {
			if selected[i].DocumentID == selected[j].DocumentID {
				return selected[i].Index < selected[j].Index
			}
			return selected[i].DocumentID < selected[j].DocumentID
		}
		return selected[i].Score > selected[j].Score
	})
	return selected
}

func keywordCoverage(query, text string) float64 {
	queryTerms := splitTerms(query)
	if len(queryTerms) == 0 {
		return 0
	}
	textTerms := splitTerms(text)
	if len(textTerms) == 0 {
		return 0
	}

	textSet := make(map[string]struct{}, len(textTerms))
	for _, term := range textTerms {
		textSet[term] = struct{}{}
	}

	hit := 0
	for _, term := range queryTerms {
		if _, ok := textSet[term]; ok {
			hit++
		}
	}
	return float64(hit) / float64(len(queryTerms))
}

func maxTextSimilarity(text string, selected []RetrievedChunk) float64 {
	if len(selected) == 0 {
		return 0
	}
	maxSimilarity := 0.0
	for _, item := range selected {
		similarity := textJaccardSimilarity(text, item.Text)
		if similarity > maxSimilarity {
			maxSimilarity = similarity
		}
	}
	return maxSimilarity
}

func textJaccardSimilarity(a, b string) float64 {
	aTerms := splitTerms(a)
	bTerms := splitTerms(b)
	if len(aTerms) == 0 || len(bTerms) == 0 {
		return 0
	}

	aSet := make(map[string]struct{}, len(aTerms))
	for _, term := range aTerms {
		aSet[term] = struct{}{}
	}
	bSet := make(map[string]struct{}, len(bTerms))
	for _, term := range bTerms {
		bSet[term] = struct{}{}
	}

	intersect := 0
	for term := range aSet {
		if _, ok := bSet[term]; ok {
			intersect++
		}
	}
	union := len(aSet) + len(bSet) - intersect
	if union <= 0 {
		return 0
	}
	return float64(intersect) / float64(union)
}

func isLowConfidenceSelection(query string, chunks []RetrievedChunk) bool {
	if len(chunks) == 0 {
		return true
	}
	topScore := chunks[0].Score
	avgScore := averageScore(chunks)
	if topScore < lowConfidenceTopScoreThreshold || avgScore < lowConfidenceAvgScoreThreshold {
		return true
	}
	return entityCoverage(query, chunks) < 0.2
}

func entityCoverage(query string, chunks []RetrievedChunk) float64 {
	entities := splitTerms(query)
	if len(entities) == 0 {
		return 1
	}
	joined := strings.ToLower(strings.Join(chunkTextsFromRetrieved(chunks), "\n"))
	if strings.TrimSpace(joined) == "" {
		return 0
	}

	hit := 0
	for _, entity := range entities {
		if strings.Contains(joined, strings.ToLower(entity)) {
			hit++
		}
	}
	return float64(hit) / float64(len(entities))
}

func chunkTextsFromRetrieved(chunks []RetrievedChunk) []string {
	texts := make([]string, 0, len(chunks))
	for _, chunk := range chunks {
		texts = append(texts, chunk.Text)
	}
	return texts
}

func cosineSimilarity(a, b []float32) float32 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		normA += float64(a[i]) * float64(a[i])
		normB += float64(b[i]) * float64(b[i])
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return float32(dot / (math.Sqrt(normA) * math.Sqrt(normB)))
}

func parseLLMScore(content string) (float64, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return 0, fmt.Errorf("empty llm score")
	}

	num := strings.Builder{}
	for _, r := range content {
		if (r >= '0' && r <= '9') || r == '.' {
			num.WriteRune(r)
			continue
		}
		if num.Len() == 0 {
			continue
		}
		break
	}
	if num.Len() == 0 {
		return 0, fmt.Errorf("no numeric score in llm response")
	}
	score, err := strconv.ParseFloat(num.String(), 64)
	if err != nil {
		return 0, fmt.Errorf("parse llm score: %w", err)
	}
	if score < 0 {
		score = 0
	}
	if score > 10 {
		score = 10
	}
	return score, nil
}

func (s *AppService) shouldUseHybridSearch(req model.ChatCompletionRequest) bool {
	if s == nil {
		return false
	}
	return s.serverConfig.EnableHybridSearch
}

func selectionQuality(chunks []RetrievedChunk) float64 {
	if len(chunks) == 0 {
		return math.Inf(-1)
	}
	return chunks[0].Score + 0.35*averageScore(chunks)
}

func averageScore(chunks []RetrievedChunk) float64 {
	if len(chunks) == 0 {
		return 0
	}
	sum := 0.0
	for _, chunk := range chunks {
		sum += chunk.Score
	}
	return sum / float64(len(chunks))
}

func logRetrievalMetrics(req model.ChatCompletionRequest, query string, params retrievalParams, candidates, selected []RetrievedChunk) {
	docIDs := make(map[string]struct{})
	kbIDs := make(map[string]struct{})
	for _, chunk := range selected {
		if strings.TrimSpace(chunk.DocumentID) != "" {
			docIDs[chunk.DocumentID] = struct{}{}
		}
		if strings.TrimSpace(chunk.KnowledgeBaseID) != "" {
			kbIDs[chunk.KnowledgeBaseID] = struct{}{}
		}
	}
	topScore := 0.0
	if len(selected) > 0 {
		topScore = selected[0].Score
	}

	log.Printf(
		"retrieval_metrics query=%q scope_kb=%q scope_doc=%q candidate_topk=%d final_topk=%d per_doc_limit=%d candidates=%d selected=%d docs=%d knowledge_bases=%d top_score=%.4f avg_score=%.4f low_confidence=%t",
		strings.TrimSpace(query),
		strings.TrimSpace(req.KnowledgeBaseID),
		strings.TrimSpace(req.DocumentID),
		params.candidateTopK,
		params.finalTopK,
		params.perDocumentLimit,
		len(candidates),
		len(selected),
		len(docIDs),
		len(kbIDs),
		topScore,
		averageScore(selected),
		isLowConfidenceSelection(query, selected),
	)
}

// splitTerms 对连续中文提取相邻双字词，英文和字段名沿用原有词边界；去重避免长句重复加权。
func splitTerms(text string) []string {
	terms := make([]string, 0)
	seen := make(map[string]struct{})
	add := func(term string) {
		if _, exists := seen[term]; !exists {
			seen[term] = struct{}{}
			terms = append(terms, term)
		}
	}
	var word, han []rune
	flushWord := func() {
		if len(word) >= 2 {
			add(string(word))
		}
		word = word[:0]
	}
	flushHan := func() {
		if len(han) == 1 {
			add(string(han))
		}
		for i := 0; i+1 < len(han); i++ {
			add(string(han[i : i+2]))
		}
		han = han[:0]
	}
	for _, r := range strings.ToLower(text) {
		switch {
		case unicode.Is(unicode.Han, r):
			flushWord()
			han = append(han, r)
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			flushHan()
			word = append(word, r)
		default:
			flushWord()
			flushHan()
		}
	}
	flushWord()
	flushHan()
	return terms
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func scoreBoost(text string) float64 {
	runes := []rune(strings.TrimSpace(text))
	if len(runes) >= 80 && len(runes) <= 220 {
		return 0.015
	}
	if len(runes) < 20 {
		return -0.02
	}
	return 0
}

func payloadString(payload map[string]any, key, fallback string) string {
	value, ok := payload[key]
	if !ok {
		return fallback
	}
	text := strings.TrimSpace(fmt.Sprint(value))
	if text == "" || text == "<nil>" {
		return fallback
	}
	return text
}

func qdrantPointID(value string) any {
	h := fnv.New64a()
	_, _ = h.Write([]byte(value))
	return h.Sum64()
}

func payloadInt(payload map[string]any, key string) int {
	value, ok := payload[key]
	if !ok {
		return 0
	}
	switch typed := value.(type) {
	case int:
		return typed
	case int32:
		return int(typed)
	case int64:
		return int(typed)
	case float64:
		return int(typed)
	default:
		return 0
	}
}

func payloadFloat64(payload map[string]any, key string) float64 {
	value, ok := payload[key]
	if !ok {
		return 0
	}
	switch typed := value.(type) {
	case float64:
		return typed
	case float32:
		return float64(typed)
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	default:
		return 0
	}
}

func payloadStringSlice(payload map[string]any, key string) []string {
	value, ok := payload[key]
	if !ok {
		return nil
	}
	switch typed := value.(type) {
	case []string:
		if len(typed) == 0 {
			return nil
		}
		out := make([]string, len(typed))
		copy(out, typed)
		return out
	case []any:
		if len(typed) == 0 {
			return nil
		}
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			text := strings.TrimSpace(fmt.Sprint(item))
			if text != "" && text != "<nil>" {
				out = append(out, text)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	default:
		return nil
	}
}
