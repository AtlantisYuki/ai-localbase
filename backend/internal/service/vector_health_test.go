package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"ai-localbase/internal/model"
)

// TestDocumentVectorHealth 验证实测零值、缺失集合及异常不会被本地分块数替代，并能从读回内容识别零向量。
func TestDocumentVectorHealth(t *testing.T) {
	const twoPoints = `{"result":{"count":2}}`
	for _, test := range []struct {
		name             string
		collectionStatus int
		size             int
		named            bool
		countBody        string
		scrollStatus     int
		scrollBody       string
		source, status   string
		count            int
		scrollCalls      int32
	}{
		{name: "actual", collectionStatus: 200, size: 3, countBody: twoPoints, scrollStatus: 200,
			scrollBody: `{"result":{"points":[{"id":1,"vector":[0,0.6,0.8]},{"id":2,"vector":[1,0,0]}]}}`,
			source:     "actual", status: "ok", count: 2, scrollCalls: 1},
		{name: "zero", collectionStatus: 200, size: 3, countBody: `{"result":{"count":0}}`, source: "actual", status: "ok"},
		{name: "missing", collectionStatus: 404, size: 3, source: "unknown", status: "collection_missing"},
		{name: "dimension", collectionStatus: 200, size: 5, source: "unknown", status: "dimension_mismatch"},
		{name: "unavailable", collectionStatus: 500, size: 3, source: "unknown", status: "unavailable"},
		{name: "malformed", collectionStatus: 200, size: 3, countBody: `{"result":{}}`, source: "unknown", status: "unavailable"},
		{name: "zero vectors", collectionStatus: 200, size: 3, countBody: twoPoints, scrollStatus: 200,
			scrollBody: `{"result":{"points":[{"id":1,"vector":[0,0.6,0.8]},{"id":2,"vector":[0,0,0]}]}}`,
			source:     "actual", status: vectorStatusZeroVectors, count: 2, scrollCalls: 1},
		{name: "named actual", collectionStatus: 200, size: 3, named: true, countBody: twoPoints, scrollStatus: 200,
			scrollBody: `{"result":{"points":[{"id":1,"vector":{"dense":[0,1,0]}}]}}`,
			source:     "actual", status: "ok", count: 2, scrollCalls: 1},
		{name: "named zero vectors", collectionStatus: 200, size: 3, named: true, countBody: twoPoints, scrollStatus: 200,
			scrollBody: `{"result":{"points":[{"id":1,"vector":{"dense":[0,0,0]}}]}}`,
			source:     "actual", status: vectorStatusZeroVectors, count: 2, scrollCalls: 1},
		{name: "named missing dense", collectionStatus: 200, size: 3, named: true, countBody: twoPoints, scrollStatus: 200,
			scrollBody: `{"result":{"points":[{"id":1,"vector":{}}]}}`,
			source:     "actual", status: vectorStatusZeroVectors, count: 2, scrollCalls: 1},
		{name: "scroll unavailable", collectionStatus: 200, size: 3, countBody: twoPoints, scrollStatus: 500,
			scrollBody: `{"status":{"error":"storage failure"}}`,
			source:     "unknown", status: "unavailable", scrollCalls: 1},
		{name: "scroll malformed vector", collectionStatus: 200, size: 3, countBody: twoPoints, scrollStatus: 200,
			scrollBody: `{"result":{"points":[{"id":1,"vector":"broken"}]}}`,
			source:     "unknown", status: "unavailable", scrollCalls: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			var scrollCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.Path, "/points/count"):
					var request struct {
						Exact  bool           `json:"exact"`
						Filter map[string]any `json:"filter"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || !request.Exact || request.Filter == nil {
						t.Errorf("invalid count request: %+v %v", request, err)
					}
					_, _ = w.Write([]byte(test.countBody))
				case strings.HasSuffix(r.URL.Path, "/points/scroll"):
					scrollCalls.Add(1)
					var request struct {
						Filter      map[string]any `json:"filter"`
						Limit       int            `json:"limit"`
						WithPayload *bool          `json:"with_payload"`
						WithVector  any            `json:"with_vector"`
					}
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.Filter == nil || request.Limit != vectorHealthSampleSize || request.WithPayload == nil || *request.WithPayload {
						t.Errorf("invalid scroll request: %+v %v", request, err)
					}
					// 具名集合只请求稠密向量；旧式集合没有向量名称，只能整体读回。
					var wantVector any = true
					if test.named {
						wantVector = []any{qdrantDenseVectorName}
					}
					if !reflect.DeepEqual(request.WithVector, wantVector) {
						t.Errorf("unexpected with_vector %#v, want %#v", request.WithVector, wantVector)
					}
					w.WriteHeader(test.scrollStatus)
					_, _ = w.Write([]byte(test.scrollBody))
				default:
					vectors := map[string]any{"size": test.size, "distance": "Cosine"}
					if test.named {
						vectors = map[string]any{qdrantDenseVectorName: vectors}
					}
					w.WriteHeader(test.collectionStatus)
					_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"config": map[string]any{"params": map[string]any{"vectors": vectors}}}})
				}
			}))
			defer server.Close()
			qdrant := NewQdrantService(model.ServerConfig{QdrantURL: server.URL, QdrantVectorSize: 3})
			got := qdrant.InspectDocumentVectors(context.Background(), model.Document{ID: "doc-1", KnowledgeBaseID: "kb-1", Status: "indexed", ChunkCount: 99})
			if got.Source != test.source || got.Status != test.status || got.Count != test.count {
				t.Fatalf("unexpected health: %+v", got)
			}
			if calls := scrollCalls.Load(); calls != test.scrollCalls {
				t.Fatalf("expected %d vector sample requests, got %d", test.scrollCalls, calls)
			}
		})
	}
}

// fixtureVectorQdrant 按文档返回预置向量，让健康检查经过真实的计数、抽样和汇总代码。
func fixtureVectorQdrant(t *testing.T, dimension int, vectors map[string][][]float64) *QdrantService {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"result":{"config":{"params":{"vectors":{"size":%d,"distance":"Cosine"}}}}}`, dimension)
			return
		}
		var request struct {
			Filter struct {
				Must []struct {
					Key   string `json:"key"`
					Match struct {
						Value string `json:"value"`
					} `json:"match"`
				} `json:"must"`
			} `json:"filter"`
			Limit int `json:"limit"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode qdrant fixture request: %v", err)
		}
		documentID := ""
		for _, condition := range request.Filter.Must {
			if condition.Key == "document_id" {
				documentID = condition.Match.Value
			}
		}
		stored := vectors[documentID]
		if strings.HasSuffix(r.URL.Path, "/points/count") {
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"count": len(stored)}})
			return
		}
		points := make([]map[string]any, 0, len(stored))
		for index, vector := range stored {
			if index >= request.Limit {
				break
			}
			points = append(points, map[string]any{"id": index + 1, "vector": vector})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"points": points}})
	}))
	t.Cleanup(server.Close)
	return NewQdrantService(model.ServerConfig{QdrantURL: server.URL, QdrantVectorSize: dimension})
}
