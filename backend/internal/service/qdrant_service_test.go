package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ai-localbase/internal/model"
)

func TestQdrantEnsureCollectionAcceptsExistingMatchingSchema(t *testing.T) {
	var putCalled bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/collections/kb_kb-1" {
			writeQdrantCollectionInfo(t, w, 1024, "Cosine")
			return
		}
		if r.Method == http.MethodPut && r.URL.Path == "/collections/kb_kb-1" {
			putCalled = true
			http.Error(w, "collection already exists", http.StatusConflict)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	qdrant := NewQdrantService(model.ServerConfig{
		QdrantURL:              server.URL,
		QdrantCollectionPrefix: "kb_",
		QdrantVectorSize:       1024,
		QdrantDistance:         "Cosine",
	})

	if err := qdrant.EnsureCollection(context.Background(), "kb-1"); err != nil {
		t.Fatalf("ensure existing collection: %v", err)
	}
	if putCalled {
		t.Fatal("expected existing matching collection to be reused without PUT")
	}
}

func TestQdrantEnsureCollectionRejectsExistingDimensionMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/collections/kb_kb-1" {
			writeQdrantCollectionInfo(t, w, 768, "Cosine")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)

	qdrant := NewQdrantService(model.ServerConfig{
		QdrantURL:              server.URL,
		QdrantCollectionPrefix: "kb_",
		QdrantVectorSize:       1024,
		QdrantDistance:         "Cosine",
	})

	err := qdrant.EnsureCollection(context.Background(), "kb-1")
	if err == nil {
		t.Fatal("expected collection schema mismatch error")
	}
	if !strings.Contains(err.Error(), "qdrant collection schema mismatch") {
		t.Fatalf("expected schema mismatch error, got %v", err)
	}
}

func TestQdrantEnsureCollectionCreatesNamedDenseAndSparseSchema(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/collections/kb_kb-1":
			http.NotFound(w, r)
		case r.Method == http.MethodPut && r.URL.Path == "/collections/kb_kb-1":
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Fatalf("decode collection request: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	qdrant := newQdrantTestService(server.URL)
	if err := qdrant.EnsureCollection(context.Background(), "kb-1"); err != nil {
		t.Fatalf("ensure new collection: %v", err)
	}

	vectors, ok := requestBody["vectors"].(map[string]any)
	if !ok || vectors["dense"] == nil {
		t.Fatalf("expected named dense vector schema, got %#v", requestBody)
	}
	sparseVectors, ok := requestBody["sparse_vectors"].(map[string]any)
	if !ok || sparseVectors["sparse"] == nil {
		t.Fatalf("expected named sparse vector schema, got %#v", requestBody)
	}
}

func TestQdrantUpsertUsesLegacyDenseVectorForLegacyCollection(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/collections/kb_kb-1":
			writeQdrantCollectionInfo(t, w, 1024, "Cosine")
		case r.Method == http.MethodPut && r.URL.Path == "/collections/kb_kb-1/points":
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Fatalf("decode point request: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	qdrant := newQdrantTestService(server.URL)
	err := qdrant.UpsertPoints(context.Background(), "kb-1", []QdrantPoint{{
		ID:           "point-1",
		Vector:       make([]float64, 1024),
		SparseVector: SparseVector{Indices: []uint32{3}, Values: []float32{1}},
	}})
	if err != nil {
		t.Fatalf("upsert legacy point: %v", err)
	}

	points := requestBody["points"].([]any)
	vector := points[0].(map[string]any)["vector"]
	if _, ok := vector.([]any); !ok {
		t.Fatalf("expected unnamed dense vector array, got %#v", vector)
	}
}

func TestQdrantUpsertUsesNamedDenseAndSparseVectors(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/collections/kb_kb-1":
			writeQdrantNamedCollectionInfo(t, w, 1024, "Cosine", true)
		case r.Method == http.MethodPut && r.URL.Path == "/collections/kb_kb-1/points":
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Fatalf("decode point request: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	qdrant := newQdrantTestService(server.URL)
	err := qdrant.UpsertPoints(context.Background(), "kb-1", []QdrantPoint{{
		ID:           "point-1",
		Vector:       make([]float64, 1024),
		SparseVector: SparseVector{Indices: []uint32{3}, Values: []float32{1}},
	}})
	if err != nil {
		t.Fatalf("upsert named point: %v", err)
	}

	points := requestBody["points"].([]any)
	vectors := points[0].(map[string]any)["vector"].(map[string]any)
	if _, ok := vectors["dense"].([]any); !ok {
		t.Fatalf("expected named dense vector, got %#v", vectors)
	}
	if _, ok := vectors["sparse"].(map[string]any); !ok {
		t.Fatalf("expected named sparse vector, got %#v", vectors)
	}
}

func TestQdrantSearchFallsBackToLegacyOnlyForCompatibilityError(t *testing.T) {
	var legacySearchCalled bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/collections/kb_kb-1/points/query":
			http.Error(w, "unknown vector name dense", http.StatusBadRequest)
		case "/collections/kb_kb-1/points/search":
			legacySearchCalled = true
			writeQdrantSearchResponse(t, w, false)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	results, err := newQdrantTestService(server.URL).Search(
		context.Background(),
		"kb-1",
		make([]float64, 1024),
		5,
		nil,
	)
	if err != nil {
		t.Fatalf("search legacy collection: %v", err)
	}
	if !legacySearchCalled || len(results) != 1 || results[0].ID != "point-1" {
		t.Fatalf("expected legacy result, got %#v", results)
	}
}

func TestQdrantSearchReadsNamedQueryResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/collections/kb_kb-1/points/query" {
			http.NotFound(w, r)
			return
		}
		writeQdrantSearchResponse(t, w, true)
	}))
	t.Cleanup(server.Close)

	results, err := newQdrantTestService(server.URL).Search(
		context.Background(),
		"kb-1",
		make([]float64, 1024),
		5,
		nil,
	)
	if err != nil {
		t.Fatalf("search named collection: %v", err)
	}
	if len(results) != 1 || results[0].ID != "point-1" {
		t.Fatalf("unexpected query result: %#v", results)
	}
}

func TestQdrantHybridReturnsDenseWhenSparseQueryFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body qdrantQueryRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode query request: %v", err)
		}
		if body.Using == qdrantSparseVectorName {
			http.Error(w, "sparse vector unavailable", http.StatusBadRequest)
			return
		}
		writeQdrantSearchResponse(t, w, true)
	}))
	t.Cleanup(server.Close)

	results, err := newQdrantTestService(server.URL).SearchHybrid(context.Background(), HybridSearchParams{
		CollectionName: "kb-1",
		DenseVector:    make([]float32, 1024),
		SparseVector:   SparseVector{Indices: []uint32{1}, Values: []float32{1}},
		TopK:           5,
	})
	if err != nil {
		t.Fatalf("hybrid search: %v", err)
	}
	if len(results) != 1 || results[0].ID != "point-1" {
		t.Fatalf("expected dense fallback result, got %#v", results)
	}
}

func TestRRFFusionAddsRetrievalChannelMetadata(t *testing.T) {
	results := rrfFusion(
		[]SearchResult{{ID: "shared", Payload: map[string]any{"text": "dense"}}},
		[]SearchResult{{ID: "shared", Payload: map[string]any{"text": "sparse"}}},
		5,
	)
	if len(results) != 1 {
		t.Fatalf("expected one fused result, got %#v", results)
	}
	channels, ok := results[0].Payload[qdrantPayloadRetrievalChannels].([]string)
	if !ok || strings.Join(channels, ",") != "dense,sparse" {
		t.Fatalf("unexpected retrieval channels: %#v", results[0].Payload)
	}
	if results[0].Payload[qdrantPayloadRetrievalChannel] != qdrantRetrievalChannelBoth {
		t.Fatalf("unexpected retrieval channel provenance: %#v", results[0].Payload)
	}
	if results[0].Payload[qdrantPayloadDenseRank] != 1 || results[0].Payload[qdrantPayloadSparseRank] != 1 {
		t.Fatalf("unexpected rank metadata: %#v", results[0].Payload)
	}
}

func TestQdrantEnsureCollectionSetsSparseIDFModifierAndAcceptsLegacySchema(t *testing.T) {
	var requestBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/collections/kb_new":
			http.NotFound(w, r)
		case r.Method == http.MethodPut && r.URL.Path == "/collections/kb_new":
			if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
				t.Fatalf("decode collection request: %v", err)
			}
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/collections/kb_legacy_named":
			writeQdrantNamedCollectionInfo(t, w, 1024, "Cosine", true)
		case r.Method == http.MethodGet && r.URL.Path == "/collections/kb_legacy_unnamed":
			writeQdrantCollectionInfo(t, w, 1024, "Cosine")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)

	qdrant := newQdrantTestService(server.URL)
	if err := qdrant.EnsureCollection(context.Background(), "new"); err != nil {
		t.Fatalf("ensure new collection: %v", err)
	}

	sparseVectors, ok := requestBody["sparse_vectors"].(map[string]any)
	if !ok {
		t.Fatalf("expected sparse_vectors in create payload, got %#v", requestBody)
	}
	sparseCfg, ok := sparseVectors["sparse"].(map[string]any)
	if !ok || sparseCfg["modifier"] != "idf" {
		t.Fatalf("expected sparse vector modifier=idf, got %#v", sparseVectors)
	}

	// 历史具名集合（无 modifier）与历史未命名集合均应保持兼容可读。
	legacyNamed, err := qdrant.getCollectionSchema(context.Background(), "kb_legacy_named")
	if err != nil || legacyNamed.Mode != qdrantCollectionNamed || !legacyNamed.HasSparse {
		t.Fatalf("expected legacy named collection without IDF to be accepted, got schema=%+v err=%v", legacyNamed, err)
	}
	if err := qdrant.EnsureCollection(context.Background(), "legacy_named"); err != nil {
		t.Fatalf("ensure legacy named collection: %v", err)
	}
	legacyUnnamed, err := qdrant.getCollectionSchema(context.Background(), "kb_legacy_unnamed")
	if err != nil || legacyUnnamed.Mode != qdrantCollectionLegacyUnnamed || legacyUnnamed.HasSparse {
		t.Fatalf("expected legacy unnamed collection to be accepted, got schema=%+v err=%v", legacyUnnamed, err)
	}
	if err := qdrant.EnsureCollection(context.Background(), "legacy_unnamed"); err != nil {
		t.Fatalf("ensure legacy unnamed collection: %v", err)
	}
}

func TestQdrantHybridSlicesDenseResultsToTopKOnSparseFallback(t *testing.T) {
	densePoints := []map[string]any{
		{"id": "point-1", "score": 0.95, "payload": map[string]any{"text": "doc 1"}},
		{"id": "point-2", "score": 0.90, "payload": map[string]any{"text": "doc 2"}},
		{"id": "point-3", "score": 0.85, "payload": map[string]any{"text": "doc 3"}},
		{"id": "point-4", "score": 0.80, "payload": map[string]any{"text": "doc 4"}},
		{"id": "point-5", "score": 0.75, "payload": map[string]any{"text": "doc 5"}},
		{"id": "point-6", "score": 0.70, "payload": map[string]any{"text": "doc 6"}},
	}

	for _, tc := range []struct {
		name        string
		sparseError bool
	}{
		{name: "sparse error", sparseError: true},
		{name: "empty sparse results", sparseError: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body qdrantQueryRequest
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatalf("decode query request: %v", err)
				}
				if body.Using == qdrantSparseVectorName {
					if tc.sparseError {
						http.Error(w, "sparse query failed", http.StatusBadRequest)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": []map[string]any{}}})
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": densePoints}})
			}))
			t.Cleanup(server.Close)

			results, err := newQdrantTestService(server.URL).SearchHybrid(context.Background(), HybridSearchParams{
				CollectionName: "kb-1",
				DenseVector:    make([]float32, 1024),
				SparseVector:   SparseVector{Indices: []uint32{1}, Values: []float32{1}},
				TopK:           3,
			})
			if err != nil {
				t.Fatalf("hybrid search fallback failed: %v", err)
			}
			if len(results) != 3 {
				t.Fatalf("expected fallback results truncated to topK=3, got %d", len(results))
			}
			if results[0].ID != "point-1" || results[2].ID != "point-3" {
				t.Fatalf("unexpected fallback result order: %#v", results)
			}
		})
	}
}

func TestRRFFusionCalibratesScoresAndRecordsProvenance(t *testing.T) {
	dense := []SearchResult{
		{ID: "both", Score: 0.80, Payload: map[string]any{"text": "dual hit"}},
		{ID: "dense-only", Score: 0.78, Payload: map[string]any{"text": "dense hit"}},
	}
	sparse := []SearchResult{
		{ID: "both", Score: 8.5, Payload: map[string]any{"text": "dual hit"}},
		{ID: "sparse-only", Score: 7.2, Payload: map[string]any{"text": "sparse hit"}},
	}

	merged := rrfFusion(dense, sparse, 5)
	if len(merged) != 3 {
		t.Fatalf("expected 3 fused results, got %d", len(merged))
	}
	if merged[0].ID != "both" {
		t.Fatalf("expected dual-channel hit to rank first, got %s", merged[0].ID)
	}

	byID := make(map[string]SearchResult, len(merged))
	for _, item := range merged {
		byID[item.ID] = item
		if item.Score <= 0 || item.Score > 1 {
			t.Fatalf("expected calibrated score in (0, 1] for %s, got %f", item.ID, item.Score)
		}
		rrfScore, ok := item.Payload[qdrantPayloadRRFScore].(float64)
		if !ok || rrfScore <= 0 {
			t.Fatalf("expected positive retrieval_rrf_score for %s, got %#v", item.ID, item.Payload[qdrantPayloadRRFScore])
		}
	}

	if byID["both"].Payload[qdrantPayloadRetrievalChannel] != qdrantRetrievalChannelBoth {
		t.Fatalf("expected both channel provenance, got %#v", byID["both"].Payload)
	}
	if byID["dense-only"].Payload[qdrantPayloadRetrievalChannel] != qdrantDenseVectorName {
		t.Fatalf("expected dense channel provenance, got %#v", byID["dense-only"].Payload)
	}
	if byID["sparse-only"].Payload[qdrantPayloadRetrievalChannel] != qdrantSparseVectorName {
		t.Fatalf("expected sparse channel provenance, got %#v", byID["sparse-only"].Payload)
	}
	if byID["sparse-only"].Payload[qdrantPayloadDenseScore] != 0.0 {
		t.Fatalf("expected sparse-only retrieval_dense_score=0.0, got %#v", byID["sparse-only"].Payload[qdrantPayloadDenseScore])
	}
	if byID["sparse-only"].Score <= 0.4 {
		t.Fatalf("expected non-zero calibrated score for sparse-only hit, got %f", byID["sparse-only"].Score)
	}
	if byID["both"].Score <= byID["dense-only"].Score {
		t.Fatalf("expected dual-channel score (%f) > dense-only score (%f)", byID["both"].Score, byID["dense-only"].Score)
	}
}

func newQdrantTestService(serverURL string) *QdrantService {
	return NewQdrantService(model.ServerConfig{
		QdrantURL:              serverURL,
		QdrantCollectionPrefix: "kb_",
		QdrantVectorSize:       1024,
		QdrantDistance:         "Cosine",
	})
}

func writeQdrantCollectionInfo(t *testing.T, w http.ResponseWriter, size int, distance string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	err := json.NewEncoder(w).Encode(map[string]any{
		"result": map[string]any{
			"config": map[string]any{
				"params": map[string]any{
					"vectors": map[string]any{
						"size":     size,
						"distance": distance,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("encode qdrant collection info: %v", err)
	}
}

func writeQdrantNamedCollectionInfo(t *testing.T, w http.ResponseWriter, size int, distance string, sparse bool) {
	t.Helper()
	params := map[string]any{
		"vectors": map[string]any{
			"dense": map[string]any{
				"size":     size,
				"distance": distance,
			},
		},
	}
	if sparse {
		params["sparse_vectors"] = map[string]any{"sparse": map[string]any{}}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{
		"result": map[string]any{
			"config": map[string]any{
				"params": params,
			},
		},
	}); err != nil {
		t.Fatalf("encode named qdrant collection info: %v", err)
	}
}

func writeQdrantSearchResponse(t *testing.T, w http.ResponseWriter, queryStyle bool) {
	t.Helper()
	points := []map[string]any{{
		"id":      "point-1",
		"score":   0.9,
		"payload": map[string]any{"text": "result"},
	}}
	result := any(points)
	if queryStyle {
		result = map[string]any{"points": points}
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"result": result}); err != nil {
		t.Fatalf("encode qdrant search response: %v", err)
	}
}

// TestUpsertDocumentChunksRecreatesMissingCollection 覆盖集合丢失补建、知识库已删不补建、补建途中删库须清理。
func TestUpsertDocumentChunksRecreatesMissingCollection(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		deleteBefore, deleteDuring bool
		wantErr, wantExists        bool
		wantCreates                int
	}{
		{name: "recreate", wantExists: true, wantCreates: 1},
		{name: "deleted before write", deleteBefore: true, wantErr: true},
		{name: "deleted during recreate", deleteDuring: true, wantErr: true, wantCreates: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: t.TempDir()})
			defer s.Close()
			kbID := s.ListKnowledgeBases()[0].ID
			removeKB := func() {
				s.state.Mu.Lock()
				delete(s.state.KnowledgeBases, kbID)
				s.state.Mu.Unlock()
			}
			exists, creates, upserts := false, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points"):
					upserts++
				case r.Method == http.MethodPut:
					if tc.deleteDuring {
						removeKB()
					}
					exists = true
					creates++
				case r.Method == http.MethodDelete:
					exists = false
				case r.Method == http.MethodGet && exists:
					writeQdrantNamedCollectionInfo(t, w, 3, "Cosine", true)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			s.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: server.URL, QdrantVectorSize: 3})
			if tc.deleteBefore {
				removeKB()
			}
			err := s.upsertDocumentChunks(kbID, []DocumentChunk{{ID: "c1", KnowledgeBaseID: kbID, DocumentID: "d1", Text: "hello"}}, [][]float64{{1, 0, 0}})
			if (err != nil) != tc.wantErr {
				t.Fatalf("unexpected error: %v", err)
			}
			if exists != tc.wantExists || creates != tc.wantCreates {
				t.Fatalf("exists=%v creates=%d", exists, creates)
			}
			if !tc.wantErr && upserts != 1 {
				t.Fatalf("expected one upsert, got %d", upserts)
			}
		})
	}
}

// TestQdrantDeletePointsByDocumentID 验证等待删除完成、集合缺失视为成功、其他错误照常上报。
func TestQdrantDeletePointsByDocumentID(t *testing.T) {
	for status, wantErr := range map[int]bool{
		http.StatusOK:                  false,
		http.StatusNotFound:            false,
		http.StatusInternalServerError: true,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/collections/kb_kb-1/points/delete" || r.URL.Query().Get("wait") != "true" {
				t.Errorf("unexpected delete request: %s", r.URL)
			}
			w.WriteHeader(status)
		}))
		err := newQdrantTestService(server.URL).DeletePointsByDocumentID(context.Background(), "kb-1", "doc-1")
		server.Close()
		if (err != nil) != wantErr {
			t.Errorf("status %d: unexpected error %v", status, err)
		}
	}
}
