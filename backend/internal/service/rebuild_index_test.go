package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

func TestDiscoverUploadFilesIncludesArchivesWhenRequested(t *testing.T) {
	root := t.TempDir()
	writeRebuildTestFile(t, filepath.Join(root, "a.md"), "A")
	writeRebuildTestFile(t, filepath.Join(root, "skip.tmp"), "ignored")
	writeRebuildTestFile(t, filepath.Join(root, "md", "kb-1", "doc-1.md"), "archive")
	writeRebuildTestFile(t, filepath.Join(root, "wiki", "kb-1", "pages", "wiki-1", "1.md"), "知识页")
	writeRebuildTestFile(t, filepath.Join(root, "wiki", "kb-1", "sources", "doc-1", "version.md"), "来源版本")

	files, err := discoverUploadFiles(root, true)
	if err != nil {
		t.Fatalf("discover upload files: %v", err)
	}

	expected := []string{
		filepath.Join(root, "a.md"),
		filepath.Join(root, "md", "kb-1", "doc-1.md"),
	}
	assertRebuildStringSlicesEqual(t, expected, files)
}

func TestDiscoverUploadFilesCanSkipGeneratedArchives(t *testing.T) {
	root := t.TempDir()
	writeRebuildTestFile(t, filepath.Join(root, "a.md"), "A")
	writeRebuildTestFile(t, filepath.Join(root, "md", "kb-1", "doc-1.md"), "archive")
	writeRebuildTestFile(t, filepath.Join(root, "wiki", "kb-1", "pages", "wiki-1", "1.md"), "知识页")

	files, err := discoverUploadFiles(root, false)
	if err != nil {
		t.Fatalf("discover upload files: %v", err)
	}

	expected := []string{filepath.Join(root, "a.md")}
	assertRebuildStringSlicesEqual(t, expected, files)
}

func TestOriginalUploadNameDropsTimestampPrefix(t *testing.T) {
	got := originalUploadName(filepath.Join("data", "uploads", "1776757219680994827_restore.md"))
	if got != "restore.md" {
		t.Fatalf("expected original upload name restore.md, got %q", got)
	}
}

func TestOriginalUploadNameDropsBatchDocPrefix(t *testing.T) {
	cases := []struct {
		name string
		path string
		want string
	}{
		{
			name: "timestamp prefix",
			path: filepath.Join("uploads", "kb-1", "1776757219680994827_guide.md"),
			want: "guide.md",
		},
		{
			name: "doc batch prefix",
			path: filepath.Join("uploads", "kb-1", "doc-12_report.md"),
			want: "report.md",
		},
		{
			name: "doc batch prefix with extra underscores",
			path: filepath.Join("uploads", "kb-1", "doc-3_release_notes_v2.txt"),
			want: "release_notes_v2.txt",
		},
		{
			name: "non-numeric doc prefix preserved",
			path: filepath.Join("uploads", "kb-1", "doc-abc_report.md"),
			want: "doc-abc_report.md",
		},
		{
			name: "empty doc number preserved",
			path: filepath.Join("uploads", "kb-1", "doc-_report.md"),
			want: "doc-_report.md",
		},
		{
			name: "regular underscore filename preserved",
			path: filepath.Join("uploads", "kb-1", "architecture_overview.md"),
			want: "architecture_overview.md",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := originalUploadName(tc.path); got != tc.want {
				t.Fatalf("originalUploadName(%q) = %q, want %q", tc.path, got, tc.want)
			}
		})
	}
}

func TestRebuildQdrantIndexFullMultiKBIsolationAndMetadataPreservation(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")

	// 预先在 Qdrant 中创建多个集合（含一个非本应用前缀的外部集合，验证不会被误删）。
	env.qdrantMock.seedCollection("test_kb_kb-1")
	env.qdrantMock.seedCollection("test_kb_kb-2")
	env.qdrantMock.seedCollection("external_other_collection")

	// 准备三个知识库的文件：kb-1、kb-2、以及落在根目录的历史文件（应路由到 kb-0），
	// 同时放置派生的 wiki 与 md 目录验证默认跳过。
	kb1File := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-10________.md")
	kb2File := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-2", "doc-20_api_spec.md")
	legacyRootFile := filepath.Join(env.uploadDir, "1776757219680994827_legacy.md")
	writeRebuildTestFile(t, kb1File, strings.Repeat("产品设计规范与核心架构说明。", 20))
	writeRebuildTestFile(t, kb2File, strings.Repeat("API 接口契约与错误码定义。", 20))
	writeRebuildTestFile(t, legacyRootFile, strings.Repeat("旧版根目录上传文档内容。", 20))
	writeRebuildTestFile(t, filepath.Join(env.uploadDir, "wiki", "kb-1", "pages", "wiki-1", "1.md"), "派生知识页")
	writeRebuildTestFile(t, filepath.Join(env.uploadDir, "md", "kb-1", "doc-10.md"), "派生归档")

	// 预置重建前状态：含自定义名称、描述、Wiki 设置、ExplicitRules 与中文原始文件名。
	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {
			ID:          "kb-1",
			Name:        "产品研发库",
			Description: "保存产品需求与架构设计",
			CreatedAt:   "2026-01-01T00:00:00Z",
			ExplicitRules: []model.ExplicitRule{{
				ID:        "rule-1",
				Title:     "接口兼容口径",
				Rule:      "保持向后兼容",
				Status:    "active",
				CreatedAt: "2026-01-02T00:00:00Z",
				UpdatedAt: "2026-01-02T00:00:00Z",
			}},
			Wiki: &model.WikiState{
				Enabled:        false,
				RulesVersion:   "v2",
				PendingSources: map[string]string{"doc-10": "abc"},
			},
			Documents: []model.Document{{
				ID:              "doc-10",
				KnowledgeBaseID: "kb-1",
				Name:            "中文产品说明.md",
				Path:            kb1File,
				UploadedAt:      "2026-01-03T00:00:00Z",
			}},
		},
		"kb-2": {
			ID:          "kb-2",
			Name:        "开放接口库",
			Description: "对外 API 文档",
			CreatedAt:   "2026-01-04T00:00:00Z",
			Wiki: &model.WikiState{
				Enabled:        true,
				RulesVersion:   "v3",
				PendingSources: map[string]string{},
			},
		},
	}
	env.service.state.Mu.Unlock()
	if err := env.service.saveState(); err != nil {
		t.Fatalf("save initial state: %v", err)
	}

	result, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:              true,
		DiscoverUnregistered: true,
	})
	if err != nil {
		t.Fatalf("full rebuild failed: %v", err)
	}

	// 验证备份文件已生成。
	if result.StateBackupPath == "" {
		t.Fatalf("expected non-empty stateBackupPath")
	}
	if _, err := os.Stat(result.StateBackupPath); err != nil {
		t.Fatalf("expected state backup file to exist at %s: %v", result.StateBackupPath, err)
	}

	// 验证仅删除本应用前缀集合，且为 kb-0 / kb-1 / kb-2 分别重建独立集合。
	assertRebuildStringSlicesEqual(t, []string{"test_kb_kb-1", "test_kb_kb-2"}, result.DeletedCollections)
	if !env.qdrantMock.hasCollection("external_other_collection") {
		t.Fatalf("expected unrelated external collection to remain intact")
	}
	for _, col := range []string{"test_kb_kb-0", "test_kb_kb-1", "test_kb_kb-2"} {
		if !env.qdrantMock.hasCollection(col) {
			t.Fatalf("expected rebuilt collection %s to exist", col)
		}
	}

	// 验证返回结果包含所有重建的知识库，且总文档数为 3。
	if result.IndexedDocuments != 3 {
		t.Fatalf("expected 3 indexed documents across all KBs, got %d", result.IndexedDocuments)
	}
	if len(result.KnowledgeBases) != 3 {
		t.Fatalf("expected 3 rebuilt knowledge bases, got %d: %#v", len(result.KnowledgeBases), result.KnowledgeBases)
	}

	// 验证状态中的每个知识库均完整保留名称、描述、Wiki 设置和 ExplicitRules。
	env.service.state.Mu.RLock()
	kbs := cloneKnowledgeBases(env.service.state.KnowledgeBases)
	env.service.state.Mu.RUnlock()

	if len(kbs) != 3 {
		t.Fatalf("expected 3 knowledge bases in state, got %d", len(kbs))
	}
	kb1 := kbs["kb-1"]
	if kb1.Name != "产品研发库" || kb1.Description != "保存产品需求与架构设计" {
		t.Fatalf("expected kb-1 name/description preserved, got name=%q desc=%q", kb1.Name, kb1.Description)
	}
	if len(kb1.ExplicitRules) != 1 || kb1.ExplicitRules[0].ID != "rule-1" {
		t.Fatalf("expected kb-1 explicit rules preserved, got %#v", kb1.ExplicitRules)
	}
	if kb1.Wiki == nil || kb1.Wiki.Enabled || kb1.Wiki.RulesVersion != "v2" {
		t.Fatalf("expected kb-1 wiki settings preserved, got %#v", kb1.Wiki)
	}
	if len(kb1.Documents) != 1 {
		t.Fatalf("expected 1 document in kb-1, got %d", len(kb1.Documents))
	}
	if kb1.Documents[0].Name != "中文产品说明.md" {
		t.Fatalf("expected non-ASCII document name restored from pre-rebuild state, got %q", kb1.Documents[0].Name)
	}

	kb2 := kbs["kb-2"]
	if kb2.Name != "开放接口库" || kb2.Description != "对外 API 文档" {
		t.Fatalf("expected kb-2 name/description preserved, got name=%q desc=%q", kb2.Name, kb2.Description)
	}
	if kb2.Wiki == nil || !kb2.Wiki.Enabled || kb2.Wiki.RulesVersion != "v3" {
		t.Fatalf("expected kb-2 wiki settings preserved, got %#v", kb2.Wiki)
	}
	if len(kb2.Documents) != 1 {
		t.Fatalf("expected 1 document in kb-2, got %d", len(kb2.Documents))
	}
	if kb2.Documents[0].Name != "api_spec.md" {
		t.Fatalf("expected batch prefix doc-20_ stripped to api_spec.md, got %q", kb2.Documents[0].Name)
	}

	kb0 := kbs["kb-0"]
	if len(kb0.Documents) != 1 || kb0.Documents[0].Name != "legacy.md" {
		t.Fatalf("expected legacy root file routed to kb-0 as legacy.md, got %#v", kb0.Documents)
	}
}

func TestRebuildQdrantIndexSingleKBScopedLeavesOthersUntouched(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")

	env.qdrantMock.seedCollection("test_kb_kb-1")
	env.qdrantMock.seedCollection("test_kb_kb-2")
	env.qdrantMock.seedPoint("test_kb_kb-2", mockQdrantPoint{
		ID:      "sentinel-kb2",
		Vector:  map[string]any{qdrantDenseVectorName: []float64{0.5, 0.5, 0.5, 0.5}},
		Payload: map[string]any{"document_id": "doc-keep", "index_generation": "gen-keep"},
	})

	kb1File := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-5_target.md")
	kb2File := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-2", "doc-6_other.md")
	writeRebuildTestFile(t, kb1File, strings.Repeat("目标知识库需要重建的正文内容。", 15))
	writeRebuildTestFile(t, kb2File, strings.Repeat("其他知识库不应受本次重建影响。", 15))

	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {
			ID:          "kb-1",
			Name:        "损坏的知识库",
			Description: "只重建这个库",
			CreatedAt:   "2026-01-01T00:00:00Z",
		},
		"kb-2": {
			ID:          "kb-2",
			Name:        "健康的知识库",
			Description: "保持不变",
			CreatedAt:   "2026-01-02T00:00:00Z",
			Documents: []model.Document{{
				ID:              "doc-keep",
				KnowledgeBaseID: "kb-2",
				Name:            "保留文档.md",
				Path:            kb2File,
				Status:          "indexed",
				IndexGeneration: "gen-keep",
				ChunkCount:      1,
			}},
		},
	}
	env.service.state.Mu.Unlock()

	result, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:              true,
		KnowledgeBaseID:      "kb-1",
		DiscoverUnregistered: true,
	})
	if err != nil {
		t.Fatalf("scoped rebuild failed: %v", err)
	}

	// 验证仅删除了 kb-1 的集合，kb-2 的集合和向量完好无损。
	assertRebuildStringSlicesEqual(t, []string{"test_kb_kb-1"}, result.DeletedCollections)
	if !env.qdrantMock.hasCollection("test_kb_kb-2") {
		t.Fatalf("expected kb-2 collection to remain untouched")
	}
	if count := env.qdrantMock.pointCount("test_kb_kb-2", "doc-keep", "gen-keep"); count != 1 {
		t.Fatalf("expected kb-2 sentinel point to remain intact, got count=%d", count)
	}

	// 验证返回结果仅报告 kb-1。
	if result.KnowledgeBase.ID != "kb-1" || result.KnowledgeBase.Name != "损坏的知识库" {
		t.Fatalf("unexpected result.KnowledgeBase: %#v", result.KnowledgeBase)
	}
	if len(result.KnowledgeBases) != 1 || result.KnowledgeBases[0].ID != "kb-1" {
		t.Fatalf("expected 1 rebuilt KB in result.KnowledgeBases, got %#v", result.KnowledgeBases)
	}
	if result.IndexedDocuments != 1 || len(result.KnowledgeBase.Documents) != 1 {
		t.Fatalf("expected 1 indexed document for kb-1, got %d", result.IndexedDocuments)
	}
	if result.KnowledgeBase.Documents[0].Name != "target.md" {
		t.Fatalf("expected doc-5_ stripped to target.md, got %q", result.KnowledgeBase.Documents[0].Name)
	}

	// 验证 s.state.KnowledgeBases 中 kb-2 仍保持原样。
	env.service.state.Mu.RLock()
	kb2After := env.service.state.KnowledgeBases["kb-2"]
	env.service.state.Mu.RUnlock()
	if kb2After.Name != "健康的知识库" || len(kb2After.Documents) != 1 || kb2After.Documents[0].ID != "doc-keep" || kb2After.Documents[0].IndexGeneration != "gen-keep" {
		t.Fatalf("expected kb-2 in state to remain unchanged, got %#v", kb2After)
	}
}

func TestRebuildDocumentMetadataDuplicateRejectionAndVectorHealth(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")

	docText := strings.Repeat("这是用于验证重建后校验和、去重检测与向量健康检查的测试正文。", 20)
	kb1File := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-7_health_check.md")
	writeRebuildTestFile(t, kb1File, docText)

	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {
			ID:        "kb-1",
			Name:      "健康检查测试库",
			CreatedAt: "2026-01-01T00:00:00Z",
		},
	}
	env.service.state.Mu.Unlock()

	result, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:              true,
		KnowledgeBaseID:      "kb-1",
		DiscoverUnregistered: true,
	})
	if err != nil {
		t.Fatalf("rebuild failed: %v", err)
	}
	if len(result.KnowledgeBase.Documents) != 1 {
		t.Fatalf("expected 1 rebuilt document, got %d", len(result.KnowledgeBase.Documents))
	}

	rebuiltDoc := result.KnowledgeBase.Documents[0]
	expectedChecksum := hashDocumentContent(docText)
	if rebuiltDoc.ContentChecksum != expectedChecksum {
		t.Fatalf("expected ContentChecksum %q, got %q", expectedChecksum, rebuiltDoc.ContentChecksum)
	}
	if rebuiltDoc.ChunkCount <= 0 {
		t.Fatalf("expected positive ChunkCount, got %d", rebuiltDoc.ChunkCount)
	}
	if rebuiltDoc.IndexGeneration == "" {
		t.Fatalf("expected non-empty IndexGeneration")
	}
	if _, err := time.Parse(time.RFC3339, rebuiltDoc.IndexedAt); err != nil {
		t.Fatalf("expected RFC3339 IndexedAt, got %q: %v", rebuiltDoc.IndexedAt, err)
	}

	// 验证 findDuplicateDocument 与 IndexDocument 能正确拒绝重复文本。
	dupDoc, found := env.service.findDuplicateDocument("kb-1", expectedChecksum, "doc-new")
	if !found || dupDoc.ID != rebuiltDoc.ID {
		t.Fatalf("expected findDuplicateDocument to match rebuilt doc %s, got found=%v doc=%#v", rebuiltDoc.ID, found, dupDoc)
	}

	dupPath := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "1776757219999_duplicate.md")
	writeRebuildTestFile(t, dupPath, docText)
	_, indexErr := env.service.IndexDocument(model.Document{
		ID:              "doc-dup-upload",
		KnowledgeBaseID: "kb-1",
		Name:            "duplicate.md",
		Path:            dupPath,
		Status:          "processing",
		UploadedAt:      util.NowRFC3339(),
	})
	var duplicateErr *DuplicateDocumentError
	if !errors.As(indexErr, &duplicateErr) {
		t.Fatalf("expected DuplicateDocumentError on duplicate upload after rebuild, got %v", indexErr)
	}

	// 验证 InspectDocumentVectors 返回 Status: "ok" 且点数与 ChunkCount 一致。
	health := env.service.qdrant.InspectDocumentVectors(context.Background(), rebuiltDoc)
	if health.Status != "ok" || health.Source != "actual" || health.Count != rebuiltDoc.ChunkCount {
		t.Fatalf("expected healthy vectors (status=ok, source=actual, count=%d), got %+v", rebuiltDoc.ChunkCount, health)
	}
}

func TestRebuildQdrantIndexConfirmGuardDoesNotDeleteCollections(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")
	env.qdrantMock.seedCollection("test_kb_kb-1")

	_, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:         false,
		KnowledgeBaseID: "kb-1",
	})
	if !errors.Is(err, ErrRebuildConfirmationRequired) {
		t.Fatalf("expected ErrRebuildConfirmationRequired, got %v", err)
	}
	if !env.qdrantMock.hasCollection("test_kb_kb-1") {
		t.Fatalf("expected collection to remain intact when confirm=false")
	}
}

type rebuildTestEnv struct {
	service    *AppService
	uploadDir  string
	qdrantMock *mockQdrantServer
}

func newRebuildTestEnv(t *testing.T, collectionPrefix string) *rebuildTestEnv {
	t.Helper()
	const vectorSize = 4

	qdrantMock := newMockQdrantServer(t, vectorSize)
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count := 1
		if list, ok := req.Input.([]any); ok {
			count = len(list)
		}
		data := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			data = append(data, map[string]any{
				"index":     i,
				"embedding": []float64{0.5, 0.5, 0.5, 0.5},
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(embedServer.Close)

	tempDir := t.TempDir()
	uploadDir := filepath.Join(tempDir, "uploads")
	stateFile := filepath.Join(tempDir, "app-state.json")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatalf("create upload dir: %v", err)
	}

	cfg := model.ServerConfig{
		UploadDir:              uploadDir,
		StagingDir:             filepath.Join(tempDir, "staging"),
		StateFile:              stateFile,
		QdrantURL:              qdrantMock.server.URL,
		QdrantCollectionPrefix: collectionPrefix,
		QdrantVectorSize:       vectorSize,
		QdrantDistance:         "Cosine",
		QdrantTimeoutSeconds:   5,
	}

	qdrantService := NewQdrantService(cfg)
	store := NewAppStateStore(stateFile)
	appService := NewAppService(qdrantService, store, nil, cfg)
	qdrantMock.reset()
	appService.state.Mu.Lock()
	appService.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai",
		BaseURL:  embedServer.URL,
		Model:    "test-embed",
		APIKey:   "test-key",
	}
	appService.state.Mu.Unlock()

	return &rebuildTestEnv{
		service:    appService,
		uploadDir:  uploadDir,
		qdrantMock: qdrantMock,
	}
}

type mockQdrantPoint struct {
	ID      any            `json:"id"`
	Vector  any            `json:"vector"`
	Payload map[string]any `json:"payload"`
}

type mockQdrantServer struct {
	mu          sync.Mutex
	vectorSize  int
	collections map[string][]mockQdrantPoint
	server      *httptest.Server
}

func newMockQdrantServer(t *testing.T, vectorSize int) *mockQdrantServer {
	t.Helper()
	m := &mockQdrantServer{
		vectorSize:  vectorSize,
		collections: map[string][]mockQdrantPoint{},
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockQdrantServer) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.collections = map[string][]mockQdrantPoint{}
}

func (m *mockQdrantServer) seedCollection(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.collections[name]; !ok {
		m.collections[name] = []mockQdrantPoint{}
	}
}

func (m *mockQdrantServer) seedPoint(collection string, point mockQdrantPoint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.collections[collection] = append(m.collections[collection], point)
}

func (m *mockQdrantServer) hasCollection(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.collections[name]
	return ok
}

func (m *mockQdrantServer) pointCount(collection, docID, generation string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	points := m.collections[collection]
	count := 0
	for _, p := range points {
		if p.Payload["document_id"] == docID && p.Payload["index_generation"] == generation {
			count++
		}
	}
	return count
}

func (m *mockQdrantServer) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if r.URL.Path == "/collections" && r.Method == http.MethodGet {
		names := make([]string, 0, len(m.collections))
		for name := range m.collections {
			names = append(names, name)
		}
		sort.Strings(names)
		items := make([]map[string]string, 0, len(names))
		for _, name := range names {
			items = append(items, map[string]string{"name": name})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"collections": items}})
		return
	}

	if !strings.HasPrefix(r.URL.Path, "/collections/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/collections/")
	parts := strings.Split(rest, "/")
	collection := parts[0]

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			if _, ok := m.collections[collection]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":{"error":"Not found"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{
					"config": map[string]any{
						"params": map[string]any{
							"vectors": map[string]any{
								qdrantDenseVectorName: map[string]any{"size": m.vectorSize, "distance": "Cosine"},
							},
							"sparse_vectors": map[string]any{
								qdrantSparseVectorName: map[string]any{},
							},
						},
					},
				},
			})
		case http.MethodPut:
			if _, ok := m.collections[collection]; !ok {
				m.collections[collection] = []mockQdrantPoint{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
		case http.MethodDelete:
			if _, ok := m.collections[collection]; !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":{"error":"Not found"}}`))
				return
			}
			delete(m.collections, collection)
			_ = json.NewEncoder(w).Encode(map[string]any{"result": true})
		}
		return
	}

	if _, ok := m.collections[collection]; !ok {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"status":{"error":"Not found"}}`))
		return
	}

	subpath := strings.Join(parts[1:], "/")
	switch {
	case subpath == "points" && r.Method == http.MethodPut:
		var req struct {
			Points []mockQdrantPoint `json:"points"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.collections[collection] = append(m.collections[collection], req.Points...)
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"status": "completed"}})
	case subpath == "points/count" && r.Method == http.MethodPost:
		var req struct {
			Filter map[string]any `json:"filter"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		matched := filterMockPoints(m.collections[collection], req.Filter)
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"count": len(matched)}})
	case subpath == "points/scroll" && r.Method == http.MethodPost:
		var req struct {
			Filter map[string]any `json:"filter"`
			Limit  int            `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		matched := filterMockPoints(m.collections[collection], req.Filter)
		if req.Limit > 0 && len(matched) > req.Limit {
			matched = matched[:req.Limit]
		}
		out := make([]map[string]any, 0, len(matched))
		for _, p := range matched {
			out = append(out, map[string]any{"id": p.ID, "vector": p.Vector})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": out}})
	case subpath == "points/delete" && r.Method == http.MethodPost:
		var req struct {
			Filter map[string]any `json:"filter"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		kept := make([]mockQdrantPoint, 0, len(m.collections[collection]))
		for _, p := range m.collections[collection] {
			if !matchesMockFilter(p, req.Filter) {
				kept = append(kept, p)
			}
		}
		m.collections[collection] = kept
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"status": "completed"}})
	default:
		http.NotFound(w, r)
	}
}

func filterMockPoints(points []mockQdrantPoint, filter map[string]any) []mockQdrantPoint {
	result := make([]mockQdrantPoint, 0, len(points))
	for _, p := range points {
		if matchesMockFilter(p, filter) {
			result = append(result, p)
		}
	}
	return result
}

func matchesMockFilter(point mockQdrantPoint, filter map[string]any) bool {
	if len(filter) == 0 {
		return true
	}
	if must, ok := filter["must"].([]any); ok {
		for _, rawCond := range must {
			cond, ok := rawCond.(map[string]any)
			if !ok {
				continue
			}
			if !matchesMockCondition(point, cond) {
				return false
			}
		}
	}
	return true
}

func matchesMockCondition(point mockQdrantPoint, cond map[string]any) bool {
	if should, ok := cond["should"].([]any); ok {
		for _, rawSub := range should {
			sub, ok := rawSub.(map[string]any)
			if ok && matchesMockCondition(point, sub) {
				return true
			}
		}
		return false
	}
	if isEmpty, ok := cond["is_empty"].(map[string]any); ok {
		key, _ := isEmpty["key"].(string)
		val, exists := point.Payload[key]
		return !exists || val == nil || val == ""
	}
	key, _ := cond["key"].(string)
	if match, ok := cond["match"].(map[string]any); ok {
		want, _ := match["value"].(string)
		got, _ := point.Payload[key].(string)
		return got == want
	}
	return true
}

func writeRebuildTestFile(t *testing.T, path string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("create dir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertRebuildStringSlicesEqual(t *testing.T, expected, actual []string) {
	t.Helper()
	if len(expected) != len(actual) {
		t.Fatalf("expected %d items %#v, got %d %#v", len(expected), expected, len(actual), actual)
	}
	for index := range expected {
		if expected[index] != actual[index] {
			t.Fatalf("item %d expected %q, got %q; all=%#v", index, expected[index], actual[index], actual)
		}
	}
}

// TestRebuildQdrantIndexKeepsRegisteredKnowledge 验证完整重建后：根目录旧资料留在原知识库，知识页与事实仍可检索，
// 失败的资料保留登记，未登记文件不占用已有文档 ID。
func TestRebuildQdrantIndexKeepsRegisteredKnowledge(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")
	body := strings.Repeat("退款期限为七天。", 20)
	rootFile := filepath.Join(env.uploadDir, "1776757219680994827_refund.md")
	orphanFile := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-4", "a_unregistered.md")
	pageFile := filepath.Join(env.uploadDir, "wiki", "kb-4", "pages", "wiki-1", "1.md")
	writeRebuildTestFile(t, rootFile, body)
	writeRebuildTestFile(t, orphanFile, strings.Repeat("未登记的资料。", 20))
	writeRebuildTestFile(t, pageFile, "# 退款\n\n"+body)
	ref := model.WikiSourceRef{DocumentID: "doc-1", Checksum: hashDocumentContent(body), Quote: "退款期限为七天。"}
	revisions := []model.SourceRevision{{Checksum: ref.Checksum, SnapshotPath: "snapshot.md"}}

	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{"kb-4": {
		ID: "kb-4", Name: "人资",
		Documents: []model.Document{
			{ID: "doc-1", KnowledgeBaseID: "kb-4", Name: "退款.md", Path: rootFile, Kind: "source", ContentChecksum: ref.Checksum, SourceRevisions: revisions},
			{ID: "doc-2", KnowledgeBaseID: "kb-4", Name: "丢失.md", Path: filepath.Join(env.uploadDir, "kb-4", "missing.md")},
			{ID: "wiki-1", KnowledgeBaseID: "kb-4", Name: "退款", Path: pageFile, Kind: "wiki", Wiki: &model.WikiPageMetadata{
				PageID: "wiki-1", PageType: "topic", Revision: 1, IndexedRevision: 1, Freshness: "fresh", SourceRefs: []model.WikiSourceRef{ref},
				History: []model.WikiRevision{{Revision: 1, Path: pageFile, Title: "退款"}},
			}},
		},
		Wiki: &model.WikiState{Enabled: true, RulesVersion: defaultWikiRulesVersion, PendingSources: map[string]string{}, Facts: []model.WikiFact{{
			ID: "fact-1", Entity: "退款", Attribute: "期限", Statement: "七天", Status: WikiFactStatusActive, Freshness: "fresh", SourceRefs: []model.WikiSourceRef{ref},
		}}},
	}}
	env.service.state.Mu.Unlock()

	result, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:              true,
		DiscoverUnregistered: true,
	})
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if len(result.KnowledgeBases) != 1 || result.KnowledgeBase.ID != "kb-4" {
		t.Fatalf("expected registered root file to stay in kb-4, got %#v", result.KnowledgeBases)
	}
	docs := map[string]model.Document{}
	for _, doc := range result.KnowledgeBase.Documents {
		docs[doc.ID] = doc
	}
	if len(docs) != 4 || docs["doc-3"].Path != orphanFile {
		t.Fatalf("expected 3 registered documents plus doc-3, got %#v", docs)
	}
	if doc := docs["doc-1"]; doc.Status != "indexed" || doc.Name != "退款.md" || len(doc.SourceRevisions) != 1 || doc.Kind != "source" {
		t.Fatalf("unexpected rebuilt source: %#v", doc)
	}
	if doc := docs["doc-2"]; doc.Status != "failed" || doc.IndexError == "" || len(result.SkippedFiles) != 1 {
		t.Fatalf("expected missing source to be kept as failed, got %#v skipped=%#v", doc, result.SkippedFiles)
	}
	page := docs["wiki-1"]
	if page.Wiki == nil || page.Wiki.IndexedRevision != 1 || env.qdrantMock.pointCount("test_kb_kb-4", "wiki-1", page.IndexGeneration) == 0 {
		t.Fatalf("expected wiki page to be reindexed, got %#v", page)
	}
	fact := result.KnowledgeBase.Wiki.Facts[0]
	if fact.IndexGeneration == "" || env.qdrantMock.pointCount("test_kb_kb-4", "fact-1", fact.IndexGeneration) == 0 {
		t.Fatalf("expected fact to be reindexed, got %#v", fact)
	}
}

func TestDeleteKnowledgeBaseRemovesFilesAndPreventsResurrectionOnRebuild(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")

	kb1Upload := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-1_active.md")
	kb2Upload := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-2", "doc-2_deleted.md")
	kb2Archive := filepath.Join(env.uploadDir, "md", "kb-2", "doc-2.md")
	kb2WikiSource := filepath.Join(env.uploadDir, "wiki", "kb-2", "sources", "doc-2", "abc.md")
	kb2WikiPage := filepath.Join(env.uploadDir, "wiki", "kb-2", "pages", "wiki-2", "1.md")
	kb2LegacyRoot := filepath.Join(env.uploadDir, "1776757219680994827_legacy_kb2.md")

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "must_not_delete.md")

	writeRebuildTestFile(t, kb1Upload, strings.Repeat("保留知识库文档正文。", 15))
	writeRebuildTestFile(t, kb2Upload, strings.Repeat("待删除知识库文档正文。", 15))
	writeRebuildTestFile(t, kb2Archive, "# archive")
	writeRebuildTestFile(t, kb2WikiSource, "source snapshot")
	writeRebuildTestFile(t, kb2WikiPage, "# wiki page")
	writeRebuildTestFile(t, kb2LegacyRoot, strings.Repeat("旧版根目录文档。", 15))
	writeRebuildTestFile(t, outsideFile, "outside upload root")

	env.qdrantMock.seedCollection("test_kb_kb-1")
	env.qdrantMock.seedCollection("test_kb_kb-2")

	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {
			ID:        "kb-1",
			Name:      "保留库",
			CreatedAt: "2026-01-01T00:00:00Z",
			Documents: []model.Document{{
				ID:              "doc-1",
				KnowledgeBaseID: "kb-1",
				Name:            "active.md",
				Path:            kb1Upload,
			}},
		},
		"kb-2": {
			ID:        "kb-2",
			Name:      "待删除库",
			CreatedAt: "2026-01-02T00:00:00Z",
			Documents: []model.Document{
				{
					ID:              "doc-2",
					KnowledgeBaseID: "kb-2",
					Name:            "deleted.md",
					Path:            kb2Upload,
					MarkdownPath:    kb2Archive,
					SourceRevisions: []model.SourceRevision{{Checksum: "abc", SnapshotPath: kb2WikiSource}},
				},
				{
					ID:              "doc-3",
					KnowledgeBaseID: "kb-2",
					Name:            "legacy_kb2.md",
					Path:            kb2LegacyRoot,
				},
				{
					ID:              "doc-outside",
					KnowledgeBaseID: "kb-2",
					Name:            "outside.md",
					Path:            outsideFile,
				},
			},
		},
		"kb-empty": {
			ID:        "kb-empty",
			Name:      "无文件夹库",
			CreatedAt: "2026-01-03T00:00:00Z",
		},
	}
	env.service.state.Mu.Unlock()

	remaining, err := env.service.DeleteKnowledgeBase("kb-2")
	if err != nil {
		t.Fatalf("DeleteKnowledgeBase(kb-2) failed: %v", err)
	}
	if remaining != 2 {
		t.Fatalf("expected 2 remaining KBs, got %d", remaining)
	}

	// 验证 kb-2 的所有目录及受控追踪文件均已删除。
	for _, removed := range []string{
		util.KnowledgeBaseUploadDir(env.uploadDir, "kb-2"),
		filepath.Join(env.uploadDir, "md", "kb-2"),
		filepath.Join(env.uploadDir, "wiki", "kb-2"),
		kb2LegacyRoot,
	} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be deleted, stat err=%v", removed, err)
		}
	}
	// 验证 uploads 根之外的文件不会被删除，且 kb-1 文件保持完好。
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("expected outside file to remain untouched: %v", err)
	}
	if _, err := os.Stat(kb1Upload); err != nil {
		t.Fatalf("expected kb-1 upload to remain untouched: %v", err)
	}

	// 验证删除不存在对应子目录的知识库时也能干净成功。
	if _, err := env.service.DeleteKnowledgeBase("kb-empty"); err != nil {
		t.Fatalf("DeleteKnowledgeBase(kb-empty) should tolerate absent folders, got: %v", err)
	}

	// 即使磁盘上残留孤儿目录，默认完整重建也不会复活已删除知识库。
	orphanDeletedFile := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-2", "doc-99_resurrect.md")
	writeRebuildTestFile(t, orphanDeletedFile, strings.Repeat("不应复活的孤儿文件。", 15))

	result, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm: true,
	})
	if err != nil {
		t.Fatalf("default full rebuild failed: %v", err)
	}
	if len(result.KnowledgeBases) != 1 || result.KnowledgeBases[0].ID != "kb-1" {
		t.Fatalf("expected only kb-1 after rebuild, got %#v", result.KnowledgeBases)
	}
	if result.IndexedDocuments != 1 {
		t.Fatalf("expected 1 indexed document, got %d", result.IndexedDocuments)
	}
	if len(result.SkippedFiles) != 1 || result.SkippedFiles[0].Path != orphanDeletedFile {
		t.Fatalf("expected orphan file reported as skipped, got %#v", result.SkippedFiles)
	}
}

func TestRebuildQdrantIndexDefaultIsStateAuthoritative(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")

	kb1Registered := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-1_registered.md")
	kb1Orphan := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-2_unregistered.md")
	orphanKBFile := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-deleted", "doc-3_orphan.md")
	legacyRootOrphan := filepath.Join(env.uploadDir, "1776757219680994827_unregistered_root.md")

	writeRebuildTestFile(t, kb1Registered, strings.Repeat("已登记的合法文档正文。", 15))
	writeRebuildTestFile(t, kb1Orphan, strings.Repeat("同库未登记的孤儿文件。", 15))
	writeRebuildTestFile(t, orphanKBFile, strings.Repeat("未登记目录中的孤儿文件。", 15))
	writeRebuildTestFile(t, legacyRootOrphan, strings.Repeat("根目录未登记的孤儿文件。", 15))

	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {
			ID:        "kb-1",
			Name:      "生产知识库",
			CreatedAt: "2026-01-01T00:00:00Z",
			Documents: []model.Document{{
				ID:              "doc-1",
				KnowledgeBaseID: "kb-1",
				Name:            "registered.md",
				Path:            kb1Registered,
			}},
		},
	}
	env.service.state.Mu.Unlock()

	// 1. 默认全量重建仅索引已登记的 kb-1 与 doc-1，所有未登记磁盘文件记入 SkippedFiles。
	fullResult, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm: true,
	})
	if err != nil {
		t.Fatalf("default full rebuild failed: %v", err)
	}
	if len(fullResult.KnowledgeBases) != 1 || fullResult.KnowledgeBases[0].ID != "kb-1" {
		t.Fatalf("expected only kb-1 in full rebuild, got %#v", fullResult.KnowledgeBases)
	}
	if fullResult.IndexedDocuments != 1 || len(fullResult.KnowledgeBases[0].Documents) != 1 || fullResult.KnowledgeBases[0].Documents[0].ID != "doc-1" {
		t.Fatalf("expected only doc-1 indexed, got count=%d docs=%#v", fullResult.IndexedDocuments, fullResult.KnowledgeBases[0].Documents)
	}
	skippedPaths := make([]string, 0, len(fullResult.SkippedFiles))
	for _, item := range fullResult.SkippedFiles {
		skippedPaths = append(skippedPaths, item.Path)
	}
	sort.Strings(skippedPaths)
	expectedSkipped := []string{kb1Orphan, legacyRootOrphan, orphanKBFile}
	sort.Strings(expectedSkipped)
	assertRebuildStringSlicesEqual(t, expectedSkipped, skippedPaths)

	// 2. 默认单库重建仅索引该库已登记文档，同库未登记文件记入 SkippedFiles。
	scopedResult, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:         true,
		KnowledgeBaseID: "kb-1",
	})
	if err != nil {
		t.Fatalf("default scoped rebuild failed: %v", err)
	}
	if scopedResult.IndexedDocuments != 1 || len(scopedResult.KnowledgeBase.Documents) != 1 {
		t.Fatalf("expected only 1 registered document in scoped rebuild, got %#v", scopedResult.KnowledgeBase.Documents)
	}
	if len(scopedResult.SkippedFiles) != 1 || scopedResult.SkippedFiles[0].Path != kb1Orphan {
		t.Fatalf("expected kb1Orphan in skippedFiles, got %#v", scopedResult.SkippedFiles)
	}

	// 3. 默认单库重建未在状态中登记的知识库应返回错误且不创建集合或知识库。
	env.qdrantMock.seedCollection("test_kb_kb-deleted")
	_, err = env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:         true,
		KnowledgeBaseID: "kb-deleted",
	})
	if !errors.Is(err, ErrRebuildKnowledgeBaseNotFound) {
		t.Fatalf("expected ErrRebuildKnowledgeBaseNotFound for unregistered KB, got %v", err)
	}
	if !env.qdrantMock.hasCollection("test_kb_kb-deleted") {
		t.Fatalf("expected unregistered KB collection not to be deleted on validation error")
	}

	// 4. 开启 DiscoverUnregistered 后仍可按灾难恢复模式导入未登记目录和根目录文件。
	recoveryResult, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{
		Confirm:              true,
		DiscoverUnregistered: true,
	})
	if err != nil {
		t.Fatalf("disaster recovery rebuild failed: %v", err)
	}
	if len(recoveryResult.KnowledgeBases) != 3 {
		t.Fatalf("expected 3 KBs (kb-0, kb-1, kb-deleted) on opt-in discovery, got %#v", recoveryResult.KnowledgeBases)
	}
	if recoveryResult.IndexedDocuments != 4 {
		t.Fatalf("expected 4 indexed documents on opt-in discovery, got %d", recoveryResult.IndexedDocuments)
	}
}

func TestIndexStagedJobUploadCleansDestinationOnFailureDuplicateCancelAndSupportsRetry(t *testing.T) {
	const vectorSize = 4
	qdrantMock := newMockQdrantServer(t, vectorSize)

	var embedMu sync.Mutex
	failEmbed := true
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedMu.Lock()
		shouldFail := failEmbed
		embedMu.Unlock()
		if shouldFail {
			http.Error(w, "embedding upstream failed", http.StatusInternalServerError)
			return
		}
		var req struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count := 1
		if list, ok := req.Input.([]any); ok {
			count = len(list)
		}
		data := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			data = append(data, map[string]any{
				"index":     i,
				"embedding": []float64{0.5, 0.5, 0.5, 0.5},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(embedServer.Close)

	rootDir := t.TempDir()
	uploadDir := filepath.Join(rootDir, "uploads")
	stateFile := filepath.Join(rootDir, "app_state.json")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatalf("create upload dir: %v", err)
	}
	cfg := model.ServerConfig{
		UploadDir:              uploadDir,
		StagingDir:             filepath.Join(rootDir, "staging"),
		StateFile:              stateFile,
		QdrantURL:              qdrantMock.server.URL,
		QdrantCollectionPrefix: "test_batch_",
		QdrantVectorSize:       vectorSize,
		QdrantDistance:         "Cosine",
		QdrantTimeoutSeconds:   5,
	}
	svc := NewAppService(NewQdrantService(cfg), NewAppStateStore(stateFile), nil, cfg)
	t.Cleanup(func() { _ = svc.Close() })
	qdrantMock.reset()
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai",
		BaseURL:  embedServer.URL,
		APIKey:   "test-key",
		Model:    "test-embed",
	}
	svc.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {ID: "kb-1", Name: "批量上传库", CreatedAt: "2026-01-01T00:00:00Z"},
	}
	svc.state.Mu.Unlock()
	if err := svc.ensureKnowledgeBaseCollection("kb-1"); err != nil {
		t.Fatalf("ensure collection: %v", err)
	}

	// 1. 失败路径：嵌入失败时删除 uploads/kb-1/<docID>_<name>，但保留暂存副本供重试。
	stagedFail, err := svc.StageUploadedBytes("retryable.md", []byte(strings.Repeat("可重试批量文档内容。", 15)))
	if err != nil {
		t.Fatalf("stage upload: %v", err)
	}
	failDocPath := util.BuildKnowledgeBaseUploadPath(uploadDir, "kb-1", "doc-fail_retryable.md")
	failState := &indexJobState{
		job:       &model.IndexJob{ID: "job-fail", KnowledgeBaseID: "kb-1"},
		uploadIDs: []string{stagedFail.ID},
		documents: map[string]model.Document{
			stagedFail.ID: {
				ID:              "doc-fail",
				KnowledgeBaseID: "kb-1",
				Name:            "retryable.md",
				Path:            failDocPath,
				Status:          "processing",
				UploadedAt:      util.NowRFC3339(),
			},
		},
	}
	item := svc.indexStagedJobUpload(failState, "kb-1", stagedFail.ID)
	if item.Success {
		t.Fatalf("expected indexStagedJobUpload to fail when embedding fails")
	}
	if _, err := os.Stat(failDocPath); !os.IsNotExist(err) {
		t.Fatalf("expected copied destination file %s to be removed on failure, stat err=%v", failDocPath, err)
	}
	if svc.staging.FileName(stagedFail.ID) == "" {
		t.Fatalf("expected staged upload copy to remain available for retry")
	}

	// 重试同一任务：嵌入恢复后应能复用暂存副本并成功索引。
	embedMu.Lock()
	failEmbed = false
	embedMu.Unlock()
	retryItem := svc.indexStagedJobUpload(failState, "kb-1", stagedFail.ID)
	if !retryItem.Success {
		t.Fatalf("expected retry to succeed using preserved staged copy, got err=%s", retryItem.Error)
	}
	if _, err := os.Stat(failDocPath); err != nil {
		t.Fatalf("expected destination file to exist after successful retry: %v", err)
	}

	// 2. 重复路径：相同内容第二次批量上传应删除目标拷贝文件并保留暂存副本。
	stagedDup, err := svc.StageUploadedBytes("duplicate.md", []byte(strings.Repeat("可重试批量文档内容。", 15)))
	if err != nil {
		t.Fatalf("stage duplicate upload: %v", err)
	}
	dupDocPath := util.BuildKnowledgeBaseUploadPath(uploadDir, "kb-1", "doc-dup_duplicate.md")
	dupState := &indexJobState{
		job:       &model.IndexJob{ID: "job-dup", KnowledgeBaseID: "kb-1"},
		uploadIDs: []string{stagedDup.ID},
		documents: map[string]model.Document{
			stagedDup.ID: {
				ID:              "doc-dup",
				KnowledgeBaseID: "kb-1",
				Name:            "duplicate.md",
				Path:            dupDocPath,
				Status:          "processing",
				UploadedAt:      util.NowRFC3339(),
			},
		},
	}
	dupItem := svc.indexStagedJobUpload(dupState, "kb-1", stagedDup.ID)
	if dupItem.Success || dupItem.ErrorCode != indexErrorDuplicate {
		t.Fatalf("expected duplicate failure, got %+v", dupItem)
	}
	if _, err := os.Stat(dupDocPath); !os.IsNotExist(err) {
		t.Fatalf("expected duplicate destination file %s to be removed, stat err=%v", dupDocPath, err)
	}
	if svc.staging.FileName(stagedDup.ID) == "" {
		t.Fatalf("expected staged upload copy to remain intact on duplicate")
	}

	// 3. 取消路径：任务被标记取消时发布守卫拒绝发布，目标拷贝文件必须被删除。
	stagedCancel, err := svc.StageUploadedBytes("canceled.md", []byte(strings.Repeat("被取消的全新文档正文。", 15)))
	if err != nil {
		t.Fatalf("stage canceled upload: %v", err)
	}
	cancelDocPath := util.BuildKnowledgeBaseUploadPath(uploadDir, "kb-1", "doc-cancel_canceled.md")
	cancelState := &indexJobState{
		job:       &model.IndexJob{ID: "job-cancel", KnowledgeBaseID: "kb-1"},
		uploadIDs: []string{stagedCancel.ID},
		canceled:  true,
		documents: map[string]model.Document{
			stagedCancel.ID: {
				ID:              "doc-cancel",
				KnowledgeBaseID: "kb-1",
				Name:            "canceled.md",
				Path:            cancelDocPath,
				Status:          "processing",
				UploadedAt:      util.NowRFC3339(),
			},
		},
	}
	cancelItem := svc.indexStagedJobUpload(cancelState, "kb-1", stagedCancel.ID)
	if cancelItem.Success {
		t.Fatalf("expected canceled upload to fail publish")
	}
	if _, err := os.Stat(cancelDocPath); !os.IsNotExist(err) {
		t.Fatalf("expected canceled destination file %s to be removed, stat err=%v", cancelDocPath, err)
	}
	if svc.staging.FileName(stagedCancel.ID) == "" {
		t.Fatalf("expected staged upload copy to remain intact on cancel")
	}
}

func TestIndexDocumentDuplicateAndFailureDoNotLeaveWikiSnapshot(t *testing.T) {
	const vectorSize = 4
	qdrantMock := newMockQdrantServer(t, vectorSize)

	var embedMu sync.Mutex
	failEmbed := false
	embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embedMu.Lock()
		shouldFail := failEmbed
		embedMu.Unlock()
		if shouldFail {
			http.Error(w, "embed failed", http.StatusInternalServerError)
			return
		}
		var req struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		count := 1
		if list, ok := req.Input.([]any); ok {
			count = len(list)
		}
		data := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			data = append(data, map[string]any{
				"index":     i,
				"embedding": []float64{0.5, 0.5, 0.5, 0.5},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(embedServer.Close)

	rootDir := t.TempDir()
	uploadDir := filepath.Join(rootDir, "uploads")
	stateFile := filepath.Join(rootDir, "app_state.json")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatalf("create upload dir: %v", err)
	}
	cfg := model.ServerConfig{
		UploadDir:              uploadDir,
		StagingDir:             filepath.Join(rootDir, "staging"),
		StateFile:              stateFile,
		QdrantURL:              qdrantMock.server.URL,
		QdrantCollectionPrefix: "test_wiki_snap_",
		QdrantVectorSize:       vectorSize,
		QdrantDistance:         "Cosine",
		QdrantTimeoutSeconds:   5,
	}
	svc := NewAppService(NewQdrantService(cfg), NewAppStateStore(stateFile), nil, cfg)
	t.Cleanup(func() { _ = svc.Close() })
	qdrantMock.reset()
	svc.state.Mu.Lock()
	svc.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai",
		BaseURL:  embedServer.URL,
		APIKey:   "test-key",
		Model:    "test-embed",
	}
	svc.state.KnowledgeBases = map[string]model.KnowledgeBase{
		"kb-1": {
			ID:        "kb-1",
			Name:      "Wiki 快照测试库",
			CreatedAt: "2026-01-01T00:00:00Z",
			Wiki:      &model.WikiState{Enabled: true, RulesVersion: defaultWikiRulesVersion, PendingSources: map[string]string{}},
		},
	}
	svc.state.Mu.Unlock()
	if err := svc.ensureKnowledgeBaseCollection("kb-1"); err != nil {
		t.Fatalf("ensure collection: %v", err)
	}

	// 1. 先成功索引一份文档，生成合法的 wiki source snapshot。
	origText := strings.Repeat("原始 Wiki 来源文档内容。", 15)
	origPath := util.BuildKnowledgeBaseUploadPath(uploadDir, "kb-1", "doc-orig.md")
	writeRebuildTestFile(t, origPath, origText)
	indexed, err := svc.IndexDocument(model.Document{
		ID:              "doc-orig",
		KnowledgeBaseID: "kb-1",
		Name:            "orig.md",
		Path:            origPath,
		Status:          "processing",
		UploadedAt:      util.NowRFC3339(),
	})
	if err != nil {
		t.Fatalf("index original document failed: %v", err)
	}
	if len(indexed.SourceRevisions) != 1 {
		t.Fatalf("expected 1 wiki source revision for original document, got %#v", indexed.SourceRevisions)
	}

	// 2. 重复内容索引应在写快照之前被拦截，不产生 doc-dup 的任何快照文件。
	dupPath := util.BuildKnowledgeBaseUploadPath(uploadDir, "kb-1", "doc-dup.md")
	writeRebuildTestFile(t, dupPath, origText)
	_, err = svc.IndexDocument(model.Document{
		ID:              "doc-dup",
		KnowledgeBaseID: "kb-1",
		Name:            "dup.md",
		Path:            dupPath,
		Status:          "processing",
		UploadedAt:      util.NowRFC3339(),
	})
	var dupErr *DuplicateDocumentError
	if !errors.As(err, &dupErr) {
		t.Fatalf("expected DuplicateDocumentError, got %v", err)
	}
	dupSnapshotDir := filepath.Join(uploadDir, "wiki", "kb-1", "sources", "doc-dup")
	if _, statErr := os.Stat(dupSnapshotDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected no wiki source snapshot dir for duplicate doc, stat err=%v", statErr)
	}

	// 3. 后续嵌入步骤失败时，新创建的 wiki source snapshot 与 markdown archive 都必须被回滚清理。
	embedMu.Lock()
	failEmbed = true
	embedMu.Unlock()
	failText := strings.Repeat("嵌入失败的新文档正文。", 15)
	failPath := util.BuildKnowledgeBaseUploadPath(uploadDir, "kb-1", "doc-embed-fail.md")
	writeRebuildTestFile(t, failPath, failText)
	_, err = svc.IndexDocument(model.Document{
		ID:              "doc-embed-fail",
		KnowledgeBaseID: "kb-1",
		Name:            "embed_fail.md",
		Path:            failPath,
		Status:          "processing",
		UploadedAt:      util.NowRFC3339(),
	})
	if err == nil {
		t.Fatalf("expected indexing to fail when embedding fails")
	}
	failSnapshotPath := filepath.Join(uploadDir, "wiki", "kb-1", "sources", "doc-embed-fail", hashDocumentContent(failText)+".md")
	if _, statErr := os.Stat(failSnapshotPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected wiki source snapshot %s to be rolled back on failure, stat err=%v", failSnapshotPath, statErr)
	}
	failArchivePath := filepath.Join(uploadDir, "md", "kb-1", "doc-embed-fail.md")
	if _, statErr := os.Stat(failArchivePath); !os.IsNotExist(statErr) {
		t.Fatalf("expected markdown archive %s to be rolled back on failure, stat err=%v", failArchivePath, statErr)
	}
}

// TestRebuildQdrantIndexRejectsEmptyStateBeforeDeletingCollections 验证状态丢失时默认重建不会清空现有集合。
func TestRebuildQdrantIndexRejectsEmptyStateBeforeDeletingCollections(t *testing.T) {
	env := newRebuildTestEnv(t, "test_kb_")
	env.service.state.Mu.Lock()
	env.service.state.KnowledgeBases = map[string]model.KnowledgeBase{}
	env.service.state.Mu.Unlock()
	env.qdrantMock.seedCollection("test_kb_kb-1")

	_, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), RebuildQdrantIndexRequest{Confirm: true})
	if !errors.Is(err, ErrRebuildKnowledgeBaseNotFound) {
		t.Fatalf("expected empty state to be rejected, got %v", err)
	}
	if !env.qdrantMock.hasCollection("test_kb_kb-1") {
		t.Fatal("existing collection must survive a rejected rebuild")
	}
}

// TestRebuildQdrantIndexSaveFailurePreservesPriorState 验证重建状态落盘失败时不替换内存中的 s.state.KnowledgeBases。
func TestRebuildQdrantIndexSaveFailurePreservesPriorState(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		name := "full"
		if scoped {
			name = "scoped"
		}
		t.Run(name, func(t *testing.T) {
			env := newRebuildTestEnv(t, "test_kb_")
			kb1File := util.BuildKnowledgeBaseUploadPath(env.uploadDir, "kb-1", "doc-1_spec.md")
			writeRebuildTestFile(t, kb1File, strings.Repeat("重建状态落盘失败不能污染内存状态。", 20))

			stateDir := t.TempDir()
			statePath := filepath.Join(stateDir, "app-state.json")
			env.service.store = NewAppStateStore(statePath)

			// 在 embedding 请求期间将 statePath 替换为目录，使 backupStateFile 正常跳过后 store.Save 必然失败。
			var blockOnce sync.Once
			embedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				blockOnce.Do(func() {
					_ = os.Remove(statePath)
					_ = os.MkdirAll(statePath, 0o755)
				})
				var req struct {
					Input any `json:"input"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				count := 1
				if list, ok := req.Input.([]any); ok {
					count = len(list)
				}
				data := make([]map[string]any, 0, count)
				for i := 0; i < count; i++ {
					data = append(data, map[string]any{
						"index":     i,
						"embedding": []float64{0.5, 0.5, 0.5, 0.5},
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			t.Cleanup(embedServer.Close)

			priorKBs := map[string]model.KnowledgeBase{
				"kb-1": {
					ID:          "kb-1",
					Name:        "原始知识库",
					Description: "重建前描述",
					CreatedAt:   "2026-01-01T00:00:00Z",
					Documents: []model.Document{{
						ID:              "doc-prev",
						KnowledgeBaseID: "kb-1",
						Name:            "old.md",
						Status:          "indexed",
						IndexGeneration: "gen-prev",
					}},
				},
			}
			env.service.state.Mu.Lock()
			env.service.state.Config.Embedding.BaseURL = embedServer.URL
			env.service.state.KnowledgeBases = cloneKnowledgeBases(priorKBs)
			env.service.state.Mu.Unlock()

			req := RebuildQdrantIndexRequest{Confirm: true, DiscoverUnregistered: true}
			if scoped {
				req.KnowledgeBaseID = "kb-1"
				req.KnowledgeBaseName = "新知识库名称"
			}
			if _, err := env.service.RebuildQdrantIndexFromUploads(context.Background(), req); err == nil {
				t.Fatal("expected RebuildQdrantIndexFromUploads to fail when store.Save fails")
			}

			env.service.state.Mu.RLock()
			afterKBs := cloneKnowledgeBases(env.service.state.KnowledgeBases)
			env.service.state.Mu.RUnlock()

			if !reflect.DeepEqual(afterKBs, priorKBs) {
				t.Fatalf("expected s.state.KnowledgeBases to remain unchanged on save failure:\nwant: %#v\ngot:  %#v", priorKBs, afterKBs)
			}
		})
	}
}
