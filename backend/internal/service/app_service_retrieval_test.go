package service

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-localbase/internal/model"
)

func TestResolveRetrievalParams(t *testing.T) {
	t.Run("document scope", func(t *testing.T) {
		params := resolveRetrievalParams(model.ChatCompletionRequest{DocumentID: "doc-1"})
		if params.candidateTopK != ragSearchCandidateTopKDocument {
			t.Fatalf("expected document candidateTopK %d, got %d", ragSearchCandidateTopKDocument, params.candidateTopK)
		}
		if params.finalTopK != ragSearchTopKDocument {
			t.Fatalf("expected document finalTopK %d, got %d", ragSearchTopKDocument, params.finalTopK)
		}
		if params.perDocumentLimit != ragSearchTopKDocument {
			t.Fatalf("expected document perDocumentLimit %d, got %d", ragSearchTopKDocument, params.perDocumentLimit)
		}
	})

	t.Run("all documents scope", func(t *testing.T) {
		params := resolveRetrievalParams(model.ChatCompletionRequest{KnowledgeBaseID: "kb-1"})
		if params.candidateTopK != ragSearchCandidateTopKAllDocs {
			t.Fatalf("expected all-docs candidateTopK %d, got %d", ragSearchCandidateTopKAllDocs, params.candidateTopK)
		}
		if params.finalTopK != ragSearchTopKKnowledgeBase {
			t.Fatalf("expected all-docs finalTopK %d, got %d", ragSearchTopKKnowledgeBase, params.finalTopK)
		}
		if params.perDocumentLimit != ragMaxChunksPerDocument {
			t.Fatalf("expected all-docs perDocumentLimit %d, got %d", ragMaxChunksPerDocument, params.perDocumentLimit)
		}
	})

	t.Run("explicit topK override", func(t *testing.T) {
		params := resolveRetrievalParams(model.ChatCompletionRequest{KnowledgeBaseID: "kb-1", TopK: 8})
		if params.finalTopK != 8 || params.candidateTopK != ragSearchCandidateTopKAllDocs {
			t.Fatalf("expected finalTopK=8 with default candidateTopK, got %+v", params)
		}
		clamped := resolveRetrievalParams(model.ChatCompletionRequest{KnowledgeBaseID: "kb-1", TopK: 50})
		if clamped.finalTopK != 32 || clamped.candidateTopK != 64 {
			t.Fatalf("expected topK clamped to 32 and candidateTopK expanded to 64, got %+v", clamped)
		}
	})
}

func TestSelectWithMMRRespectsPerDocumentLimit(t *testing.T) {
	candidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-a", Text: "武汉大学 师资 规模", Index: 0}, Score: 0.98},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-a", Text: "武汉大学 教学 团队", Index: 1}, Score: 0.96},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-b", Text: "师资 结构 与 职称", Index: 0}, Score: 0.95},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-c", Text: "高层次 人才 平台", Index: 0}, Score: 0.94},
	}

	selected := selectWithMMR(candidates, 3, 1)
	if len(selected) != 3 {
		t.Fatalf("expected selected size 3, got %d", len(selected))
	}

	counter := map[string]int{}
	for _, item := range selected {
		counter[item.DocumentID]++
	}
	for docID, count := range counter {
		if count > 1 {
			t.Fatalf("expected per-document limit to be respected, doc %s selected %d times", docID, count)
		}
	}
}

func TestRerankCandidatesBoostsKeywordCoverage(t *testing.T) {
	query := "武汉大学 师资"
	candidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-redis", Text: "Redis 缓存 集群 高可用"}, Score: 0.90},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-whu", Text: "武汉大学 师资 规模 与 职称结构"}, Score: 0.89},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-misc", Text: "数据库 连接 池 参数"}, Score: 0.10},
	}

	service := &AppService{}
	ranked := service.rerankCandidates(context.Background(), candidates, query)
	if len(ranked) != 2 {
		t.Fatalf("expected 2 relevant candidates, got %d", len(ranked))
	}
	if ranked[0].DocumentID != "doc-whu" {
		t.Fatalf("expected keyword-related doc to rank first, got %s", ranked[0].DocumentID)
	}
}

func TestCosineSimilarity(t *testing.T) {
	vecA := []float32{1, 0, 0}
	vecB := []float32{1, 0, 0}
	vecC := []float32{0, 1, 0}

	if got := cosineSimilarity(vecA, vecB); math.Abs(float64(got-1)) > 1e-6 {
		t.Fatalf("expected cosine similarity 1, got %f", got)
	}
	if got := cosineSimilarity(vecA, vecC); math.Abs(float64(got)) > 1e-6 {
		t.Fatalf("expected cosine similarity 0, got %f", got)
	}
}

func TestEmbeddingRerankerOrder(t *testing.T) {
	reranker := &EmbeddingReranker{}
	reranker.embed = func(ctx context.Context, cfg model.EmbeddingModelConfig, texts []string, vectorSize int) ([][]float64, error) {
		if len(texts) == 1 {
			return [][]float64{{1, 0}}, nil
		}
		vectors := make([][]float64, 0, len(texts))
		for _, text := range texts {
			if text == "match" {
				vectors = append(vectors, []float64{1, 0})
			} else {
				vectors = append(vectors, []float64{0, 1})
			}
		}
		return vectors, nil
	}

	candidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", Text: "match", Index: 0}, Score: 0.1},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-2", Text: "other", Index: 0}, Score: 0.9},
	}
	result, err := reranker.Rerank(context.Background(), "query", candidates)
	if err != nil {
		t.Fatalf("expected rerank success, got %v", err)
	}
	if len(result) != len(candidates) {
		t.Fatalf("expected ranked size %d, got %d", len(candidates), len(result))
	}
	if result[0].DocumentID != "doc-1" {
		t.Fatalf("expected embedding-related doc to rank first, got %s", result[0].DocumentID)
	}
}

func TestIsLowConfidenceSelection(t *testing.T) {
	t.Run("low scores", func(t *testing.T) {
		chunks := []RetrievedChunk{
			{DocumentChunk: DocumentChunk{DocumentID: "doc-1", Text: "随机片段"}, Score: 0.12},
			{DocumentChunk: DocumentChunk{DocumentID: "doc-2", Text: "无关内容"}, Score: 0.10},
		}
		if !isLowConfidenceSelection("武汉大学 师资", chunks) {
			t.Fatal("expected low confidence when scores are too low")
		}
	})

	t.Run("good scores and entity coverage", func(t *testing.T) {
		chunks := []RetrievedChunk{
			{DocumentChunk: DocumentChunk{DocumentID: "doc-1", Text: "武汉大学 师资 规模 超过 3800 人"}, Score: 0.85},
			{DocumentChunk: DocumentChunk{DocumentID: "doc-2", Text: "师资 结构 包含 教授 与 青年人才"}, Score: 0.72},
		}
		if isLowConfidenceSelection("武汉大学 师资", chunks) {
			t.Fatal("expected confident selection when scores and coverage are sufficient")
		}
	})
}

func TestDeduplicateRetrievedChunks(t *testing.T) {
	chunks := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", DocumentName: "employees.csv", Text: "文件：employees.csv。字段：姓名、职称。数据行数：4。"}, Score: 0.99},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", DocumentName: "employees.csv", Text: "文件：employees.csv。字段：姓名、职称。数据行数：4。"}, Score: 0.95},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", DocumentName: "employees.csv", Text: "第2行：姓名：张三。职称：高级职称。"}, Score: 0.94},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-2", DocumentName: "other.csv", Text: "文件：other.csv。字段：姓名。数据行数：1。"}, Score: 0.90},
	}

	filtered := deduplicateRetrievedChunks(chunks)
	if len(filtered) != 3 {
		t.Fatalf("expected 3 unique chunks, got %d", len(filtered))
	}
	if filtered[0].Text != chunks[0].Text {
		t.Fatalf("expected first chunk to be preserved, got %q", filtered[0].Text)
	}
}

func TestBuildChunkTextDeduplicatesRepeatedChunks(t *testing.T) {
	chunks := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", DocumentName: "employees.csv", Text: "文件：employees.csv。字段：姓名、职称。数据行数：4。", Index: 0}, Score: 0.99},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", DocumentName: "employees.csv", Text: "文件：employees.csv。字段：姓名、职称。数据行数：4。", Index: 1}, Score: 0.95},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-1", DocumentName: "employees.csv", Text: "第2行：姓名：张三。职称：高级职称。", Index: 2}, Score: 0.94},
	}

	text := buildChunkText(chunks)
	if strings.Count(text, "字段：姓名、职称。数据行数：4。") != 1 {
		t.Fatalf("expected repeated summary to appear once, got %q", text)
	}
	if !strings.Contains(text, "第2行：姓名：张三。职称：高级职称。") {
		t.Fatalf("expected row detail to be preserved, got %q", text)
	}
}

func TestSelectWithRetrievalPolicyEnforcesWikiQuotaAndLineageDedup(t *testing.T) {
	candidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-52", Kind: "source", Text: "对外员工查询接口 鉴权与 app_id 设计正文第一段", Index: 0}, Score: 0.90},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-174", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-52"}}, Text: "对外员工查询接口鉴权与查询契约 Wiki 总结", Index: 0}, Score: 0.88},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-94", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-52"}}, Text: "对外员工查询接口总览与范围 Wiki 页面", Index: 0}, Score: 0.86},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-95", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-52"}}, Text: "对外员工查询接口数据来源与生命周期 Wiki 页面", Index: 0}, Score: 0.85},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-52", Kind: "source", Text: "对外员工查询接口 参数校验与错误码第二段", Index: 1}, Score: 0.84},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-200", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-88"}}, Text: "组织架构与岗位挂载 现行生效规则", Index: 0}, Score: 0.82},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-300", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-99"}}, Text: "试岗与转正审批 现行生效规则", Index: 0}, Score: 0.80},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-55", Kind: "source", Text: "对外员工查询接口 交付总结与发布步骤", Index: 0}, Score: 0.78},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-88", Kind: "source", Text: "组织架构迁移 劳动关系公司限制", Index: 0}, Score: 0.76},
	}

	selected := selectWithRetrievalPolicy(candidates, 6, 2, RetrievalScopeAuto, false)
	if len(selected) != 5 {
		t.Fatalf("expected 5 selected chunks after wiki cap & lineage dedup, got %d: %+v", len(selected), selected)
	}
	wikiCount := 0
	doc52LineageCount := 0
	doc52WikiCount := 0
	hasDoc55 := false
	hasDoc88 := false
	for _, item := range selected {
		if item.Kind == "wiki" {
			wikiCount++
		}
		for _, key := range chunkLineageKeys(item) {
			if key == "doc-52" {
				doc52LineageCount++
				if item.Kind == "wiki" {
					doc52WikiCount++
				}
			}
		}
		if item.DocumentID == "doc-55" {
			hasDoc55 = true
		}
		if item.DocumentID == "doc-88" {
			hasDoc88 = true
		}
	}
	if wikiCount != 2 {
		t.Fatalf("expected wiki quota cap of 2 in auto mode, got %d", wikiCount)
	}
	if doc52WikiCount != 1 {
		t.Fatalf("expected only 1 wiki page covering doc-52, got %d", doc52WikiCount)
	}
	if doc52LineageCount != 2 {
		t.Fatalf("expected doc-52 source+wiki lineage total capped at 2, got %d", doc52LineageCount)
	}
	if !hasDoc55 || !hasDoc88 {
		t.Fatalf("expected distinct source documents doc-55 and doc-88 to surface, got %+v", selected)
	}

	// scope=wiki 不受 auto 的 2 条配额限制，便于查询全部相关知识页。
	wikiOnly := filterChunksByRetrievalScope(candidates, RetrievalScopeWiki)
	wikiSelected := selectWithRetrievalPolicy(wikiOnly, 5, 2, RetrievalScopeWiki, false)
	if len(wikiSelected) != 5 {
		t.Fatalf("expected 5 wiki pages in explicit wiki scope, got %d", len(wikiSelected))
	}

	// 低相关 Wiki（低于 topSourceScore * 0.65）不应被强行塞入 auto 结果，
	// 而高相关且与原文几乎逐字重合的 Wiki 在两阶段选择下不应被 MMR 饿死。
	guardedCandidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "doc-55", Kind: "source", Text: "开放目录查询接口 client_id 鉴权 开放分组 完整规范段落", Index: 0}, Score: 0.90},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-55", Kind: "source", Text: "开放目录查询接口 client_id 鉴权 开放分组 实施说明段落", Index: 1}, Score: 0.86},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-174", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-55"}}, Text: "开放目录查询接口 client_id 鉴权 开放分组 完整规范段落", Index: 0}, Score: 0.83},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-irrelevant", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-999"}}, Text: "完全无关的食堂报销制度说明", Index: 0}, Score: 0.40},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-70", Kind: "source", Text: "开放目录查询接口新增编号字段 2026-11-06 变更说明", Index: 0}, Score: 0.75},
	}
	guardedSelected := selectWithRetrievalPolicy(guardedCandidates, 4, 2, RetrievalScopeAuto, false)
	hasWiki174 := false
	hasIrrelevant := false
	doc55SourceCount := 0
	for _, item := range guardedSelected {
		if item.DocumentID == "wiki-174" {
			hasWiki174 = true
		}
		if item.DocumentID == "wiki-irrelevant" {
			hasIrrelevant = true
		}
		if item.DocumentID == "doc-55" && item.Kind == "source" {
			doc55SourceCount++
		}
	}
	if !hasWiki174 {
		t.Fatalf("expected high-relevance verbatim wiki-174 to survive in two-phase auto selection, got %+v", guardedSelected)
	}
	if hasIrrelevant {
		t.Fatalf("expected low-score irrelevant wiki (< 0.65 * topSourceScore) to be excluded, got %+v", guardedSelected)
	}
	if doc55SourceCount != 1 {
		t.Fatalf("expected doc-55 source chunks capped at 1 when wiki-174 already consumes 1 lineage slot, got %d", doc55SourceCount)
	}
}

func TestNormalizeRetrievalScopeAndExtractDocumentDate(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"", RetrievalScopeAuto, true},
		{"auto", RetrievalScopeAuto, true},
		{"SOURCE", RetrievalScopeSource, true},
		{"wiki", RetrievalScopeWiki, true},
		{"FACT", RetrievalScopeFact, true},
		{"invalid", "", false},
	} {
		got, err := NormalizeRetrievalScope(tc.in)
		if tc.ok && (err != nil || got != tc.want) {
			t.Fatalf("NormalizeRetrievalScope(%q) = (%q, %v), want (%q, nil)", tc.in, got, err, tc.want)
		}
		if !tc.ok && err == nil {
			t.Fatalf("NormalizeRetrievalScope(%q) expected error", tc.in)
		}
	}

	if got := extractDocumentDate("20261125-api-调用方开放分组-summary.md", "2026-12-08T01:00:00Z"); got != "2026-11-25" {
		t.Fatalf("compact filename date mismatch: %q", got)
	}
	if got := extractDocumentDate("开放目录查询接口（2026-09-22）", "2026-12-08T01:00:00Z"); got != "2026-09-22" {
		t.Fatalf("iso title date mismatch: %q", got)
	}
	if got := extractDocumentDate("readme.md", "2026-11-06T16:11:38Z"); got != "2026-11-06" {
		t.Fatalf("fallback uploadedAt date mismatch: %q", got)
	}

	if !strings.Contains(wikiRules, "现行生效结论") || !strings.Contains(wikiRules, "历史变更与已失效口径") || !strings.Contains(wikiRules, "正文轻引用") {
		t.Fatalf("expected wiki_rules.md v3 to define current/history sections and concise citation policy")
	}

	if got := classifyWikiSourceRole("20261106-api-编号规范-002-施工文档.md"); got != "process" {
		t.Fatalf("expected 002-施工文档 to be process, got %q", got)
	}
	if got := classifyWikiSourceRole("20261106-api-编号规范-003-测试文档.md"); got != "process" {
		t.Fatalf("expected 003-测试文档 to be process, got %q", got)
	}
	if got := classifyWikiSourceRole("20261106-api-编号规范-knowledge.md"); got != "knowledge" {
		t.Fatalf("expected knowledge doc to be knowledge, got %q", got)
	}
	if got := classifyWikiSourceRole("20261106-api-编号规范-summary.md"); got != "summary" {
		t.Fatalf("expected summary to be summary, got %q", got)
	}
	if got := classifyWikiSourceRole("20261106-api-编号规范-001-设计文档.md"); got != "design" {
		t.Fatalf("expected 001-设计文档 to be design, got %q", got)
	}
	if got := classifyWikiSourceRole("退款规则.md"); got != "reference" {
		t.Fatalf("expected normal doc to be reference, got %q", got)
	}
	if !shouldSkipAutoWikiSource(model.Document{ID: "doc-68", Name: "20261106-api-编号规范-002-施工文档.md"}) {
		t.Fatal("expected process doc to skip auto wiki compilation")
	}
	if !shouldSkipAutoWikiSource(model.Document{ID: "wiki-94", Name: "旧孤儿知识页"}) {
		t.Fatal("expected legacy orphan wiki-* doc without Wiki metadata to skip auto wiki compilation")
	}
	if shouldSkipAutoWikiSource(model.Document{ID: "doc-70", Name: "20261106-api-编号规范-summary.md"}) {
		t.Fatal("expected summary doc to remain eligible for auto wiki compilation")
	}
}

func TestThreeTierRetrievalPolicyAndQdrantFilters(t *testing.T) {
	// 1. Qdrant filter 校验：source 排除 wiki 与 fact；fact 仅匹配 fact
	srcFilter := buildQdrantFilter("", RetrievalScopeSource)
	mustNot, ok := srcFilter["must_not"].([]map[string]any)
	if !ok || len(mustNot) != 2 {
		t.Fatalf("expected source filter must_not to exclude wiki and fact, got %#v", srcFilter)
	}
	factFilter := buildQdrantFilter("", RetrievalScopeFact)
	must, ok := factFilter["must"].([]map[string]any)
	if !ok || len(must) != 1 {
		t.Fatalf("expected fact filter must document_kind=fact, got %#v", factFilter)
	}

	// 2. 三层自动配额：fact + wiki + source 协同召回，distilled 不得饿死原文且共享来源血缘
	candidates := []RetrievedChunk{
		{DocumentChunk: DocumentChunk{DocumentID: "fact-1", Kind: "fact", FactEntity: "开放平台接口", FactAttribute: "编号脱敏", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-70"}}, Text: "账号编号仅返回后 4 位脱敏值。"}, Score: 0.91},
		{DocumentChunk: DocumentChunk{DocumentID: "fact-2", Kind: "fact", FactEntity: "开放平台接口", FactAttribute: "鉴权方式", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-52"}}, Text: "接口采用 Header Token 鉴权。"}, Score: 0.87},
		{DocumentChunk: DocumentChunk{DocumentID: "fact-dup", Kind: "fact", FactEntity: "开放平台接口", FactAttribute: "编号脱敏", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-71"}}, Text: "重复属性应被实体属性去重拦截。"}, Score: 0.85},
		{DocumentChunk: DocumentChunk{DocumentID: "wiki-1", Kind: "wiki", SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-55"}}, Text: "开放平台接口常青专题页总览。"}, Score: 0.86},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-70", Kind: "source", Text: "20261106 编号脱敏详细实现与字段清单。"}, Score: 0.90},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-52", Kind: "source", Text: "20250510 鉴权头格式与错误码说明。"}, Score: 0.84},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-55", Kind: "source", Text: "20260922 开放分组字段映射表。"}, Score: 0.82},
		{DocumentChunk: DocumentChunk{DocumentID: "doc-80", Kind: "source", Text: "20261201 限流与重试策略详述。"}, Score: 0.80},
	}

	selected := selectWithRetrievalPolicy(candidates, 6, 2, RetrievalScopeAuto, false)
	if len(selected) != 6 {
		t.Fatalf("expected 6 selected chunks, got %d", len(selected))
	}
	factCount, wikiCount, sourceCount := 0, 0, 0
	for _, item := range selected {
		switch item.Kind {
		case "fact":
			factCount++
			if item.DocumentID == "fact-dup" {
				t.Fatalf("duplicate (entity, attribute) fact should not be selected alongside higher-scored fact-1")
			}
		case "wiki":
			wikiCount++
		default:
			sourceCount++
		}
	}
	if factCount != 2 || wikiCount != 1 || sourceCount < 3 {
		t.Fatalf("expected balanced 3-tier mix (fact=2, wiki=1, source>=3), got fact=%d wiki=%d source=%d", factCount, wikiCount, sourceCount)
	}
}

func TestHybridCollectCandidatesAndRerankPreservesSparseOnlyHit(t *testing.T) {
	query := "生产环境网关集群限流配置异常排查手册 ERR_9042"
	sparseText := "错误码 ERR_9042 表示下游证书握手超时。"
	if kw := keywordCoverage(query, sparseText); kw >= 0.2 {
		t.Fatalf("test setup requires keywordCoverage < 0.2, got %f", kw)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeQdrantNamedCollectionInfo(t, w, 3, "Cosine", true)
			return
		}
		var body qdrantQueryRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode query request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if body.Using == qdrantSparseVectorName {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"points": []map[string]any{{
						"id":    "chunk-sparse",
						"score": 9.4,
						"payload": map[string]any{
							"chunk_id":          "chunk-sparse",
							"document_id":       "doc-sparse",
							"document_name":     "errors.md",
							"knowledge_base_id": "kb-1",
							"text":              sparseText,
						},
					}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"points": []map[string]any{{
					"id":    "chunk-dense",
					"score": 0.72,
					"payload": map[string]any{
						"chunk_id":          "chunk-dense",
						"document_id":       "doc-dense",
						"document_name":     "gateway.md",
						"knowledge_base_id": "kb-1",
						"text":              "生产环境网关集群限流配置说明文档。",
					},
				}},
			},
		})
	}))
	t.Cleanup(server.Close)

	cfg := model.ServerConfig{
		QdrantURL:        server.URL,
		QdrantVectorSize: 3,
		QdrantDistance:   "Cosine",
	}
	service := NewAppService(NewQdrantService(cfg), nil, nil, cfg)
	defer service.Close()

	candidates, err := service.collectCandidates(
		[]string{"kb-1"},
		model.ChatCompletionRequest{KnowledgeBaseID: "kb-1"},
		[]float64{1, 0, 0},
		5,
		true,
		query,
	)
	if err != nil {
		t.Fatalf("collectCandidates hybrid: %v", err)
	}

	var sparseCandidate *RetrievedChunk
	for i := range candidates {
		if candidates[i].ID == "chunk-sparse" {
			sparseCandidate = &candidates[i]
			break
		}
	}
	if sparseCandidate == nil {
		t.Fatalf("expected sparse-only candidate to be collected, got %+v", candidates)
	}
	if sparseCandidate.Score <= 0 {
		t.Fatalf("expected non-zero calibrated hybrid score for sparse-only hit, got %f", sparseCandidate.Score)
	}
	if !sparseCandidate.HasSparseSupport() || sparseCandidate.RetrievalChannel != qdrantSparseVectorName {
		t.Fatalf("expected sparse channel metadata on RetrievedChunk, got %+v", *sparseCandidate)
	}
	if sparseCandidate.DenseScore != 0 || sparseCandidate.RRFScore <= 0 {
		t.Fatalf("expected DenseScore=0 and RRFScore>0, got %+v", *sparseCandidate)
	}

	ranked := service.rerankCandidates(context.Background(), candidates, query)
	foundSparse := false
	for _, item := range ranked {
		if item.ID == "chunk-sparse" {
			foundSparse = true
			if item.Score <= lowConfidenceTopScoreThreshold {
				t.Fatalf("expected surviving sparse-only hit to retain calibrated score > %f, got %f", lowConfidenceTopScoreThreshold, item.Score)
			}
		}
	}
	if !foundSparse {
		t.Fatalf("expected sparse-only hit to survive rerankCandidates despite low keywordCoverage, got %+v", ranked)
	}
}

func TestHybridDualChannelOutranksEquivalentDenseOnlyHit(t *testing.T) {
	query := "开放平台鉴权"
	sharedText := "开放平台鉴权规范与签名校验流程说明。"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeQdrantNamedCollectionInfo(t, w, 3, "Cosine", true)
			return
		}
		var body qdrantQueryRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode query request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		if body.Using == qdrantSparseVectorName {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"points": []map[string]any{{
						"id":    "chunk-both",
						"score": 8.0,
						"payload": map[string]any{
							"chunk_id":          "chunk-both",
							"document_id":       "doc-both",
							"document_name":     "both.md",
							"knowledge_base_id": "kb-1",
							"text":              sharedText,
						},
					}},
				},
			})
			return
		}
		// 两个候选在稠密路具有相同余弦分数，且 dense-only 排在前面。
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"points": []map[string]any{
					{
						"id":    "chunk-dense-only",
						"score": 0.78,
						"payload": map[string]any{
							"chunk_id":          "chunk-dense-only",
							"document_id":       "doc-dense",
							"document_name":     "dense.md",
							"knowledge_base_id": "kb-1",
							"text":              sharedText,
						},
					},
					{
						"id":    "chunk-both",
						"score": 0.78,
						"payload": map[string]any{
							"chunk_id":          "chunk-both",
							"document_id":       "doc-both",
							"document_name":     "both.md",
							"knowledge_base_id": "kb-1",
							"text":              sharedText,
						},
					},
				},
			},
		})
	}))
	t.Cleanup(server.Close)

	cfg := model.ServerConfig{
		QdrantURL:        server.URL,
		QdrantVectorSize: 3,
		QdrantDistance:   "Cosine",
	}
	service := NewAppService(NewQdrantService(cfg), nil, nil, cfg)
	defer service.Close()

	candidates, err := service.collectCandidates(
		[]string{"kb-1"},
		model.ChatCompletionRequest{KnowledgeBaseID: "kb-1"},
		[]float64{1, 0, 0},
		5,
		true,
		query,
	)
	if err != nil {
		t.Fatalf("collectCandidates hybrid: %v", err)
	}
	ranked := service.rerankCandidates(context.Background(), candidates, query)
	if len(ranked) != 2 {
		t.Fatalf("expected 2 ranked candidates, got %d", len(ranked))
	}
	if ranked[0].ID != "chunk-both" {
		t.Fatalf("expected dual-channel chunk to outrank dense-only chunk, got %+v", ranked)
	}
	if ranked[0].Score <= ranked[1].Score {
		t.Fatalf("expected dual-channel score (%f) > dense-only score (%f)", ranked[0].Score, ranked[1].Score)
	}
}

func TestDenseOnlyModePreservesLowConfidenceFiltering(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeQdrantNamedCollectionInfo(t, w, 3, "Cosine", true)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{
				"points": []map[string]any{{
					"id":    "chunk-low",
					"score": 0.12,
					"payload": map[string]any{
						"chunk_id":          "chunk-low",
						"document_id":       "doc-low",
						"document_name":     "unrelated.md",
						"knowledge_base_id": "kb-1",
						"text":              "完全无关的会议纪要记录内容。",
					},
				}},
			},
		})
	}))
	t.Cleanup(server.Close)

	cfg := model.ServerConfig{
		QdrantURL:        server.URL,
		QdrantVectorSize: 3,
		QdrantDistance:   "Cosine",
	}
	service := NewAppService(NewQdrantService(cfg), nil, nil, cfg)
	defer service.Close()

	candidates, err := service.collectCandidates(
		[]string{"kb-1"},
		model.ChatCompletionRequest{KnowledgeBaseID: "kb-1"},
		[]float64{1, 0, 0},
		5,
		false,
		"数据库连接池参数",
	)
	if err != nil {
		t.Fatalf("collectCandidates dense-only: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("expected 1 dense-only candidate before rerank, got %d", len(candidates))
	}
	ranked := service.rerankCandidates(context.Background(), candidates, "数据库连接池参数")
	if len(ranked) != 0 {
		t.Fatalf("expected low-confidence dense-only hit to be dropped, got %+v", ranked)
	}
}
