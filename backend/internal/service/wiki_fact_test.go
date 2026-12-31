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

	"ai-localbase/internal/model"
)

// TestWikiFactPartialSupersedePreservesSiblingFacts 验证“老文档多条事实仅废弃 1 条”：
// 其余未变更事实保持 active，被替代事实精准标为 superseded 并立即退出活跃召回。
func TestWikiFactPartialSupersedePreservesSiblingFacts(t *testing.T) {
	var round atomic.Int32
	var capturedActiveFacts []map[string]any

	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Sources []struct {
				DocumentID string `json:"documentId"`
				Checksum   string `json:"checksum"`
				Name       string `json:"name"`
				Content    string `json:"content"`
			} `json:"sources"`
			ActiveFacts []map[string]any `json:"activeFacts"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		step := round.Add(1)
		if step == 1 {
			src := payload.Sources[0]
			plan := model.WikiPlan{
				Pages: []model.WikiPageChange{},
				Facts: []model.WikiFactOperation{
					{
						Op:            WikiFactOpAdd,
						Entity:        "开放平台接口",
						Attribute:     "鉴权方式",
						Statement:     "开放平台查询接口统一使用 Header Token 鉴权。",
						EffectiveDate: "2025-05-10",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "鉴权方式：Header Token"}},
					},
					{
						Op:            WikiFactOpAdd,
						Entity:        "开放平台接口",
						Attribute:     "分页上限",
						Statement:     "单次查询分页上限为 500 条。",
						EffectiveDate: "2025-05-10",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "分页上限：500 条"}},
					},
					{
						Op:            WikiFactOpAdd,
						Entity:        "开放平台接口",
						Attribute:     "编号返回口径",
						Statement:     "开放接口默认明文返回账号编号。",
						EffectiveDate: "2025-05-10",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "编号口径：明文返回"}},
					},
				},
			}
			body, _ := json.Marshal(plan)
			return string(body), 200
		}

		capturedActiveFacts = payload.ActiveFacts
		var authFactID, codeFactID string
		for _, item := range payload.ActiveFacts {
			switch item["attribute"] {
			case "鉴权方式":
				authFactID, _ = item["factId"].(string)
			case "编号返回口径":
				codeFactID, _ = item["factId"].(string)
			}
		}
		src := payload.Sources[0]
		plan := model.WikiPlan{
			Pages: []model.WikiPageChange{},
			Facts: []model.WikiFactOperation{
				{
					Op:           WikiFactOpConfirm,
					TargetFactID: authFactID,
					SourceRefs:   []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "沿用 Header Token 鉴权"}},
				},
				{
					Op:            WikiFactOpSupersede,
					TargetFactID:  codeFactID,
					Entity:        "开放平台接口",
					Attribute:     "编号返回口径",
					Statement:     "开放接口账号编号仅返回后 4 位脱敏值，禁止返回明文。",
					EffectiveDate: "2026-11-06",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "编号改为仅返回后 4 位脱敏值"}},
				},
			},
		}
		body, _ := json.Marshal(plan)
		return string(body), 200
	})

	dir := t.TempDir()
	doc1Body := "鉴权方式：Header Token\n分页上限：500 条\n编号口径：明文返回"
	doc1Path := filepath.Join(dir, "20250510-api-开放接口.md")
	if err := os.WriteFile(doc1Path, []byte(doc1Body), 0600); err != nil {
		t.Fatal(err)
	}
	doc1 := s.AddDocument(kbID, model.Document{ID: "doc-api-v1", KnowledgeBaseID: kbID, Name: "20250510-api-开放接口.md", Path: doc1Path, ContentChecksum: hashDocumentContent(doc1Body)})

	job1, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: []string{doc1.ID}, RequestKey: "fact-v1"})
	if err != nil {
		t.Fatal(err)
	}
	job1 = waitWikiJob(t, s, kbID, job1.ID)
	if job1.Status != "succeeded" || len(job1.ChangedFactIDs) != 3 {
		t.Fatalf("job1 failed: %+v", job1)
	}

	doc2Body := "本次变更仅调整编号口径：编号改为仅返回后 4 位脱敏值。其余沿用 Header Token 鉴权。"
	doc2Path := filepath.Join(dir, "20261106-api-编号规范-knowledge.md")
	if err := os.WriteFile(doc2Path, []byte(doc2Body), 0600); err != nil {
		t.Fatal(err)
	}
	doc2 := s.AddDocument(kbID, model.Document{ID: "doc-api-v2", KnowledgeBaseID: kbID, Name: "20261106-api-编号规范-knowledge.md", Path: doc2Path, ContentChecksum: hashDocumentContent(doc2Body)})

	job2, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: []string{doc2.ID}, RequestKey: "fact-v2"})
	if err != nil {
		t.Fatal(err)
	}
	job2 = waitWikiJob(t, s, kbID, job2.ID)
	if job2.Status != "succeeded" {
		t.Fatalf("job2 failed: %+v", job2)
	}
	if len(capturedActiveFacts) != 3 {
		t.Fatalf("expected 3 activeFacts passed to round 2 compiler, got %d", len(capturedActiveFacts))
	}

	// 验证最终事实状态：3 条 active（鉴权、分页上限、新编号），1 条 superseded（旧编号）
	activeResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	activeFacts := activeResp["items"].([]model.WikiFact)
	if len(activeFacts) != 3 {
		t.Fatalf("expected 3 active facts, got %d: %+v", len(activeFacts), activeFacts)
	}
	supersededResp, err := s.WikiFacts(kbID, WikiFactStatusSuperseded, "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	supersededFacts := supersededResp["items"].([]model.WikiFact)
	if len(supersededFacts) != 1 {
		t.Fatalf("expected 1 superseded fact, got %d", len(supersededFacts))
	}
	oldCodeFact := supersededFacts[0]
	if oldCodeFact.Attribute != "编号返回口径" || oldCodeFact.SupersededBy == "" || oldCodeFact.SupersededAt != "2026-11-06" {
		t.Fatalf("unexpected superseded fact metadata: %+v", oldCodeFact)
	}

	// 验证读时守卫 filterWikiChunks：立刻过滤 superseded 旧事实，保留 active 新事实及未变更的兄弟事实
	kbSnap, _ := s.WikiSnapshot(kbID)
	testChunks := make([]RetrievedChunk, 0, len(kbSnap.Wiki.Facts))
	for _, fact := range kbSnap.Wiki.Facts {
		testChunks = append(testChunks, RetrievedChunk{
			DocumentChunk: buildWikiFactChunk(kbID, fact, fact.IndexGeneration),
			Score:         0.9,
		})
	}
	kept := s.filterWikiChunks(testChunks, true)
	if len(kept) != 3 {
		t.Fatalf("expected filterWikiChunks to keep 3 active facts and drop superseded fact, got %d", len(kept))
	}
	for _, item := range kept {
		if item.DocumentID == oldCodeFact.ID {
			t.Fatalf("superseded fact %s leaked into retrieval", oldCodeFact.ID)
		}
	}

	// 验证演进链详情 + 一键升格到 L1 顶层硬口径
	detail, err := s.WikiFactDetail(kbID, oldCodeFact.SupersededBy)
	if err != nil {
		t.Fatal(err)
	}
	if prev, ok := detail["supersedes"].(model.WikiFact); !ok || prev.ID != oldCodeFact.ID {
		t.Fatalf("expected supersedes chain to point to %s, got %+v", oldCodeFact.ID, detail["supersedes"])
	}
	promotedRule, _, created, err := s.PromoteWikiFactToExplicitRule(kbID, oldCodeFact.SupersededBy, "", "", 10, "user", "")
	if err != nil || !created || promotedRule.Module != "开放平台接口" || promotedRule.Title != "编号返回口径" {
		t.Fatalf("promote fact failed: rule=%+v created=%v err=%v", promotedRule, created, err)
	}
}

// TestWikiFactConflictProtectsExplicitRule 验证 L1 顶层硬口径绝对不可被后台 Wiki 静默覆写：
// 矛盾资料只落盘为 conflict 候选并触发 high 级别 explicit-rule-conflict 告警。
func TestWikiFactConflictProtectsExplicitRule(t *testing.T) {
	var capturedRules []map[string]any
	var targetRuleID string

	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Sources []struct {
				DocumentID string `json:"documentId"`
				Checksum   string `json:"checksum"`
			} `json:"sources"`
			ExplicitRules []map[string]any `json:"explicitRules"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		capturedRules = payload.ExplicitRules
		src := payload.Sources[0]
		plan := model.WikiPlan{
			Pages: []model.WikiPageChange{},
			Facts: []model.WikiFactOperation{{
				Op:             WikiFactOpConflict,
				Entity:         "财务退款",
				Attribute:      "退款周期",
				Statement:      "新草案建议将退款期限延长至 30 天。",
				EffectiveDate:  "2026-12-09",
				ConflictRuleID: targetRuleID,
				Reason:         "新文档提出 30 天退款期限，与人工确认的 L1 硬口径 7 天矛盾",
				SourceRefs:     []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "退款期限延长至 30 天"}},
			}},
		}
		body, _ := json.Marshal(plan)
		return string(body), 200
	})

	rule, _, err := s.UpsertExplicitRule(kbID, model.ExplicitRuleUpsertRequest{
		Module:        "财务退款",
		Title:         "退款周期硬口径",
		Rule:          "标准订单退款期限严格为 7 天。",
		EffectiveDate: "2026-01-01",
		ConfirmedBy:   "user",
	})
	if err != nil {
		t.Fatal(err)
	}
	targetRuleID = rule.ID

	dir := t.TempDir()
	docBody := "讨论稿：建议退款期限延长至 30 天。"
	docPath := filepath.Join(dir, "20261209-退款讨论.md")
	if err := os.WriteFile(docPath, []byte(docBody), 0600); err != nil {
		t.Fatal(err)
	}
	doc := s.AddDocument(kbID, model.Document{ID: "doc-refund-draft", KnowledgeBaseID: kbID, Name: "20261209-退款讨论.md", Path: docPath, ContentChecksum: hashDocumentContent(docBody)})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: []string{doc.ID}, RequestKey: "conflict-test"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected conflict job to succeed and raise issue, got %+v", job)
	}
	if len(capturedRules) != 1 || capturedRules[0]["ruleId"] != rule.ID {
		t.Fatalf("expected active explicit rules injected into wiki compile payload, got %+v", capturedRules)
	}

	// 1. L1 硬口径纹丝不动
	rulesAfter, err := s.ListExplicitRules(kbID, ExplicitRuleStatusActive, "", "")
	if err != nil || len(rulesAfter) != 1 || rulesAfter[0].Rule != "标准订单退款期限严格为 7 天。" {
		t.Fatalf("explicit rule was unexpectedly mutated: %+v", rulesAfter)
	}

	// 2. 冲突事实处于 conflict 挂起态，不能进入活跃召回，也不能直接升格 L1
	conflictsResp, err := s.WikiFacts(kbID, WikiFactStatusConflict, "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	conflicts := conflictsResp["items"].([]model.WikiFact)
	if len(conflicts) != 1 || conflicts[0].ConflictRuleID != rule.ID {
		t.Fatalf("expected 1 conflict fact referencing %s, got %+v", rule.ID, conflicts)
	}
	if _, _, _, err := s.PromoteWikiFactToExplicitRule(kbID, conflicts[0].ID, "", "", 0, "user", ""); err == nil {
		t.Fatal("expected conflict fact promotion to be rejected before human resolution")
	}

	// 3. 自动生成 high 级别 explicit-rule-conflict 问题单
	issuesResp, err := s.WikiIssues(kbID, "open", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	issues := issuesResp["items"].([]model.WikiIssue)
	if len(issues) != 1 || issues[0].Type != "explicit-rule-conflict" || issues[0].Severity != "high" || len(issues[0].RuleIDs) != 1 || issues[0].RuleIDs[0] != rule.ID {
		t.Fatalf("expected high explicit-rule-conflict issue, got %+v", issues)
	}

	// 4. 人工裁决通过后可转为 active 并进入召回
	resolved, err := s.UpdateWikiFact(kbID, conflicts[0].ID, WikiFactStatusActive, "业务总监已拍板延长至30天", "", "", "", "")
	if err != nil || resolved.Status != WikiFactStatusActive {
		t.Fatalf("manual fact resolution failed: %+v err=%v", resolved, err)
	}

	// 5. 原始来源删除后，依赖该来源的 fact 标记为 missing-source 且结构 lint 报错
	if _, err := s.DeleteDocument(kbID, doc.ID); err != nil {
		t.Fatal(err)
	}
	lintJob, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-after-delete"})
	if err != nil {
		t.Fatal(err)
	}
	lintJob = waitWikiJob(t, s, kbID, lintJob.ID)
	if lintJob.Status != "succeeded" {
		t.Fatalf("lint job failed: %+v", lintJob)
	}
	issuesAfterDelete, _ := s.WikiIssues(kbID, "open", 0, 20)
	foundMissing := false
	for _, item := range issuesAfterDelete["items"].([]model.WikiIssue) {
		if item.Type == "missing-source" && strings.Contains(item.Reason, doc.ID) {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("expected missing-source lint issue for fact after source deletion, got %+v", issuesAfterDelete["items"])
	}
}

// TestWikiCompileBudgetsLargeActiveFactsByRelevance 验证大知识库存在数百条活跃原子事实时，
// 编译器按相关性筛选并在预算内截断 activeFacts，不触发 60000 字符容量失败且不挤占关联旧页。
func TestWikiCompileBudgetsLargeActiveFactsByRelevance(t *testing.T) {
	var capturedInputRunes int
	var capturedFactIDs []string
	var capturedRelatedPageIDs []string

	s, kbID, doc := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		input := req.Messages[len(req.Messages)-1].Content
		capturedInputRunes = len([]rune(input))
		var payload struct {
			Sources      []wikiSourceInput `json:"sources"`
			ActiveFacts  []map[string]any  `json:"activeFacts"`
			RelatedPages []map[string]any  `json:"relatedPages"`
		}
		if err := json.Unmarshal([]byte(input), &payload); err != nil {
			t.Fatalf("unmarshal compile payload: %v", err)
		}
		capturedFactIDs = nil
		for _, item := range payload.ActiveFacts {
			if id, ok := item["factId"].(string); ok {
				capturedFactIDs = append(capturedFactIDs, id)
			}
		}
		capturedRelatedPageIDs = nil
		for _, item := range payload.RelatedPages {
			if id, ok := item["pageId"].(string); ok {
				capturedRelatedPageIDs = append(capturedRelatedPageIDs, id)
			}
		}
		src := payload.Sources[0]
		plan := model.WikiPlan{
			Pages: []model.WikiPageChange{
				{
					PageID:       "wiki-target",
					BaseRevision: 1,
					Title:        "开放平台接口分组权限",
					PageType:     "topic",
					Markdown:     "# 现行生效结论\n开放接口分组权限已改为调用方级配置。",
					SourceRefs:   []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: src.Content}},
				},
			},
			Facts: []model.WikiFactOperation{
				{
					Op:            WikiFactOpSupersede,
					TargetFactID:  "fact-target-entity",
					Entity:        "开放接口分组权限",
					Attribute:     "配置粒度",
					Statement:     "开放分组已改为每个调用方独立配置。",
					EffectiveDate: "2026-11-25",
					PageID:        "wiki-target",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: src.Content}},
				},
			},
		}
		raw, _ := json.Marshal(plan)
		return string(raw), 200
	})

	// 写入指向目标主题的新原文
	if err := os.WriteFile(doc.Path, []byte("2026-11-25 开放接口分组权限改为调用方独立配置，不再使用全局键。"), 0600); err != nil {
		t.Fatal(err)
	}
	pagePath := doc.Path + ".wiki"
	if err := os.WriteFile(pagePath, []byte("# 开放平台接口分组权限\n旧版采用全局配置。"), 0600); err != nil {
		t.Fatal(err)
	}
	s.AddDocument(kbID, model.Document{
		ID:   "wiki-target",
		Name: "开放平台接口分组权限",
		Path: pagePath,
		Kind: "wiki",
		Wiki: &model.WikiPageMetadata{Revision: 1, PageType: "topic", Freshness: "fresh"},
	})

	// 注入 300 条总计超过 75000 字符的活跃原子事实（远超 60000 字符请求硬上限）
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		filler := strings.Repeat("历史无关模块业务口径说明内容", 18)
		for i := 0; i < 298; i++ {
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID:            fmt.Sprintf("fact-noise-%03d", i),
				Entity:        fmt.Sprintf("无关历史模块-%03d", i),
				Attribute:     fmt.Sprintf("旧属性-%03d", i),
				Statement:     filler,
				Status:        WikiFactStatusActive,
				Freshness:     "fresh",
				EffectiveDate: "2026-08-01",
				PageID:        "wiki-other",
				CreatedAt:     "2026-08-01T00:00:00Z",
				UpdatedAt:     "2026-08-01T00:00:00Z",
			})
		}
		kb.Wiki.Facts = append(kb.Wiki.Facts,
			model.WikiFact{
				ID:            "fact-target-page",
				Entity:        "旧版接口",
				Attribute:     "默认分组",
				Statement:     "旧版默认开放标准档位。",
				Status:        WikiFactStatusActive,
				Freshness:     "fresh",
				EffectiveDate: "2026-09-22",
				PageID:        "wiki-target",
				CreatedAt:     "2026-09-22T00:00:00Z",
				UpdatedAt:     "2026-09-22T00:00:00Z",
			},
			model.WikiFact{
				ID:            "fact-target-entity",
				Entity:        "开放接口分组权限",
				Attribute:     "配置粒度",
				Statement:     "旧版为全局配置键。",
				Status:        WikiFactStatusActive,
				Freshness:     "fresh",
				EffectiveDate: "2026-09-22",
				PageID:        "wiki-target",
				CreatedAt:     "2026-09-22T00:00:00Z",
				UpdatedAt:     "2026-09-22T00:00:00Z",
			},
		)
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{
		DocumentIDs:  []string{doc.ID},
		TargetPageID: "wiki-target",
		RequestKey:   "budget-large-active-facts",
	})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected compile job with 300 active facts to succeed, got %+v", job)
	}
	if capturedInputRunes <= 0 || capturedInputRunes > wikiPlanHardPayloadRunes {
		t.Fatalf("expected payload within hard budget %d, got %d", wikiPlanHardPayloadRunes, capturedInputRunes)
	}
	if len(capturedFactIDs) == 0 || len(capturedFactIDs) > wikiActiveFactsMaxCount {
		t.Fatalf("expected budgeted activeFacts in (0, %d], got %d", wikiActiveFactsMaxCount, len(capturedFactIDs))
	}
	hasTargetPageFact, hasTargetEntityFact := false, false
	for _, id := range capturedFactIDs {
		if id == "fact-target-page" {
			hasTargetPageFact = true
		}
		if id == "fact-target-entity" {
			hasTargetEntityFact = true
		}
	}
	if !hasTargetPageFact || !hasTargetEntityFact {
		t.Fatalf("expected high-relevance target facts to be prioritized, got %v", capturedFactIDs)
	}
	hasRelatedTarget := false
	for _, id := range capturedRelatedPageIDs {
		if id == "wiki-target" {
			hasRelatedTarget = true
		}
	}
	if !hasRelatedTarget {
		t.Fatalf("expected target baseline page not crowded out by facts, got %v", capturedRelatedPageIDs)
	}
}

type recordedQdrantRequests struct {
	mu           sync.Mutex
	upserts      []string
	deleteBodies []string
}

func (r *recordedQdrantRequests) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upserts = nil
	r.deleteBodies = nil
}

func (r *recordedQdrantRequests) snapshot() ([]string, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.upserts...), append([]string(nil), r.deleteBodies...)
}

func newRecordingQdrantFixture(t *testing.T, dimension int) (*QdrantService, *recordedQdrantRequests) {
	t.Helper()
	rec := &recordedQdrantRequests{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet:
			fmt.Fprintf(w, `{"result":{"config":{"params":{"vectors":{"size":%d,"distance":"Cosine"}}}}}`, dimension)
			return
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points"):
			rec.mu.Lock()
			rec.upserts = append(rec.upserts, string(bodyBytes))
			rec.mu.Unlock()
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/points/delete"):
			rec.mu.Lock()
			rec.deleteBodies = append(rec.deleteBodies, string(bodyBytes))
			rec.mu.Unlock()
		}
		_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
	}))
	t.Cleanup(server.Close)
	return NewQdrantService(model.ServerConfig{QdrantURL: server.URL, QdrantVectorSize: dimension}), rec
}

func assertConfirmedFactHealthy(t *testing.T, s *AppService, rec *recordedQdrantRequests, kbID, factID, oldGen string) model.WikiFact {
	t.Helper()

	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	var fact *model.WikiFact
	for i := range kb.Wiki.Facts {
		if kb.Wiki.Facts[i].ID == factID {
			copyFact := kb.Wiki.Facts[i]
			fact = &copyFact
			break
		}
	}
	if fact == nil {
		t.Fatalf("fact %s not found", factID)
	}
	if !wikiFactUsable(kb, *fact) {
		t.Fatalf("expected wikiFactUsable=true for confirmed fact, got false: %+v", *fact)
	}

	rec.reset()
	if err := s.syncSingleWikiFactIndex(kbID, factID); err != nil {
		t.Fatalf("syncSingleWikiFactIndex failed: %v", err)
	}
	upserts, deletes := rec.snapshot()
	if len(upserts) != 1 {
		t.Fatalf("expected 1 Qdrant upsert for confirmed fact, got %d (deletes=%v)", len(upserts), deletes)
	}
	for _, delBody := range deletes {
		if !strings.Contains(delBody, `"index_generation"`) || (oldGen != "" && !strings.Contains(delBody, oldGen)) {
			t.Fatalf("expected syncSingleWikiFactIndex not to call deleteDocumentChunks for confirmed fact (oldGen=%q), got delete: %s", oldGen, delBody)
		}
	}

	kbAfterSync, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	var synced *model.WikiFact
	for i := range kbAfterSync.Wiki.Facts {
		if kbAfterSync.Wiki.Facts[i].ID == factID {
			copyFact := kbAfterSync.Wiki.Facts[i]
			synced = &copyFact
			break
		}
	}
	if synced == nil || synced.IndexGeneration == "" || synced.IndexGeneration == oldGen {
		t.Fatalf("expected new IndexGeneration after sync (old=%q), got %+v", oldGen, synced)
	}

	kept := s.filterWikiChunks([]RetrievedChunk{{
		DocumentChunk: buildWikiFactChunk(kbID, *synced, synced.IndexGeneration),
		Score:         0.95,
	}}, true)
	if len(kept) != 1 || kept[0].DocumentID != factID {
		t.Fatalf("expected filterWikiChunks(evidence=true) to return confirmed fact %s, got %+v", factID, kept)
	}

	lintJob := model.WikiJob{ID: "lint-" + factID, KnowledgeBaseID: kbID, Kind: "lint", Semantic: false}
	if err := s.runWikiLint(&lintJob, model.ChatModelConfig{}); err != nil {
		t.Fatalf("runWikiLint failed: %v", err)
	}
	issuesResp, err := s.WikiIssues(kbID, "open", 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, issue := range issuesResp["items"].([]model.WikiIssue) {
		if (issue.Type == "stale-source" || issue.Type == "missing-source") && strings.Contains(strings.Join(issue.FactIDs, ","), factID) {
			t.Fatalf("unexpected lint issue for confirmed fact %s: %+v", factID, issue)
		}
	}
	return *synced
}

// TestWikiFactConfirmPrunesStaleSingleSourceRef 验证单来源文档更新并 confirm 后，旧版本 checksum 引文被清理，
// 事实保持可用、可写入新代际 Qdrant 向量、通过 evidence 过滤且无 stale-source/missing-source 体检告警。
func TestWikiFactConfirmPrunesStaleSingleSourceRef(t *testing.T) {
	s, kbID, doc := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
	qdrant, rec := newRecordingQdrantFixture(t, 768)
	s.qdrant = qdrant

	var factID string
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		changed, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:            WikiFactOpAdd,
			Entity:        "退款政策",
			Attribute:     "退款期限",
			Statement:     "标准订单退款期限为七天。",
			EffectiveDate: "2026-01-01",
			SourceRefs:    []model.WikiSourceRef{{DocumentID: doc.ID, Checksum: doc.ContentChecksum, Quote: "退款期限为七天。"}},
		}}, map[string]string{}, map[string]bool{})
		if err != nil {
			return err
		}
		factID = changed[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.syncSingleWikiFactIndex(kbID, factID); err != nil {
		t.Fatal(err)
	}
	kbInitial, _ := s.WikiSnapshot(kbID)
	oldGen := kbInitial.Wiki.Facts[0].IndexGeneration

	// 更新源文档到 v2 并记录来源变更（将依赖事实标记为 stale）
	v2Body := "修订说明：退款期限为七天，自签收日起算。"
	if err := os.WriteFile(doc.Path, []byte(v2Body), 0600); err != nil {
		t.Fatal(err)
	}
	doc.ContentChecksum = hashDocumentContent(v2Body)
	if err := s.recordWikiSourceChange(doc); err != nil {
		t.Fatal(err)
	}

	// confirm 新版本引文
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		_, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:            WikiFactOpConfirm,
			TargetFactID:  factID,
			EffectiveDate: "2026-02-01",
			SourceRefs:    []model.WikiSourceRef{{DocumentID: doc.ID, Checksum: doc.ContentChecksum, Quote: "退款期限为七天，自签收日起算。"}},
		}}, map[string]string{}, map[string]bool{})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	synced := assertConfirmedFactHealthy(t, s, rec, kbID, factID, oldGen)
	if len(synced.SourceRefs) != 1 || synced.SourceRefs[0].DocumentID != doc.ID || synced.SourceRefs[0].Checksum != doc.ContentChecksum || synced.SourceRefs[0].Quote != "退款期限为七天，自签收日起算。" {
		t.Fatalf("expected only v2 sourceRef after confirm, got %+v", synced.SourceRefs)
	}
}

// TestWikiFactConfirmMultiSourcePartialUpdate 验证多来源事实在部分来源更新后 confirm：
// 1) 更新的来源替换旧 checksum，未变更的现行来源得以保留，误挂的 wiki 页面来源被清理；
// 2) 再次 confirm 同一未变更来源的新引文时，旧引文被新引文替换而非重复堆积。
func TestWikiFactConfirmMultiSourcePartialUpdate(t *testing.T) {
	s, kbID, docA := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
	qdrant, rec := newRecordingQdrantFixture(t, 768)
	s.qdrant = qdrant

	dir := t.TempDir()
	docBBody := "补充口径：退款期限为七天。客服审批需在 24 小时内完成。"
	docBPath := filepath.Join(dir, "doc-b.md")
	if err := os.WriteFile(docBPath, []byte(docBBody), 0600); err != nil {
		t.Fatal(err)
	}
	docB := s.AddDocument(kbID, model.Document{
		ID:              "source-b",
		KnowledgeBaseID: kbID,
		Name:            "补充规则",
		Path:            docBPath,
		ContentChecksum: hashDocumentContent(docBBody),
	})
	wikiPagePath := filepath.Join(dir, "wiki-page.md")
	if err := os.WriteFile(wikiPagePath, []byte("# 退款概览"), 0600); err != nil {
		t.Fatal(err)
	}
	wikiDoc := s.AddDocument(kbID, model.Document{
		ID:              "wiki-page-1",
		KnowledgeBaseID: kbID,
		Name:            "退款概览",
		Path:            wikiPagePath,
		Kind:            "wiki",
		ContentChecksum: hashDocumentContent("# 退款概览"),
		Wiki:            &model.WikiPageMetadata{Revision: 1, PageType: "topic", Freshness: "fresh"},
	})

	var factID string
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		changed, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:            WikiFactOpAdd,
			Entity:        "退款政策",
			Attribute:     "退款期限",
			Statement:     "标准订单退款期限为七天。",
			EffectiveDate: "2026-01-01",
			SourceRefs: []model.WikiSourceRef{
				{DocumentID: docA.ID, Checksum: docA.ContentChecksum, Quote: "退款期限为七天。"},
				{DocumentID: docB.ID, Checksum: docB.ContentChecksum, Quote: "退款期限为七天。"},
			},
		}}, map[string]string{}, map[string]bool{})
		if err != nil {
			return err
		}
		factID = changed[0]
		// 注入一条指向 wiki 页面的非法历史引文，验证 confirm 时一并清理
		kb.Wiki.Facts[0].SourceRefs = append(kb.Wiki.Facts[0].SourceRefs, model.WikiSourceRef{
			DocumentID: wikiDoc.ID,
			Checksum:   wikiDoc.ContentChecksum,
			Quote:      "# 退款概览",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 仅更新 docA 到 v2，docB 保持不变
	docAV2Body := "2026新版：退款期限为七天，节假日顺延。"
	if err := os.WriteFile(docA.Path, []byte(docAV2Body), 0600); err != nil {
		t.Fatal(err)
	}
	docA.ContentChecksum = hashDocumentContent(docAV2Body)
	if err := s.recordWikiSourceChange(docA); err != nil {
		t.Fatal(err)
	}

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		_, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:            WikiFactOpConfirm,
			TargetFactID:  factID,
			EffectiveDate: "2026-03-01",
			SourceRefs:    []model.WikiSourceRef{{DocumentID: docA.ID, Checksum: docA.ContentChecksum, Quote: "退款期限为七天，节假日顺延。"}},
		}}, map[string]string{}, map[string]bool{})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	synced := assertConfirmedFactHealthy(t, s, rec, kbID, factID, "")
	if len(synced.SourceRefs) != 2 {
		t.Fatalf("expected 2 sourceRefs (docB retained + docA v2), got %+v", synced.SourceRefs)
	}
	byDoc := map[string]model.WikiSourceRef{}
	for _, ref := range synced.SourceRefs {
		byDoc[ref.DocumentID] = ref
	}
	if refA, ok := byDoc[docA.ID]; !ok || refA.Checksum != docA.ContentChecksum || refA.Quote != "退款期限为七天，节假日顺延。" {
		t.Fatalf("expected docA v2 ref, got %+v", synced.SourceRefs)
	}
	if refB, ok := byDoc[docB.ID]; !ok || refB.Checksum != docB.ContentChecksum || refB.Quote != "退款期限为七天。" {
		t.Fatalf("expected docB v1 ref retained, got %+v", synced.SourceRefs)
	}

	// 再次 confirm 刷新 docB 的引文，验证旧 quote 被新 quote 替换，且 docA 仍保留
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		_, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:           WikiFactOpConfirm,
			TargetFactID: factID,
			SourceRefs:   []model.WikiSourceRef{{DocumentID: docB.ID, Checksum: docB.ContentChecksum, Quote: "补充口径：退款期限为七天。"}},
		}}, map[string]string{}, map[string]bool{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	synced2 := assertConfirmedFactHealthy(t, s, rec, kbID, factID, synced.IndexGeneration)
	if len(synced2.SourceRefs) != 3 {
		t.Fatalf("expected still-valid docB quote to be kept beside the new one, got %+v", synced2.SourceRefs)
	}
	byDoc2 := map[string]model.WikiSourceRef{}
	for _, ref := range synced2.SourceRefs {
		byDoc2[ref.DocumentID] = ref
	}
	if byDoc2[docB.ID].Quote != "补充口径：退款期限为七天。" || byDoc2[docA.ID].Checksum != docA.ContentChecksum {
		t.Fatalf("unexpected sourceRefs after refreshing docB quote: %+v", synced2.SourceRefs)
	}
}

// TestWikiFactConfirmPrunesDeletedSourceRef 验证多来源事实在其中一个源文档被删除后，
// 用剩余现行文档 confirm 能移除已删来源引用，事实保持可用、保留 Qdrant 索引、可检索且无 missing-source 告警。
func TestWikiFactConfirmPrunesDeletedSourceRef(t *testing.T) {
	s, kbID, docDel := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
	qdrant, rec := newRecordingQdrantFixture(t, 768)
	s.qdrant = qdrant

	dir := t.TempDir()
	keepBody := "长期有效规范：退款期限为七天。"
	keepPath := filepath.Join(dir, "doc-keep.md")
	if err := os.WriteFile(keepPath, []byte(keepBody), 0600); err != nil {
		t.Fatal(err)
	}
	docKeep := s.AddDocument(kbID, model.Document{
		ID:              "source-keep",
		KnowledgeBaseID: kbID,
		Name:            "长期有效规范",
		Path:            keepPath,
		ContentChecksum: hashDocumentContent(keepBody),
	})

	var factID string
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		changed, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:            WikiFactOpAdd,
			Entity:        "退款政策",
			Attribute:     "退款期限",
			Statement:     "标准订单退款期限为七天。",
			EffectiveDate: "2026-01-01",
			SourceRefs: []model.WikiSourceRef{
				{DocumentID: docDel.ID, Checksum: docDel.ContentChecksum, Quote: "退款期限为七天。"},
				{DocumentID: docKeep.ID, Checksum: docKeep.ContentChecksum, Quote: "退款期限为七天。"},
			},
		}}, map[string]string{}, map[string]bool{})
		if err != nil {
			return err
		}
		factID = changed[0]
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.syncSingleWikiFactIndex(kbID, factID); err != nil {
		t.Fatal(err)
	}
	kbInitial, _ := s.WikiSnapshot(kbID)
	oldGen := kbInitial.Wiki.Facts[0].IndexGeneration

	// 删除其中一个来源文档
	if _, err := s.DeleteDocument(kbID, docDel.ID); err != nil {
		t.Fatal(err)
	}

	// 使用剩余现行文档 confirm 该事实
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		_, _, err := applyWikiFactOperations(kb, []model.WikiFactOperation{{
			Op:           WikiFactOpConfirm,
			TargetFactID: factID,
			SourceRefs:   []model.WikiSourceRef{{DocumentID: docKeep.ID, Checksum: docKeep.ContentChecksum, Quote: "长期有效规范：退款期限为七天。"}},
		}}, map[string]string{}, map[string]bool{})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	synced := assertConfirmedFactHealthy(t, s, rec, kbID, factID, oldGen)
	if len(synced.SourceRefs) != 2 {
		t.Fatalf("expected deleted sourceRef to be pruned and both docKeep quotes retained, got %+v", synced.SourceRefs)
	}
	for _, ref := range synced.SourceRefs {
		if ref.DocumentID != docKeep.ID || ref.Checksum != docKeep.ContentChecksum {
			t.Fatalf("unexpected sourceRef after pruning: %+v", ref)
		}
	}
}

// TestUpdateWikiFactResolvesLinkedConflictIssuesAndSurvivesLint 验证人工裁决 conflict 事实为 active 或 archived 时，
// 同次提交自动将关联的 open 冲突问题单置为 resolved 并刷新指纹，不误关无关结构问题，且后续 runWikiLint 保持 resolved。
func TestUpdateWikiFactResolvesLinkedConflictIssuesAndSurvivesLint(t *testing.T) {
	s, kbID, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })

	rule, _, err := s.UpsertExplicitRule(kbID, model.ExplicitRuleUpsertRequest{
		Module:        "财务退款",
		Title:         "退款周期硬口径",
		Rule:          "标准订单退款期限严格为 7 天。",
		EffectiveDate: "2026-01-01",
		ConfirmedBy:   "user",
	})
	if err != nil {
		t.Fatal(err)
	}

	pageIDs, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{
		{Key: "main", Title: "退款说明", PageType: "question", Markdown: "退款期限为七天。", Links: []string{"dead"}},
		{Key: "dead", Title: "待删页", PageType: "question", Markdown: "临时"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDocument(kbID, pageIDs[1]); err != nil {
		t.Fatal(err)
	}

	ref := model.WikiSourceRef{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}
	var factRuleConflictID, factDupConflictID string
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID:            "fact-base-active",
			Entity:        "财务退款",
			Attribute:     "审批渠道",
			Statement:     "退款审批统一走财务系统。",
			Status:        WikiFactStatusActive,
			Freshness:     "fresh",
			EffectiveDate: "2026-05-01",
			SourceRefs:    []model.WikiSourceRef{ref},
			CreatedAt:     "2026-05-01T00:00:00Z",
			UpdatedAt:     "2026-05-01T00:00:00Z",
		})
		_, keys, err := applyWikiFactOperations(kb, []model.WikiFactOperation{
			{
				Op:             WikiFactOpConflict,
				Key:            "rule-conflict",
				Entity:         "财务退款",
				Attribute:      "退款周期",
				Statement:      "草案建议退款期限改为 15 天。",
				EffectiveDate:  "2026-06-01",
				ConflictRuleID: rule.ID,
				Reason:         "与 L1 硬口径冲突",
				SourceRefs:     []model.WikiSourceRef{ref},
			},
			{
				Op:            WikiFactOpConflict,
				Key:           "dup-conflict",
				TargetFactID:  "fact-base-active",
				Entity:        "财务退款",
				Attribute:     "审批渠道",
				Statement:     "退款审批改为飞书群审批。",
				EffectiveDate: "2026-06-02",
				Reason:        "与现行活跃事实矛盾",
				SourceRefs:    []model.WikiSourceRef{ref},
			},
		}, map[string]string{}, map[string]bool{})
		if err != nil {
			return err
		}
		factRuleConflictID = keys["rule-conflict"]
		factDupConflictID = keys["dup-conflict"]
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 先运行一次结构 lint，生成无关的 broken-link 结构问题。
	lint1, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-before-arbitration"})
	if err != nil {
		t.Fatal(err)
	}
	lint1 = waitWikiJob(t, s, kbID, lint1.ID)
	if lint1.Status != "succeeded" {
		t.Fatalf("lint1 failed: %+v", lint1)
	}

	// 1. 将 L1 冲突事实裁决为 archived，应关闭 explicit-rule-conflict。
	if _, err := s.UpdateWikiFact(kbID, factRuleConflictID, WikiFactStatusArchived, "维持 L1 硬口径，废弃草案", "", "", "", ""); err != nil {
		t.Fatal(err)
	}
	// 2. 将重复事实冲突裁决为 active，应关闭 suspected-contradiction 并刷新指纹。
	if _, err := s.UpdateWikiFact(kbID, factDupConflictID, WikiFactStatusActive, "人工确认两条口径并行有效", "", "", "", ""); err != nil {
		t.Fatal(err)
	}

	// 再次运行 lint，验证两条冲突问题仍保持 resolved，而无关的 broken-link 仍保持 open。
	lint2, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-after-arbitration"})
	if err != nil {
		t.Fatal(err)
	}
	lint2 = waitWikiJob(t, s, kbID, lint2.ID)
	if lint2.Status != "succeeded" {
		t.Fatalf("lint2 failed: %+v", lint2)
	}

	resolvedResp, err := s.WikiIssues(kbID, "resolved", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	resolvedIssues := resolvedResp["items"].([]model.WikiIssue)
	if len(resolvedIssues) != 2 {
		t.Fatalf("expected 2 resolved conflict issues after arbitration and lint, got %+v", resolvedIssues)
	}
	byType := map[string]model.WikiIssue{}
	for _, issue := range resolvedIssues {
		byType[issue.Type] = issue
	}
	if byType["explicit-rule-conflict"].Reason != "维持 L1 硬口径，废弃草案" {
		t.Fatalf("unexpected explicit-rule-conflict issue: %+v", byType["explicit-rule-conflict"])
	}
	if byType["suspected-contradiction"].Reason != "人工确认两条口径并行有效" {
		t.Fatalf("unexpected suspected-contradiction issue: %+v", byType["suspected-contradiction"])
	}

	openResp, err := s.WikiIssues(kbID, "open", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	openIssues := openResp["items"].([]model.WikiIssue)
	if len(openIssues) != 1 || openIssues[0].Type != "broken-link" {
		t.Fatalf("expected only unrelated broken-link issue to remain open, got %+v", openIssues)
	}
}

// TestWikiFactSupersedeRejectsOlderEffectiveDate 验证更早生效日期的事实不能通过 supersede 覆盖更新的活跃事实。
func TestWikiFactSupersedeRejectsOlderEffectiveDate(t *testing.T) {
	s, kbID, _ := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })

	dir := t.TempDir()
	oldBody := "旧版规定：编号默认明文返回。"
	oldPath := filepath.Join(dir, "20250510-old-policy.md")
	if err := os.WriteFile(oldPath, []byte(oldBody), 0600); err != nil {
		t.Fatal(err)
	}
	oldDoc := s.AddDocument(kbID, model.Document{
		ID:              "doc-old-2025",
		KnowledgeBaseID: kbID,
		Name:            "20250510-old-policy.md",
		Path:            oldPath,
		ContentChecksum: hashDocumentContent(oldBody),
	})

	newBody := "新版规定：编号仅返回后 4 位脱敏值。"
	newPath := filepath.Join(dir, "20261201-new-policy.md")
	if err := os.WriteFile(newPath, []byte(newBody), 0600); err != nil {
		t.Fatal(err)
	}
	newDoc := s.AddDocument(kbID, model.Document{
		ID:              "doc-new-2026",
		KnowledgeBaseID: kbID,
		Name:            "20261201-new-policy.md",
		Path:            newPath,
		ContentChecksum: hashDocumentContent(newBody),
	})

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID:            "fact-newer",
			Entity:        "开放平台接口",
			Attribute:     "编号返回口径",
			Statement:     "编号仅返回后 4 位脱敏值。",
			Status:        WikiFactStatusActive,
			Freshness:     "fresh",
			EffectiveDate: "2026-11-06",
			SourceRefs:    []model.WikiSourceRef{{DocumentID: newDoc.ID, Checksum: newDoc.ContentChecksum, Quote: "编号仅返回后 4 位脱敏值"}},
			CreatedAt:     "2026-11-06T00:00:00Z",
			UpdatedAt:     "2026-11-06T00:00:00Z",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	kbSnap, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 显式传入更早的 effectiveDate，应被拒绝且不得覆盖活跃事实。
	olderExplicitOp := []model.WikiFactOperation{{
		Op:            WikiFactOpSupersede,
		TargetFactID:  "fact-newer",
		Entity:        "开放平台接口",
		Attribute:     "编号返回口径",
		Statement:     "编号默认明文返回。",
		EffectiveDate: "2025-05-10",
		SourceRefs:    []model.WikiSourceRef{{DocumentID: oldDoc.ID, Checksum: oldDoc.ContentChecksum, Quote: "编号默认明文返回"}},
	}}
	if _, _, err := applyWikiFactOperations(&kbSnap, olderExplicitOp, map[string]string{}, map[string]bool{}); err == nil {
		t.Fatal("expected supersede with older explicit effectiveDate to be rejected")
	}

	// 2. 省略 effectiveDate 但来源文档日期更早，同样应被拒绝。
	olderInferredOp := []model.WikiFactOperation{{
		Op:           WikiFactOpSupersede,
		TargetFactID: "fact-newer",
		Entity:       "开放平台接口",
		Attribute:    "编号返回口径",
		Statement:    "编号默认明文返回。",
		SourceRefs:   []model.WikiSourceRef{{DocumentID: oldDoc.ID, Checksum: oldDoc.ContentChecksum, Quote: "编号默认明文返回"}},
	}}
	if _, _, err := applyWikiFactOperations(&kbSnap, olderInferredOp, map[string]string{}, map[string]bool{}); err == nil {
		t.Fatal("expected supersede with older inferred source date to be rejected")
	}

	// 确认目标活跃事实未被改写。
	if len(kbSnap.Wiki.Facts) != 1 || kbSnap.Wiki.Facts[0].Status != WikiFactStatusActive || kbSnap.Wiki.Facts[0].SupersededBy != "" {
		t.Fatalf("newer active fact was unexpectedly modified: %+v", kbSnap.Wiki.Facts)
	}

	// 3. 更新的 effectiveDate 仍可正常 supersede。
	newerOp := []model.WikiFactOperation{{
		Op:            WikiFactOpSupersede,
		TargetFactID:  "fact-newer",
		Entity:        "开放平台接口",
		Attribute:     "编号返回口径",
		Statement:     "编号仅返回后 4 位脱敏值（2026-12 修订版）。",
		EffectiveDate: "2026-12-01",
		SourceRefs:    []model.WikiSourceRef{{DocumentID: newDoc.ID, Checksum: newDoc.ContentChecksum, Quote: "编号仅返回后 4 位脱敏值"}},
	}}
	if _, _, err := applyWikiFactOperations(&kbSnap, newerOp, map[string]string{}, map[string]bool{}); err != nil {
		t.Fatalf("expected supersede with newer effectiveDate to succeed, got %v", err)
	}
	if kbSnap.Wiki.Facts[0].Status != WikiFactStatusSuperseded {
		t.Fatalf("expected target fact to become superseded, got %+v", kbSnap.Wiki.Facts[0])
	}
}
