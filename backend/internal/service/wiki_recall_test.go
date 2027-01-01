package service

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"ai-localbase/internal/model"
)

func TestNonGenericWikiSourceNameAndBatchRecallQueries(t *testing.T) {
	for _, generic := range []string{
		"notes-2026-05.md",
		"2026-05-meeting-notes.md",
		"20260501-会议纪要-v2.md",
		"draft_summary_2026.txt",
	} {
		if got := nonGenericWikiSourceName(generic); got != "" {
			t.Fatalf("expected %q to be treated as generic, got %q", generic, got)
		}
	}
	if got := nonGenericWikiSourceName("20261106-api-编号规范-knowledge.md"); got != "api 编号规范" {
		t.Fatalf("unexpected non-generic name: %q", got)
	}

	// Short document with generic filename: queries should come from headings, opening context, and representative segments.
	shortBatch := []wikiSourceInput{{
		DocumentID: "doc-short",
		Name:       "notes-2026-05.md",
		Content: strings.Join([]string{
			"# Weekly Sync",
			"## API Pagination Limit",
			"Starting next month, external API responses cap page size at 200 records per request.",
			"",
			"## Token Expiry",
			"OAuth access tokens now expire after 30 minutes and require refresh token rotation.",
			"",
			"## Billing Settlement",
			"Enterprise invoices settle on net-45 terms after finance approval.",
			"",
			"## Audit Retention",
			"Security audit logs must be retained for 365 days in immutable storage.",
			"",
			"## Webhook Retries",
			"Failed webhook deliveries retry exponentially up to 5 attempts.",
		}, "\n"),
	}}
	shortQueries := buildWikiBatchRecallQueries(shortBatch)
	if len(shortQueries) == 0 || len(shortQueries) > wikiBatchRecallMaxQueries {
		t.Fatalf("expected 1..%d queries, got %d: %v", wikiBatchRecallMaxQueries, len(shortQueries), shortQueries)
	}
	if strings.Contains(shortQueries[0], "notes-2026-05") {
		t.Fatalf("generic filename leaked into short doc query: %q", shortQueries[0])
	}
	if !strings.Contains(shortQueries[0], "API Pagination Limit") || !strings.Contains(shortQueries[0], "200 records") {
		t.Fatalf("expected heading and opening context in first query, got %q", shortQueries[0])
	}
	sawLaterSegment := false
	for _, q := range shortQueries {
		if utf8.RuneCountInString(q) > wikiBatchRecallMaxQueryRunes {
			t.Fatalf("query exceeded max rune cap %d: len=%d %q", wikiBatchRecallMaxQueryRunes, utf8.RuneCountInString(q), q)
		}
		if strings.Contains(q, "Webhook Retries") || strings.Contains(q, "Audit Retention") {
			sawLaterSegment = true
		}
	}
	if !sawLaterSegment {
		t.Fatalf("expected representative later content segment in queries: %v", shortQueries)
	}

	// Long document with extracted evidences: queries should use claims, representative quotes, and non-generic source name.
	evidences := make([]wikiExtractedEvidence, 0, 12)
	for i := 0; i < 12; i++ {
		evidences = append(evidences, wikiExtractedEvidence{
			EvidenceID: fmt.Sprintf("ev-%d", i+1),
			Claim:      fmt.Sprintf("Domain rule %d restricts subsystem-%d rate limit to %d requests per minute.", i+1, i+1, (i+1)*100),
			Quote:      fmt.Sprintf("Verbatim policy excerpt %d: subsystem-%d max throughput is %d rpm.", i+1, i+1, (i+1)*100),
		})
	}
	longBatch := []wikiSourceInput{{
		DocumentID: "doc-long",
		Name:       "20260501-gateway-限流规范.md",
		Evidences:  evidences,
	}}
	longQueries := buildWikiBatchRecallQueries(longBatch)
	if len(longQueries) == 0 || len(longQueries) > wikiBatchRecallMaxQueries {
		t.Fatalf("expected 1..%d evidence queries, got %d: %v", wikiBatchRecallMaxQueries, len(longQueries), longQueries)
	}
	for _, q := range longQueries {
		if utf8.RuneCountInString(q) > wikiBatchRecallMaxQueryRunes {
			t.Fatalf("evidence query exceeded max rune cap %d: len=%d %q", wikiBatchRecallMaxQueryRunes, utf8.RuneCountInString(q), q)
		}
		if !strings.Contains(q, "gateway 限流规范") {
			t.Fatalf("expected non-generic source name prefix in evidence query, got %q", q)
		}
	}
	if !strings.Contains(longQueries[0], "subsystem-1") || !strings.Contains(longQueries[len(longQueries)-1], "subsystem-12") {
		t.Fatalf("expected sampled evidence queries to cover start and end of batch, got %v", longQueries)
	}
}

func TestSelectWikiActiveFactsSparseTokenLexicalOverlap(t *testing.T) {
	kb := model.KnowledgeBase{
		ID:        "kb-lexical",
		Documents: []model.Document{{ID: "doc-src", ContentChecksum: "sum-src"}},
		Wiki: &model.WikiState{
			Enabled: true,
			Facts: []model.WikiFact{
				{
					ID:            "fact-unrelated-new",
					Entity:        "物流仓储",
					Attribute:     "入库检验",
					Statement:     "货品到达后需完成条码扫描与重量复核。",
					Status:        WikiFactStatusActive,
					Freshness:     "fresh",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-src", Checksum: "sum-src"}},
					EffectiveDate: "2026-12-01",
					UpdatedAt:     "2026-12-01T00:00:00Z",
				},
				{
					ID:            "fact-cjk-paraphrase",
					Entity:        "对外开放服务",
					Attribute:     "每页条数限制",
					Statement:     "接口列表查询单次最多返回 500 条记录。",
					Status:        WikiFactStatusActive,
					Freshness:     "fresh",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-src", Checksum: "sum-src"}},
					EffectiveDate: "2025-05-01",
					UpdatedAt:     "2025-05-01T00:00:00Z",
				},
				{
					ID:            "fact-en-paraphrase",
					Entity:        "Partner Gateway",
					Attribute:     "Response Page Size",
					Statement:     "External pagination requests are capped at 500 records.",
					Status:        WikiFactStatusActive,
					Freshness:     "fresh",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-src", Checksum: "sum-src"}},
					EffectiveDate: "2025-06-01",
					UpdatedAt:     "2025-06-01T00:00:00Z",
				},
			},
		},
	}

	// CJK paraphrase: exact Entity ("对外开放服务") and Attribute ("每页条数限制") do NOT appear as substrings,
	// but sparse CJK bigrams ("查询", "返回", "记录", "条数", "限制") overlap across Attribute and Statement.
	cjkBatch := []wikiSourceInput{{
		DocumentID: "doc-cjk",
		Name:       "notes-2026-05.md",
		Content:    "本次评审调整了查询接口返回记录的条数限制，后续改为最多 200 条。",
	}}
	cjkPicked := selectWikiActiveFactsForBatch(kb, cjkBatch, map[string]bool{"doc-cjk": true}, nil, nil, nil, wikiActiveFactsBudgetRunes, 1)
	if len(cjkPicked) != 1 || cjkPicked[0]["factId"] != "fact-cjk-paraphrase" {
		t.Fatalf("expected CJK paraphrased fact to outrank newer unrelated fact, got %+v", cjkPicked)
	}

	// English paraphrase: exact Entity ("Partner Gateway") and Attribute ("Response Page Size") do NOT appear as substrings,
	// but sparse English tokens ("pagination", "records", "capped") overlap.
	enBatch := []wikiSourceInput{{
		DocumentID: "doc-en",
		Name:       "2026-05-meeting-notes.md",
		Content:    "Meeting update: public pagination endpoints are now capped at 200 records.",
	}}
	enPicked := selectWikiActiveFactsForBatch(kb, enBatch, map[string]bool{"doc-en": true}, nil, nil, nil, wikiActiveFactsBudgetRunes, 1)
	if len(enPicked) != 1 || enPicked[0]["factId"] != "fact-en-paraphrase" {
		t.Fatalf("expected English paraphrased fact to outrank newer unrelated fact, got %+v", enPicked)
	}

	// Verify deterministic tie-breaking when scores are equal (EffectiveDate DESC, UpdatedAt DESC, ID DESC).
	zeroBatch := []wikiSourceInput{{
		DocumentID: "doc-empty",
		Name:       "notes-2026-05.md",
		Content:    "Completely unrelated topic about astronomy.",
	}}
	tiePicked := selectWikiActiveFactsForBatch(kb, zeroBatch, map[string]bool{"doc-empty": true}, nil, nil, nil, wikiActiveFactsBudgetRunes, 3)
	if len(tiePicked) != 3 || tiePicked[0]["factId"] != "fact-unrelated-new" || tiePicked[1]["factId"] != "fact-en-paraphrase" || tiePicked[2]["factId"] != "fact-cjk-paraphrase" {
		t.Fatalf("unexpected deterministic tie-breaking order: %+v", tiePicked)
	}
}

func TestWikiCompileGenericFilenameContentRecallAndSupersede(t *testing.T) {
	var mu sync.Mutex
	embeddedQueries := []string{}
	qdrantSearchKinds := []string{}
	var capturedActiveFacts []map[string]any
	var capturedRelatedPages []map[string]any

	// Mock chat + embedding server: encodes topic signal into vector[1] so mock Qdrant only returns hits
	// when the query actually carries the document content (not just the generic filename).
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			data := make([]any, 0, len(req.Input))
			for i, text := range req.Input {
				mu.Lock()
				embeddedQueries = append(embeddedQueries, text)
				mu.Unlock()
				vec := make([]float64, 8)
				vec[0] = 1
				if strings.Contains(strings.ToLower(text), "pagination") || strings.Contains(text, "200") {
					vec[1] = 1
				}
				data = append(data, map[string]any{"index": i, "embedding": vec})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var req model.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var payload struct {
			Sources      []wikiSourceInput `json:"sources"`
			ActiveFacts  []map[string]any  `json:"activeFacts"`
			RelatedPages []map[string]any  `json:"relatedPages"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		mu.Lock()
		capturedActiveFacts = payload.ActiveFacts
		capturedRelatedPages = payload.RelatedPages
		mu.Unlock()

		var targetFactID string
		for _, item := range payload.ActiveFacts {
			if item["factId"] == "fact-pagination-old" {
				targetFactID = "fact-pagination-old"
			}
		}
		if targetFactID == "" {
			t.Errorf("expected fact-pagination-old in activeFacts, got %+v", payload.ActiveFacts)
		}
		src := payload.Sources[0]
		plan := model.WikiPlan{
			Pages: []model.WikiPageChange{},
			Facts: []model.WikiFactOperation{{
				Op:            WikiFactOpSupersede,
				TargetFactID:  targetFactID,
				Entity:        "External API",
				Attribute:     "Pagination Cap",
				Statement:     "External API responses cap page size at 200 items.",
				EffectiveDate: "2026-05-12",
				SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "pagination now caps each response at 200 items"}},
			}},
		}
		raw, _ := json.Marshal(plan)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": string(raw)}}},
		})
	}))
	t.Cleanup(modelServer.Close)

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bodyBytes, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":8,"distance":"Cosine"}}}}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/points/search") || strings.HasSuffix(r.URL.Path, "/points/query") {
			var req struct {
				Vector []float64       `json:"vector"`
				Query  json.RawMessage `json:"query"`
				Using  string          `json:"using"`
				Filter struct {
					Must []struct {
						Key   string `json:"key"`
						Match struct {
							Value string `json:"value"`
						} `json:"match"`
					} `json:"must"`
				} `json:"filter"`
			}
			_ = json.Unmarshal(bodyBytes, &req)
			vec := req.Vector
			if len(vec) == 0 && req.Using != "sparse" {
				_ = json.Unmarshal(req.Query, &vec)
			}
			kind := ""
			for _, cond := range req.Filter.Must {
				if cond.Key == "document_kind" {
					kind = cond.Match.Value
				}
			}
			mu.Lock()
			qdrantSearchKinds = append(qdrantSearchKinds, kind)
			mu.Unlock()
			// Only return hits if the query vector carried the content signal (vec[1] > 0).
			if len(vec) > 1 && vec[1] > 0.5 {
				if kind == "wiki" {
					_, _ = w.Write([]byte(`{"result":[{"id":"p1","score":0.92,"payload":{"document_id":"wiki-api-rules","document_name":"API Rules","document_kind":"wiki","chunk_id":"c1","text":"API pagination rules","index_generation":"gen-w1","wiki_revision":1}}]}`))
					return
				}
				if kind == "fact" {
					_, _ = w.Write([]byte(`{"result":[{"id":"f1","score":0.95,"payload":{"document_id":"fact-pagination-old","document_name":"External API","document_kind":"fact","chunk_id":"fc1","text":"Pagination cap is 500 items","index_generation":"gen-f1"}}]}`))
					return
				}
			}
			_, _ = w.Write([]byte(`{"result":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
	}))
	t.Cleanup(qdrantServer.Close)

	dir := t.TempDir()
	qdrant := NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 8, QdrantDistance: "Cosine"})
	s := NewAppService(qdrant, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{UploadDir: dir, QdrantURL: qdrantServer.URL, QdrantVectorSize: 8, QdrantDistance: "Cosine"})
	t.Cleanup(func() { _ = s.Close() })

	s.state.Mu.Lock()
	s.state.Config.Chat = model.ChatConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-chat"}
	s.state.Config.Embedding = model.EmbeddingConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-embed"}
	s.state.Mu.Unlock()

	kbID := s.ListKnowledgeBases()[0].ID
	if _, err := s.ConfigureWiki(kbID, true); err != nil {
		t.Fatal(err)
	}

	origSpecBody := "Default page size allows up to 500 entries."
	origSpecPath := filepath.Join(dir, "orig-api-spec.md")
	if err := os.WriteFile(origSpecPath, []byte(origSpecBody), 0600); err != nil {
		t.Fatal(err)
	}
	origSpecChecksum := hashDocumentContent(origSpecBody)
	s.AddDocument(kbID, model.Document{
		ID:              "doc-orig-spec",
		KnowledgeBaseID: kbID,
		Name:            "orig-api-spec.md",
		Path:            origSpecPath,
		ContentChecksum: origSpecChecksum,
	})
	origRef := model.WikiSourceRef{DocumentID: "doc-orig-spec", Checksum: origSpecChecksum, Quote: origSpecBody}

	wikiPagePath := filepath.Join(dir, "wiki-api-rules.md")
	if err := os.WriteFile(wikiPagePath, []byte("# API Rules\nExisting API rules."), 0600); err != nil {
		t.Fatal(err)
	}
	s.AddDocument(kbID, model.Document{
		ID:              "wiki-api-rules",
		KnowledgeBaseID: kbID,
		Name:            "API Rules",
		Path:            wikiPagePath,
		Kind:            "wiki",
		Status:          "indexed",
		IndexGeneration: "gen-w1",
		Wiki:            &model.WikiPageMetadata{Revision: 1, IndexedRevision: 1, PageType: "topic", Freshness: "fresh", SourceRefs: []model.WikiSourceRef{origRef}},
	})

	// Seed 80 newer unrelated filler facts so fact-pagination-old can only enter activeFacts if scored positively.
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		for i := 0; i < 80; i++ {
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID:              fmt.Sprintf("fact-filler-%02d", i),
				Entity:          fmt.Sprintf("Warehouse-%02d", i),
				Attribute:       "Inspection",
				Statement:       "Check barcode labels upon arrival.",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				EffectiveDate:   "2026-05-10",
				IndexGeneration: "gen-fill",
				SourceRefs:      []model.WikiSourceRef{origRef},
				CreatedAt:       "2026-05-10T00:00:00Z",
				UpdatedAt:       "2026-05-10T00:00:00Z",
			})
		}
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID:              "fact-pagination-old",
			Entity:          "External API",
			Attribute:       "Pagination Cap",
			Statement:       "Default page size allows up to 500 entries.",
			Status:          WikiFactStatusActive,
			Freshness:       "fresh",
			EffectiveDate:   "2025-01-01",
			IndexGeneration: "gen-f1",
			SourceRefs:      []model.WikiSourceRef{origRef},
			CreatedAt:       "2025-01-01T00:00:00Z",
			UpdatedAt:       "2025-01-01T00:00:00Z",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	noteBody := "# May Sync\n## Limits\nAfter the review, pagination now caps each response at 200 items."
	notePath := filepath.Join(dir, "notes-2026-05.md")
	if err := os.WriteFile(notePath, []byte(noteBody), 0600); err != nil {
		t.Fatal(err)
	}
	doc := s.AddDocument(kbID, model.Document{
		ID:              "doc-generic-note",
		KnowledgeBaseID: kbID,
		Name:            "notes-2026-05.md",
		Path:            notePath,
		ContentChecksum: hashDocumentContent(noteBody),
	})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{
		Kind:        "ingest",
		DocumentIDs: []string{doc.ID},
		RequestKey:  "generic-note-supersede",
	})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected job to succeed, got %+v", job)
	}

	mu.Lock()
	queriesCopy := append([]string(nil), embeddedQueries...)
	kindsCopy := append([]string(nil), qdrantSearchKinds...)
	relatedCopy := append([]map[string]any(nil), capturedRelatedPages...)
	activeCopy := append([]map[string]any(nil), capturedActiveFacts...)
	mu.Unlock()

	sawWikiScope, sawFactScope := false, false
	for _, kind := range kindsCopy {
		if kind == "wiki" {
			sawWikiScope = true
		}
		if kind == "fact" {
			sawFactScope = true
		}
	}
	if !sawWikiScope || !sawFactScope {
		t.Fatalf("expected both wiki and fact retrieval scopes, got %v", kindsCopy)
	}
	sawContentQuery := false
	for _, q := range queriesCopy {
		if strings.Contains(q, "pagination") && !strings.Contains(q, "notes-2026-05.md") {
			sawContentQuery = true
		}
	}
	if !sawContentQuery {
		t.Fatalf("expected content-derived query without generic filename, got %v", queriesCopy)
	}
	if len(relatedCopy) == 0 || relatedCopy[0]["pageId"] != "wiki-api-rules" {
		t.Fatalf("expected semantically recalled wiki page in relatedPages, got %+v", relatedCopy)
	}
	if len(activeCopy) == 0 || activeCopy[0]["factId"] != "fact-pagination-old" {
		t.Fatalf("expected semantically recalled fact ranked first in activeFacts, got %+v", activeCopy)
	}

	supersededResp, err := s.WikiFacts(kbID, WikiFactStatusSuperseded, "", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	superseded := supersededResp["items"].([]model.WikiFact)
	if len(superseded) != 1 || superseded[0].ID != "fact-pagination-old" || superseded[0].SupersededBy == "" {
		t.Fatalf("expected fact-pagination-old to be superseded, got %+v", superseded)
	}
}

func TestWikiCompileMultiBatchPerBatchRecall(t *testing.T) {
	var mu sync.Mutex
	var batchNum atomic.Int32
	batchActiveFactIDs := map[int][]string{}
	embeddedQueries := []string{}

	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			data := make([]any, 0, len(req.Input))
			for i, text := range req.Input {
				mu.Lock()
				embeddedQueries = append(embeddedQueries, text)
				mu.Unlock()
				vec := make([]float64, 8)
				vec[0] = 1
				if strings.Contains(text, "ALPHA_AUTH") {
					vec[1] = 1
				}
				if strings.Contains(text, "BETA_BILLING") {
					vec[2] = 1
				}
				data = append(data, map[string]any{"index": i, "embedding": vec})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var req model.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var payload struct {
			Batch       int              `json:"batch"`
			ActiveFacts []map[string]any `json:"activeFacts"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		ids := make([]string, 0, len(payload.ActiveFacts))
		for _, item := range payload.ActiveFacts {
			if id, ok := item["factId"].(string); ok {
				ids = append(ids, id)
			}
		}
		mu.Lock()
		batchActiveFactIDs[payload.Batch] = ids
		mu.Unlock()
		batchNum.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": `{"pages":[],"facts":[],"issues":[]}`}}},
		})
	}))
	t.Cleanup(modelServer.Close)

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bodyBytes, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":8,"distance":"Cosine"}}}}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/points/search") || strings.HasSuffix(r.URL.Path, "/points/query") {
			var req struct {
				Vector []float64       `json:"vector"`
				Query  json.RawMessage `json:"query"`
				Using  string          `json:"using"`
				Filter struct {
					Must []struct {
						Key   string `json:"key"`
						Match struct {
							Value string `json:"value"`
						} `json:"match"`
					} `json:"must"`
				} `json:"filter"`
			}
			_ = json.Unmarshal(bodyBytes, &req)
			vec := req.Vector
			if len(vec) == 0 && req.Using != "sparse" {
				_ = json.Unmarshal(req.Query, &vec)
			}
			kind := ""
			for _, cond := range req.Filter.Must {
				if cond.Key == "document_kind" {
					kind = cond.Match.Value
				}
			}
			if kind == "fact" {
				if len(vec) > 1 && vec[1] > 0.5 {
					_, _ = w.Write([]byte(`{"result":[{"id":"fa","score":0.95,"payload":{"document_id":"fact-alpha","document_name":"Auth","document_kind":"fact","chunk_id":"fca","text":"Auth token policy","index_generation":"gen-a"}}]}`))
					return
				}
				if len(vec) > 2 && vec[2] > 0.5 {
					_, _ = w.Write([]byte(`{"result":[{"id":"fb","score":0.95,"payload":{"document_id":"fact-beta","document_name":"Billing","document_kind":"fact","chunk_id":"fcb","text":"Billing net terms","index_generation":"gen-b"}}]}`))
					return
				}
			}
			_, _ = w.Write([]byte(`{"result":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
	}))
	t.Cleanup(qdrantServer.Close)

	dir := t.TempDir()
	qdrant := NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 8, QdrantDistance: "Cosine"})
	s := NewAppService(qdrant, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{UploadDir: dir, QdrantURL: qdrantServer.URL, QdrantVectorSize: 8, QdrantDistance: "Cosine"})
	t.Cleanup(func() { _ = s.Close() })

	s.state.Mu.Lock()
	s.state.Config.Chat = model.ChatConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-chat"}
	s.state.Config.Embedding = model.EmbeddingConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-embed"}
	s.state.Mu.Unlock()

	kbID := s.ListKnowledgeBases()[0].ID
	if _, err := s.ConfigureWiki(kbID, true); err != nil {
		t.Fatal(err)
	}
	origMultiBody := "Session credentials rotate every hour.\nStandard settlement window is 30 days."
	origMultiPath := filepath.Join(dir, "orig-multi.md")
	if err := os.WriteFile(origMultiPath, []byte(origMultiBody), 0600); err != nil {
		t.Fatal(err)
	}
	origMultiChecksum := hashDocumentContent(origMultiBody)
	s.AddDocument(kbID, model.Document{
		ID:              "doc-orig-multi",
		KnowledgeBaseID: kbID,
		Name:            "orig-multi.md",
		Path:            origMultiPath,
		ContentChecksum: origMultiChecksum,
	})
	alphaRef := model.WikiSourceRef{DocumentID: "doc-orig-multi", Checksum: origMultiChecksum, Quote: "Session credentials rotate every hour."}
	betaRef := model.WikiSourceRef{DocumentID: "doc-orig-multi", Checksum: origMultiChecksum, Quote: "Standard settlement window is 30 days."}

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		for i := 0; i < 70; i++ {
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID:              fmt.Sprintf("fact-noise-%02d", i),
				Entity:          fmt.Sprintf("Misc-%02d", i),
				Attribute:       "Note",
				Statement:       "Unrelated operational note.",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				EffectiveDate:   "2026-04-01",
				IndexGeneration: "gen-n",
				SourceRefs:      []model.WikiSourceRef{alphaRef},
				CreatedAt:       "2026-04-01T00:00:00Z",
				UpdatedAt:       "2026-04-01T00:00:00Z",
			})
		}
		kb.Wiki.Facts = append(kb.Wiki.Facts,
			model.WikiFact{
				ID:              "fact-alpha",
				Entity:          "Identity",
				Attribute:       "Credential TTL",
				Statement:       "Session credentials rotate every hour.",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				EffectiveDate:   "2025-01-01",
				IndexGeneration: "gen-a",
				SourceRefs:      []model.WikiSourceRef{alphaRef},
				CreatedAt:       "2025-01-01T00:00:00Z",
				UpdatedAt:       "2025-01-01T00:00:00Z",
			},
			model.WikiFact{
				ID:              "fact-beta",
				Entity:          "Finance",
				Attribute:       "Invoice Terms",
				Statement:       "Standard settlement window is 30 days.",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				EffectiveDate:   "2025-01-02",
				IndexGeneration: "gen-b",
				SourceRefs:      []model.WikiSourceRef{betaRef},
				CreatedAt:       "2025-01-02T00:00:00Z",
				UpdatedAt:       "2025-01-02T00:00:00Z",
			},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Build two sources whose serialized sizes force 2 separate batches (> wikiBatchSourceRunes combined).
	pad := strings.Repeat("x", 6500)
	sources := []wikiSourceInput{
		{
			DocumentID: "doc-multi",
			Checksum:   "cs-1",
			Name:       "2026-05-notes.md",
			Evidences: []wikiExtractedEvidence{{
				EvidenceID: "ev-1",
				Claim:      "ALPHA_AUTH updates token lifetime.",
				Quote:      "ALPHA_AUTH " + pad,
			}},
		},
		{
			DocumentID: "doc-multi",
			Checksum:   "cs-1",
			Name:       "2026-05-notes.md",
			Evidences: []wikiExtractedEvidence{{
				EvidenceID: "ev-2",
				Claim:      "BETA_BILLING changes settlement period.",
				Quote:      "BETA_BILLING " + pad,
			}},
		},
	}

	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	job := model.WikiJob{
		ID:              "job-multi-batch",
		KnowledgeBaseID: kbID,
		Kind:            "ingest",
		Status:          "running",
		ModelCallLimit:  16,
	}
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Jobs = append(kb.Wiki.Jobs, job)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.compileWikiBatches(&job, model.ChatModelConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-chat"}, kb, sources, nil, map[string]bool{}, nil)
	if err != nil {
		t.Fatalf("compileWikiBatches failed: %v", err)
	}
	if batchNum.Load() != 2 {
		t.Fatalf("expected 2 batches, got %d", batchNum.Load())
	}

	mu.Lock()
	b1 := batchActiveFactIDs[1]
	b2 := batchActiveFactIDs[2]
	queriesCopy := append([]string(nil), embeddedQueries...)
	mu.Unlock()

	if len(b1) == 0 || b1[0] != "fact-alpha" {
		t.Fatalf("expected batch 1 to rank fact-alpha first via batch 1 recall, got %v", b1)
	}
	if len(b2) == 0 || b2[0] != "fact-beta" {
		t.Fatalf("expected batch 2 to rank fact-beta first via batch 2 recall, got %v", b2)
	}
	sawAlphaQ, sawBetaQ := false, false
	for _, q := range queriesCopy {
		if strings.Contains(q, "ALPHA_AUTH") {
			sawAlphaQ = true
		}
		if strings.Contains(q, "BETA_BILLING") {
			sawBetaQ = true
		}
	}
	if !sawAlphaQ || !sawBetaQ {
		t.Fatalf("expected separate per-batch recall queries for ALPHA_AUTH and BETA_BILLING, got %v", queriesCopy)
	}
}

func TestWikiCompileDegradesGracefullyWhenFactRetrievalFails(t *testing.T) {
	var capturedFirstFactID string
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			data := make([]any, 0, len(req.Input))
			for i := range req.Input {
				vec := make([]float64, 8)
				vec[0] = 1
				data = append(data, map[string]any{"index": i, "embedding": vec})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var req model.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var payload struct {
			ActiveFacts []map[string]any `json:"activeFacts"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		if len(payload.ActiveFacts) > 0 {
			capturedFirstFactID, _ = payload.ActiveFacts[0]["factId"].(string)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": `{"pages":[],"facts":[],"issues":[]}`}}},
		})
	}))
	t.Cleanup(modelServer.Close)

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bodyBytes, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":8,"distance":"Cosine"}}}}}`))
			return
		}
		if (strings.HasSuffix(r.URL.Path, "/points/search") || strings.HasSuffix(r.URL.Path, "/points/query")) && strings.Contains(string(bodyBytes), `"fact"`) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"status":{"error":"simulated fact search error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":[]}`))
	}))
	t.Cleanup(qdrantServer.Close)

	dir := t.TempDir()
	qdrant := NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 8, QdrantDistance: "Cosine"})
	s := NewAppService(qdrant, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{UploadDir: dir, QdrantURL: qdrantServer.URL, QdrantVectorSize: 8, QdrantDistance: "Cosine"})
	t.Cleanup(func() { _ = s.Close() })

	s.state.Mu.Lock()
	s.state.Config.Chat = model.ChatConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-chat"}
	s.state.Config.Embedding = model.EmbeddingConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "test-embed"}
	s.state.Mu.Unlock()

	kbID := s.ListKnowledgeBases()[0].ID
	if _, err := s.ConfigureWiki(kbID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Documents = append(kb.Documents, model.Document{ID: "doc-src", Name: "src.md", ContentChecksum: "sum-src"})
		kb.Wiki.Facts = []model.WikiFact{
			{
				ID:              "fact-unrelated-newer",
				Entity:          "Logistics",
				Attribute:       "Shipment",
				Statement:       "Packages ship on weekdays.",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				SourceRefs:      []model.WikiSourceRef{{DocumentID: "doc-src", Checksum: "sum-src"}},
				EffectiveDate:   "2026-10-01",
				IndexGeneration: "gen-1",
				CreatedAt:       "2026-10-01T00:00:00Z",
				UpdatedAt:       "2026-10-01T00:00:00Z",
			},
			{
				ID:              "fact-lexical-fallback",
				Entity:          "对外接口服务",
				Attribute:       "单页条数限制",
				Statement:       "列表接口单次查询最多返回 500 条记录。",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				SourceRefs:      []model.WikiSourceRef{{DocumentID: "doc-src", Checksum: "sum-src"}},
				EffectiveDate:   "2025-01-01",
				IndexGeneration: "gen-2",
				CreatedAt:       "2025-01-01T00:00:00Z",
				UpdatedAt:       "2025-01-01T00:00:00Z",
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	noteBody := "本次更新把查询接口返回记录的条数限制调整为 200 条。"
	notePath := filepath.Join(dir, "2026-05-meeting-notes.md")
	if err := os.WriteFile(notePath, []byte(noteBody), 0600); err != nil {
		t.Fatal(err)
	}
	doc := s.AddDocument(kbID, model.Document{
		ID:              "doc-fallback",
		KnowledgeBaseID: kbID,
		Name:            "2026-05-meeting-notes.md",
		Path:            notePath,
		ContentChecksum: hashDocumentContent(noteBody),
	})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: []string{doc.ID}, RequestKey: "fact-fallback"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected graceful degradation on fact search error, got %+v", job)
	}
	if capturedFirstFactID != "fact-lexical-fallback" {
		t.Fatalf("expected lexical fallback to rank fact-lexical-fallback first, got %q", capturedFirstFactID)
	}
}
