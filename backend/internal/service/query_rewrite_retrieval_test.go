package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-localbase/internal/model"
)

type stubQueryRewriter struct {
	mu          sync.Mutex
	calls       int
	lastQuery   string
	lastHistory []string
	lastChatCfg model.ChatModelConfig
	rewriteFunc func(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error)
}

func (r *stubQueryRewriter) Rewrite(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error) {
	r.mu.Lock()
	r.calls++
	r.lastQuery = query
	r.lastHistory = slices.Clone(history)
	r.lastChatCfg = chatConfig
	fn := r.rewriteFunc
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, query, history, chatConfig)
	}
	return QueryRewriteResult{
		OriginalQuery:    query,
		RewrittenQueries: []string{query},
	}, nil
}

func TestQueryRewriteSingleDocumentFiltersBeforeTopKAndDeduplicatesMaxScore(t *testing.T) {
	var embedRequests atomic.Int32
	var embeddedBatches [][]string
	var embedMu sync.Mutex

	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode embedding request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		embedRequests.Add(1)
		embedMu.Lock()
		embeddedBatches = append(embeddedBatches, slices.Clone(req.Input))
		embedMu.Unlock()

		data := make([]map[string]any, 0, len(req.Input))
		for i, text := range req.Input {
			vec := []float64{1, 0, 0}
			if strings.Contains(text, "变体二") {
				vec = []float64{0, 1, 0}
			}
			data = append(data, map[string]any{"index": i, "embedding": vec})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()

	var qdrantMu sync.Mutex
	var observedFilters []map[string]any

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":3,"distance":"Cosine"}}}}}`))
		case strings.HasSuffix(r.URL.Path, "/points/search"):
			var req struct {
				Vector []float64      `json:"vector"`
				Limit  int            `json:"limit"`
				Filter map[string]any `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode qdrant search request: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			qdrantMu.Lock()
			observedFilters = append(observedFilters, req.Filter)
			qdrantMu.Unlock()

			// Check whether Qdrant received the document_id="doc-target" filter.
			hasDocFilter := false
			if must, ok := req.Filter["must"].([]any); ok {
				for _, cond := range must {
					if m, ok := cond.(map[string]any); ok && m["key"] == "document_id" {
						if match, ok := m["match"].(map[string]any); ok && match["value"] == "doc-target" {
							hasDocFilter = true
						}
					}
				}
			}

			var resp qdrantSearchResponse
			if !hasDocFilter {
				// Simulate a large KB where unrelated documents rank higher globally and crowd out top-K.
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{
					{
						ID:    "other-1",
						Score: 0.99,
						Payload: map[string]any{
							"chunk_id":          "other-1",
							"document_id":       "doc-other",
							"document_name":     "other.md",
							"knowledge_base_id": "kb-1",
							"text":              "其他文档高分干扰内容",
							"chunk_index":       0,
						},
					},
				}
			} else {
				score := 0.72
				if len(req.Vector) >= 2 && req.Vector[1] > 0.5 {
					score = 0.91
				}
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{
					{
						ID:    "target-chunk-1",
						Score: score,
						Payload: map[string]any{
							"chunk_id":          "target-chunk-1",
							"document_id":       "doc-target",
							"document_name":     "target.md",
							"knowledge_base_id": "kb-1",
							"text":              "目标文档关于退款审批流程的详细规范。",
							"chunk_index":       0,
						},
					},
				}
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai-compatible",
		BaseURL:  embeddingServer.URL,
		Model:    "fixture-embed",
	}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID:   "kb-1",
		Name: "KB 1",
		Documents: []model.Document{
			{ID: "doc-target", KnowledgeBaseID: "kb-1", Name: "target.md", Status: "indexed"},
			{ID: "doc-other", KnowledgeBaseID: "kb-1", Name: "other.md", Status: "indexed"},
		},
	}
	svc.state.Mu.Unlock()

	rewriter := &stubQueryRewriter{
		rewriteFunc: func(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error) {
			return QueryRewriteResult{
				OriginalQuery:    query,
				RewrittenQueries: []string{"退款审批 变体一", "退款审批 变体二", "退款审批 变体一"},
			}, nil
		},
	}
	svc.SetQueryRewriter(rewriter)

	chunks, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-1",
		DocumentID:      "doc-target",
		Messages:        []model.ChatMessage{{Role: "user", Content: "退款审批流程"}},
	})
	if err != nil {
		t.Fatalf("EvaluateRetrieve failed: %v", err)
	}
	if len(chunks) != 1 {
		t.Fatalf("expected 1 deduplicated chunk from doc-target, got %d: %+v", len(chunks), chunks)
	}
	if chunks[0].ID != "target-chunk-1" || chunks[0].DocumentID != "doc-target" {
		t.Fatalf("unexpected chunk returned: %+v", chunks[0])
	}
	if chunks[0].Kind != "source" {
		t.Fatalf("expected default kind source, got %q", chunks[0].Kind)
	}
	// Verify highest score (0.91) was kept before rerank (0.72 * 0.78 < 0.91 * 0.78).
	if chunks[0].Score < 0.70 {
		t.Fatalf("expected max-score variant (0.91) to be kept before rerank, got final score %v", chunks[0].Score)
	}
	// Verify batch embedding happened in a single call with deduplicated variants.
	if got := embedRequests.Load(); got != 1 {
		t.Fatalf("expected 1 batched embedding request, got %d", got)
	}
	if len(embeddedBatches) != 1 || len(embeddedBatches[0]) != 2 {
		t.Fatalf("expected 2 unique variants in batch embed, got %#v", embeddedBatches)
	}
	if len(observedFilters) != 2 {
		t.Fatalf("expected 2 Qdrant search calls (1 per unique variant), got %d", len(observedFilters))
	}
}

func TestQueryRewriteAutoScopeRunsThreeLayerSplitRecall(t *testing.T) {
	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()

	var qdrantMu sync.Mutex
	seenScopes := map[string]int{}

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":3,"distance":"Cosine"}}}}}`))
		case strings.HasSuffix(r.URL.Path, "/points/search"):
			var req struct {
				Filter map[string]any `json:"filter"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)

			scope := "unfiltered"
			if must, ok := req.Filter["must"].([]any); ok {
				for _, cond := range must {
					if m, ok := cond.(map[string]any); ok && m["key"] == "document_kind" {
						if match, ok := m["match"].(map[string]any); ok {
							scope = fmt.Sprint(match["value"])
						}
					}
				}
			} else if mustNot, ok := req.Filter["must_not"].([]any); ok && len(mustNot) == 2 {
				scope = "source"
			}

			qdrantMu.Lock()
			seenScopes[scope]++
			qdrantMu.Unlock()

			var resp qdrantSearchResponse
			switch scope {
			case "source":
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "src-1", Score: 0.88,
					Payload: map[string]any{
						"chunk_id": "src-1", "document_id": "doc-1", "document_name": "design.md",
						"knowledge_base_id": "kb-1", "text": "接口鉴权原文规范采用 Bearer Token。", "chunk_index": 0,
					},
				}}
			case "fact":
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "fact-chunk-1", Score: 0.90,
					Payload: map[string]any{
						"chunk_id": "fact-chunk-1", "document_id": "fact-1", "document_name": "接口鉴权",
						"document_kind": "fact", "index_generation": "gen-fact-1",
						"knowledge_base_id": "kb-1", "text": "现行接口鉴权采用 Bearer Token。", "chunk_index": 0,
					},
				}}
			case "wiki":
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "wiki-chunk-1", Score: 0.86,
					Payload: map[string]any{
						"chunk_id": "wiki-chunk-1", "document_id": "wiki-1", "document_name": "鉴权专题页",
						"document_kind": "wiki", "wiki_revision": 1,
						"knowledge_base_id": "kb-1", "text": "接口鉴权专题页总结 Bearer Token 规则。", "chunk_index": 0,
					},
				}}
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qdrantServer.Close()

	sourceText := "接口鉴权原文规范采用 Bearer Token。"
	sourcePath := t.TempDir() + "/design.md"
	if err := os.WriteFile(sourcePath, []byte(sourceText), 0o644); err != nil {
		t.Fatalf("write source fixture: %v", err)
	}
	sourceChecksum := hashDocumentContent(sourceText)
	sourceRef := model.WikiSourceRef{
		DocumentID: "doc-1",
		Checksum:   sourceChecksum,
		Quote:      sourceText,
	}

	wikiSourceText := "鉴权专题页总结了网关 Token 校验规则。"
	wikiSourcePath := t.TempDir() + "/gateway.md"
	if err := os.WriteFile(wikiSourcePath, []byte(wikiSourceText), 0o644); err != nil {
		t.Fatalf("write wiki source fixture: %v", err)
	}
	wikiSourceChecksum := hashDocumentContent(wikiSourceText)
	wikiSourceRef := model.WikiSourceRef{
		DocumentID: "doc-2",
		Checksum:   wikiSourceChecksum,
		Quote:      wikiSourceText,
	}

	svc := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai-compatible",
		BaseURL:  embeddingServer.URL,
		Model:    "fixture-embed",
	}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID:   "kb-1",
		Name: "KB 1",
		Wiki: &model.WikiState{
			Enabled: true,
			Facts: []model.WikiFact{
				{
					ID:              "fact-1",
					Entity:          "接口",
					Attribute:       "鉴权",
					Status:          WikiFactStatusActive,
					Freshness:       "fresh",
					IndexGeneration: "gen-fact-1",
					SourceRefs:      []model.WikiSourceRef{sourceRef},
				},
			},
		},
		Documents: []model.Document{
			{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "design.md", Path: sourcePath, ContentChecksum: sourceChecksum, Status: "indexed"},
			{ID: "doc-2", KnowledgeBaseID: "kb-1", Name: "gateway.md", Path: wikiSourcePath, ContentChecksum: wikiSourceChecksum, Status: "indexed"},
			{
				ID: "wiki-1", KnowledgeBaseID: "kb-1", Name: "鉴权专题页", Kind: "wiki", Status: "indexed",
				Wiki: &model.WikiPageMetadata{Revision: 1, IndexedRevision: 1, Freshness: "fresh", SourceRefs: []model.WikiSourceRef{wikiSourceRef}},
			},
		},
	}
	svc.state.Mu.Unlock()

	svc.SetQueryRewriter(&stubQueryRewriter{
		rewriteFunc: func(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error) {
			return QueryRewriteResult{
				OriginalQuery:    query,
				RewrittenQueries: []string{"接口鉴权方式", "Bearer Token 鉴权规则"},
			}, nil
		},
	})

	chunks, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-1",
		RetrievalScope:  RetrievalScopeAuto,
		Messages:        []model.ChatMessage{{Role: "user", Content: "接口鉴权怎么做的"}},
	})
	if err != nil {
		t.Fatalf("EvaluateRetrieve failed: %v", err)
	}

	if seenScopes["source"] != 2 || seenScopes["fact"] != 2 || seenScopes["wiki"] != 2 {
		t.Fatalf("expected 3-layer split recall (2 calls each for source/fact/wiki), got %v", seenScopes)
	}
	kinds := map[string]bool{}
	for _, chunk := range chunks {
		kinds[chunk.Kind] = true
	}
	if !kinds["source"] || !kinds["fact"] || !kinds["wiki"] {
		t.Fatalf("expected chunks from all 3 tiers (source, fact, wiki), got kinds=%v chunks=%+v", kinds, chunks)
	}
}

func TestQueryRewriteUsesHybridSearchWhenEnabled(t *testing.T) {
	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()

	var hybridQueryCalls atomic.Int32
	var denseOnlyCalls atomic.Int32

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"dense":{"size":3,"distance":"Cosine"}},"sparse_vectors":{"sparse":{}}}}}}`))
		case strings.HasSuffix(r.URL.Path, "/points/query"):
			hybridQueryCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"points": []map[string]any{
						{
							"id":    "hybrid-1",
							"score": 0.92,
							"payload": map[string]any{
								"chunk_id":          "hybrid-1",
								"document_id":       "doc-1",
								"document_name":     "hybrid.md",
								"knowledge_base_id": "kb-1",
								"text":              "混合检索命中内容：订单超时取消策略。",
								"chunk_index":       0,
							},
						},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/points/search"):
			denseOnlyCalls.Add(1)
			_ = json.NewEncoder(w).Encode(qdrantSearchResponse{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, nil, nil, model.ServerConfig{
		UploadDir:          t.TempDir(),
		EnableHybridSearch: true,
	})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai-compatible",
		BaseURL:  embeddingServer.URL,
		Model:    "fixture-embed",
	}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID:        "kb-1",
		Name:      "KB 1",
		Documents: []model.Document{{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "hybrid.md", Status: "indexed"}},
	}
	svc.state.Mu.Unlock()
	svc.SetQueryRewriter(&stubQueryRewriter{
		rewriteFunc: func(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error) {
			return QueryRewriteResult{
				OriginalQuery:    query,
				RewrittenQueries: []string{"订单超时取消", "未支付订单自动关闭"},
			}, nil
		},
	})

	chunks, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-1",
		Messages:        []model.ChatMessage{{Role: "user", Content: "订单超时怎么处理"}},
	})
	if err != nil {
		t.Fatalf("EvaluateRetrieve with hybrid search failed: %v", err)
	}
	if len(chunks) != 1 || chunks[0].ID != "hybrid-1" {
		t.Fatalf("expected hybrid-1 chunk, got %+v", chunks)
	}
	if hybridQueryCalls.Load() < 2 {
		t.Fatalf("expected SearchHybrid (/points/query) to be called for rewritten queries, got %d calls", hybridQueryCalls.Load())
	}
	if denseOnlyCalls.Load() != 0 {
		t.Fatalf("expected no legacy /points/search calls when hybrid search is enabled, got %d", denseOnlyCalls.Load())
	}
}

func TestQueryRewriteReceivesPriorTurnsOnlyMatchingCacheHistory(t *testing.T) {
	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":3,"distance":"Cosine"}}}}}`))
		case strings.HasSuffix(r.URL.Path, "/points/search"):
			_ = json.NewEncoder(w).Encode(qdrantSearchResponse{
				Result: []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "chunk-1", Score: 0.9,
					Payload: map[string]any{
						"chunk_id": "chunk-1", "document_id": "doc-1", "document_name": "policy.md",
						"knowledge_base_id": "kb-1", "text": "审批时限为 3 个工作日。", "chunk_index": 0,
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, nil, nil, model.ServerConfig{
		UploadDir:           t.TempDir(),
		EnableSemanticCache: true,
	})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai-compatible",
		BaseURL:  embeddingServer.URL,
		Model:    "fixture-embed",
	}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID:        "kb-1",
		Name:      "KB 1",
		Documents: []model.Document{{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "policy.md", Status: "indexed"}},
	}
	svc.state.Mu.Unlock()

	rewriter := &stubQueryRewriter{}
	svc.SetQueryRewriter(rewriter)

	messages := []model.ChatMessage{
		{Role: "user", Content: "第一轮提问：报销流程是什么"},
		{Role: "assistant", Content: "第一轮回答：提交单据后由主管审批"},
		{Role: "user", Content: "第二轮提问：审批时限是多久"},
	}

	_, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-1",
		Messages:        messages,
	})
	if err != nil {
		t.Fatalf("EvaluateRetrieve failed: %v", err)
	}

	wantHistory := []string{
		"第一轮提问：报销流程是什么",
		"第一轮回答：提交单据后由主管审批",
	}
	if !slices.Equal(rewriter.lastHistory, wantHistory) {
		t.Fatalf("expected prior-turn-only history %v, got %v", wantHistory, rewriter.lastHistory)
	}
	if rewriter.lastQuery != "第二轮提问：审批时限是多久" {
		t.Fatalf("unexpected query passed to Rewrite: %q", rewriter.lastQuery)
	}
}

func TestQueryRewriteLowConfidenceExpansionUsesFilteredCollectCandidates(t *testing.T) {
	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()

	var qdrantMu sync.Mutex
	var observedLimits []int

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":3,"distance":"Cosine"}}}}}`))
		case strings.HasSuffix(r.URL.Path, "/points/search"):
			var req struct {
				Limit  int            `json:"limit"`
				Filter map[string]any `json:"filter"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			qdrantMu.Lock()
			observedLimits = append(observedLimits, req.Limit)
			qdrantMu.Unlock()

			var resp qdrantSearchResponse
			if req.Limit > ragSearchCandidateTopKAllDocs {
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "expanded-1", Score: 0.90,
					Payload: map[string]any{
						"chunk_id": "expanded-1", "document_id": "doc-1", "document_name": "guide.md",
						"knowledge_base_id": "kb-1", "text": "扩展召回命中：数据库连接池超时配置。", "chunk_index": 0,
					},
				}}
			} else {
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "weak-1", Score: 0.25,
					Payload: map[string]any{
						"chunk_id": "weak-1", "document_id": "doc-1", "document_name": "guide.md",
						"knowledge_base_id": "kb-1", "text": "弱相关片段。", "chunk_index": 0,
					},
				}}
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai-compatible",
		BaseURL:  embeddingServer.URL,
		Model:    "fixture-embed",
	}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID:        "kb-1",
		Name:      "KB 1",
		Documents: []model.Document{{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "guide.md", Status: "indexed"}},
	}
	svc.state.Mu.Unlock()

	rewriter := &stubQueryRewriter{
		rewriteFunc: func(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error) {
			return QueryRewriteResult{
				OriginalQuery:    query,
				RewrittenQueries: []string{"连接池超时", "数据库超时参数"},
			}, nil
		},
	}
	svc.SetQueryRewriter(rewriter)

	chunks, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-1",
		RetrievalScope:  RetrievalScopeSource,
		Messages:        []model.ChatMessage{{Role: "user", Content: "数据库连接池超时配置"}},
	})
	if err != nil {
		t.Fatalf("EvaluateRetrieve failed: %v", err)
	}
	if len(chunks) != 1 || chunks[0].ID != "expanded-1" {
		t.Fatalf("expected expanded-1 from low-confidence expansion, got %+v", chunks)
	}
	if rewriter.calls != 1 {
		t.Fatalf("expected Rewrite to be called once (reused for expansion), got %d", rewriter.calls)
	}
	hasExpandedLimit := false
	for _, limit := range observedLimits {
		if limit == ragSearchCandidateTopKAllDocs*2 {
			hasExpandedLimit = true
		}
	}
	if !hasExpandedLimit {
		t.Fatalf("expected expanded candidateTopK=%d in Qdrant calls, got %v", ragSearchCandidateTopKAllDocs*2, observedLimits)
	}
}

func TestLLMQueryRewriterConcurrentRequestsRaceFree(t *testing.T) {
	llmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode llm request: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := openAIChatResponse{
			ID:      "chatcmpl-concurrent",
			Object:  "chat.completion",
			Created: 123,
			Model:   req.Model,
			Choices: []model.ChatCompletionChoice{{
				Index: 0,
				Message: model.ChatMessage{
					Role:    "assistant",
					Content: fmt.Sprintf("variant-for-%s", req.Model),
				},
			}},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer llmServer.Close()

	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":3,"distance":"Cosine"}}}}}`))
		case strings.HasSuffix(r.URL.Path, "/points/search"):
			_ = json.NewEncoder(w).Encode(qdrantSearchResponse{
				Result: []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{{
					ID: "chunk-1", Score: 0.9,
					Payload: map[string]any{
						"chunk_id": "chunk-1", "document_id": "doc-1", "document_name": "doc.md",
						"knowledge_base_id": "kb-1", "text": "并发测试文档内容。", "chunk_index": 0,
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai-compatible",
		BaseURL:  embeddingServer.URL,
		Model:    "fixture-embed",
	}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID:        "kb-1",
		Name:      "KB 1",
		Documents: []model.Document{{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "doc.md", Status: "indexed"}},
	}
	svc.state.Mu.Unlock()

	rewriter := NewLLMQueryRewriter(&LLMService{client: llmServer.Client()}, 2)
	svc.SetQueryRewriter(rewriter)

	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan error, workers*2)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			modelName := fmt.Sprintf("chat-model-%d", idx)
			cfg := model.ChatModelConfig{
				Provider: "openai-compatible",
				BaseURL:  llmServer.URL,
				Model:    modelName,
			}

			// Direct concurrent Rewrite verification: each call must observe its own model config.
			res, err := rewriter.Rewrite(context.Background(), fmt.Sprintf("问题-%d", idx), nil, cfg)
			if err != nil {
				errCh <- fmt.Errorf("worker %d rewrite: %w", idx, err)
				return
			}
			expectedVariant := fmt.Sprintf("variant-for-%s", modelName)
			if !slices.Contains(res.RewrittenQueries, expectedVariant) {
				errCh <- fmt.Errorf("worker %d expected variant %q, got %v", idx, expectedVariant, res.RewrittenQueries)
				return
			}

			// Concurrent EvaluateRetrieve through AppService with per-request ChatModelConfig.
			chunks, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
				KnowledgeBaseID: "kb-1",
				Config:          cfg,
				Messages:        []model.ChatMessage{{Role: "user", Content: fmt.Sprintf("并发测试文档内容 %d", idx)}},
			})
			if err != nil {
				errCh <- fmt.Errorf("worker %d retrieve: %w", idx, err)
				return
			}
			if len(chunks) == 0 {
				errCh <- fmt.Errorf("worker %d expected chunks, got empty", idx)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestQueryRewriteFailureFallsBackToOriginalQueryWithoutCaching(t *testing.T) {
	embeddingServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req openAIEmbeddingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embeddingServer.Close()
	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"result": []map[string]any{{
			"id": "c1", "score": 0.9,
			"payload": map[string]any{"chunk_id": "c1", "document_id": "doc-1", "document_name": "a.md", "knowledge_base_id": "kb-1", "text": "退款审批流程说明", "chunk_index": 0},
		}}})
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
	defer svc.Close()
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 3})
	svc.SetSemanticCache(NewSemanticCache(0.95, 10, time.Minute))
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{Provider: "openai-compatible", BaseURL: embeddingServer.URL, Model: "fixture-embed"}
	svc.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID: "kb-1", Name: "KB 1",
		Documents: []model.Document{{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "a.md", Status: "indexed"}},
	}
	svc.state.Mu.Unlock()
	rewriter := &stubQueryRewriter{
		rewriteFunc: func(ctx context.Context, query string, history []string, chatConfig model.ChatModelConfig) (QueryRewriteResult, error) {
			return QueryRewriteResult{OriginalQuery: query}, fmt.Errorf("model unavailable")
		},
	}
	svc.SetQueryRewriter(rewriter)

	for attempt := 1; attempt <= 2; attempt++ {
		chunks, err := svc.EvaluateRetrieve(model.ChatCompletionRequest{
			KnowledgeBaseID: "kb-1",
			Messages:        []model.ChatMessage{{Role: "user", Content: "退款审批流程"}},
		})
		if err != nil || len(chunks) != 1 || chunks[0].ID != "c1" {
			t.Fatalf("attempt %d: expected fallback to original query, got chunks=%+v err=%v", attempt, chunks, err)
		}
		if rewriter.calls != attempt {
			t.Fatalf("attempt %d: degraded result must not be cached, rewriter calls=%d", attempt, rewriter.calls)
		}
	}
}

func TestMergeCandidatesByChunkIDKeepsSparseEvidence(t *testing.T) {
	chunk := DocumentChunk{ID: "c1", DocumentID: "doc-1", Text: "XK-2041 设备参数"}
	dense := RetrievedChunk{DocumentChunk: chunk, Score: 0.21, DenseScore: 0.21, RRFScore: 0.016, RetrievalChannels: []string{"dense"}, RetrievalChannel: "dense"}
	sparse := RetrievedChunk{DocumentChunk: chunk, Score: 0.15, RRFScore: 0.015, RetrievalChannels: []string{qdrantSparseVectorName}, RetrievalChannel: qdrantSparseVectorName}
	for _, batches := range [][][]RetrievedChunk{{{dense}, {sparse}}, {{sparse}, {dense}}} {
		merged := mergeCandidatesByChunkID(batches)
		if len(merged) != 1 || merged[0].Score != 0.21 || !merged[0].HasSparseSupport() {
			t.Fatalf("expected max score with sparse evidence, got %+v", merged)
		}
		if ranked := (*AppService)(nil).rerankCandidates(context.Background(), merged, "完全不同的提问"); len(ranked) != 1 {
			t.Fatalf("keyword-supported chunk was dropped after merge: %+v", ranked)
		}
	}
	if len(dense.RetrievalChannels) != 1 {
		t.Fatalf("source evidence must not be mutated: %+v", dense)
	}
}
