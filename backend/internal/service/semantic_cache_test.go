package service

import (
	"math"
	"testing"
	"time"
)

func TestSemanticCacheHit(t *testing.T) {
	cache := NewSemanticCache(0.92, 10, time.Minute)
	vecA := normalizeFloat32Vector([]float32{1, 0, 0})
	vecB := normalizeFloat32Vector([]float32{0.99, 0.01, 0})
	chunks := []RetrievedChunk{{DocumentChunk: DocumentChunk{ID: "c1", DocumentName: "doc", Text: "hello"}}}

	cache.Set(vecA, "query-a", chunks)
	entry, ok := cache.Get(vecB)
	if !ok || entry == nil {
		t.Fatalf("expected cache hit")
	}
	if entry.Query != "query-a" {
		t.Fatalf("expected query-a, got %s", entry.Query)
	}
	stats := cache.Stats()
	if stats["hits"].(int) != 1 {
		t.Fatalf("expected hit count 1, got %v", stats["hits"])
	}

	// 范围隔离不应关闭语义相似命中，但不同知识库或数据版本必须未命中。
	cache.Set(vecA, "query-a", chunks, "kb-one:version-1")
	if _, ok := cache.Get(vecB, "kb-one:version-1"); !ok {
		t.Fatal("similar query should hit within the same scope")
	}
	if _, ok := cache.Get(vecB, "kb-two:version-1"); ok {
		t.Fatal("cache must not cross knowledge bases")
	}
	if _, ok := cache.Get(vecB, "kb-one:version-2"); ok {
		t.Fatal("cache must not cross data revisions")
	}
}

func TestSemanticCacheMiss(t *testing.T) {
	cache := NewSemanticCache(0.92, 10, time.Minute)
	vecA := normalizeFloat32Vector([]float32{1, 0, 0})
	vecB := normalizeFloat32Vector([]float32{0, 1, 0})
	cache.Set(vecA, "query-a", nil)
	if _, ok := cache.Get(vecB); ok {
		t.Fatalf("expected cache miss")
	}
}

func TestSemanticCacheTTL(t *testing.T) {
	ttl := 20 * time.Millisecond
	cache := NewSemanticCache(0.92, 10, ttl)
	vec := normalizeFloat32Vector([]float32{1, 0, 0})
	cache.Set(vec, "query-a", nil)
	if len(cache.entries) != 1 {
		t.Fatalf("expected 1 entry")
	}
	cache.entries[0].CreatedAt = time.Now().Add(-2 * ttl)
	if _, ok := cache.Get(vec); ok {
		t.Fatalf("expected cache miss after ttl")
	}
	if len(cache.entries) != 0 {
		t.Fatalf("expected entries cleared after ttl")
	}
}

func TestSemanticCacheMaxEntries(t *testing.T) {
	cache := NewSemanticCache(0.92, 2, time.Minute)
	cache.Set(normalizeFloat32Vector([]float32{1, 0, 0}), "q1", nil)
	cache.Set(normalizeFloat32Vector([]float32{0, 1, 0}), "q2", nil)
	cache.Set(normalizeFloat32Vector([]float32{0, 0, 1}), "q3", nil)
	if len(cache.entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(cache.entries))
	}
	if cache.entries[0].Query != "q2" || cache.entries[1].Query != "q3" {
		t.Fatalf("expected FIFO eviction, got %s, %s", cache.entries[0].Query, cache.entries[1].Query)
	}
}

func TestSemanticCacheSelectsHighestSimilarityEntry(t *testing.T) {
	cache := NewSemanticCache(0.92, 10, time.Minute)
	nearVec := normalizeFloat32Vector([]float32{0.95, 0.31225, 0})
	exactVec := normalizeFloat32Vector([]float32{1, 0, 0})
	queryVec := normalizeFloat32Vector([]float32{1, 0, 0})

	nearChunks := []RetrievedChunk{{DocumentChunk: DocumentChunk{ID: "c-near", DocumentName: "near.md", Text: "near"}}}
	exactChunks := []RetrievedChunk{{DocumentChunk: DocumentChunk{ID: "c-exact", DocumentName: "exact.md", Text: "exact"}}}
	otherChunks := []RetrievedChunk{{DocumentChunk: DocumentChunk{ID: "c-other", DocumentName: "other.md", Text: "other"}}}

	cache.Set(nearVec, "query-near", nearChunks, "scope-1")
	cache.Set(exactVec, "query-exact", exactChunks, "scope-1")
	cache.Set(exactVec, "query-other-scope", otherChunks, "scope-2")

	entry, ok := cache.Get(queryVec, "scope-1")
	if !ok || entry == nil {
		t.Fatalf("expected cache hit")
	}
	if entry.Query != "query-exact" {
		t.Fatalf("expected highest-similarity entry query-exact, got %q", entry.Query)
	}
	if entry.HitCount != 1 {
		t.Fatalf("expected winning entry hit count 1, got %d", entry.HitCount)
	}
	if cache.entries[0].HitCount != 0 || cache.entries[1].HitCount != 1 || cache.entries[2].HitCount != 0 {
		t.Fatalf("expected hit count incremented only on winning entry, got [%d, %d, %d]",
			cache.entries[0].HitCount, cache.entries[1].HitCount, cache.entries[2].HitCount)
	}
	if hits := cache.Stats()["hits"].(int); hits != 1 {
		t.Fatalf("expected total hits 1, got %d", hits)
	}

	// Mutating returned clone must not alter cached entry.
	entry.Chunks[0].Text = "mutated"
	if cache.entries[1].Chunks[0].Text != "exact" {
		t.Fatalf("expected returned entry to be a clone, got %q", cache.entries[1].Chunks[0].Text)
	}
}

func TestSemanticCacheTieBreakingIsDeterministic(t *testing.T) {
	cache := NewSemanticCache(0.92, 10, time.Minute)
	vec := normalizeFloat32Vector([]float32{1, 0, 0})

	cache.Set(vec, "query-first", []RetrievedChunk{{DocumentChunk: DocumentChunk{ID: "c1", Text: "first"}}}, "scope-tie")
	cache.Set(vec, "query-second", []RetrievedChunk{{DocumentChunk: DocumentChunk{ID: "c2", Text: "second"}}}, "scope-tie")

	for attempt := 1; attempt <= 2; attempt++ {
		entry, ok := cache.Get(vec, "scope-tie")
		if !ok || entry == nil {
			t.Fatalf("attempt %d: expected cache hit", attempt)
		}
		if entry.Query != "query-first" {
			t.Fatalf("attempt %d: expected deterministic tie-breaker query-first, got %q", attempt, entry.Query)
		}
	}
	if cache.entries[0].HitCount != 2 || cache.entries[1].HitCount != 0 {
		t.Fatalf("expected only first tied entry to accumulate hits, got [%d, %d]",
			cache.entries[0].HitCount, cache.entries[1].HitCount)
	}
}

func normalizeFloat32Vector(vec []float32) []float32 {
	var sum float64
	for _, v := range vec {
		sum += float64(v * v)
	}
	if sum == 0 {
		return vec
	}
	den := float32(math.Sqrt(sum))
	out := make([]float32, len(vec))
	for i, v := range vec {
		out[i] = v / den
	}
	return out
}
