package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"ai-localbase/internal/model"
)

const (
	// vectorStatusZeroVectors 表示点数量正常但已存向量为零或缺失，余弦相似度恒为 0，语义检索失效。
	vectorStatusZeroVectors = "zero_vectors"
	// vectorHealthSampleSize 限制每份文档读回的向量数量；单个向量的响应约十余 KB，全量读回会拖慢健康检查。
	vectorHealthSampleSize = 4
)

// VectorHealth 描述真实远端索引状态；unknown 表示查询失败而非数量为零。
type VectorHealth struct {
	Count  int
	Source string
	Status string
}

// InspectDocumentVectors 查询集合结构、当前文档的实际向量数量，并抽样核对向量内容，不创建或修复集合。
// 复用当前版本对具名与旧式未命名向量的兼容；远端错误不暴露响应正文。
func (s *QdrantService) InspectDocumentVectors(ctx context.Context, document model.Document) VectorHealth {
	if !s.IsEnabled() || document.Status != "indexed" {
		return VectorHealth{Source: "not_applicable", Status: "not_applicable"}
	}
	schema, err := s.getCollectionSchema(ctx, s.CollectionName(document.KnowledgeBaseID))
	if err != nil {
		if isQdrantNotFound(err) {
			return VectorHealth{Source: "unknown", Status: "collection_missing"}
		}
		return VectorHealth{Source: "unknown", Status: "unavailable"}
	}
	if schema.Dense.Size != s.vectorSize {
		return VectorHealth{Source: "unknown", Status: "dimension_mismatch"}
	}
	filter := generationFilter(document.ID, document.IndexGeneration)
	count, err := s.CountPointsByFilter(ctx, document.KnowledgeBaseID, filter)
	if err != nil {
		return VectorHealth{Source: "unknown", Status: "unavailable"}
	}
	health := VectorHealth{Count: count, Source: "actual", Status: "ok"}
	if count == 0 {
		return health
	}
	// 数量一致不代表内容可用：存储损坏后点和载荷仍在，向量却可能整体变为零。
	hasZero, err := s.sampleHasZeroVector(ctx, document.KnowledgeBaseID, filter, schema.Mode)
	if err != nil {
		return VectorHealth{Source: "unknown", Status: "unavailable"}
	}
	if hasZero {
		health.Status = vectorStatusZeroVectors
	}
	return health
}

// sampleHasZeroVector 读回少量稠密向量并判断是否存在零向量；只请求向量本身，不下载载荷。
func (s *QdrantService) sampleHasZeroVector(ctx context.Context, knowledgeBaseID string, filter map[string]any, mode qdrantCollectionMode) (bool, error) {
	var withVector any = true
	if mode == qdrantCollectionNamed {
		// 具名集合只取稠密向量，避免同时返回稀疏向量。
		withVector = []string{qdrantDenseVectorName}
	}
	response, err := s.doJSON(ctx, http.MethodPost, "/collections/"+url.PathEscape(s.CollectionName(knowledgeBaseID))+"/points/scroll", map[string]any{
		"filter":       filter,
		"limit":        vectorHealthSampleSize,
		"with_payload": false,
		"with_vector":  withVector,
	})
	if err != nil {
		return false, err
	}
	var result struct {
		Result struct {
			Points []struct {
				Vector json.RawMessage `json:"vector"`
			} `json:"points"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return false, fmt.Errorf("decode qdrant scroll: %w", err)
	}
	for _, point := range result.Result.Points {
		dense, err := decodeDenseVector(point.Vector)
		if err != nil {
			return false, err
		}
		if isZeroVector(dense) {
			return true, nil
		}
	}
	return false, nil
}

// decodeDenseVector 兼容旧式未命名向量（数组）与具名向量（对象）两种读回结构。
func decodeDenseVector(raw json.RawMessage) ([]float64, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var dense []float64
	if err := json.Unmarshal(raw, &dense); err == nil {
		return dense, nil
	}
	var named map[string]json.RawMessage
	if err := json.Unmarshal(raw, &named); err != nil {
		return nil, fmt.Errorf("decode qdrant point vector: %w", err)
	}
	denseRaw, ok := named[qdrantDenseVectorName]
	if !ok {
		return nil, nil
	}
	if err := json.Unmarshal(denseRaw, &dense); err != nil {
		return nil, fmt.Errorf("decode qdrant dense vector: %w", err)
	}
	return dense, nil
}

// isZeroVector 将缺失向量与全零向量同样视为不可检索。
func isZeroVector(vector []float64) bool {
	for _, value := range vector {
		if value != 0 {
			return false
		}
	}
	return true
}

// CountPointsByFilter 通过 Qdrant exact count 读取数量，不下载原文、向量或 point ID。
func (s *QdrantService) CountPointsByFilter(ctx context.Context, knowledgeBaseID string, filter map[string]any) (int, error) {
	response, err := s.doJSON(ctx, http.MethodPost, "/collections/"+url.PathEscape(s.CollectionName(knowledgeBaseID))+"/points/count", map[string]any{"filter": filter, "exact": true})
	if err != nil {
		return 0, err
	}
	var result struct {
		Result struct {
			Count *int `json:"count"`
		} `json:"result"`
	}
	if err := json.Unmarshal(response, &result); err != nil {
		return 0, fmt.Errorf("decode qdrant count: %w", err)
	}
	if result.Result.Count == nil || *result.Result.Count < 0 {
		return 0, fmt.Errorf("qdrant count response has no valid count")
	}
	return *result.Result.Count, nil
}
