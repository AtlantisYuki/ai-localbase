package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

func TestRagServiceChunkText(t *testing.T) {
	rag := NewRagService()
	input := strings.Repeat("知识库检索能力验证。", 120)

	chunks := rag.ChunkText(input)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}

	for index, chunk := range chunks {
		if strings.TrimSpace(chunk) == "" {
			t.Fatalf("chunk %d should not be empty", index)
		}
	}
}

func TestRagServiceBuildDocumentChunks(t *testing.T) {
	rag := NewRagService()
	document := model.Document{
		ID:              "doc-1",
		KnowledgeBaseID: "kb-1",
		Name:            "demo.md",
	}

	chunks := rag.BuildDocumentChunks(document, strings.Repeat("RAG 文档切分测试。", 100))
	if len(chunks) == 0 {
		t.Fatal("expected non-empty document chunks")
	}

	first := chunks[0]
	if first.DocumentID != document.ID {
		t.Fatalf("expected document id %s, got %s", document.ID, first.DocumentID)
	}
	if first.KnowledgeBaseID != document.KnowledgeBaseID {
		t.Fatalf("expected knowledge base id %s, got %s", document.KnowledgeBaseID, first.KnowledgeBaseID)
	}
}

func TestRagServiceEmbedTextsReturnsModelFailure(t *testing.T) {
	rag := NewRagService()
	cfg := model.EmbeddingModelConfig{Provider: "ollama", BaseURL: "http://127.0.0.1:0", Model: "fixture"}
	vectors, err := rag.EmbedTexts(t.Context(), cfg, []string{"redis 缓存", "qdrant 检索"}, 8)
	if err == nil || vectors != nil || !strings.Contains(err.Error(), "生成向量失败") {
		t.Fatalf("model failure must not produce substitute vectors: %v %v", vectors, err)
	}
}

func TestRagServiceEmbedTextsRejectsUnexpectedDimension(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse{
			Data: []struct {
				Embedding []float64 `json:"embedding"`
				Index     int       `json:"index"`
			}{
				{Index: 0, Embedding: []float64{0.1, 0.2, 0.3}},
			},
		})
	}))
	t.Cleanup(server.Close)

	rag := NewRagService()
	_, err := rag.EmbedTexts(t.Context(), model.EmbeddingModelConfig{
		Provider: "openai-compatible",
		BaseURL:  server.URL,
		Model:    "dimension-test-model",
	}, []string{"维度必须严格匹配"}, 4)
	if err == nil {
		t.Fatal("expected dimension mismatch error")
	}
	if !strings.Contains(err.Error(), "embedding dimension mismatch") {
		t.Fatalf("expected dimension mismatch error, got %v", err)
	}
}

func TestRagServiceBuildContext(t *testing.T) {
	rag := NewRagService()
	contextText, sources := rag.BuildContext([]RetrievedChunk{
		{
			DocumentChunk: DocumentChunk{
				ID:              "chunk-1",
				KnowledgeBaseID: "kb-1",
				DocumentID:      "doc-1",
				DocumentName:    "demo.md",
				Text:            "这是一个用于回答问题的片段。",
				Index:           0,
			},
			Score: 0.92,
		},
	})

	if !strings.Contains(contextText, "demo.md") {
		t.Fatalf("expected context to contain document name, got %s", contextText)
	}
	if len(sources) != 1 {
		t.Fatalf("expected 1 source, got %d", len(sources))
	}
	if sources[0]["chunkId"] != "chunk-1" {
		t.Fatalf("expected chunkId chunk-1, got %s", sources[0]["chunkId"])
	}
}

func TestRagServiceBuildContextPopulatesWikiAndFactSourceRefFields(t *testing.T) {
	rag := NewRagService()
	chunks := []RetrievedChunk{
		{
			DocumentChunk: DocumentChunk{
				ID:              "doc-chunk-1",
				KnowledgeBaseID: "kb-1",
				DocumentID:      "doc-policy",
				DocumentName:    "退款政策.md",
				Text:            "普通文档片段。",
				Index:           0,
			},
			Score: 0.65,
		},
		{
			DocumentChunk: DocumentChunk{
				ID:              "wiki-chunk-1",
				KnowledgeBaseID: "kb-1",
				DocumentID:      "wiki-page-1",
				DocumentName:    "退款说明",
				Kind:            "wiki",
				WikiRevision:    3,
				Text:            "知识页摘要内容。",
				SourceRefs: []model.WikiSourceRef{
					{
						DocumentID: "doc-policy",
						Checksum:   "chk-policy-1",
						Anchor:     "sec-1",
						Quote:      "标准退款周期为 7 个工作日。",
					},
					{
						DocumentID: "doc-unretrieved",
						Checksum:   "chk-other-1",
						Anchor:     "sec-2",
						Quote:      "加急退款需财务审批。",
					},
				},
			},
			Score: 0.875,
		},
		{
			DocumentChunk: DocumentChunk{
				ID:              "fact-chunk-1",
				KnowledgeBaseID: "kb-1",
				DocumentID:      "fact-1",
				DocumentName:    "SLA 事实",
				Kind:            "fact",
				Text:            "服务等级协议摘要。",
				SourceRefs: []model.WikiSourceRef{
					{
						DocumentID: "doc-sla",
						Checksum:   "chk-sla-1",
						Anchor:     "p-3",
						Quote:      "核心接口可用性目标为 99.95%。",
					},
				},
			},
			Score: 0.72,
		},
	}

	_, sources := rag.BuildContext(chunks)
	_, sourcesAgain := rag.BuildContext(chunks)

	var sourceRefs []map[string]string
	for _, src := range sources {
		if src["kind"] == "source" {
			sourceRefs = append(sourceRefs, src)
		}
	}
	if len(sourceRefs) != 3 {
		t.Fatalf("expected 3 primary-source entries, got %d (%+v)", len(sourceRefs), sources)
	}

	// First wiki SourceRef resolves documentName from sibling chunk.
	if sourceRefs[0]["documentName"] != "退款政策.md" {
		t.Fatalf("expected resolved documentName 退款政策.md, got %q", sourceRefs[0]["documentName"])
	}
	if sourceRefs[0]["snippet"] != "标准退款周期为 7 个工作日。" {
		t.Fatalf("expected snippet from ref.Quote, got %q", sourceRefs[0]["snippet"])
	}
	if sourceRefs[0]["score"] != "0.8750" {
		t.Fatalf("expected parent wiki score 0.8750, got %q", sourceRefs[0]["score"])
	}
	if sourceRefs[0]["chunkId"] == "" || sourceRefs[0]["chunkId"] == "wiki-chunk-1" || sourceRefs[0]["chunkId"] == "doc-chunk-1" {
		t.Fatalf("expected non-empty non-colliding chunkId, got %q", sourceRefs[0]["chunkId"])
	}

	// Second wiki SourceRef falls back to ref.DocumentID when documentName is unavailable.
	if sourceRefs[1]["documentName"] != "doc-unretrieved" {
		t.Fatalf("expected fallback documentName doc-unretrieved, got %q", sourceRefs[1]["documentName"])
	}
	if sourceRefs[1]["chunkId"] == sourceRefs[0]["chunkId"] {
		t.Fatalf("expected distinct chunkIds for distinct SourceRefs, both got %q", sourceRefs[0]["chunkId"])
	}

	// Fact SourceRef populates all required citation keys and inherits fact score.
	if sourceRefs[2]["factId"] != "fact-1" || sourceRefs[2]["score"] != "0.7200" || sourceRefs[2]["snippet"] != "核心接口可用性目标为 99.95%。" {
		t.Fatalf("unexpected fact SourceRef fields: %+v", sourceRefs[2])
	}
	if sourceRefs[2]["documentName"] != "doc-sla" {
		t.Fatalf("expected fallback documentName doc-sla, got %q", sourceRefs[2]["documentName"])
	}

	// All valid SourceRef entries must pass isCompleteCitationSource and have deterministic chunkId.
	for i, src := range sourceRefs {
		if !isCompleteCitationSource(src) {
			t.Fatalf("sourceRef %d failed isCompleteCitationSource: %+v", i, src)
		}
	}
	var againIndex int
	for _, src := range sourcesAgain {
		if src["kind"] != "source" {
			continue
		}
		if src["chunkId"] != sourceRefs[againIndex]["chunkId"] {
			t.Fatalf("chunkId not deterministic at %d: %q vs %q", againIndex, src["chunkId"], sourceRefs[againIndex]["chunkId"])
		}
		againIndex++
	}

	// Malformed SourceRef without DocumentID must still fail isCompleteCitationSource.
	_, malformedSources := rag.BuildContext([]RetrievedChunk{
		{
			DocumentChunk: DocumentChunk{
				ID:              "wiki-malformed",
				KnowledgeBaseID: "kb-1",
				DocumentID:      "wiki-page-bad",
				DocumentName:    "坏页",
				Kind:            "wiki",
				SourceRefs:      []model.WikiSourceRef{{Quote: "缺少文档ID的引文"}},
			},
			Score: 0.9,
		},
	})
	if len(malformedSources) != 2 || isCompleteCitationSource(malformedSources[1]) {
		t.Fatalf("expected malformed SourceRef to fail isCompleteCitationSource, got %+v", malformedSources)
	}
}

func TestExtractDocumentTextFromMarkdown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "demo.md")
	content := "# 标题\n\n第一段内容。\n第二段内容。\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write markdown file: %v", err)
	}

	text, err := util.ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract markdown text: %v", err)
	}

	if !strings.Contains(text, "第一段内容。") {
		t.Fatalf("expected extracted text to contain markdown content, got %q", text)
	}
}

func TestExtractContentPreviewFromMarkdown(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "preview.md")
	content := strings.Repeat("用于摘要生成的内容。", 20)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write markdown file: %v", err)
	}

	preview := util.ExtractContentPreview(path)
	if !strings.Contains(preview, "用于摘要生成的内容") {
		t.Fatalf("expected preview to contain file content, got %q", preview)
	}
	if len([]rune(preview)) > 123 {
		t.Fatalf("expected preview to be truncated to a reasonable length, got %d runes", len([]rune(preview)))
	}
}

func TestAppServiceIndexDocumentWithExtractedText(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "indexed.md")
	content := strings.Repeat("真实文本抽取后进入索引链路。", 80)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write indexed markdown file: %v", err)
	}

	service := NewAppService(nil, NewAppStateStore(""), nil, model.ServerConfig{})
	configureFixtureEmbedding(t, service)
	knowledgeBases := service.ListKnowledgeBases()
	if len(knowledgeBases) == 0 {
		t.Fatal("expected default knowledge base")
	}

	document := model.Document{
		ID:              "doc-indexed",
		KnowledgeBaseID: knowledgeBases[0].ID,
		Name:            "indexed.md",
		Path:            path,
		Status:          "processing",
	}

	indexed, err := service.IndexDocument(document)
	if err != nil {
		t.Fatalf("index document: %v", err)
	}

	if indexed.Status != "indexed" {
		t.Fatalf("expected indexed status, got %s", indexed.Status)
	}
	if !strings.Contains(indexed.ContentPreview, "真实文本抽取后进入索引链路") {
		t.Fatalf("expected content preview to come from extracted text, got %q", indexed.ContentPreview)
	}
}

func TestAppServiceIndexDocumentCreatesMarkdownArchive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "indexed-source.md")
	content := strings.Repeat("索引后应该产出 markdown 归档文件。", 80)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write indexed markdown file: %v", err)
	}

	service := NewAppService(nil, NewAppStateStore(""), nil, model.ServerConfig{})
	configureFixtureEmbedding(t, service)
	knowledgeBases := service.ListKnowledgeBases()
	if len(knowledgeBases) == 0 {
		t.Fatal("expected default knowledge base")
	}

	document := model.Document{
		ID:              "doc-indexed-archive",
		KnowledgeBaseID: knowledgeBases[0].ID,
		Name:            "indexed-source.md",
		Path:            path,
		Status:          "processing",
	}

	indexed, err := service.IndexDocument(document)
	if err != nil {
		t.Fatalf("index document: %v", err)
	}

	markdownPath := mustReadMarkdownPathFromDocument(t, indexed)
	if filepath.Ext(markdownPath) != ".md" {
		t.Fatalf("expected markdown archive path to end with .md, got %q", markdownPath)
	}

	archivedContent, err := os.ReadFile(markdownPath)
	if err != nil {
		t.Fatalf("read markdown archive file %q: %v", markdownPath, err)
	}
	if !strings.Contains(string(archivedContent), "索引后应该产出 markdown 归档文件") {
		t.Fatalf("expected markdown archive to contain indexed content, got %q", string(archivedContent))
	}
}

func TestAppServiceIndexDocumentRemovesMarkdownArchiveWhenEmbeddingFails(t *testing.T) {
	modelHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(openAIEmbeddingResponse{
			Data: []struct {
				Embedding []float64 `json:"embedding"`
				Index     int       `json:"index"`
			}{
				{Index: 0, Embedding: []float64{0.1, 0.2}},
			},
		})
	}))
	t.Cleanup(modelHTTP.Close)

	dir := t.TempDir()
	uploadDir := filepath.Join(dir, "uploads")
	path := filepath.Join(uploadDir, "source.md")
	content := strings.Repeat("索引失败时不应残留 markdown 归档。", 80)
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatalf("create upload dir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write source markdown file: %v", err)
	}

	service := NewAppService(nil, NewAppStateStore(""), nil, model.ServerConfig{
		UploadDir: uploadDir,
	})
	knowledgeBases := service.ListKnowledgeBases()
	if len(knowledgeBases) == 0 {
		t.Fatal("expected default knowledge base")
	}
	_, err := service.UpdateConfig(model.ConfigUpdateRequest{
		Chat: model.ChatConfig{
			Provider:            "openai-compatible",
			BaseURL:             modelHTTP.URL,
			Model:               "chat-test-model",
			Temperature:         0.2,
			ContextMessageLimit: 12,
		},
		Embedding: model.EmbeddingConfig{
			Provider: "openai-compatible",
			BaseURL:  modelHTTP.URL,
			Model:    "embedding-test-model",
		},
	})
	if err != nil {
		t.Fatalf("update config: %v", err)
	}

	document := model.Document{
		ID:              "doc-failed-archive",
		KnowledgeBaseID: knowledgeBases[0].ID,
		Name:            "source.md",
		Path:            path,
		Status:          "processing",
	}
	_, err = service.IndexDocument(document)
	if err == nil {
		t.Fatal("expected index document to fail")
	}
	markdownPath := filepath.Join(uploadDir, "md", document.KnowledgeBaseID, document.ID+".md")
	if _, statErr := os.Stat(markdownPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected markdown archive %q to be removed, got err=%v", markdownPath, statErr)
	}
}

func TestAppServiceRewriteDocumentContentRefreshesMarkdownArchive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rewrite-source.md")
	originalContent := strings.Repeat("初始内容用于写入 markdown 归档。", 80)
	if err := os.WriteFile(path, []byte(originalContent), 0o644); err != nil {
		t.Fatalf("write source markdown file: %v", err)
	}

	service := NewAppService(nil, NewAppStateStore(""), nil, model.ServerConfig{})
	configureFixtureEmbedding(t, service)
	knowledgeBases := service.ListKnowledgeBases()
	if len(knowledgeBases) == 0 {
		t.Fatal("expected default knowledge base")
	}

	document := model.Document{
		ID:              "doc-rewrite-archive",
		KnowledgeBaseID: knowledgeBases[0].ID,
		Name:            "rewrite-source.md",
		Path:            path,
		Status:          "processing",
	}

	indexed, err := service.IndexDocument(document)
	if err != nil {
		t.Fatalf("index document: %v", err)
	}
	originalMarkdownPath := mustReadMarkdownPathFromDocument(t, indexed)

	rewrittenContent := strings.Repeat("重写后的内容需要同步刷新 markdown 归档。", 80)
	updated, err := service.RewriteDocumentContent(knowledgeBases[0].ID, indexed.ID, rewrittenContent)
	if err != nil {
		t.Fatalf("rewrite document content: %v", err)
	}
	updatedMarkdownPath := mustReadMarkdownPathFromDocument(t, updated)
	if updatedMarkdownPath != originalMarkdownPath {
		t.Fatalf("expected rewrite to keep markdown archive path %q, got %q", originalMarkdownPath, updatedMarkdownPath)
	}

	archivedContent, err := os.ReadFile(updatedMarkdownPath)
	if err != nil {
		t.Fatalf("read updated markdown archive %q: %v", updatedMarkdownPath, err)
	}
	if !strings.Contains(string(archivedContent), "重写后的内容需要同步刷新 markdown 归档") {
		t.Fatalf("expected markdown archive to contain rewritten content, got %q", string(archivedContent))
	}
	if strings.Contains(string(archivedContent), "初始内容用于写入 markdown 归档") {
		t.Fatalf("expected markdown archive to drop stale content, got %q", string(archivedContent))
	}

	// 模拟旧向量已删除但新向量写入失败，必须记录可恢复的失败状态而不是继续显示已索引。
	vectorHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/points/delete") {
			_, _ = w.Write([]byte(`{"result":true,"status":"ok"}`))
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"vector store unavailable"}`))
	}))
	defer vectorHTTP.Close()
	service.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: vectorHTTP.URL, QdrantVectorSize: 8})
	if _, err := service.RewriteDocumentContent(knowledgeBases[0].ID, indexed.ID, rewrittenContent); err == nil {
		t.Fatal("expected rewrite indexing failure")
	}
	failed, err := service.GetDocument(knowledgeBases[0].ID, indexed.ID)
	if err != nil || failed.Status != "failed" || failed.ChunkCount != 0 || failed.IndexedAt != "" || failed.IndexError == "" {
		t.Fatalf("rewrite failure was not persisted: status=%s chunks=%d indexedAt=%s error=%s, load=%v", failed.Status, failed.ChunkCount, failed.IndexedAt, failed.IndexError, err)
	}
	// 上游恢复后使用保留的正文重建，失败标识必须清除。
	service.qdrant = fixtureWritableQdrant(t, 8)
	recovered, err := service.ReindexDocument(knowledgeBases[0].ID, indexed.ID)
	if err != nil || recovered.Status != "indexed" || recovered.IndexError != "" {
		t.Fatalf("recover failed rewrite: status=%s, error=%v", recovered.Status, err)
	}
}

func mustReadMarkdownPathFromDocument(t *testing.T, document model.Document) string {
	t.Helper()

	payload, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshal document for markdownPath assertion: %v", err)
	}

	var documentMap map[string]any
	if err := json.Unmarshal(payload, &documentMap); err != nil {
		t.Fatalf("decode document json payload: %v", err)
	}

	rawPath, ok := documentMap["markdownPath"]
	if !ok {
		t.Fatalf("expected indexed document to expose markdownPath for export archive contract, got %#v", documentMap)
	}

	markdownPath, ok := rawPath.(string)
	if !ok {
		t.Fatalf("expected markdownPath to be string, got %#v", rawPath)
	}
	markdownPath = strings.TrimSpace(markdownPath)
	if markdownPath == "" {
		t.Fatalf("expected markdownPath to be non-empty, got %#v", documentMap)
	}
	return markdownPath
}

func TestBuildSparseVector(t *testing.T) {
	vector := BuildSparseVector("混合 Hybrid Search 支持 iPhone14 Pro Max")
	if len(vector.Indices) == 0 {
		t.Fatal("expected sparse vector indices")
	}
	if len(vector.Indices) != len(vector.Values) {
		t.Fatalf("expected indices and values length match, got %d and %d", len(vector.Indices), len(vector.Values))
	}
	if len(vector.Indices) < 5 {
		t.Fatalf("expected more tokens, got %d", len(vector.Indices))
	}
}

func TestBuildSparseVectorCJKBigramStopwordsAndSublinearTF(t *testing.T) {
	tokens := splitSparseTokens("请问关于知识库的检索架构是什么 ERR_404")
	if !slices.Contains(tokens, "知识") || !slices.Contains(tokens, "识库") || !slices.Contains(tokens, "检索") || !slices.Contains(tokens, "架构") {
		t.Fatalf("expected CJK bigrams to be emitted, got %v", tokens)
	}
	if !slices.Contains(tokens, "err_404") {
		t.Fatalf("expected lowercased alphanumeric token err_404, got %v", tokens)
	}
	for _, forbidden := range []string{"的", "是", "请问", "关于", "什么", "库的", "的检"} {
		if slices.Contains(tokens, forbidden) {
			t.Fatalf("expected stopword or cross-stopword bigram %q to be stripped, got %v", forbidden, tokens)
		}
	}

	if empty := BuildSparseVector("的了是在和"); len(empty.Indices) != 0 {
		t.Fatalf("expected stopword-only input to produce empty sparse vector, got %+v", empty)
	}

	// 验证 bigram 权重高于单字且重复词使用次线性 TF（1 + ln(tf)）。
	vec := BuildSparseVector("架构 架构 架构 架构 检索")
	lookup := make(map[uint32]float32, len(vec.Indices))
	for i, idx := range vec.Indices {
		lookup[idx] = vec.Values[i]
	}

	hashToken := func(token string) uint32 {
		v := BuildSparseVector(token)
		// 对双字词取权重最高的 bigram 索引；对单字取唯一索引。
		bestIdx := v.Indices[0]
		bestVal := v.Values[0]
		for i, val := range v.Values {
			if val > bestVal {
				bestVal = val
				bestIdx = v.Indices[i]
			}
		}
		return bestIdx
	}

	repeatedBigram := lookup[hashToken("架构")]
	singleBigram := lookup[hashToken("检索")]
	singleChar := lookup[hashToken("检")]
	if singleBigram <= singleChar {
		t.Fatalf("expected bigram weight (%f) > single-char weight (%f)", singleBigram, singleChar)
	}
	ratio := repeatedBigram / singleBigram
	if ratio <= 1.5 || ratio >= 3.5 {
		t.Fatalf("expected sublinear TF ratio for 4x term to be around 1+ln(4)=2.386, got %f (4x=%f, 1x=%f)", ratio, repeatedBigram, singleBigram)
	}
}

func TestRRFFusion(t *testing.T) {
	dense := []SearchResult{
		{ID: "a", Score: 0.9},
		{ID: "b", Score: 0.8},
		{ID: "c", Score: 0.7},
	}
	sparse := []SearchResult{
		{ID: "b", Score: 0.95},
		{ID: "d", Score: 0.6},
		{ID: "a", Score: 0.55},
	}

	merged := rrfFusion(dense, sparse, 4)
	if len(merged) < 3 {
		t.Fatalf("expected merged results, got %d", len(merged))
	}
	if merged[0].ID != "a" && merged[0].ID != "b" {
		t.Fatalf("expected top1 to be a or b, got %s", merged[0].ID)
	}
	if merged[0].ID == "b" && merged[1].ID != "a" {
		t.Fatalf("expected a to rank near top, got %s", merged[1].ID)
	}
}

func TestMultiQueryDeduplication(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/points/search") {
			call := atomic.AddInt32(&calls, 1)
			var resp qdrantSearchResponse
			if call == 1 {
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{
					{
						ID:    "chunk-1",
						Score: 0.9,
						Payload: map[string]any{
							"chunk_id":          "chunk-1",
							"text":              "片段一",
							"document_id":       "doc-1",
							"document_name":     "Doc 1",
							"knowledge_base_id": "kb-1",
							"chunk_index":       0,
						},
					},
					{
						ID:    "chunk-2",
						Score: 0.8,
						Payload: map[string]any{
							"chunk_id":          "chunk-2",
							"text":              "片段二",
							"document_id":       "doc-2",
							"document_name":     "Doc 2",
							"knowledge_base_id": "kb-1",
							"chunk_index":       1,
						},
					},
				}
			} else {
				resp.Result = []struct {
					ID      any            `json:"id"`
					Score   float64        `json:"score"`
					Payload map[string]any `json:"payload"`
				}{
					{
						ID:    "chunk-1",
						Score: 0.95,
						Payload: map[string]any{
							"chunk_id":          "chunk-1",
							"text":              "片段一",
							"document_id":       "doc-1",
							"document_name":     "Doc 1",
							"knowledge_base_id": "kb-1",
							"chunk_index":       0,
						},
					},
					{
						ID:    "chunk-3",
						Score: 0.7,
						Payload: map[string]any{
							"chunk_id":          "chunk-3",
							"text":              "片段三",
							"document_id":       "doc-3",
							"document_name":     "Doc 3",
							"knowledge_base_id": "kb-1",
							"chunk_index":       2,
						},
					},
				}
			}
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				t.Fatalf("encode qdrant response: %v", err)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	rag := NewRagService()
	qdrant := NewQdrantService(model.ServerConfig{
		QdrantURL:        server.URL,
		QdrantVectorSize: 4,
		QdrantDistance:   "cosine",
	})
	rag.SetQdrantService(qdrant)

	results, err := rag.MultiQuerySearch(
		t.Context(),
		[]string{"  Foo", "foo", "Bar"},
		"kb-1",
		3,
		0,
		fixtureEmbeddingConfig(t, func() int { return 4 }),
	)
	if err != nil {
		t.Fatalf("multi query search: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 unique chunks, got %d", len(results))
	}
	if results[0].ID != "chunk-1" {
		t.Fatalf("expected top chunk-1, got %s", results[0].ID)
	}
	if results[0].Score != 0.95 {
		t.Fatalf("expected chunk-1 score 0.95, got %v", results[0].Score)
	}
	for _, item := range results {
		if item.Kind != "source" {
			t.Fatalf("expected missing document_kind to default to source, got %q for %s", item.Kind, item.ID)
		}
	}
}

func TestLLMQueryRewriterParsing(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/chat/completions") {
			resp := openAIChatResponse{
				ID:      "chatcmpl-test",
				Object:  "chat.completion",
				Created: 123,
				Model:   "test-model",
				Choices: []model.ChatCompletionChoice{
					{
						Index: 0,
						Message: model.ChatMessage{
							Role:    "assistant",
							Content: "- 查询一\n• 查询二\n\n* 查询三\n- 查询一",
						},
					},
				},
			}
			if err := json.NewEncoder(w).Encode(resp); err != nil {
				t.Fatalf("encode chat response: %v", err)
			}
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	llm := &LLMService{client: server.Client()}
	rewriter := NewLLMQueryRewriter(llm, 3)

	result, err := rewriter.Rewrite(t.Context(), "原始问题", []string{"上下文1", "上下文2"}, model.ChatModelConfig{
		Provider: "openai",
		BaseURL:  server.URL,
		Model:    "test-model",
	})
	if err != nil {
		t.Fatalf("rewrite query: %v", err)
	}
	if len(result.RewrittenQueries) != 4 {
		t.Fatalf("expected 4 queries, got %d", len(result.RewrittenQueries))
	}
	assertContains := func(target string) {
		for _, item := range result.RewrittenQueries {
			if item == target {
				return
			}
		}
		t.Fatalf("expected queries to contain %s", target)
	}
	assertContains("查询一")
	assertContains("查询二")
	assertContains("查询三")
	assertContains("原始问题")
}

// TestBuildDocumentChunksAddsDocumentAndSectionContext 验证分块正文不变，文档名与章节只进入向量化文本和提示词行。
func TestBuildDocumentChunksAddsDocumentAndSectionContext(t *testing.T) {
	rag := NewRagService()
	content := "# 组织架构设计\n## 岗位挂载\n" + strings.Repeat("岗位挂载在部门节点下，员工任职记录引用岗位编码。", 70) +
		"\n## 权限\n" + strings.Repeat("数据权限按门店范围过滤，超级管理员不受限制。", 70)
	document := model.Document{ID: "doc-1", KnowledgeBaseID: "kb-1", Name: "组织架构-001-设计文档.md"}

	chunks := rag.BuildDocumentChunks(document, content)
	plain := rag.ChunkText(content)
	if len(chunks) != len(plain) || len(chunks) < 4 {
		t.Fatalf("expected chunk count to match plain chunking, got %d vs %d", len(chunks), len(plain))
	}
	sections := map[string]int{}
	for index, chunk := range chunks {
		if chunk.Text != plain[index] {
			t.Fatalf("chunk %d text changed: %q", index, chunk.Text)
		}
		if chunk.ID != fmt.Sprintf("doc-1-chunk-%d", index) || chunk.Index != index {
			t.Fatalf("chunk %d identity changed: %#v", index, chunk)
		}
		sections[chunk.Section]++
		embedded := chunk.EmbeddingText()
		if embedded != "文档：组织架构-001-设计文档.md\n章节："+chunk.Section+"\n\n"+chunk.Text {
			t.Fatalf("unexpected embedding text: %q", embedded)
		}
		if line := chunk.contextLine(); line != fmt.Sprintf("[组织架构-001-设计文档.md#%d]（章节：%s）%s", index+1, chunk.Section, chunk.Text) {
			t.Fatalf("unexpected context line: %q", line)
		}
	}
	// 第一块以两级标题开头，后续块从正文中间开始，都应落在所属的二级章节下。
	if chunks[0].Section != "组织架构设计 > 岗位挂载" || chunks[len(chunks)-1].Section != "组织架构设计 > 权限" {
		t.Fatalf("unexpected first/last sections: %q / %q", chunks[0].Section, chunks[len(chunks)-1].Section)
	}
	if len(sections) != 2 || sections["组织架构设计 > 岗位挂载"] < 2 || sections["组织架构设计 > 权限"] < 1 {
		t.Fatalf("unexpected section distribution: %v", sections)
	}

	// 没有章节的片段保持原有提示词格式；没有任何位置信息时按原文向量化。
	legacy := DocumentChunk{DocumentName: "demo.md", Text: "片段。", Index: 2}
	if legacy.contextLine() != "[demo.md#3] 片段。" || legacy.EmbeddingText() != "文档：demo.md\n\n片段。" {
		t.Fatalf("unexpected legacy rendering: %q / %q", legacy.contextLine(), legacy.EmbeddingText())
	}
	if bare := (DocumentChunk{Text: "片段。"}); bare.EmbeddingText() != "片段。" {
		t.Fatalf("expected bare chunk to embed raw text, got %q", bare.EmbeddingText())
	}
	// 知识页名称与一级标题相同时不重复写文档名；仅前缀相似的不同名称不受影响。
	page := DocumentChunk{DocumentName: "岗位级别扩展", Section: "岗位级别扩展 > 兼容约束", Text: "片段。"}
	if page.EmbeddingText() != "章节：岗位级别扩展 > 兼容约束\n\n片段。" {
		t.Fatalf("expected duplicated page title to be dropped, got %q", page.EmbeddingText())
	}
	similar := DocumentChunk{DocumentName: "岗位级别", Section: "岗位级别扩展 > 兼容约束", Text: "片段。"}
	if similar.EmbeddingText() != "文档：岗位级别\n章节：岗位级别扩展 > 兼容约束\n\n片段。" {
		t.Fatalf("expected distinct document name to be kept, got %q", similar.EmbeddingText())
	}
}

// TestReindexSendsContextualTextToEmbeddingAndStoresSection 验证重建时模型收到带文档名和章节的文本，
// 而向量库中保存的正文仍是原文片段，章节单独落在载荷里，检索读回后进入提示词和引用来源。
func TestReindexSendsContextualTextToEmbeddingAndStoresSection(t *testing.T) {
	var embedded []string
	embedding := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		embedded = append(embedded, req.Input...)
		data := make([]any, 0, len(req.Input))
		for i := range req.Input {
			data = append(data, map[string]any{"index": i, "embedding": []float64{1, 0, 0}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer embedding.Close()

	type storedPoint struct {
		ID     any `json:"id"`
		Vector struct {
			Sparse struct {
				Indices []uint32 `json:"indices"`
			} `json:"sparse"`
		} `json:"vector"`
		Payload map[string]any `json:"payload"`
	}
	var stored []storedPoint
	qdrant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			// 具名稠密加稀疏的集合结构，与线上新建集合一致。
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"dense":{"size":3,"distance":"Cosine"}},"sparse_vectors":{"sparse":{}}}}}}`))
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points"):
			var req struct {
				Points []storedPoint `json:"points"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			stored = append(stored, req.Points...)
			_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
		case strings.HasSuffix(r.URL.Path, "/points/query"):
			points := make([]map[string]any, 0, len(stored))
			for _, point := range stored {
				points = append(points, map[string]any{"id": point.ID, "score": 0.9, "payload": point.Payload})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
		default:
			_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
		}
	}))
	defer qdrant.Close()

	service := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
	defer service.Close()
	service.state.Config.Embedding = model.EmbeddingConfig{Provider: "openai-compatible", BaseURL: embedding.URL, Model: "fixture"}
	service.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrant.URL, QdrantVectorSize: 3})
	knowledgeBase := service.ListKnowledgeBases()[0]
	content := "# 组织架构设计\n## 岗位挂载\n" + strings.Repeat("岗位挂载在部门节点下，员工任职记录引用岗位编码。", 40)
	path := filepath.Join(t.TempDir(), "org.md")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	service.AddDocument(knowledgeBase.ID, model.Document{ID: "doc-org", KnowledgeBaseID: knowledgeBase.ID, Name: "组织架构设计.md", Path: path, Status: "indexed"})

	indexed, err := service.ReindexDocument(knowledgeBase.ID, "doc-org")
	if err != nil {
		t.Fatalf("reindex: %v", err)
	}
	if indexed.ChunkCount < 2 || len(embedded) != indexed.ChunkCount || len(stored) != indexed.ChunkCount {
		t.Fatalf("expected one embedding and one point per chunk, chunks=%d embedded=%d stored=%d", indexed.ChunkCount, len(embedded), len(stored))
	}
	for index, input := range embedded {
		payload := stored[index].Payload
		text := fmt.Sprint(payload["text"])
		if payload["section"] != "组织架构设计 > 岗位挂载" {
			t.Fatalf("point %d: unexpected section payload %#v", index, payload["section"])
		}
		if strings.Contains(text, "文档：") || strings.Contains(text, "章节：") {
			t.Fatalf("point %d: stored text must stay raw, got %q", index, text)
		}
		if input != "文档：组织架构设计.md\n章节：组织架构设计 > 岗位挂载\n\n"+text {
			t.Fatalf("point %d: embedding input lacks context: %q", index, input)
		}
		// “架”只出现在文档名和标题里，“岗”出现在正文里；稀疏向量应同时覆盖两者。
		sparse := stored[index].Vector.Sparse.Indices
		if !slices.Contains(sparse, BuildSparseVector("架").Indices[0]) || !slices.Contains(sparse, BuildSparseVector("岗").Indices[0]) {
			t.Fatalf("point %d: sparse vector must cover heading and body terms, got %d indices", index, len(sparse))
		}
	}

	chunks, err := service.EvaluateRetrieve(model.ChatCompletionRequest{
		KnowledgeBaseID: knowledgeBase.ID,
		Messages:        []model.ChatMessage{{Role: "user", Content: "岗位挂载在哪里"}},
	})
	if err != nil || len(chunks) == 0 {
		t.Fatalf("retrieve: chunks=%d err=%v", len(chunks), err)
	}
	contextText, sources := service.rag.BuildContext(chunks)
	for index, chunk := range chunks {
		if chunk.Section != "组织架构设计 > 岗位挂载" || sources[index]["section"] != chunk.Section {
			t.Fatalf("retrieved chunk %d lost its section: %q / %q", index, chunk.Section, sources[index]["section"])
		}
		if strings.Contains(chunk.Text, "章节：") || sources[index]["quote"] != chunk.Text {
			t.Fatalf("retrieved chunk %d: quote must stay raw, got %q", index, sources[index]["quote"])
		}
		if !strings.Contains(contextText, fmt.Sprintf("[组织架构设计.md#%d]（章节：组织架构设计 > 岗位挂载）%s", chunk.Index+1, chunk.Text)) {
			t.Fatalf("context line for chunk %d lacks section: %s", index, contextText)
		}
	}
}

// TestBuildContextKeepsDistinctQuotesFromSameDocument 验证同一文档的两条引文各有标识，引用检查后都能保留。
func TestBuildContextKeepsDistinctQuotesFromSameDocument(t *testing.T) {
	_, sources := (&RagService{}).BuildContext([]RetrievedChunk{{
		DocumentChunk: DocumentChunk{
			ID: "wiki-1-chunk-0", KnowledgeBaseID: "kb-1", DocumentID: "wiki-1", DocumentName: "售后政策", Kind: "wiki", WikiRevision: 1, Text: "概览",
			SourceRefs: []model.WikiSourceRef{
				{DocumentID: "doc-1", Checksum: "sum", Quote: "退款期限为7天。"},
				{DocumentID: "doc-1", Checksum: "sum", Quote: "保修期限为365天。"},
			},
		},
		Score: 0.9,
	}})
	report := AssessCitationSupport("退款和保修期限分别是多少", "退款期限为7天。保修期限为365天。", sources, "kb-1", "")
	if len(report.SupportedSources) != 2 || report.SupportedSources[0]["chunkId"] == report.SupportedSources[1]["chunkId"] {
		t.Fatalf("expected both quotes to be kept with distinct chunkIds, got %#v", report.SupportedSources)
	}
}
