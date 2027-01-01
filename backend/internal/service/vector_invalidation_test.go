package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"ai-localbase/internal/model"
)

type scoredMockPoint struct {
	ID      string         `json:"id"`
	Payload map[string]any `json:"payload"`
	Score   float64        `json:"score"`
}

type statefulMockQdrant struct {
	mu           sync.Mutex
	vectorSize   int
	points       map[string]scoredMockPoint
	failDelete   bool
	onUpsertHook func(points []scoredMockPoint)
	deleteCount  int
	server       *httptest.Server
}

func newStatefulMockQdrant(t *testing.T, vectorSize int) *statefulMockQdrant {
	t.Helper()
	m := &statefulMockQdrant{
		vectorSize: vectorSize,
		points:     make(map[string]scoredMockPoint),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/collections/"):
			_, _ = fmt.Fprintf(w, `{"result":{"config":{"params":{"vectors":{"dense":{"size":%d,"distance":"Cosine"}},"sparse_vectors":{"sparse":{}}}}},"status":"ok"}`, m.vectorSize)
			return
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points"):
			var req struct {
				Points []struct {
					ID      any            `json:"id"`
					Payload map[string]any `json:"payload"`
				} `json:"points"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			upserted := make([]scoredMockPoint, 0, len(req.Points))
			m.mu.Lock()
			for _, pt := range req.Points {
				id := fmt.Sprint(pt.ID)
				score := 0.85
				if rawScore, ok := pt.Payload["_test_score"].(float64); ok {
					score = rawScore
				}
				mp := scoredMockPoint{ID: id, Payload: pt.Payload, Score: score}
				m.points[id] = mp
				upserted = append(upserted, mp)
			}
			hook := m.onUpsertHook
			m.mu.Unlock()
			if hook != nil {
				hook(upserted)
			}
			_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
			return
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/collections/"):
			_, _ = w.Write([]byte(`{"result":true,"status":"ok"}`))
			return
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/points/delete"):
			var req struct {
				Filter map[string]any `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			m.deleteCount++
			if m.failDelete {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"status":{"error":"service unavailable"}}`))
				return
			}
			for id, pt := range m.points {
				if mockMatchesFilter(pt.Payload, req.Filter) {
					delete(m.points, id)
				}
			}
			_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
			return
		case r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/points/query") || strings.HasSuffix(r.URL.Path, "/points/search")):
			var req struct {
				Limit  int            `json:"limit"`
				Filter map[string]any `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			m.mu.Lock()
			matched := make([]scoredMockPoint, 0, len(m.points))
			for _, pt := range m.points {
				if mockMatchesFilter(pt.Payload, req.Filter) {
					matched = append(matched, pt)
				}
			}
			m.mu.Unlock()
			sort.Slice(matched, func(i, j int) bool {
				if matched[i].Score != matched[j].Score {
					return matched[i].Score > matched[j].Score
				}
				return matched[i].ID < matched[j].ID
			})
			if req.Limit > 0 && len(matched) > req.Limit {
				matched = matched[:req.Limit]
			}
			resp := map[string]any{
				"result": matched,
				"status": "ok",
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *statefulMockQdrant) qdrantService() *QdrantService {
	return NewQdrantService(model.ServerConfig{
		QdrantURL:        m.server.URL,
		QdrantVectorSize: m.vectorSize,
	})
}

func (m *statefulMockQdrant) putPoint(id string, payload map[string]any, score float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.points[id] = scoredMockPoint{ID: id, Payload: payload, Score: score}
}

func (m *statefulMockQdrant) pointsForDoc(docID string) []scoredMockPoint {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []scoredMockPoint
	for _, pt := range m.points {
		if fmt.Sprint(pt.Payload["document_id"]) == docID {
			out = append(out, pt)
		}
	}
	return out
}

func (m *statefulMockQdrant) allPoints() []scoredMockPoint {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]scoredMockPoint, 0, len(m.points))
	for _, pt := range m.points {
		out = append(out, pt)
	}
	return out
}

func mockMatchesFilter(payload map[string]any, filter map[string]any) bool {
	if len(filter) == 0 {
		return true
	}
	if must, ok := filter["must"].([]any); ok {
		for _, cond := range must {
			condMap, ok := cond.(map[string]any)
			if !ok {
				continue
			}
			if !mockMatchesCondition(payload, condMap) {
				return false
			}
		}
	}
	if mustNot, ok := filter["must_not"].([]any); ok {
		for _, cond := range mustNot {
			condMap, ok := cond.(map[string]any)
			if !ok {
				continue
			}
			if mockMatchesCondition(payload, condMap) {
				return false
			}
		}
	}
	if should, ok := filter["should"].([]any); ok && len(should) > 0 {
		matchedAny := false
		for _, cond := range should {
			condMap, ok := cond.(map[string]any)
			if !ok {
				continue
			}
			if mockMatchesCondition(payload, condMap) {
				matchedAny = true
				break
			}
		}
		if !matchedAny {
			return false
		}
	}
	return true
}

func mockMatchesCondition(payload map[string]any, cond map[string]any) bool {
	if _, hasMust := cond["must"]; hasMust {
		return mockMatchesFilter(payload, cond)
	}
	if _, hasShould := cond["should"]; hasShould {
		return mockMatchesFilter(payload, cond)
	}
	if _, hasMustNot := cond["must_not"]; hasMustNot {
		return mockMatchesFilter(payload, cond)
	}
	if isEmpty, ok := cond["is_empty"].(map[string]any); ok {
		key, _ := isEmpty["key"].(string)
		val, exists := payload[key]
		return !exists || val == nil || fmt.Sprint(val) == ""
	}
	key, _ := cond["key"].(string)
	if match, ok := cond["match"].(map[string]any); ok {
		expected := fmt.Sprint(match["value"])
		actual, exists := payload[key]
		return exists && fmt.Sprint(actual) == expected
	}
	return true
}

func newStaticEmbeddingServer(t *testing.T, vec []float64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		data := make([]map[string]any, 0, max(1, len(req.Input)))
		count := len(req.Input)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			data = append(data, map[string]any{"index": i, "embedding": vec})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newVectorTestService(t *testing.T, mockQdrant *statefulMockQdrant, embedURL string) (*AppService, string) {
	t.Helper()
	dir := t.TempDir()
	store := NewAppStateStore(filepath.Join(dir, "state.json"))
	s := NewAppService(nil, store, nil, model.ServerConfig{
		UploadDir:        dir,
		StagingDir:       filepath.Join(dir, "staging"),
		QdrantVectorSize: mockQdrant.vectorSize,
	})
	t.Cleanup(func() { _ = s.Close() })
	s.qdrant = mockQdrant.qdrantService()
	s.state.Mu.Lock()
	s.state.Config.Embedding = model.EmbeddingConfig{
		Provider: "openai",
		BaseURL:  embedURL,
		Model:    "text-embedding-test",
	}
	s.state.Mu.Unlock()
	kbID := s.ListKnowledgeBases()[0].ID
	if _, err := s.ConfigureWiki(kbID, true); err != nil {
		t.Fatal(err)
	}
	return s, kbID
}

// TestDeleteDocumentCleansUpDependentWikiAndFactVectors 验证删除原文时同步清理依赖 Wiki 页与 L2 事实向量，
// 清空 IndexGeneration，并在 Qdrant 失败/停用时落盘恢复意图供重启清理。
func TestDeleteDocumentCleansUpDependentWikiAndFactVectors(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	srcA := s.AddDocument(kbID, model.Document{
		ID: "src-a", KnowledgeBaseID: kbID, Name: "policy-a.md", Kind: "source",
		ContentChecksum: "chk-a", IndexGeneration: "src-gen-a", Status: "indexed",
	})
	srcB := s.AddDocument(kbID, model.Document{
		ID: "src-b", KnowledgeBaseID: kbID, Name: "policy-b.md", Kind: "source",
		ContentChecksum: "chk-b", IndexGeneration: "src-gen-b", Status: "indexed",
	})
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Documents = append(kb.Documents,
			model.Document{
				ID: "wiki-a", KnowledgeBaseID: kbID, Name: "Wiki A", Kind: "wiki", Status: "indexed", IndexGeneration: "wiki-gen-a",
				Wiki: &model.WikiPageMetadata{
					PageType: "topic", Revision: 1, IndexedRevision: 1, Freshness: "fresh",
					SourceRefs: []model.WikiSourceRef{{DocumentID: srcA.ID, Checksum: "chk-a", Quote: "q-a"}},
				},
			},
			model.Document{
				ID: "wiki-b", KnowledgeBaseID: kbID, Name: "Wiki B", Kind: "wiki", Status: "indexed", IndexGeneration: "wiki-gen-b",
				Wiki: &model.WikiPageMetadata{
					PageType: "topic", Revision: 1, IndexedRevision: 1, Freshness: "fresh",
					SourceRefs: []model.WikiSourceRef{{DocumentID: srcB.ID, Checksum: "chk-b", Quote: "q-b"}},
				},
			},
		)
		kb.Wiki.Facts = append(kb.Wiki.Facts,
			model.WikiFact{
				ID: "fact-a", Entity: "PolicyA", Attribute: "Rule", Statement: "Rule A",
				Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "fact-gen-a",
				SourceRefs: []model.WikiSourceRef{{DocumentID: srcA.ID, Checksum: "chk-a", Quote: "q-a"}},
			},
			model.WikiFact{
				ID: "fact-b", Entity: "PolicyB", Attribute: "Rule", Statement: "Rule B",
				Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "fact-gen-b",
				SourceRefs: []model.WikiSourceRef{{DocumentID: srcB.ID, Checksum: "chk-b", Quote: "q-b"}},
			},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	mockQ.putPoint("pt-src-a", map[string]any{"document_id": "src-a", "document_kind": "source", "index_generation": "src-gen-a", "text": "src a"}, 0.9)
	mockQ.putPoint("pt-wiki-a", map[string]any{"document_id": "wiki-a", "document_kind": "wiki", "index_generation": "wiki-gen-a", "text": "wiki a"}, 0.9)
	mockQ.putPoint("pt-fact-a", map[string]any{"document_id": "fact-a", "document_kind": "fact", "index_generation": "fact-gen-a", "text": "fact a"}, 0.9)
	mockQ.putPoint("pt-src-b", map[string]any{"document_id": "src-b", "document_kind": "source", "index_generation": "src-gen-b", "text": "src b"}, 0.9)
	mockQ.putPoint("pt-wiki-b", map[string]any{"document_id": "wiki-b", "document_kind": "wiki", "index_generation": "wiki-gen-b", "text": "wiki b"}, 0.9)
	mockQ.putPoint("pt-fact-b", map[string]any{"document_id": "fact-b", "document_kind": "fact", "index_generation": "fact-gen-b", "text": "fact b"}, 0.9)

	if _, err := s.DeleteDocument(kbID, srcA.ID); err != nil {
		t.Fatalf("DeleteDocument(src-a) failed: %v", err)
	}

	if got := len(mockQ.pointsForDoc("src-a")); got != 0 {
		t.Fatalf("expected 0 Qdrant points for src-a, got %d", got)
	}
	if got := len(mockQ.pointsForDoc("wiki-a")); got != 0 {
		t.Fatalf("expected 0 Qdrant points for dependent wiki-a, got %d", got)
	}
	if got := len(mockQ.pointsForDoc("fact-a")); got != 0 {
		t.Fatalf("expected 0 Qdrant points for dependent fact-a, got %d", got)
	}
	if len(mockQ.pointsForDoc("src-b")) != 1 || len(mockQ.pointsForDoc("wiki-b")) != 1 || len(mockQ.pointsForDoc("fact-b")) != 1 {
		t.Fatalf("unrelated document/wiki/fact points were unexpectedly deleted")
	}

	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	for _, doc := range kb.Documents {
		if doc.ID == "wiki-a" {
			if doc.Wiki.Freshness != "missing-source" || doc.IndexGeneration != "" {
				t.Fatalf("expected wiki-a missing-source with empty IndexGeneration, got freshness=%q gen=%q", doc.Wiki.Freshness, doc.IndexGeneration)
			}
		}
		if doc.ID == "wiki-b" {
			if doc.Wiki.Freshness != "fresh" || doc.IndexGeneration != "wiki-gen-b" {
				t.Fatalf("expected wiki-b untouched, got freshness=%q gen=%q", doc.Wiki.Freshness, doc.IndexGeneration)
			}
		}
	}
	for _, fact := range kb.Wiki.Facts {
		if fact.ID == "fact-a" {
			if fact.Freshness != "missing-source" || fact.IndexGeneration != "" {
				t.Fatalf("expected fact-a missing-source with empty IndexGeneration, got freshness=%q gen=%q", fact.Freshness, fact.IndexGeneration)
			}
		}
		if fact.ID == "fact-b" {
			if fact.Freshness != "fresh" || fact.IndexGeneration != "fact-gen-b" {
				t.Fatalf("expected fact-b untouched, got freshness=%q gen=%q", fact.Freshness, fact.IndexGeneration)
			}
		}
	}
	if intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json"); len(intents) != 0 {
		t.Fatalf("expected 0 pending intents on successful delete, got %v", intents)
	}

	// Qdrant 停用时删除 src-b，应清空 IndexGeneration 并落盘待恢复清理意图，启用后 recoverIndexGenerations 清理。
	savedQdrant := s.qdrant
	s.qdrant = nil
	if _, err := s.DeleteDocument(kbID, srcB.ID); err != nil {
		t.Fatalf("DeleteDocument(src-b) with disabled qdrant failed: %v", err)
	}
	intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json")
	if len(intents) != 3 {
		t.Fatalf("expected 3 pending delete intents (src-b + wiki-b + fact-b) when qdrant disabled, got %d: %v", len(intents), intents)
	}
	s.qdrant = savedQdrant
	s.recoverIndexGenerations()
	if intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json"); len(intents) != 0 {
		t.Fatalf("expected all intents cleaned after recovery, got %v", intents)
	}
	if len(mockQ.pointsForDoc("src-b")) != 0 || len(mockQ.pointsForDoc("wiki-b")) != 0 || len(mockQ.pointsForDoc("fact-b")) != 0 {
		t.Fatalf("expected src-b, wiki-b and fact-b points deleted by recovery")
	}
}

// TestDeleteDocumentSaveFailureKeepsStateAndSkipsQdrantDelete 验证 DeleteDocument 状态保存失败时不删除 Qdrant 向量且保持内存文档完整。
func TestDeleteDocumentSaveFailureKeepsStateAndSkipsQdrantDelete(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	doc := s.AddDocument(kbID, model.Document{
		ID:              "doc-keep",
		KnowledgeBaseID: kbID,
		Name:            "keep.md",
		Kind:            "source",
		Status:          "indexed",
		IndexGeneration: "gen-keep-1",
	})
	mockQ.putPoint("pt-keep", map[string]any{
		"document_id":      doc.ID,
		"document_kind":    "source",
		"index_generation": doc.IndexGeneration,
		"text":             "keep me",
	}, 0.9)

	// 让 store.Save 必然失败。
	blocker := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	s.store = NewAppStateStore(filepath.Join(blocker, "state.json"))

	if _, err := s.DeleteDocument(kbID, doc.ID); err == nil {
		t.Fatal("expected DeleteDocument to fail when store.Save fails")
	}

	mockQ.mu.Lock()
	deleteCount := mockQ.deleteCount
	mockQ.mu.Unlock()
	if deleteCount != 0 {
		t.Fatalf("expected Qdrant delete never to be called on save failure, got %d calls", deleteCount)
	}
	if got := len(mockQ.pointsForDoc(doc.ID)); got != 1 {
		t.Fatalf("expected Qdrant points to remain intact, got %d", got)
	}
	stored, err := s.GetDocument(kbID, doc.ID)
	if err != nil {
		t.Fatalf("expected document to remain in memory after save failure: %v", err)
	}
	if stored.Status != "indexed" || stored.IndexGeneration != "gen-keep-1" {
		t.Fatalf("expected intact document metadata, got %+v", stored)
	}
}

// TestDeleteDocumentQdrantFailurePersistsDeleteIntent 验证状态落盘后 Qdrant 删除失败时写入 .indexes 待恢复意图，恢复后清理向量。
func TestDeleteDocumentQdrantFailurePersistsDeleteIntent(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	doc := s.AddDocument(kbID, model.Document{
		ID:              "doc-deferred-del",
		KnowledgeBaseID: kbID,
		Name:            "deferred.md",
		Kind:            "source",
		Status:          "indexed",
		IndexGeneration: "gen-del-1",
	})
	mockQ.putPoint("pt-del", map[string]any{
		"document_id":      doc.ID,
		"document_kind":    "source",
		"index_generation": doc.IndexGeneration,
		"text":             "to be deleted",
	}, 0.9)

	mockQ.mu.Lock()
	mockQ.failDelete = true
	mockQ.mu.Unlock()

	removed, err := s.DeleteDocument(kbID, doc.ID)
	if err != nil {
		t.Fatalf("expected DeleteDocument to succeed after state commit even when Qdrant delete fails, got: %v", err)
	}
	if removed.ID != doc.ID {
		t.Fatalf("expected removed document ID %q, got %q", doc.ID, removed.ID)
	}
	if _, err := s.GetDocument(kbID, doc.ID); err == nil {
		t.Fatal("expected document to be removed from in-memory state")
	}

	intents, err := filepath.Glob(s.store.Path() + ".indexes/*.json")
	if err != nil {
		t.Fatalf("glob intents: %v", err)
	}
	if len(intents) != 1 {
		t.Fatalf("expected 1 durable delete intent under .indexes, got %d: %v", len(intents), intents)
	}
	body, err := os.ReadFile(intents[0])
	if err != nil {
		t.Fatalf("read intent: %v", err)
	}
	var intent indexGenerationIntent
	if err := json.Unmarshal(body, &intent); err != nil {
		t.Fatalf("unmarshal intent: %v", err)
	}
	if !intent.DeleteAll || intent.DocumentID != doc.ID || intent.KnowledgeBaseID != kbID {
		t.Fatalf("unexpected delete intent payload: %+v", intent)
	}

	// Qdrant 恢复后，recoverIndexGenerations 应完成清理并删除意图文件。
	mockQ.mu.Lock()
	mockQ.failDelete = false
	mockQ.mu.Unlock()
	s.recoverIndexGenerations()

	if remaining, _ := filepath.Glob(s.store.Path() + ".indexes/*.json"); len(remaining) != 0 {
		t.Fatalf("expected delete intent removed after recovery, got %v", remaining)
	}
	if got := len(mockQ.pointsForDoc(doc.ID)); got != 0 {
		t.Fatalf("expected Qdrant points deleted after recovery, got %d", got)
	}
}

// TestRecordWikiSourceChangeCleansUpStaleWikiAndFactVectors 验证来源变更标 stale 时同步清理向量与 IndexGeneration，
// 失败时落盘待恢复意图，且恢复时不误删重新索引后的新代际。
func TestRecordWikiSourceChangeCleansUpStaleWikiAndFactVectors(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	src := s.AddDocument(kbID, model.Document{
		ID: "src-1", KnowledgeBaseID: kbID, Name: "spec.md", Kind: "source",
		ContentChecksum: "chk-v1", IndexGeneration: "src-gen-1", Status: "indexed",
	})
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Documents = append(kb.Documents, model.Document{
			ID: "wiki-1", KnowledgeBaseID: kbID, Name: "Wiki 1", Kind: "wiki", Status: "indexed", IndexGeneration: "wiki-gen-1",
			Wiki: &model.WikiPageMetadata{
				PageType: "topic", Revision: 1, IndexedRevision: 1, Freshness: "fresh",
				SourceRefs: []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-v1", Quote: "v1"}},
			},
		})
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID: "fact-1", Entity: "Spec", Attribute: "Limit", Statement: "Limit is 10",
			Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "fact-gen-1",
			SourceRefs: []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-v1", Quote: "v1"}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	mockQ.putPoint("pt-wiki-1", map[string]any{"document_id": "wiki-1", "document_kind": "wiki", "index_generation": "wiki-gen-1", "text": "wiki 1"}, 0.9)
	mockQ.putPoint("pt-fact-1", map[string]any{"document_id": "fact-1", "document_kind": "fact", "index_generation": "fact-gen-1", "text": "fact 1"}, 0.9)

	// 1. 正常路径：校验和变更，立即清理 wiki-1 和 fact-1 的 Qdrant 点并清空 IndexGeneration。
	updated := src
	updated.ContentChecksum = "chk-v2"
	if err := s.recordWikiSourceChange(updated); err != nil {
		t.Fatalf("recordWikiSourceChange failed: %v", err)
	}
	if len(mockQ.pointsForDoc("wiki-1")) != 0 || len(mockQ.pointsForDoc("fact-1")) != 0 {
		t.Fatalf("expected stale wiki-1 and fact-1 Qdrant points deleted immediately")
	}
	kb, _ := s.WikiSnapshot(kbID)
	for _, d := range kb.Documents {
		if d.ID == "wiki-1" && (d.Wiki.Freshness != "stale" || d.IndexGeneration != "") {
			t.Fatalf("expected wiki-1 stale with empty IndexGeneration, got %+v", d)
		}
	}
	if kb.Wiki.Facts[0].Freshness != "stale" || kb.Wiki.Facts[0].IndexGeneration != "" {
		t.Fatalf("expected fact-1 stale with empty IndexGeneration, got %+v", kb.Wiki.Facts[0])
	}

	// 2. Qdrant 503 失败路径：落盘待恢复意图；若恢复前 fact-1 已被重新索引为新代际，恢复只删旧代不误删新代。
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		for i := range kb.Documents {
			if kb.Documents[i].ID == "wiki-1" {
				kb.Documents[i].Wiki.Freshness = "fresh"
				kb.Documents[i].Wiki.SourceRefs = []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-v2", Quote: "v2"}}
				kb.Documents[i].IndexGeneration = "wiki-gen-2"
			}
		}
		kb.Wiki.Facts[0].Freshness = "fresh"
		kb.Wiki.Facts[0].SourceRefs = []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-v2", Quote: "v2"}}
		kb.Wiki.Facts[0].IndexGeneration = "fact-gen-2"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mockQ.putPoint("pt-wiki-2", map[string]any{"document_id": "wiki-1", "document_kind": "wiki", "index_generation": "wiki-gen-2", "text": "wiki 2"}, 0.9)
	mockQ.putPoint("pt-fact-2", map[string]any{"document_id": "fact-1", "document_kind": "fact", "index_generation": "fact-gen-2", "text": "fact 2"}, 0.9)

	mockQ.mu.Lock()
	mockQ.failDelete = true
	mockQ.mu.Unlock()

	updated.ContentChecksum = "chk-v3"
	if err := s.recordWikiSourceChange(updated); err != nil {
		t.Fatalf("recordWikiSourceChange with qdrant 503 should not fail state commit: %v", err)
	}
	intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json")
	if len(intents) != 2 {
		t.Fatalf("expected 2 persisted delete intents on qdrant 503, got %d", len(intents))
	}

	// 模拟 fact-1 在恢复前重新发布了 fact-gen-3，wiki-1 仍未重建。
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts[0].Freshness = "fresh"
		kb.Wiki.Facts[0].IndexGeneration = "fact-gen-3"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mockQ.putPoint("pt-fact-3", map[string]any{"document_id": "fact-1", "document_kind": "fact", "index_generation": "fact-gen-3", "text": "fact 3"}, 0.9)

	mockQ.mu.Lock()
	mockQ.failDelete = false
	mockQ.mu.Unlock()

	s.recoverIndexGenerations()
	if intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json"); len(intents) != 0 {
		t.Fatalf("expected all intents removed after recovery, got %v", intents)
	}
	if len(mockQ.pointsForDoc("wiki-1")) != 0 {
		t.Fatalf("expected wiki-1 points deleted after recovery, got %+v", mockQ.pointsForDoc("wiki-1"))
	}
	factPts := mockQ.pointsForDoc("fact-1")
	if len(factPts) != 1 || fmt.Sprint(factPts[0].Payload["index_generation"]) != "fact-gen-3" {
		t.Fatalf("expected recovery to delete fact-gen-2 while preserving fact-gen-3, got %+v", factPts)
	}
}

// TestSyncSingleWikiFactIndexRollbackOnCommitFailure 验证 commitWikiChange 落盘失败时回滚新代际 newGen，
// 保留原有已发布代际 oldGen。
func TestSyncSingleWikiFactIndexRollbackOnCommitFailure(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	src := s.AddDocument(kbID, model.Document{
		ID: "src-commit-fail", KnowledgeBaseID: kbID, Name: "doc.md", Kind: "source",
		ContentChecksum: "chk-1", Status: "indexed",
	})
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID: "fact-commit-fail", Entity: "Billing", Attribute: "Cycle", Statement: "Monthly billing",
			Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "old-fact-gen",
			SourceRefs: []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-1", Quote: "Monthly"}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mockQ.putPoint("pt-old", map[string]any{
		"document_id": "fact-commit-fail", "document_kind": "fact", "index_generation": "old-fact-gen", "text": "Monthly billing",
	}, 0.9)

	// 阻塞 state.json 写入以触发 commitWikiChange 失败；先确保 .indexes 目录可写或仅让 state.json 失败。
	// 通过将 s.store 指向一个路径，在 upsert 钩子中把 store 切换为不可写路径，以模拟提交阶段失败。
	blocker := filepath.Join(t.TempDir(), "blocked-file")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	origStore := s.store
	mockQ.mu.Lock()
	mockQ.onUpsertHook = func(_ []scoredMockPoint) {
		s.stateSaveMu.Lock()
		s.store = NewAppStateStore(filepath.Join(blocker, "state.json"))
		s.stateSaveMu.Unlock()
	}
	mockQ.mu.Unlock()

	err := s.syncSingleWikiFactIndex(kbID, "fact-commit-fail")
	s.stateSaveMu.Lock()
	s.store = origStore
	s.stateSaveMu.Unlock()

	if err == nil {
		t.Fatalf("expected syncSingleWikiFactIndex to fail when commitWikiChange fails")
	}
	pts := mockQ.pointsForDoc("fact-commit-fail")
	if len(pts) != 1 || fmt.Sprint(pts[0].Payload["index_generation"]) != "old-fact-gen" {
		t.Fatalf("expected newGen rolled back and old-fact-gen preserved, got %+v", pts)
	}
}

// TestSyncSingleWikiFactIndexRollbackOnConcurrentStatusChange 验证 upsert 后、commit 前事实被并发标为 superseded，
// 不会发布 newGen 且会立刻回滚已写入 Qdrant 的 newGen 向量。
func TestSyncSingleWikiFactIndexRollbackOnConcurrentStatusChange(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	src := s.AddDocument(kbID, model.Document{
		ID: "src-concurrent", KnowledgeBaseID: kbID, Name: "doc.md", Kind: "source",
		ContentChecksum: "chk-1", Status: "indexed",
	})
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID: "fact-concurrent", Entity: "Auth", Attribute: "Method", Statement: "Use Token",
			Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "old-gen",
			SourceRefs: []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-1", Quote: "Token"}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mockQ.putPoint("pt-old", map[string]any{
		"document_id": "fact-concurrent", "document_kind": "fact", "index_generation": "old-gen", "text": "Use Token",
	}, 0.9)

	// 在 Qdrant upsert 期间并发将事实改为 superseded 并清空代际（也同时验证 Qdrant 网络请求期间未持有 state.Mu）。
	mockQ.mu.Lock()
	mockQ.onUpsertHook = func(_ []scoredMockPoint) {
		if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
			for i := range kb.Wiki.Facts {
				if kb.Wiki.Facts[i].ID == "fact-concurrent" {
					kb.Wiki.Facts[i].Status = WikiFactStatusSuperseded
					kb.Wiki.Facts[i].IndexGeneration = ""
				}
			}
			return nil
		}); err != nil {
			t.Errorf("concurrent status update failed: %v", err)
		}
	}
	mockQ.mu.Unlock()

	if err := s.syncSingleWikiFactIndex(kbID, "fact-concurrent"); err != nil {
		t.Fatalf("syncSingleWikiFactIndex returned unexpected error: %v", err)
	}
	kb, _ := s.WikiSnapshot(kbID)
	if kb.Wiki.Facts[0].IndexGeneration != "" {
		t.Fatalf("expected superseded fact IndexGeneration to remain empty, got %q", kb.Wiki.Facts[0].IndexGeneration)
	}
	if pts := mockQ.pointsForDoc("fact-concurrent"); len(pts) != 0 {
		t.Fatalf("expected newGen and old-gen points rolled back/cleaned for superseded fact, got %+v", pts)
	}
}

// TestSyncSingleWikiFactIndexRetainsIntentOnOldGenDeleteFailure 验证旧代删除失败时保留 .indexes 意图文件，
// 重启后 recoverIndexGenerations 精准删除 oldGen 并保留 newGen。
func TestSyncSingleWikiFactIndexRetainsIntentOnOldGenDeleteFailure(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	src := s.AddDocument(kbID, model.Document{
		ID: "src-oldgen", KnowledgeBaseID: kbID, Name: "doc.md", Kind: "source",
		ContentChecksum: "chk-1", Status: "indexed",
	})
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID: "fact-oldgen", Entity: "SLA", Attribute: "Timeout", Statement: "Timeout is 5s",
			Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "gen-old",
			SourceRefs: []model.WikiSourceRef{{DocumentID: src.ID, Checksum: "chk-1", Quote: "5s"}},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mockQ.putPoint("pt-old", map[string]any{
		"document_id": "fact-oldgen", "document_kind": "fact", "index_generation": "gen-old", "text": "Timeout is 5s",
	}, 0.9)

	mockQ.mu.Lock()
	mockQ.failDelete = true
	mockQ.mu.Unlock()

	if err := s.syncSingleWikiFactIndex(kbID, "fact-oldgen"); err != nil {
		t.Fatalf("syncSingleWikiFactIndex failed: %v", err)
	}
	kb, _ := s.WikiSnapshot(kbID)
	newGen := kb.Wiki.Facts[0].IndexGeneration
	if newGen == "" || newGen == "gen-old" {
		t.Fatalf("expected new generation committed, got %q", newGen)
	}

	// 旧代删除失败后，意图文件必须留在 .indexes 目录中。
	intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json")
	if len(intents) != 1 {
		t.Fatalf("expected 1 retained intent file after oldGen delete failure, got %v", intents)
	}
	if len(mockQ.pointsForDoc("fact-oldgen")) != 2 {
		t.Fatalf("expected both old and new points in qdrant before recovery, got %+v", mockQ.pointsForDoc("fact-oldgen"))
	}

	// 恢复 Qdrant 后运行 recoverIndexGenerations，应删除 gen-old、保留 newGen 并移除意图文件。
	mockQ.mu.Lock()
	mockQ.failDelete = false
	mockQ.mu.Unlock()

	s.recoverIndexGenerations()
	if intents, _ := filepath.Glob(s.store.Path() + ".indexes/*.json"); len(intents) != 0 {
		t.Fatalf("expected intent file removed after recovery, got %v", intents)
	}
	pts := mockQ.pointsForDoc("fact-oldgen")
	if len(pts) != 1 || fmt.Sprint(pts[0].Payload["index_generation"]) != newGen {
		t.Fatalf("expected only newGen %q left in qdrant after recovery, got %+v", newGen, pts)
	}
}

// TestAutoModeFactRecallNotCrowdedOutAfterEditsAndDeletions 验证反复编辑/删除来源文档后，
// 失效事实与 Wiki 向量不会挤占 RetrievalScopeAuto 的 12 候选窗口，活跃事实可稳定召回。
func TestAutoModeFactRecallNotCrowdedOutAfterEditsAndDeletions(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)

	// 创建 20 个即将被编辑或删除的来源文档（超过 ragFactCandidateCapInAuto=12），
	// 并赋予极高分数 0.99，如果向量未清理将完全占满 12 候选窗口。
	for i := 0; i < 20; i++ {
		srcID := fmt.Sprintf("src-churn-%02d", i)
		factID := fmt.Sprintf("fact-churn-%02d", i)
		wikiID := fmt.Sprintf("wiki-churn-%02d", i)
		chk := fmt.Sprintf("chk-churn-%02d", i)
		s.AddDocument(kbID, model.Document{
			ID: srcID, KnowledgeBaseID: kbID, Name: srcID + ".md", Kind: "source",
			ContentChecksum: chk, IndexGeneration: "gen-" + srcID, Status: "indexed",
		})
		if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
			kb.Documents = append(kb.Documents, model.Document{
				ID: wikiID, KnowledgeBaseID: kbID, Name: wikiID, Kind: "wiki", Status: "indexed", IndexGeneration: "gen-" + wikiID,
				Wiki: &model.WikiPageMetadata{
					PageType: "topic", Revision: 1, IndexedRevision: 1, Freshness: "fresh",
					SourceRefs: []model.WikiSourceRef{{DocumentID: srcID, Checksum: chk, Quote: "q"}},
				},
			})
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID: factID, Entity: "OldEntity", Attribute: fmt.Sprintf("Attr%02d", i), Statement: fmt.Sprintf("Obsolete fact %02d", i),
				Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "gen-" + factID,
				SourceRefs: []model.WikiSourceRef{{DocumentID: srcID, Checksum: chk, Quote: "q"}},
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		mockQ.putPoint("pt-"+srcID, map[string]any{"document_id": srcID, "document_kind": "source", "index_generation": "gen-" + srcID, "text": "source " + srcID, "chunk_id": srcID + "-0"}, 0.99)
		mockQ.putPoint("pt-"+factID, map[string]any{"document_id": factID, "document_kind": "fact", "index_generation": "gen-" + factID, "text": "obsolete fact " + factID, "chunk_id": factID + "-0"}, 0.99)
		mockQ.putPoint("pt-"+wikiID, map[string]any{"document_id": wikiID, "document_kind": "wiki", "index_generation": "gen-" + wikiID, "wiki_revision": float64(1), "text": "obsolete wiki " + wikiID, "chunk_id": wikiID + "-0"}, 0.99)
	}

	// 创建 5 个有效活跃来源 + 5 条活跃事实 + 3 个活跃 Wiki 页，分数略低（0.80）。
	for i := 0; i < 5; i++ {
		srcID := fmt.Sprintf("src-live-%02d", i)
		factID := fmt.Sprintf("fact-live-%02d", i)
		chk := fmt.Sprintf("chk-live-%02d", i)
		s.AddDocument(kbID, model.Document{
			ID: srcID, KnowledgeBaseID: kbID, Name: srcID + ".md", Kind: "source",
			ContentChecksum: chk, IndexGeneration: "gen-" + srcID, Status: "indexed",
		})
		if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID: factID, Entity: "LiveEntity", Attribute: fmt.Sprintf("Rule%02d", i), Statement: fmt.Sprintf("Active fact %02d", i),
				Status: WikiFactStatusActive, Freshness: "fresh", IndexGeneration: "gen-" + factID,
				SourceRefs: []model.WikiSourceRef{{DocumentID: srcID, Checksum: chk, Quote: "live"}},
			})
			if i < 3 {
				wikiID := fmt.Sprintf("wiki-live-%02d", i)
				kb.Documents = append(kb.Documents, model.Document{
					ID: wikiID, KnowledgeBaseID: kbID, Name: wikiID, Kind: "wiki", Status: "indexed", IndexGeneration: "gen-" + wikiID,
					Wiki: &model.WikiPageMetadata{
						PageType: "topic", Revision: 1, IndexedRevision: 1, Freshness: "fresh",
						SourceRefs: []model.WikiSourceRef{{DocumentID: srcID, Checksum: chk, Quote: "live"}},
					},
				})
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		mockQ.putPoint("pt-"+srcID, map[string]any{"document_id": srcID, "document_kind": "source", "index_generation": "gen-" + srcID, "text": "live source " + srcID, "chunk_id": srcID + "-0"}, 0.80)
		mockQ.putPoint("pt-"+factID, map[string]any{"document_id": factID, "document_kind": "fact", "index_generation": "gen-" + factID, "text": "active fact " + factID, "chunk_id": factID + "-0"}, 0.80)
		if i < 3 {
			wikiID := fmt.Sprintf("wiki-live-%02d", i)
			mockQ.putPoint("pt-"+wikiID, map[string]any{"document_id": wikiID, "document_kind": "wiki", "index_generation": "gen-" + wikiID, "wiki_revision": float64(1), "text": "active wiki " + wikiID, "chunk_id": wikiID + "-0"}, 0.80)
		}
	}

	// 编辑前 10 个来源文档，删除后 10 个来源文档。
	for i := 0; i < 10; i++ {
		srcID := fmt.Sprintf("src-churn-%02d", i)
		doc, err := s.GetDocument(kbID, srcID)
		if err != nil {
			t.Fatal(err)
		}
		doc.ContentChecksum = fmt.Sprintf("chk-edited-%02d", i)
		if err := s.recordWikiSourceChange(doc); err != nil {
			t.Fatalf("recordWikiSourceChange(%s): %v", srcID, err)
		}
	}
	for i := 10; i < 20; i++ {
		srcID := fmt.Sprintf("src-churn-%02d", i)
		if _, err := s.DeleteDocument(kbID, srcID); err != nil {
			t.Fatalf("DeleteDocument(%s): %v", srcID, err)
		}
	}

	// 验证 Qdrant 中不再残留任何已失效的 fact 或 wiki 向量。
	for _, pt := range mockQ.allPoints() {
		docID := fmt.Sprint(pt.Payload["document_id"])
		if strings.HasPrefix(docID, "fact-churn-") || strings.HasPrefix(docID, "wiki-churn-") {
			t.Fatalf("zombie vector leaked in Qdrant: %s (%+v)", docID, pt.Payload)
		}
	}

	// 执行 RetrievalScopeAuto 候选召回，全部 5 条活跃事实与 3 个活跃 Wiki 页都应进入召回窗口。
	candidates, err := s.collectCandidates(
		[]string{kbID},
		model.ChatCompletionRequest{KnowledgeBaseID: kbID, RetrievalScope: RetrievalScopeAuto},
		[]float64{1, 0, 0},
		24,
		false,
		"查询业务规则",
	)
	if err != nil {
		t.Fatalf("collectCandidates failed: %v", err)
	}
	liveFacts := 0
	liveWikis := 0
	for _, item := range candidates {
		if item.Kind == "fact" && strings.HasPrefix(item.DocumentID, "fact-live-") {
			liveFacts++
		}
		if item.Kind == "wiki" && strings.HasPrefix(item.DocumentID, "wiki-live-") {
			liveWikis++
		}
	}
	if liveFacts != 5 {
		t.Fatalf("expected all 5 active facts recalled in auto mode without crowding out, got %d (total candidates=%d)", liveFacts, len(candidates))
	}
	if liveWikis != 3 {
		t.Fatalf("expected all 3 active wiki pages recalled in auto mode without crowding out, got %d", liveWikis)
	}
}

// TestInvalidatedVectorCleanupKeepsInFlightGeneration 验证清理失效向量时，不误删另一任务已写入但尚未发布的新代际。
func TestInvalidatedVectorCleanupKeepsInFlightGeneration(t *testing.T) {
	mockQ := newStatefulMockQdrant(t, 3)
	embedSrv := newStaticEmbeddingServer(t, []float64{1, 0, 0})
	s, kbID := newVectorTestService(t, mockQ, embedSrv.URL)
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Documents = append(kb.Documents, model.Document{
			ID: "wiki-x", KnowledgeBaseID: kbID, Name: "Wiki X", Kind: "wiki", Status: "processing",
			Wiki: &model.WikiPageMetadata{PageType: "topic", Revision: 2, IndexedRevision: 1, Freshness: "fresh"},
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	mockQ.putPoint("pt-old", map[string]any{"document_id": "wiki-x", "index_generation": "gen-old"}, 0.9)
	mockQ.putPoint("pt-new", map[string]any{"document_id": "wiki-x", "index_generation": "gen-new"}, 0.9)

	s.cleanupInvalidatedVectors(kbID, []invalidatedVectorTarget{{TargetKind: indexTargetDocument, DocumentID: "wiki-x", Previous: "gen-old"}})

	points := mockQ.pointsForDoc("wiki-x")
	if len(points) != 1 || points[0].ID != "pt-new" {
		t.Fatalf("expected only in-flight generation to survive, got %+v", points)
	}
}
