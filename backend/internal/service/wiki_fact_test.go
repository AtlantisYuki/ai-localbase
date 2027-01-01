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
	activeResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	activeFacts := activeResp["items"].([]model.WikiFact)
	if len(activeFacts) != 3 {
		t.Fatalf("expected 3 active facts, got %d: %+v", len(activeFacts), activeFacts)
	}
	supersededResp, err := s.WikiFacts(kbID, WikiFactStatusSuperseded, "", "", "", 0, 20)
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
	promotedRule, promotedFact, created, err := s.PromoteWikiFactToExplicitRule(kbID, oldCodeFact.SupersededBy, "", "", 10, "user", "")
	if err != nil || !created || promotedRule.Module != "开放平台接口" || promotedRule.Title != "编号返回口径" {
		t.Fatalf("promote fact failed: rule=%+v created=%v err=%v", promotedRule, created, err)
	}
	if promotedFact.PromotedRuleID != promotedRule.ID || promotedFact.Status != WikiFactStatusArchived {
		t.Fatalf("expected promoted fact archived with promotedRuleId=%s, got %+v", promotedRule.ID, promotedFact)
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
	conflictsResp, err := s.WikiFacts(kbID, WikiFactStatusConflict, "", "", "", 0, 20)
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

	// 4. 人工裁决通过后可转为 active 并清空历史 conflictRuleId
	resolved, err := s.UpdateWikiFact(kbID, conflicts[0].ID, WikiFactStatusActive, "业务负责人已拍板延长至30天", "", "", "", "")
	if err != nil || resolved.Status != WikiFactStatusActive || resolved.ConflictRuleID != "" {
		t.Fatalf("manual fact resolution failed: %+v err=%v", resolved, err)
	}

	// 5. 原始来源删除后，唯一来源已全部消失的 fact 标记为 missing-source、清空索引代次并自动归档
	if _, err := s.DeleteDocument(kbID, doc.ID); err != nil {
		t.Fatal(err)
	}
	archivedResp, err := s.WikiFacts(kbID, WikiFactStatusArchived, "missing-source", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	archivedFacts := archivedResp["items"].([]model.WikiFact)
	if len(archivedFacts) != 1 || archivedFacts[0].ID != conflicts[0].ID || archivedFacts[0].Freshness != "missing-source" || archivedFacts[0].IndexGeneration != "" || archivedFacts[0].ResolutionNote == "" {
		t.Fatalf("expected sole-source deleted fact to be archived with missing-source and resolutionNote, got %+v", archivedFacts)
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

	// 注入一个独立历史来源文档，使 300 条合成活跃原子事实拥有有效且新鲜的 SourceRefs
	historyBody := "历史业务口径基线说明。"
	historyPath := doc.Path + ".history.md"
	if err := os.WriteFile(historyPath, []byte(historyBody), 0600); err != nil {
		t.Fatal(err)
	}
	historyDoc := s.AddDocument(kbID, model.Document{
		ID:              "src-history-baseline",
		KnowledgeBaseID: kbID,
		Name:            "历史基线.md",
		Path:            historyPath,
		ContentChecksum: hashDocumentContent(historyBody),
	})
	historyRef := []model.WikiSourceRef{{DocumentID: historyDoc.ID, Checksum: historyDoc.ContentChecksum, Quote: historyBody}}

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
				SourceRefs:    historyRef,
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
				SourceRefs:    historyRef,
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
				SourceRefs:    historyRef,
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

func TestWikiFactStateMachinePromoteGuardsAndAtomicAdjudicate(t *testing.T) {
	s, kbID, doc := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
		return `{"pages":[]}`, 200
	})
	docChecksum := doc.ContentChecksum

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = []model.WikiFact{
			{
				ID:            "fact-old",
				Entity:        "审批规则",
				Attribute:     "回看入口",
				Statement:     "节点完成后原链接失效。",
				Status:        WikiFactStatusActive,
				Freshness:     "fresh",
				EffectiveDate: "2026-07-01",
				SourceRefs:    []model.WikiSourceRef{{DocumentID: doc.ID, Checksum: docChecksum, Quote: "原链接失效"}},
				CreatedAt:     "2026-07-01T00:00:00Z",
				UpdatedAt:     "2026-07-01T00:00:00Z",
			},
			{
				ID:             "fact-new",
				Entity:         "审批规则",
				Attribute:      "回看入口",
				Statement:      "节点完成后 7 天内可凭原链接只读回看。",
				Status:         WikiFactStatusConflict,
				Freshness:      "fresh",
				EffectiveDate:  "2026-07-02",
				ConflictRuleID: "rule-99",
				SourceRefs:     []model.WikiSourceRef{{DocumentID: doc.ID, Checksum: docChecksum, Quote: "7 天内只读回看"}},
				CreatedAt:      "2026-07-02T00:00:00Z",
				UpdatedAt:      "2026-07-02T00:00:00Z",
			},
			{
				ID:         "fact-too-long",
				Entity:     "超长规则",
				Attribute:  "正文超限",
				Statement:  strings.Repeat("规", maxExplicitRuleBodyRunes+5),
				Status:     WikiFactStatusActive,
				Freshness:  "fresh",
				SourceRefs: []model.WikiSourceRef{{DocumentID: doc.ID, Checksum: docChecksum, Quote: "超长"}},
				CreatedAt:  "2026-07-02T00:00:00Z",
				UpdatedAt:  "2026-07-02T00:00:00Z",
			},
			{
				ID:         "fact-stale-src",
				Entity:     "过期来源",
				Attribute:  "校验不匹配",
				Statement:  "来源已被修改。",
				Status:     WikiFactStatusActive,
				Freshness:  "fresh",
				SourceRefs: []model.WikiSourceRef{{DocumentID: doc.ID, Checksum: "outdated-checksum", Quote: "旧文"}},
				CreatedAt:  "2026-07-02T00:00:00Z",
				UpdatedAt:  "2026-07-02T00:00:00Z",
			},
		}
		kb.Wiki.Issues = []model.WikiIssue{
			{
				ID:       "issue-conflict-1",
				Type:     "suspected-contradiction",
				Severity: "medium",
				FactIDs:  []string{"fact-old", "fact-new"},
				Status:   "open",
				Reason:   "两份文档对回看入口口径不一致",
			},
			{
				ID:       "issue-retire-1",
				Type:     "unsupported-claim",
				Severity: "low",
				FactIDs:  []string{"fact-stale-src"},
				Status:   "open",
				Reason:   "过时要点待淘汰",
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 升格守卫：超 600 字必须报 422（禁止静默截断），来源校验不匹配必须报 409。
	if _, _, _, err := s.PromoteWikiFactToExplicitRule(kbID, "fact-too-long", "", "", 0, "user", ""); err == nil || !strings.Contains(err.Error(), "超过权威规则") {
		t.Fatalf("expected 422 rule_too_long error for >600 rune fact, got %v", err)
	}
	if _, _, _, err := s.PromoteWikiFactToExplicitRule(kbID, "fact-stale-src", "", "", 0, "user", ""); err == nil {
		t.Fatal("expected promote to reject fact with mismatched source checksum")
	}

	// 2. 服务端一键原子裁决：选 fact-new 胜出、自动淘汰 fact-old 并回填 supersededBy、清空 conflictRuleId 并关闭 issue。
	adjRes, err := s.AdjudicateWikiIssue(kbID, "issue-conflict-1", "fact-new", nil, "以新版 7 天只读回看为准")
	if err != nil {
		t.Fatalf("AdjudicateWikiIssue failed: %v", err)
	}
	resolvedIssue := adjRes["issue"].(model.WikiIssue)
	winner := adjRes["winner"].(model.WikiFact)
	losers := adjRes["losers"].([]model.WikiFact)
	if resolvedIssue.Status != "resolved" || winner.Status != WikiFactStatusActive || winner.ConflictRuleID != "" {
		t.Fatalf("unexpected winner/issue after adjudicate: issue=%+v winner=%+v", resolvedIssue, winner)
	}
	if len(losers) != 1 || losers[0].ID != "fact-old" || losers[0].Status != WikiFactStatusSuperseded || losers[0].SupersededBy != "fact-new" || losers[0].SupersededAt != "2026-07-02" {
		t.Fatalf("unexpected losers after adjudicate: %+v", losers)
	}

	// 3. 状态转移白名单与关联字段清理：superseded 不可直接跳到 conflict；重新激活后清空 SupersededBy/SupersededAt。
	if _, err := s.UpdateWikiFact(kbID, "fact-old", WikiFactStatusConflict, "非法跳转", "", "", "", ""); err == nil {
		t.Fatal("expected superseded -> conflict transition to be rejected")
	}
	restored, err := s.UpdateWikiFact(kbID, "fact-old", WikiFactStatusActive, "人工恢复旧口径", "", "", "", "")
	if err != nil || restored.Status != WikiFactStatusActive || restored.SupersededBy != "" || restored.SupersededAt != "" {
		t.Fatalf("expected reactivating superseded fact to clear supersededBy/supersededAt, got %+v err=%v", restored, err)
	}

	// 4. 仅淘汰单要点的原子裁决模式（无 winnerFactId）
	retireRes, err := s.AdjudicateWikiIssue(kbID, "issue-retire-1", "", []string{"fact-stale-src"}, "确认淘汰过期要点")
	if err != nil {
		t.Fatalf("retire-only adjudicate failed: %v", err)
	}
	if retireRes["issue"].(model.WikiIssue).Status != "resolved" || len(retireRes["losers"].([]model.WikiFact)) != 1 {
		t.Fatalf("unexpected retire-only result: %+v", retireRes)
	}

	// 5. 切换 Embedding 配置时清空内存缓存。
	s.rag.cache.Set("dummy-key", []float64{1, 0})
	if s.rag.cache.Len() != 1 {
		t.Fatalf("expected cache len 1, got %d", s.rag.cache.Len())
	}
	cfg := s.GetConfig()
	cfg.Embedding.Model = "bge-m3-next"
	if _, err := s.UpdateConfig(model.ConfigUpdateRequest{Chat: cfg.Chat, Embedding: cfg.Embedding}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if s.rag.cache.Len() != 0 {
		t.Fatalf("expected embedding cache cleared after embedding config change, got %d", s.rag.cache.Len())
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

func makeMultiBatchSourceDocs(t *testing.T, s *AppService, kbID string, quotes [3]string) []string {
	t.Helper()
	dir := t.TempDir()
	pad := strings.Repeat("填充正文内容", 600) // 3600 runes per doc -> 3 docs split into 2 batches (>10000 runes)
	specs := []struct {
		id   string
		name string
		body string
	}{
		{id: "doc-mb-1", name: "20260101-批次一文档甲.md", body: quotes[0] + "\n" + pad},
		{id: "doc-mb-2", name: "20260102-批次一文档乙.md", body: quotes[1] + "\n" + pad},
		{id: "doc-mb-3", name: "20260103-批次二文档丙.md", body: quotes[2] + "\n" + pad},
	}
	ids := make([]string, 0, len(specs))
	for _, spec := range specs {
		path := filepath.Join(dir, spec.name)
		if err := os.WriteFile(path, []byte(spec.body), 0600); err != nil {
			t.Fatal(err)
		}
		doc := s.AddDocument(kbID, model.Document{
			ID:              spec.id,
			KnowledgeBaseID: kbID,
			Name:            spec.name,
			Path:            path,
			ContentChecksum: hashDocumentContent(spec.body),
		})
		ids = append(ids, doc.ID)
	}
	return ids
}

// TestWikiMultiBatchFactAddConfirmAndSupersede 验证多批编译中工作快照投影：
// 1) Batch 1 替代的旧事实不再出现在 Batch 2 的 activeFacts 中；
// 2) Batch 1 新增的带 key 事实出现在 Batch 2 的 activeFacts 中，可供 confirm 和 supersede；
// 3) previousPlan.Facts/Issues 保持为空，最终 publishWikiPlanWithFacts 原子解析全部 key 并落盘。
func TestWikiMultiBatchFactAddConfirmAndSupersede(t *testing.T) {
	var batch2ActiveIDs []string
	var batch2PrevFactsLen, batch2PrevIssuesLen int

	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Batch        int               `json:"batch"`
			BatchCount   int               `json:"batchCount"`
			Sources      []wikiSourceInput `json:"sources"`
			ActiveFacts  []map[string]any  `json:"activeFacts"`
			PreviousPlan model.WikiPlan    `json:"previousPlan"`
		}
		if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		src := payload.Sources[0]
		if payload.Batch == 1 {
			plan := model.WikiPlan{
				Pages: []model.WikiPageChange{{
					Key:        "page-b1-order",
					Title:      "订单服务口径",
					PageType:   "topic",
					Markdown:   "# 订单服务口径\n超时时间更新为 30 分钟，重试 3 次，手续费 1%。",
					SourceRefs: []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "订单超时改为30分钟"}},
				}},
				Facts: []model.WikiFactOperation{
					{
						Op:            WikiFactOpSupersede,
						Key:           "f-b1-timeout",
						TargetFactID:  "fact-legacy-timeout",
						Entity:        "订单服务",
						Attribute:     "超时时间",
						Statement:     "订单超时时间调整为 30 分钟。",
						EffectiveDate: "2026-01-01",
						PageID:        "page-b1-order",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "订单超时改为30分钟"}},
					},
					{
						Op:            WikiFactOpAdd,
						Key:           "f-b1-retry",
						Entity:        "订单服务",
						Attribute:     "重试次数",
						Statement:     "支付回调失败默认重试 3 次。",
						EffectiveDate: "2026-01-01",
						PageID:        "page-b1-order",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "失败重试3次"}},
					},
					{
						Op:            WikiFactOpAdd,
						Key:           "f-b1-fee",
						Entity:        "订单服务",
						Attribute:     "手续费率",
						Statement:     "标准订单手续费率为 1%。",
						EffectiveDate: "2026-01-01",
						PageID:        "page-b1-order",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "手续费率1%"}},
					},
				},
			}
			raw, _ := json.Marshal(plan)
			return string(raw), 200
		}

		batch2PrevFactsLen = len(payload.PreviousPlan.Facts)
		batch2PrevIssuesLen = len(payload.PreviousPlan.Issues)
		batch2ActiveIDs = nil
		for _, item := range payload.ActiveFacts {
			if id, ok := item["factId"].(string); ok {
				batch2ActiveIDs = append(batch2ActiveIDs, id)
			}
		}
		plan := model.WikiPlan{
			Pages: payload.PreviousPlan.Pages,
			Facts: []model.WikiFactOperation{
				{
					Op:           WikiFactOpConfirm,
					TargetFactID: "f-b1-retry",
					SourceRefs:   []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "继续沿用失败重试3次"}},
				},
				{
					Op:            WikiFactOpSupersede,
					Key:           "f-b2-fee",
					TargetFactID:  "f-b1-fee",
					Entity:        "订单服务",
					Attribute:     "手续费率",
					Statement:     "标准订单手续费率下调为 0.6%。",
					EffectiveDate: "2026-01-03",
					PageID:        "page-b1-order",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "手续费率下调为0.6%"}},
				},
			},
		}
		raw, _ := json.Marshal(plan)
		return string(raw), 200
	})

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID:            "fact-legacy-timeout",
			Entity:        "订单服务",
			Attribute:     "超时时间",
			Statement:     "旧版订单超时时间为 15 分钟。",
			Status:        WikiFactStatusActive,
			Freshness:     "fresh",
			EffectiveDate: "2025-01-01",
			CreatedAt:     "2025-01-01T00:00:00Z",
			UpdatedAt:     "2025-01-01T00:00:00Z",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	docIDs := makeMultiBatchSourceDocs(t, s, kbID, [3]string{
		"订单超时改为30分钟；失败重试3次；手续费率1%。",
		"批次一补充说明。",
		"继续沿用失败重试3次；手续费率下调为0.6%。",
	})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: docIDs, RequestKey: "mb-add-confirm-supersede"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" || job.TotalBatches != 2 || job.ProcessedBatches != 2 {
		t.Fatalf("expected 2-batch job to succeed, got %+v", job)
	}
	if batch2PrevFactsLen != 0 || batch2PrevIssuesLen != 0 {
		t.Fatalf("expected previousPlan facts/issues to remain empty across batches, got facts=%d issues=%d", batch2PrevFactsLen, batch2PrevIssuesLen)
	}
	activeSet := map[string]bool{}
	for _, id := range batch2ActiveIDs {
		activeSet[id] = true
	}
	if activeSet["fact-legacy-timeout"] {
		t.Fatalf("expected superseded fact-legacy-timeout to be excluded from batch 2 activeFacts, got %v", batch2ActiveIDs)
	}
	for _, expected := range []string{"f-b1-timeout", "f-b1-retry", "f-b1-fee"} {
		if !activeSet[expected] {
			t.Fatalf("expected batch 1 fact key %q in batch 2 activeFacts, got %v", expected, batch2ActiveIDs)
		}
	}

	activeResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	activeFacts := activeResp["items"].([]model.WikiFact)
	if len(activeFacts) != 3 {
		t.Fatalf("expected 3 active facts after publish, got %d: %+v", len(activeFacts), activeFacts)
	}
	byAttr := map[string]model.WikiFact{}
	for _, f := range activeFacts {
		byAttr[f.Attribute] = f
	}
	if len(byAttr["重试次数"].SourceRefs) != 2 {
		t.Fatalf("expected confirmed fact to retain both batch sourceRefs, got %+v", byAttr["重试次数"].SourceRefs)
	}
	if byAttr["超时时间"].SupersedesID != "fact-legacy-timeout" {
		t.Fatalf("expected timeout fact to supersede fact-legacy-timeout, got %+v", byAttr["超时时间"])
	}
	if byAttr["手续费率"].SupersedesID == "" || byAttr["手续费率"].SupersedesID == "f-b1-fee" {
		t.Fatalf("expected batch 2 fee fact supersedesId to resolve key to final fact ID, got %+v", byAttr["手续费率"])
	}

	supersededResp, err := s.WikiFacts(kbID, WikiFactStatusSuperseded, "", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	supersededFacts := supersededResp["items"].([]model.WikiFact)
	if len(supersededFacts) != 2 {
		t.Fatalf("expected 2 superseded facts, got %d: %+v", len(supersededFacts), supersededFacts)
	}
}

// TestWikiMultiBatchDuplicateFactKeyRejectedInCorrectionLoop 验证跨批重复 fact key 在本批纠错循环中立即拦截，
// 修正后正常发布；若持续重复则失败且不发布任何中间数据。
func TestWikiMultiBatchDuplicateFactKeyRejectedInCorrectionLoop(t *testing.T) {
	var batch2Attempts atomic.Int32
	var sawDupCorrectionPrompt atomic.Bool

	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Batch        int               `json:"batch"`
			Sources      []wikiSourceInput `json:"sources"`
			PreviousPlan model.WikiPlan    `json:"previousPlan"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		src := payload.Sources[0]
		if payload.Batch == 1 {
			plan := model.WikiPlan{
				Pages: []model.WikiPageChange{},
				Facts: []model.WikiFactOperation{{
					Op:            WikiFactOpAdd,
					Key:           "f-dup-key",
					Entity:        "计费规则",
					Attribute:     "基础费率",
					Statement:     "基础费率为 2%。",
					EffectiveDate: "2026-01-01",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "基础费率为2%"}},
				}},
			}
			raw, _ := json.Marshal(plan)
			return string(raw), 200
		}
		attempt := batch2Attempts.Add(1)
		if attempt == 2 && strings.Contains(req.Messages[0].Content, "duplicate fact key") {
			sawDupCorrectionPrompt.Store(true)
		}
		key := "f-dup-key"
		if attempt >= 2 {
			key = "f-b2-unique"
		}
		plan := model.WikiPlan{
			Pages: payload.PreviousPlan.Pages,
			Facts: []model.WikiFactOperation{{
				Op:            WikiFactOpAdd,
				Key:           key,
				Entity:        "计费规则",
				Attribute:     "封顶金额",
				Statement:     "单笔封顶金额为 100 元。",
				EffectiveDate: "2026-01-03",
				SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "单笔封顶100元"}},
			}},
		}
		raw, _ := json.Marshal(plan)
		return string(raw), 200
	})

	docIDs := makeMultiBatchSourceDocs(t, s, kbID, [3]string{
		"基础费率为2%。",
		"批次一补充。",
		"单笔封顶100元。",
	})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: docIDs, RequestKey: "mb-dup-key-recover"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected duplicate-key correction to succeed, got %+v", job)
	}
	if batch2Attempts.Load() != 2 || !sawDupCorrectionPrompt.Load() {
		t.Fatalf("expected batch 2 to retry once with duplicate key prompt, attempts=%d sawPrompt=%v", batch2Attempts.Load(), sawDupCorrectionPrompt.Load())
	}

	// 验证持续输出重复 key 时在编译阶段终止且不污染持久库
	s2, kbID2, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Batch        int               `json:"batch"`
			Sources      []wikiSourceInput `json:"sources"`
			PreviousPlan model.WikiPlan    `json:"previousPlan"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		src := payload.Sources[0]
		quote := "基础费率为2%"
		if payload.Batch == 2 {
			quote = "单笔封顶100元"
		}
		plan := model.WikiPlan{
			Pages: payload.PreviousPlan.Pages,
			Facts: []model.WikiFactOperation{{
				Op:            WikiFactOpAdd,
				Key:           "f-always-dup",
				Entity:        "计费规则",
				Attribute:     fmt.Sprintf("属性-%d", payload.Batch),
				Statement:     "重复键测试。",
				EffectiveDate: "2026-01-01",
				SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: quote}},
			}},
		}
		raw, _ := json.Marshal(plan)
		return string(raw), 200
	})
	docIDs2 := makeMultiBatchSourceDocs(t, s2, kbID2, [3]string{
		"基础费率为2%。",
		"批次一补充。",
		"单笔封顶100元。",
	})
	job2, _, err := s2.StartWikiJob(kbID2, model.WikiJobRequest{Kind: "ingest", DocumentIDs: docIDs2, RequestKey: "mb-dup-key-fail"})
	if err != nil {
		t.Fatal(err)
	}
	job2 = waitWikiJob(t, s2, kbID2, job2.ID)
	if job2.Status != "failed" || !strings.Contains(job2.Error, "duplicate fact key") {
		t.Fatalf("expected job2 to fail with duplicate fact key, got %+v", job2)
	}
	snap2, err := s2.WikiSnapshot(kbID2)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap2.Wiki.Facts) != 0 {
		t.Fatalf("expected zero facts published on failed compilation, got %d", len(snap2.Wiki.Facts))
	}
}

// TestWikiMultiBatchInvalidIssueRejectedInCorrectionLoop 验证批次中引用未知页面/事实的 issue
// 会在本批纠错循环中立即拦截并反馈错误，修正为有效草稿 page key 与 fact key 后正常发布。
func TestWikiMultiBatchInvalidIssueRejectedInCorrectionLoop(t *testing.T) {
	var batch2Attempts atomic.Int32
	var sawInvalidIssuePrompt atomic.Bool

	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Batch        int               `json:"batch"`
			Sources      []wikiSourceInput `json:"sources"`
			PreviousPlan model.WikiPlan    `json:"previousPlan"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		src := payload.Sources[0]
		if payload.Batch == 1 {
			plan := model.WikiPlan{
				Pages: []model.WikiPageChange{{
					Key:        "page-b1-policy",
					Title:      "退款策略",
					PageType:   "topic",
					Markdown:   "# 退款策略\n标准退款周期为 7 天。",
					SourceRefs: []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "标准退款周期为7天"}},
				}},
				Facts: []model.WikiFactOperation{{
					Op:            WikiFactOpAdd,
					Key:           "f-b1-policy",
					Entity:        "退款策略",
					Attribute:     "退款周期",
					Statement:     "标准退款周期为 7 天。",
					EffectiveDate: "2026-01-01",
					PageID:        "page-b1-policy",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "标准退款周期为7天"}},
				}},
			}
			raw, _ := json.Marshal(plan)
			return string(raw), 200
		}

		attempt := batch2Attempts.Add(1)
		if attempt == 2 && strings.Contains(req.Messages[0].Content, "unknown wiki page") {
			sawInvalidIssuePrompt.Store(true)
		}
		issue := model.WikiIssue{
			Type:       "suspected-contradiction",
			PageIDs:    []string{"non-existent-page"},
			FactIDs:    []string{"f-b1-policy"},
			SourceRefs: []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "疑似存在14天退款特例"}},
			Reason:     "存在疑似矛盾的退款周期描述",
		}
		if attempt >= 2 {
			issue.PageIDs = []string{"page-b1-policy"}
		}
		plan := model.WikiPlan{
			Pages:  payload.PreviousPlan.Pages,
			Issues: []model.WikiIssue{issue},
		}
		raw, _ := json.Marshal(plan)
		return string(raw), 200
	})

	docIDs := makeMultiBatchSourceDocs(t, s, kbID, [3]string{
		"标准退款周期为7天。",
		"批次一补充说明。",
		"疑似存在14天退款特例。",
	})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: docIDs, RequestKey: "mb-invalid-issue"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected invalid-issue correction to succeed, got %+v", job)
	}
	if batch2Attempts.Load() != 2 || !sawInvalidIssuePrompt.Load() {
		t.Fatalf("expected batch 2 to retry once with invalid issue prompt, attempts=%d sawPrompt=%v", batch2Attempts.Load(), sawInvalidIssuePrompt.Load())
	}

	issuesResp, err := s.WikiIssues(kbID, "open", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	issues := issuesResp["items"].([]model.WikiIssue)
	if len(issues) != 1 {
		t.Fatalf("expected 1 published issue, got %d: %+v", len(issues), issues)
	}
	if len(issues[0].PageIDs) != 1 || issues[0].PageIDs[0] == "page-b1-policy" {
		t.Fatalf("expected published issue pageId to resolve draft key, got %+v", issues[0].PageIDs)
	}
	if len(issues[0].FactIDs) != 1 || issues[0].FactIDs[0] == "f-b1-policy" {
		t.Fatalf("expected published issue factId to resolve draft key, got %+v", issues[0].FactIDs)
	}
}

// TestWikiFactSupersedeAllowsRevisedSourceDocument 验证文件名带旧日期的文档修订后仍可更新自己的事实，其他更早的文档不行。
func TestWikiFactSupersedeAllowsRevisedSourceDocument(t *testing.T) {
	body := "退款期限改为十天。"
	path := filepath.Join(t.TempDir(), "a.md")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	sum := hashDocumentContent(body)
	for _, test := range []struct {
		name, previousDoc string
		allowed           bool
	}{{"revised source", "doc-1", true}, {"unrelated older source", "doc-2", false}} {
		t.Run(test.name, func(t *testing.T) {
			kb := model.KnowledgeBase{
				ID:        "kb-1",
				Documents: []model.Document{{ID: "doc-1", Name: "20260913-退款.md", Path: path, ContentChecksum: sum}},
				Wiki: &model.WikiState{Enabled: true, Facts: []model.WikiFact{{
					ID: "fact-old", Status: WikiFactStatusActive, EffectiveDate: "2026-09-16",
					SourceRefs: []model.WikiSourceRef{{DocumentID: test.previousDoc, Checksum: "old", Quote: "七天"}},
				}}},
			}
			_, _, err := applyWikiFactOperations(&kb, []model.WikiFactOperation{{
				Op: WikiFactOpSupersede, TargetFactID: "fact-old", Entity: "退款", Attribute: "期限", Statement: "十天", EffectiveDate: "2026-09-13",
				SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-1", Checksum: sum, Quote: body}},
			}}, map[string]string{}, map[string]bool{})
			if (err == nil) != test.allowed {
				t.Fatalf("allowed=%v, got err=%v", test.allowed, err)
			}
			if test.allowed && kb.Wiki.Facts[1].EffectiveDate != "2026-09-16" {
				t.Fatalf("expected target date to be kept, got %q", kb.Wiki.Facts[1].EffectiveDate)
			}
		})
	}
}

// TestSelectWikiActiveFactsForBatchExcludesStaleAndMissingSource 验证编译提示仅纳入 usable（active 且 fresh）的原子事实，
// 即使 stale 或 missing-source 事实仍处于 active 状态也必须被排除。
func TestSelectWikiActiveFactsForBatchExcludesStaleAndMissingSource(t *testing.T) {
	kb := model.KnowledgeBase{
		ID: "kb-select-fresh",
		Documents: []model.Document{
			{ID: "doc-fresh", Name: "fresh.md", ContentChecksum: "sum-fresh"},
			{ID: "doc-updated", Name: "updated.md", ContentChecksum: "sum-new"},
		},
		Wiki: &model.WikiState{
			Enabled: true,
			Facts: []model.WikiFact{
				{
					ID:         "fact-fresh",
					Entity:     "退款",
					Attribute:  "期限",
					Statement:  "标准退款期限为七天。",
					Status:     WikiFactStatusActive,
					Freshness:  "fresh",
					SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-fresh", Checksum: "sum-fresh", Quote: "七天"}},
				},
				{
					ID:         "fact-stale-flag",
					Entity:     "退款",
					Attribute:  "旧期限",
					Statement:  "旧版退款期限为三天。",
					Status:     WikiFactStatusActive,
					Freshness:  "stale",
					SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-updated", Checksum: "sum-old", Quote: "三天"}},
				},
				{
					ID:         "fact-stale-checksum",
					Entity:     "退款",
					Attribute:  "校验和过期",
					Statement:  "即使 Freshness 字段仍写 fresh，校验和已变也不可用。",
					Status:     WikiFactStatusActive,
					Freshness:  "fresh",
					SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-updated", Checksum: "sum-old", Quote: "旧"}},
				},
				{
					ID:         "fact-missing-source",
					Entity:     "退款",
					Attribute:  "已删来源",
					Statement:  "依赖已删除文档的事实。",
					Status:     WikiFactStatusActive,
					Freshness:  "missing-source",
					SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-deleted", Checksum: "sum-del", Quote: "删"}},
				},
			},
		},
	}
	batch := []wikiSourceInput{{DocumentID: "doc-fresh", Name: "fresh.md", Content: "退款期限"}}
	picked := selectWikiActiveFactsForBatch(kb, batch, map[string]bool{"doc-fresh": true}, nil, nil, nil, 20000, 20)
	if len(picked) != 1 || picked[0]["factId"] != "fact-fresh" {
		t.Fatalf("expected only fact-fresh to be selected, got %+v", picked)
	}
}

// TestWikiOverviewAndFactsFreshnessSummaryAndFilter 验证 WikiOverview 与 WikiFacts 仅将 fresh active 事实计入
// factsActive/active，将失效的 active 事实计入 factsStale，并支持 freshness 查询过滤。
func TestWikiOverviewAndFactsFreshnessSummaryAndFilter(t *testing.T) {
	s, kbID, doc1 := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })

	dir := t.TempDir()
	doc2Body := "VIP 客户支持 30 天退货。"
	doc2Path := filepath.Join(dir, "vip.md")
	if err := os.WriteFile(doc2Path, []byte(doc2Body), 0600); err != nil {
		t.Fatal(err)
	}
	doc2 := s.AddDocument(kbID, model.Document{
		ID:              "doc-vip",
		KnowledgeBaseID: kbID,
		Name:            "vip.md",
		Path:            doc2Path,
		ContentChecksum: hashDocumentContent(doc2Body),
	})

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = []model.WikiFact{
			{
				ID:         "fact-fresh-1",
				Entity:     "退款",
				Attribute:  "标准期限",
				Statement:  "标准退款期限七天。",
				Status:     WikiFactStatusActive,
				Freshness:  "fresh",
				SourceRefs: []model.WikiSourceRef{{DocumentID: doc1.ID, Checksum: doc1.ContentChecksum, Quote: "退款期限为七天。"}},
			},
			{
				ID:         "fact-stale-1",
				Entity:     "退款",
				Attribute:  "旧说明",
				Statement:  "来源更新后过期的活跃事实。",
				Status:     WikiFactStatusActive,
				Freshness:  "stale",
				SourceRefs: []model.WikiSourceRef{{DocumentID: doc1.ID, Checksum: "old-sum", Quote: "旧"}},
			},
			{
				ID:        "fact-missing-1",
				Entity:    "VIP",
				Attribute: "退货期限",
				Statement: "部分来源缺失但仍有存活来源的活跃事实。",
				Status:    WikiFactStatusActive,
				Freshness: "missing-source",
				SourceRefs: []model.WikiSourceRef{
					{DocumentID: "doc-gone", Checksum: "gone-sum", Quote: "已删"},
					{DocumentID: doc2.ID, Checksum: doc2.ContentChecksum, Quote: doc2Body},
				},
			},
			{
				ID:         "fact-superseded-1",
				Entity:     "退款",
				Attribute:  "已替代",
				Statement:  "历史口径。",
				Status:     WikiFactStatusSuperseded,
				Freshness:  "stale",
				SourceRefs: []model.WikiSourceRef{{DocumentID: doc1.ID, Checksum: "old-sum", Quote: "旧"}},
			},
			{
				ID:         "fact-conflict-1",
				Entity:     "退款",
				Attribute:  "冲突项",
				Statement:  "冲突口径。",
				Status:     WikiFactStatusConflict,
				Freshness:  "fresh",
				SourceRefs: []model.WikiSourceRef{{DocumentID: doc1.ID, Checksum: doc1.ContentChecksum, Quote: "退款期限为七天。"}},
			},
			{
				ID:         "fact-archived-1",
				Entity:     "退款",
				Attribute:  "已归档",
				Statement:  "归档口径。",
				Status:     WikiFactStatusArchived,
				Freshness:  "missing-source",
				SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-gone", Checksum: "gone-sum", Quote: "已删"}},
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	overview, err := s.WikiOverview(kbID)
	if err != nil {
		t.Fatal(err)
	}
	counts := overview["counts"].(map[string]int)
	if counts["factsActive"] != 1 || counts["factsStale"] != 2 || counts["factsSuperseded"] != 1 || counts["factsConflict"] != 1 {
		t.Fatalf("unexpected overview counts: %+v", counts)
	}

	// WikiFacts summary 与 freshness 筛选校验
	freshResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "fresh", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	summary := freshResp["summary"].(map[string]int)
	if summary[WikiFactStatusActive] != 1 || summary["factsStale"] != 2 || summary[WikiFactStatusSuperseded] != 1 || summary[WikiFactStatusConflict] != 1 || summary[WikiFactStatusArchived] != 1 {
		t.Fatalf("unexpected WikiFacts summary: %+v", summary)
	}
	freshItems := freshResp["items"].([]model.WikiFact)
	if len(freshItems) != 1 || freshItems[0].ID != "fact-fresh-1" {
		t.Fatalf("expected only fact-fresh-1 for freshness=fresh, got %+v", freshItems)
	}

	staleResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "stale", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	staleItems := staleResp["items"].([]model.WikiFact)
	if len(staleItems) != 1 || staleItems[0].ID != "fact-stale-1" {
		t.Fatalf("expected only fact-stale-1 for freshness=stale, got %+v", staleItems)
	}

	missingResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "missing-source", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	missingItems := missingResp["items"].([]model.WikiFact)
	if len(missingItems) != 1 || missingItems[0].ID != "fact-missing-1" {
		t.Fatalf("expected only fact-missing-1 for freshness=missing-source, got %+v", missingItems)
	}

	// 非法 freshness 返回 400 invalid_filter
	if _, err := s.WikiFacts(kbID, WikiFactStatusActive, "bogus", "", "", 0, 20); err == nil {
		t.Fatal("expected error for invalid freshness filter")
	}

	// CallWikiTool("wiki_fact_list") 正确透传 freshness 参数
	toolResp, statusCode, err := s.CallWikiTool("wiki_fact_list", map[string]any{
		"knowledgeBaseId": kbID,
		"status":          "active",
		"freshness":       "stale",
	})
	if err != nil || statusCode != 200 {
		t.Fatalf("CallWikiTool wiki_fact_list failed: status=%d err=%v", statusCode, err)
	}
	toolItems := toolResp["items"].([]model.WikiFact)
	if len(toolItems) != 1 || toolItems[0].ID != "fact-stale-1" {
		t.Fatalf("expected tool freshness=stale to return fact-stale-1, got %+v", toolItems)
	}
}

// TestDeleteDocumentArchivesFactsWhenAllSourcesDeleted 验证删除唯一来源时自动归档事实并记录 ResolutionNote，
// 而多来源事实在仍有存活来源时保持 active（标记 missing-source），直至最后一个来源也被删除后归档。
func TestDeleteDocumentArchivesFactsWhenAllSourcesDeleted(t *testing.T) {
	s, kbID, doc1 := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })

	dir := t.TempDir()
	doc2Body := "第二来源文档内容。"
	doc2Path := filepath.Join(dir, "doc2.md")
	if err := os.WriteFile(doc2Path, []byte(doc2Body), 0600); err != nil {
		t.Fatal(err)
	}
	doc2 := s.AddDocument(kbID, model.Document{
		ID:              "doc-second",
		KnowledgeBaseID: kbID,
		Name:            "doc2.md",
		Path:            doc2Path,
		ContentChecksum: hashDocumentContent(doc2Body),
	})

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = []model.WikiFact{
			{
				ID:              "fact-sole-source",
				Entity:          "退款",
				Attribute:       "单源事实",
				Statement:       "仅依赖 doc1。",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				IndexGeneration: "gen-sole",
				SourceRefs:      []model.WikiSourceRef{{DocumentID: doc1.ID, Checksum: doc1.ContentChecksum, Quote: "退款期限为七天。"}},
			},
			{
				ID:              "fact-multi-source",
				Entity:          "退款",
				Attribute:       "多源事实",
				Statement:       "同时依赖 doc1 和 doc2。",
				Status:          WikiFactStatusActive,
				Freshness:       "fresh",
				IndexGeneration: "gen-multi",
				SourceRefs: []model.WikiSourceRef{
					{DocumentID: doc1.ID, Checksum: doc1.ContentChecksum, Quote: "退款期限为七天。"},
					{DocumentID: doc2.ID, Checksum: doc2.ContentChecksum, Quote: doc2Body},
				},
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 删除 doc1：单源事实立即归档；多源事实保留 active（仍存在 doc2）但标记 missing-source 并清空 IndexGeneration。
	if _, err := s.DeleteDocument(kbID, doc1.ID); err != nil {
		t.Fatal(err)
	}
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]model.WikiFact{}
	for _, fact := range kb.Wiki.Facts {
		byID[fact.ID] = fact
	}
	sole := byID["fact-sole-source"]
	if sole.Freshness != "missing-source" || sole.IndexGeneration != "" || sole.Status != WikiFactStatusArchived || !strings.Contains(sole.ResolutionNote, doc1.ID) {
		t.Fatalf("expected sole-source fact archived after deleting doc1, got %+v", sole)
	}
	multi := byID["fact-multi-source"]
	if multi.Freshness != "missing-source" || multi.IndexGeneration != "" || multi.Status != WikiFactStatusActive {
		t.Fatalf("expected multi-source fact to stay active with missing-source while doc2 survives, got %+v", multi)
	}

	// 再删除 doc2：多源事实的所有来源都已删除，此时自动归档并记录 ResolutionNote。
	if _, err := s.DeleteDocument(kbID, doc2.ID); err != nil {
		t.Fatal(err)
	}
	kb, err = s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	for _, fact := range kb.Wiki.Facts {
		if fact.ID == "fact-multi-source" {
			if fact.Freshness != "missing-source" || fact.IndexGeneration != "" || fact.Status != WikiFactStatusArchived || !strings.Contains(fact.ResolutionNote, doc2.ID) {
				t.Fatalf("expected multi-source fact archived after deleting last surviving source doc2, got %+v", fact)
			}
		}
	}
}

// TestSelectWikiActiveFactsForBatchKeepsStaleFactsOfUpdatedSource 验证原文修订后重新整理时，旧事实仍可被确认或取代。
func TestSelectWikiActiveFactsForBatchKeepsStaleFactsOfUpdatedSource(t *testing.T) {
	kb := model.KnowledgeBase{
		ID:        "kb-updated",
		Documents: []model.Document{{ID: "doc-updated", Name: "updated.md", ContentChecksum: "sum-new"}},
		Wiki: &model.WikiState{Enabled: true, Facts: []model.WikiFact{{
			ID: "fact-old", Entity: "退款", Attribute: "期限", Statement: "退款期限为三天。",
			Status: WikiFactStatusActive, Freshness: "stale",
			SourceRefs: []model.WikiSourceRef{{DocumentID: "doc-updated", Checksum: "sum-old", Quote: "三天"}},
		}}},
	}
	batch := []wikiSourceInput{{DocumentID: "doc-updated", Name: "updated.md", Content: "退款期限为七天"}}
	picked := selectWikiActiveFactsForBatch(kb, batch, map[string]bool{"doc-updated": true}, nil, nil, nil, 20000, 20)
	if len(picked) != 1 || picked[0]["factId"] != "fact-old" {
		t.Fatalf("expected stale fact of the updated source to stay available, got %+v", picked)
	}
}

// TestWikiFactNormalizeKeysAvoidsCollisions 验证缺省 key 规范化具有确定性，且不会与持久化事实 ID、历史批次 key 或本批显式 key 冲突。
func TestWikiFactNormalizeKeysAvoidsCollisions(t *testing.T) {
	kb := model.KnowledgeBase{
		ID: "kb-norm",
		Wiki: &model.WikiState{
			Enabled: true,
			Facts: []model.WikiFact{
				{ID: "fact-tmp-b1-1", Status: WikiFactStatusActive},
			},
		},
	}
	prior := []model.WikiFactOperation{
		{Op: WikiFactOpAdd, Key: "fact-tmp-b1-2"},
	}
	ops := []model.WikiFactOperation{
		{Op: WikiFactOpAdd},
		{Op: WikiFactOpSupersede, Key: "fact-tmp-b1-3"},
		{Op: WikiFactOpConflict},
		{Op: WikiFactOpConfirm, TargetFactID: "fact-tmp-b1-1"},
		{Op: WikiFactOpSupersede},
	}
	normalizeWikiFactOperationKeys(ops, 1, collectWikiFactReservedKeys(kb, prior))

	if ops[0].Key != "fact-tmp-b1-4" {
		t.Fatalf("expected ops[0] key=fact-tmp-b1-4, got %q", ops[0].Key)
	}
	if ops[1].Key != "fact-tmp-b1-3" {
		t.Fatalf("expected model-supplied ops[1] key preserved, got %q", ops[1].Key)
	}
	if ops[2].Key != "fact-tmp-b1-5" {
		t.Fatalf("expected ops[2] key=fact-tmp-b1-5, got %q", ops[2].Key)
	}
	if ops[3].Key != "" {
		t.Fatalf("expected confirm op key to stay empty, got %q", ops[3].Key)
	}
	if ops[4].Key != "fact-tmp-b1-6" {
		t.Fatalf("expected ops[4] key=fact-tmp-b1-6, got %q", ops[4].Key)
	}
}

// TestWikiFactApplyRejectsConfirmOnNonActiveWith409 验证直接调用 applyWikiFactOperations 时，
// 对 conflict/superseded/archived 事实执行 confirm 会返回 HTTP 409 conflict 且不修改原事实；
// dry-run 校验则返回 HTTP 422 invalid_model_evidence。
func TestWikiFactApplyRejectsConfirmOnNonActiveWith409(t *testing.T) {
	body := "退款期限为七天。"
	path := filepath.Join(t.TempDir(), "policy.md")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	sum := hashDocumentContent(body)

	for _, status := range []string{WikiFactStatusConflict, WikiFactStatusSuperseded, WikiFactStatusArchived} {
		t.Run(status, func(t *testing.T) {
			kb := model.KnowledgeBase{
				ID:        "kb-confirm-guard",
				Documents: []model.Document{{ID: "doc-1", Name: "20260901-退款.md", Path: path, ContentChecksum: sum}},
				Wiki: &model.WikiState{
					Enabled: true,
					Facts: []model.WikiFact{{
						ID:            "fact-target",
						Entity:        "退款政策",
						Attribute:     "退款期限",
						Statement:     "退款期限为七天。",
						Status:        status,
						Freshness:     "fresh",
						EffectiveDate: "2026-09-01",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-1", Checksum: sum, Quote: body}},
					}},
				},
			}
			ops := []model.WikiFactOperation{{
				Op:            WikiFactOpConfirm,
				TargetFactID:  "fact-target",
				EffectiveDate: "2026-09-10",
				SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-1", Checksum: sum, Quote: body}},
			}}

			// dry-run 模式返回 422 invalid_model_evidence
			dryErr := validateWikiFactOperations(ops, kb, map[string]string{}, map[string]bool{})
			dryWikiErr, ok := dryErr.(*WikiError)
			if !ok || dryWikiErr.Status != 422 || dryWikiErr.Code != "invalid_model_evidence" {
				t.Fatalf("expected dry-run 422 invalid_model_evidence for %s target, got %#v", status, dryErr)
			}

			// commit 模式返回 409 conflict 且不污染原知识库
			_, _, commitErr := applyWikiFactOperations(&kb, ops, map[string]string{}, map[string]bool{})
			commitWikiErr, ok := commitErr.(*WikiError)
			if !ok || commitWikiErr.Status != 409 || commitWikiErr.Code != "conflict" {
				t.Fatalf("expected commit 409 conflict for %s target, got %#v", status, commitErr)
			}
			if kb.Wiki.Facts[0].Status != status || kb.Wiki.Facts[0].EffectiveDate != "2026-09-01" {
				t.Fatalf("non-active fact was unexpectedly mutated: %+v", kb.Wiki.Facts[0])
			}
		})
	}
}

// TestWikiFactSupersedeDateParityBetweenDryRunAndCommit 验证同文档修订（文件名带更早日期）执行 supersede 时，
// dry-run 投影与 commit 发布得到的 EffectiveDate 与 SupersededAt 完全一致，且 dry-run 绝不修改原知识库。
func TestWikiFactSupersedeDateParityBetweenDryRunAndCommit(t *testing.T) {
	body := "退款期限改为十天。"
	path := filepath.Join(t.TempDir(), "20260913-退款.md")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	sum := hashDocumentContent(body)

	for _, explicitDate := range []string{"2026-09-13", ""} {
		name := "explicit-older-date"
		if explicitDate == "" {
			name = "inferred-older-date"
		}
		t.Run(name, func(t *testing.T) {
			baseKB := model.KnowledgeBase{
				ID:        "kb-date-parity",
				Documents: []model.Document{{ID: "doc-1", Name: "20260913-退款.md", Path: path, ContentChecksum: sum}},
				Wiki: &model.WikiState{
					Enabled: true,
					Facts: []model.WikiFact{{
						ID:            "fact-old",
						Entity:        "退款政策",
						Attribute:     "退款期限",
						Statement:     "退款期限为七天。",
						Status:        WikiFactStatusActive,
						Freshness:     "fresh",
						EffectiveDate: "2026-09-16",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-1", Checksum: "old-checksum", Quote: "七天"}},
					}},
				},
			}
			ops := []model.WikiFactOperation{{
				Op:            WikiFactOpSupersede,
				Key:           "f-b1-rev",
				TargetFactID:  "fact-old",
				Entity:        "退款政策",
				Attribute:     "退款期限",
				Statement:     "退款期限改为十天。",
				EffectiveDate: explicitDate,
				SourceRefs:    []model.WikiSourceRef{{DocumentID: "doc-1", Checksum: sum, Quote: body}},
			}}

			projectedKB, _, _, err := runWikiFactEngine(baseKB, ops, map[string]string{}, map[string]bool{}, wikiFactModeDryRun)
			if err != nil {
				t.Fatalf("dry-run supersede failed: %v", err)
			}
			// 确认 dry-run 未修改原始 baseKB
			if len(baseKB.Wiki.Facts) != 1 || baseKB.Wiki.Facts[0].Status != WikiFactStatusActive || baseKB.Wiki.Facts[0].SupersededAt != "" {
				t.Fatalf("dry-run unexpectedly mutated baseKB: %+v", baseKB.Wiki.Facts)
			}

			commitKB := cloneKnowledgeBaseForWorking(baseKB)
			_, keyToID, err := applyWikiFactOperations(&commitKB, ops, map[string]string{}, map[string]bool{})
			if err != nil {
				t.Fatalf("commit supersede failed: %v", err)
			}

			if len(projectedKB.Wiki.Facts) != 2 || len(commitKB.Wiki.Facts) != 2 {
				t.Fatalf("expected 2 facts in both dry-run (%d) and commit (%d)", len(projectedKB.Wiki.Facts), len(commitKB.Wiki.Facts))
			}
			if projectedKB.Wiki.Facts[0].SupersededAt != "2026-09-16" || commitKB.Wiki.Facts[0].SupersededAt != "2026-09-16" {
				t.Fatalf("SupersededAt mismatch: dry-run=%q commit=%q", projectedKB.Wiki.Facts[0].SupersededAt, commitKB.Wiki.Facts[0].SupersededAt)
			}
			if projectedKB.Wiki.Facts[1].EffectiveDate != "2026-09-16" || commitKB.Wiki.Facts[1].EffectiveDate != "2026-09-16" {
				t.Fatalf("EffectiveDate mismatch: dry-run=%q commit=%q", projectedKB.Wiki.Facts[1].EffectiveDate, commitKB.Wiki.Facts[1].EffectiveDate)
			}
			if projectedKB.Wiki.Facts[1].ID != "f-b1-rev" || keyToID["f-b1-rev"] != commitKB.Wiki.Facts[1].ID {
				t.Fatalf("unexpected ID mapping: dry-run=%q commit=%q map=%v", projectedKB.Wiki.Facts[1].ID, commitKB.Wiki.Facts[1].ID, keyToID)
			}
		})
	}
}

// TestWikiMultiBatchKeylessAddExposedAndPublishedCleanly 验证批次 1 省略 key 的 add 事实会被分配确定临时 key，
// 通过 selectWikiActiveFactsForBatch 暴露给批次 2，批次 2 可直接 confirm/supersede 并干净发布无重复事实。
func TestWikiMultiBatchKeylessAddExposedAndPublishedCleanly(t *testing.T) {
	var batch2ActiveFacts []map[string]any

	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Batch        int               `json:"batch"`
			Sources      []wikiSourceInput `json:"sources"`
			ActiveFacts  []map[string]any  `json:"activeFacts"`
			PreviousPlan model.WikiPlan    `json:"previousPlan"`
		}
		if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		src := payload.Sources[0]
		if payload.Batch == 1 {
			plan := model.WikiPlan{
				Pages: []model.WikiPageChange{},
				Facts: []model.WikiFactOperation{
					{
						Op:            WikiFactOpAdd,
						Entity:        "订单服务",
						Attribute:     "重试次数",
						Statement:     "支付回调失败默认重试 3 次。",
						EffectiveDate: "2026-01-01",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "失败重试3次"}},
					},
					{
						Op:            WikiFactOpAdd,
						Entity:        "订单服务",
						Attribute:     "手续费率",
						Statement:     "标准订单手续费率为 1%。",
						EffectiveDate: "2026-01-01",
						SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "手续费率1%"}},
					},
				},
			}
			raw, _ := json.Marshal(plan)
			return string(raw), 200
		}

		batch2ActiveFacts = payload.ActiveFacts
		var retryID, feeID string
		for _, item := range payload.ActiveFacts {
			switch item["attribute"] {
			case "重试次数":
				retryID, _ = item["factId"].(string)
			case "手续费率":
				feeID, _ = item["factId"].(string)
			}
		}
		plan := model.WikiPlan{
			Pages: payload.PreviousPlan.Pages,
			Facts: []model.WikiFactOperation{
				{
					Op:           WikiFactOpConfirm,
					TargetFactID: retryID,
					SourceRefs:   []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "继续沿用失败重试3次"}},
				},
				{
					Op:            WikiFactOpSupersede,
					TargetFactID:  feeID,
					Entity:        "订单服务",
					Attribute:     "手续费率",
					Statement:     "标准订单手续费率下调为 0.6%。",
					EffectiveDate: "2026-01-03",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "手续费率下调为0.6%"}},
				},
			},
		}
		raw, _ := json.Marshal(plan)
		return string(raw), 200
	})

	docIDs := makeMultiBatchSourceDocs(t, s, kbID, [3]string{
		"失败重试3次；手续费率1%。",
		"批次一补充说明。",
		"继续沿用失败重试3次；手续费率下调为0.6%。",
	})

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: docIDs, RequestKey: "mb-keyless-add"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" || job.TotalBatches != 2 || job.ProcessedBatches != 2 {
		t.Fatalf("expected keyless multi-batch job to succeed, got %+v", job)
	}
	if len(batch2ActiveFacts) != 2 {
		t.Fatalf("expected 2 keyless batch-1 facts exposed in batch-2 activeFacts, got %+v", batch2ActiveFacts)
	}
	for _, item := range batch2ActiveFacts {
		id, _ := item["factId"].(string)
		if strings.TrimSpace(id) == "" {
			t.Fatalf("expected non-empty temporary factId in batch-2 activeFacts, got %+v", item)
		}
	}

	activeResp, err := s.WikiFacts(kbID, WikiFactStatusActive, "", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	activeFacts := activeResp["items"].([]model.WikiFact)
	if len(activeFacts) != 2 {
		t.Fatalf("expected 2 active facts without duplicates, got %d: %+v", len(activeFacts), activeFacts)
	}
	byAttr := map[string]model.WikiFact{}
	for _, f := range activeFacts {
		byAttr[f.Attribute] = f
		if !strings.HasPrefix(f.ID, "fact-") || strings.HasPrefix(f.ID, "fact-tmp-") {
			t.Fatalf("expected published fact to use final util.NextID id, got %q", f.ID)
		}
	}
	if len(byAttr["重试次数"].SourceRefs) != 2 {
		t.Fatalf("expected confirmed keyless fact to retain both batch sourceRefs, got %+v", byAttr["重试次数"].SourceRefs)
	}
	if byAttr["手续费率"].SupersedesID == "" || strings.HasPrefix(byAttr["手续费率"].SupersedesID, "fact-tmp-") {
		t.Fatalf("expected superseded keyless fact to resolve SupersedesID to final fact ID, got %+v", byAttr["手续费率"])
	}

	supersededResp, err := s.WikiFacts(kbID, WikiFactStatusSuperseded, "", "", "", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	supersededFacts := supersededResp["items"].([]model.WikiFact)
	if len(supersededFacts) != 1 || supersededFacts[0].SupersededBy != byAttr["手续费率"].ID {
		t.Fatalf("expected 1 superseded keyless fact pointing to new fact, got %+v", supersededFacts)
	}
}

// TestWikiMultiBatchConflictTargetRejectedInValidation 验证批次 1 创建 conflict 事实后，
// 批次 2 尝试对其 confirm 或 supersede 会在批次校验阶段以 invalid_model_evidence 拦截，绝不到达发布阶段。
func TestWikiMultiBatchConflictTargetRejectedInValidation(t *testing.T) {
	for _, badOp := range []string{WikiFactOpConfirm, WikiFactOpSupersede} {
		t.Run(badOp, func(t *testing.T) {
			var batch2Calls atomic.Int32
			var sawCorrectionPrompt atomic.Bool

			s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
				var payload struct {
					Batch        int               `json:"batch"`
					Sources      []wikiSourceInput `json:"sources"`
					PreviousPlan model.WikiPlan    `json:"previousPlan"`
				}
				_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
				src := payload.Sources[0]
				if payload.Batch == 1 {
					plan := model.WikiPlan{
						Pages: []model.WikiPageChange{},
						Facts: []model.WikiFactOperation{{
							Op:            WikiFactOpConflict,
							Key:           "f-b1-conflict",
							Entity:        "退款规则",
							Attribute:     "退款期限",
							Statement:     "草案提出 30 天退款期限。",
							EffectiveDate: "2026-01-01",
							Reason:        "与既有口径存在矛盾",
							SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "草案提出30天退款期限"}},
						}},
					}
					raw, _ := json.Marshal(plan)
					return string(raw), 200
				}
				if batch2Calls.Add(1) >= 2 && strings.Contains(req.Messages[0].Content, "not active") {
					sawCorrectionPrompt.Store(true)
				}
				op := model.WikiFactOperation{
					Op:           badOp,
					TargetFactID: "f-b1-conflict",
					SourceRefs:   []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "确认30天退款期限"}},
				}
				if badOp == WikiFactOpSupersede {
					op.Entity = "退款规则"
					op.Attribute = "退款期限"
					op.Statement = "强行覆盖冲突事实。"
					op.EffectiveDate = "2026-01-03"
				}
				plan := model.WikiPlan{
					Pages: payload.PreviousPlan.Pages,
					Facts: []model.WikiFactOperation{op},
				}
				raw, _ := json.Marshal(plan)
				return string(raw), 200
			})

			docIDs := makeMultiBatchSourceDocs(t, s, kbID, [3]string{
				"草案提出30天退款期限。",
				"批次一补充说明。",
				"确认30天退款期限。",
			})

			job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: docIDs, RequestKey: "mb-conflict-guard-" + badOp})
			if err != nil {
				t.Fatal(err)
			}
			job = waitWikiJob(t, s, kbID, job.ID)
			if job.Status != "failed" || !strings.Contains(job.Error, "not active") {
				t.Fatalf("expected batch validation failure for %s on in-batch conflict, got %+v", badOp, job)
			}
			// invalid_model_evidence 触发最多 2 次纠错重试（总计 3 次调用），且不会进入 publish 阶段。
			if batch2Calls.Load() != 3 || !sawCorrectionPrompt.Load() {
				t.Fatalf("expected 3 batch-2 attempts with correction prompt, calls=%d sawPrompt=%v", batch2Calls.Load(), sawCorrectionPrompt.Load())
			}
			snap, err := s.WikiSnapshot(kbID)
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Wiki.Facts) != 0 || len(snap.Wiki.Issues) != 0 {
				t.Fatalf("expected persisted KB untouched after batch validation failure, got facts=%d issues=%d", len(snap.Wiki.Facts), len(snap.Wiki.Issues))
			}
		})
	}
}
