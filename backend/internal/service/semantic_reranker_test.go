package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"ai-localbase/internal/model"
)

func TestRerankCandidatesSemanticRerankerPreservesSparseAndKeywordSupport(t *testing.T) {
	t.Parallel()

	query := "ERR_CONN_RESET_4096"
	candidates := []RetrievedChunk{
		{
			DocumentChunk: DocumentChunk{
				ID:           "chunk-sparse",
				DocumentID:   "doc-sparse",
				DocumentName: "errors.md",
				Text:         "连接重置排查手册：检查防火墙超时与长连接保活配置。",
				Index:        0,
			},
			Score:             0.62,
			RetrievalChannel:  qdrantSparseVectorName,
			RetrievalChannels: []string{qdrantSparseVectorName},
			DenseScore:        0,
			RRFScore:          0.0163,
		},
		{
			DocumentChunk: DocumentChunk{
				ID:           "chunk-keyword",
				DocumentID:   "doc-keyword",
				DocumentName: "changelog.md",
				Text:         "版本变更记录提到 ERR_CONN_RESET_4096 的触发条件。",
				Index:        0,
			},
			Score: 0.50,
		},
		{
			DocumentChunk: DocumentChunk{
				ID:           "chunk-noise",
				DocumentID:   "doc-noise",
				DocumentName: "lunch.md",
				Text:         "今天食堂午餐菜单包含宫保鸡丁和番茄炒蛋。",
				Index:        0,
			},
			Score: 0.45,
		},
	}

	reranker := &EmbeddingReranker{
		embed: func(ctx context.Context, cfg model.EmbeddingModelConfig, texts []string, vectorSize int) ([][]float64, error) {
			if len(texts) == 1 {
				return [][]float64{{1, 0}}, nil
			}
			// 所有候选稠密相似度均低于 0.22，检验稀疏证据和关键词覆盖的保留逻辑。
			return [][]float64{
				{0.10, 0.995}, // chunk-sparse: cosine ~0.10 < 0.22
				{0.10, 0.995}, // chunk-keyword: cosine ~0.10 < 0.22, keywordCoverage == 1.0
				{0.05, 0.998}, // chunk-noise: cosine ~0.05 < 0.22, keywordCoverage == 0
			}, nil
		},
	}

	svc := &AppService{
		serverConfig: model.ServerConfig{EnableSemanticReranker: true},
		reranker:     reranker,
	}

	ranked := svc.rerankCandidates(context.Background(), candidates, query)
	if len(ranked) != 2 {
		t.Fatalf("expected 2 surviving candidates (sparse + keyword), got %d: %+v", len(ranked), ranked)
	}

	var foundSparse, foundKeyword bool
	for _, item := range ranked {
		if item.Score < 0 || item.Score > 1 {
			t.Fatalf("expected reranked score in [0, 1], got %f for %s", item.Score, item.ID)
		}
		switch item.ID {
		case "chunk-sparse":
			foundSparse = true
			if !item.HasSparseSupport() || item.RRFScore != 0.0163 || item.RetrievalChannel != qdrantSparseVectorName {
				t.Fatalf("expected sparse/RRF metadata to be preserved, got %+v", item)
			}
		case "chunk-keyword":
			foundKeyword = true
		case "chunk-noise":
			t.Fatalf("expected low-confidence noise without sparse/keyword support to be dropped")
		}
	}
	if !foundSparse {
		t.Fatalf("expected sparse-only hybrid candidate with dense similarity < 0.22 to survive, got %+v", ranked)
	}
	if !foundKeyword {
		t.Fatalf("expected keyword-supported candidate to survive, got %+v", ranked)
	}
}

func TestEmbeddingRerankerUsesEmbeddingTextCacheAndClampsScores(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var requestedInputs [][]string
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Fatalf("decode embedding request: %v", err)
		}
		var inputs []string
		switch raw := payload.Input.(type) {
		case []any:
			for _, item := range raw {
				if s, ok := item.(string); ok {
					inputs = append(inputs, s)
				}
			}
		case string:
			inputs = []string{raw}
		}
		mu.Lock()
		requestedInputs = append(requestedInputs, inputs)
		mu.Unlock()

		data := make([]map[string]any, 0, len(inputs))
		for i, text := range inputs {
			vec := []float64{1, 0, 0}
			switch {
			case strings.Contains(text, "反义片段"):
				// 负余弦相似度 (-1.0)，应被钳位到 0
				vec = []float64{-1, 0, 0}
			case strings.Contains(text, "核心章节"):
				vec = []float64{0.9, 0.43589, 0}
			}
			data = append(data, map[string]any{
				"index":     i,
				"embedding": vec,
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(embedServer.Close)

	embedCfg := model.EmbeddingModelConfig{
		Provider: "openai-compatible",
		BaseURL:  embedServer.URL,
		Model:    "text-embedding-test",
	}

	ragSvc := NewRagService()
	chunks := []RetrievedChunk{
		{
			DocumentChunk: DocumentChunk{
				ID:           "c1",
				DocumentID:   "doc-1",
				DocumentName: "架构设计.md",
				Section:      "核心章节 > 缓存",
				Text:         "正文内容一",
				Index:        0,
			},
			Score:             0.5,
			RetrievalChannel:  qdrantRetrievalChannelBoth,
			RetrievalChannels: []string{qdrantDenseVectorName, qdrantSparseVectorName},
			DenseScore:        0.5,
			RRFScore:          0.032,
		},
		{
			DocumentChunk: DocumentChunk{
				ID:           "c2",
				DocumentID:   "doc-2",
				DocumentName: "架构设计.md",
				Section:      "附录",
				Text:         "反义片段内容",
				Index:        1,
			},
			Score:            0.4,
			RetrievalChannel: qdrantSparseVectorName,
			RRFScore:         0.015,
		},
	}

	// 模拟索引阶段：使用 DocumentChunk.EmbeddingText() 写入向量并填充缓存。
	indexTexts := []string{chunks[0].EmbeddingText(), chunks[1].EmbeddingText()}
	if _, err := ragSvc.EmbedTexts(context.Background(), embedCfg, indexTexts, 3); err != nil {
		t.Fatalf("index EmbedTexts failed: %v", err)
	}

	reranker := NewEmbeddingReranker(ragSvc)
	reranker.SetEmbeddingConfigProvider(func() model.EmbeddingModelConfig { return embedCfg })
	reranker.SetVectorSizeProvider(func() int { return 3 })

	ranked, err := reranker.Rerank(context.Background(), "缓存架构", chunks)
	if err != nil {
		t.Fatalf("EmbeddingReranker.Rerank failed: %v", err)
	}

	mu.Lock()
	calls := make([][]string, len(requestedInputs))
	copy(calls, requestedInputs)
	mu.Unlock()

	// 第 1 次是索引 2 个分块，第 2 次仅应请求 query 本身，2 个分块全部命中缓存。
	if len(calls) != 2 {
		t.Fatalf("expected 2 upstream embedding calls (1 index + 1 query, 0 chunk misses), got %d: %+v", len(calls), calls)
	}
	if len(calls[1]) != 1 || calls[1][0] != "缓存架构" {
		t.Fatalf("expected second embedding call to only embed query, got %+v", calls[1])
	}

	if len(ranked) != 2 {
		t.Fatalf("expected 2 ranked chunks, got %d", len(ranked))
	}
	if ranked[0].ID != "c1" || ranked[1].ID != "c2" {
		t.Fatalf("unexpected rank order: %+v", ranked)
	}
	if ranked[0].Text != "正文内容一" || ranked[1].Text != "反义片段内容" {
		t.Fatalf("expected DocumentChunk.Text to remain unmodified, got %q and %q", ranked[0].Text, ranked[1].Text)
	}
	if ranked[1].Score != 0 {
		t.Fatalf("expected negative cosine similarity to clamp to 0, got %f", ranked[1].Score)
	}
	if ranked[0].Score < 0 || ranked[0].Score > 1 {
		t.Fatalf("expected score in [0, 1], got %f", ranked[0].Score)
	}
	if !ranked[0].HasSparseSupport() || ranked[0].RRFScore != 0.032 || !ranked[1].HasSparseSupport() || ranked[1].RRFScore != 0.015 {
		t.Fatalf("expected prior sparse/RRF metadata to be preserved, got %+v", ranked)
	}
}

func TestLLMRerankerNormalizesScoresUsesPerRequestConfigAndCalibratesGates(t *testing.T) {
	t.Parallel()

	var seenModel atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string              `json:"model"`
			Messages []model.ChatMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		seenModel.Store(req.Model)

		scoreText := "1"
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "高相关文档") {
			scoreText = "9"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-rerank",
			"object":  "chat.completion",
			"created": 123,
			"model":   req.Model,
			"choices": []map[string]any{{
				"index":   0,
				"message": map[string]any{"role": "assistant", "content": scoreText},
			}},
		})
	}))
	t.Cleanup(server.Close)

	llmSvc := &LLMService{client: server.Client(), streamClient: server.Client()}
	reranker := NewLLMReranker(llmSvc)
	reranker.SetChatConfigProvider(func() model.ChatModelConfig {
		return model.ChatModelConfig{
			Provider: "openai-compatible",
			BaseURL:  server.URL,
			Model:    "fallback-model",
		}
	})

	reqCfg := model.ChatModelConfig{
		Provider: "openai-compatible",
		BaseURL:  server.URL,
		Model:    "per-request-model",
	}

	// 验证 1/10 -> 0.1 触发低置信度门控
	lowChunks := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{ID: "low-1", DocumentID: "doc-low", Text: "无关内容片段"}, Score: 0.8},
	}
	lowRanked, err := reranker.RerankWithChatConfig(context.Background(), "量子纠缠原理", lowChunks, reqCfg)
	if err != nil {
		t.Fatalf("RerankWithChatConfig failed: %v", err)
	}
	if gotModel, _ := seenModel.Load().(string); gotModel != "per-request-model" {
		t.Fatalf("expected per-request model to be used, got %q", gotModel)
	}
	if math.Abs(lowRanked[0].Score-0.1) > 1e-6 {
		t.Fatalf("expected 1/10 score to normalize to 0.1, got %f", lowRanked[0].Score)
	}
	if !isLowConfidenceSelection("量子纠缠原理", lowRanked) {
		t.Fatalf("expected normalized 0.1 score to trigger isLowConfidenceSelection")
	}

	// 未传请求级配置时应回退到 chatConfig 提供器，且高分 9/10 -> 0.9
	mixedChunks := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{ID: "c-low", DocumentID: "doc-1", Text: "低相关内容"}, Score: 0.9},
		{DocumentChunk: DocumentChunk{ID: "c-high", DocumentID: "doc-2", Text: "高相关文档内容"}, Score: 0.2},
	}
	ranked, err := reranker.Rerank(context.Background(), "测试查询", mixedChunks)
	if err != nil {
		t.Fatalf("Rerank fallback config failed: %v", err)
	}
	if gotModel, _ := seenModel.Load().(string); gotModel != "fallback-model" {
		t.Fatalf("expected fallback model when per-request config is absent, got %q", gotModel)
	}
	if ranked[0].ID != "c-high" || math.Abs(ranked[0].Score-0.9) > 1e-6 {
		t.Fatalf("expected c-high ranked first with score 0.9, got %+v", ranked[0])
	}
	if ranked[1].ID != "c-low" || math.Abs(ranked[1].Score-0.1) > 1e-6 {
		t.Fatalf("expected c-low ranked second with score 0.1, got %+v", ranked[1])
	}

	// 验证在 [0, 1] 分值刻度下，MMR 多样性惩罚能够生效（重复文本被降权）
	mmrCandidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-a", Text: "redis cluster failover config", Index: 0}, Score: 0.9},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-b", Text: "redis cluster failover config", Index: 0}, Score: 0.85},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-c", Text: "sentinel quorum election timeout", Index: 0}, Score: 0.80},
	}
	selected := selectWithMMR(mmrCandidates, 2, 1)
	if len(selected) != 2 {
		t.Fatalf("expected 2 MMR selected chunks, got %d", len(selected))
	}
	if selected[0].DocumentID != "doc-a" || selected[1].DocumentID != "doc-c" {
		t.Fatalf("expected MMR to prefer diverse doc-c over duplicate doc-b under [0,1] scores, got %+v", selected)
	}
}

func TestLLMRerankerStopsPromptlyOnContextCancellation(t *testing.T) {
	t.Parallel()

	started := make(chan struct{}, 2)
	canceledOnServer := make(chan struct{}, 2)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
			select {
			case canceledOnServer <- struct{}{}:
			default:
			}
		case <-release:
		}
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})

	llmSvc := &LLMService{client: server.Client(), streamClient: server.Client()}
	reranker := NewLLMReranker(llmSvc)
	cfg := model.ChatModelConfig{
		Provider: "openai-compatible",
		BaseURL:  server.URL,
		Model:    "slow-model",
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	chunks := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{ID: "c1", DocumentID: "doc-1", Text: "内容一"}, Score: 0.6},
		{DocumentChunk: DocumentChunk{ID: "c2", DocumentID: "doc-2", Text: "内容二"}, Score: 0.5},
	}

	done := make(chan error, 1)
	go func() {
		_, err := reranker.RerankWithChatConfig(ctx, "测试取消", chunks, cfg)
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for rerank request to reach server")
	}

	cancelStart := time.Now()
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if elapsed := time.Since(cancelStart); elapsed > time.Second {
			t.Fatalf("expected prompt cancellation (<1s), took %v", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("LLMReranker.Rerank did not stop promptly on context cancellation")
	}

	select {
	case <-canceledOnServer:
	case <-time.After(time.Second):
		t.Fatal("expected in-flight server request to be canceled")
	}
}

func TestLLMRerankerPartialFailureFallbackAndAllFailureError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []model.ChatMessage `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		content := ""
		if len(req.Messages) > 0 {
			content = req.Messages[0].Content
		}
		if strings.Contains(content, "触发失败") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"message": "upstream bad request"},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      "chatcmpl-ok",
			"object":  "chat.completion",
			"created": 123,
			"model":   "test-model",
			"choices": []map[string]any{{
				"index":   0,
				"message": map[string]any{"role": "assistant", "content": "8"},
			}},
		})
	}))
	t.Cleanup(server.Close)

	llmSvc := &LLMService{client: server.Client(), streamClient: server.Client()}
	reranker := NewLLMReranker(llmSvc)
	cfg := model.ChatModelConfig{
		Provider: "openai-compatible",
		BaseURL:  server.URL,
		Model:    "test-model",
	}

	t.Run("partial failure retains pre-rerank normalized score", func(t *testing.T) {
		chunks := []RetrievedChunk{
			{
				DocumentChunk:    DocumentChunk{ID: "c-fail", DocumentID: "doc-fail", Text: "触发失败的候选"},
				Score:            0.65,
				RetrievalChannel: qdrantSparseVectorName,
				RRFScore:         0.016,
			},
			{
				DocumentChunk: DocumentChunk{ID: "c-ok", DocumentID: "doc-ok", Text: "正常打分的候选"},
				Score:         0.30,
			},
		}

		ranked, err := reranker.RerankWithChatConfig(context.Background(), "查询", chunks, cfg)
		if err != nil {
			t.Fatalf("expected partial failure to succeed, got %v", err)
		}
		if len(ranked) != 2 {
			t.Fatalf("expected 2 chunks, got %d", len(ranked))
		}
		if ranked[0].ID != "c-ok" || math.Abs(ranked[0].Score-0.8) > 1e-6 {
			t.Fatalf("expected c-ok first with score 0.8, got %+v", ranked[0])
		}
		if ranked[1].ID != "c-fail" || math.Abs(ranked[1].Score-0.65) > 1e-6 {
			t.Fatalf("expected failed chunk to retain pre-rerank score 0.65, got %+v", ranked[1])
		}
		if !ranked[1].HasSparseSupport() || ranked[1].RRFScore != 0.016 {
			t.Fatalf("expected failed chunk to retain sparse/RRF metadata, got %+v", ranked[1])
		}
	})

	t.Run("all candidates fail returns error", func(t *testing.T) {
		chunks := []RetrievedChunk{
			{DocumentChunk: DocumentChunk{ID: "c-fail-1", DocumentID: "doc-1", Text: "触发失败一"}, Score: 0.5},
			{DocumentChunk: DocumentChunk{ID: "c-fail-2", DocumentID: "doc-2", Text: "触发失败二"}, Score: 0.4},
		}
		if _, err := reranker.RerankWithChatConfig(context.Background(), "查询", chunks, cfg); err == nil {
			t.Fatal("expected error when all candidates fail")
		}
	})
}
