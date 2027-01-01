package service

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"ai-localbase/internal/model"
)

// TestWikiSemanticLintRejectsUnreadAndChangedEvidence 防止模型越过覆盖范围，或把旧结论保存到新证据版本。
func TestWikiSemanticLintRejectsUnreadAndChangedEvidence(t *testing.T) {
	for _, scenario := range []string{"unread", "page-changed", "source-changed"} {
		t.Run(scenario, func(t *testing.T) {
			var duringCall func() string
			var modelCalls atomic.Int32
			s, id, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
				modelCalls.Add(1)
				return duringCall(), 200
			})
			count := 1
			if scenario == "unread" {
				count = 16
			}
			changes := []model.WikiPageChange{}
			for i := 0; i < count; i++ {
				changes = append(changes, model.WikiPageChange{Title: fmt.Sprintf("待核实 %d", i), PageType: "question", Markdown: "退款期限需要核实", SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}}})
			}
			ids, err := s.publishWikiPlan(id, "", model.WikiPlan{Pages: changes[:min(count, 15)]})
			if err != nil {
				t.Fatal(err)
			}
			if count > 15 {
				more, err := s.publishWikiPlan(id, "", model.WikiPlan{Pages: changes[15:]})
				if err != nil {
					t.Fatal(err)
				}
				ids = append(ids, more...)
			}
			duringCall = func() string {
				if scenario != "unread" {
					if err := s.commitWikiChange(id, func(kb *model.KnowledgeBase) error {
						for i := range kb.Documents {
							doc := &kb.Documents[i]
							if scenario == "page-changed" && doc.ID == ids[0] {
								doc.Wiki.Revision++
							}
							if scenario == "source-changed" && doc.ID == source.ID {
								doc.ContentChecksum = "changed"
							}
						}
						return nil
					}); err != nil {
						t.Error(err)
					}
				}
				body, _ := json.Marshal(map[string]any{"issues": []model.WikiIssue{{Type: "unsupported-claim", PageIDs: []string{ids[len(ids)-1]}, Reason: "需要进一步核实"}}})
				return string(body)
			}
			// 使用已登记的真实任务，确保不会在模型调用前因任务不存在而提前失败。
			job, _, err := s.StartWikiJob(id, model.WikiJobRequest{Kind: "lint", RequestKey: "semantic-check", Semantic: true})
			if err != nil {
				t.Fatal(err)
			}
			job = waitWikiJob(t, s, id, job.ID)
			expectedError := map[string]string{
				"unread":         "semantic issue references an unread page",
				"page-changed":   "semantic page changed during inspection",
				"source-changed": "semantic source changed during inspection",
			}[scenario]
			// 未读页面的疑点在首批纠错一次后丢弃；第二批实际读到该页，检查继续并只保存这一条。
			wantChecked, wantCalls, wantSaved := 0, int32(1), 0
			if scenario == "unread" {
				wantChecked, wantCalls, wantSaved = 16, 3, 1
			}
			if job.Status != "partial" || job.CheckedPages != wantChecked || int32(modelCalls.Load()) != wantCalls || job.Error != expectedError {
				t.Fatalf("invalid evidence accepted: %+v", job)
			}
			result, _ := s.WikiIssues(id, "", 0, 100)
			saved := 0
			for _, issue := range result["items"].([]model.WikiIssue) {
				if issue.Type == "unsupported-claim" {
					saved++
				}
			}
			if saved != wantSaved {
				t.Fatalf("want %d grounded semantic results saved, got %d", wantSaved, saved)
			}
		})
	}
}

// TestWikiExportUsesShanghaiTime 验证导出日志跨年时转换时区，元数据仍保留机器交换格式。
func TestWikiExportUsesShanghaiTime(t *testing.T) {
	s, id, _ := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
	if err := s.commitWikiChange(id, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Jobs = []model.WikiJob{{ID: "export-time", Status: "succeeded", UpdatedAt: "2026-12-31T16:05:06Z"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	data, err := s.ExportWiki(id)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var logContent string
	for _, entry := range archive.File {
		if entry.Name != "log.md" {
			continue
		}
		reader, err := entry.Open()
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		logContent = string(body)
	}
	if !strings.Contains(logContent, "2027-01-01 00:05:06") || strings.Contains(logContent, "16:05:06Z") {
		t.Fatalf("unexpected exported time: %s", logContent)
	}
}

// TestWikiLintPartialAndIssueLifecycle 验证结构结果不会因语义模型失败丢失，处理状态按版本保存，且独立专题页不报无入链噪点。
func TestWikiLintPartialAndIssueLifecycle(t *testing.T) {
	s, id, _ := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return "", 503 })
	ids, err := s.publishWikiPlan(id, "", model.WikiPlan{Pages: []model.WikiPageChange{
		{Key: "main", Title: "待核实", PageType: "question", Markdown: "需要更多证据", Links: []string{"target"}},
		{Key: "target", Title: "将被删除的目标页", PageType: "question", Markdown: "临时目标"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteDocument(id, ids[1]); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.StartWikiJob(id, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-1", Semantic: true})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, id, job.ID)
	if job.Status != "partial" || job.SemanticStatus != "unavailable" || job.TotalPages != 1 {
		t.Fatalf("coverage: %+v", job)
	}
	result, err := s.WikiIssues(id, "open", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	issues := result["items"].([]model.WikiIssue)
	if len(issues) != 1 || issues[0].Type != "broken-link" {
		t.Fatalf("issues: %+v", issues)
	}
	if _, err = s.UpdateWikiIssue(id, issues[0].ID, "dismissed", ""); err == nil {
		t.Fatal("empty reason accepted")
	}
	if _, err = s.UpdateWikiIssue(id, issues[0].ID, "dismissed", "此链接暂不修复"); err != nil {
		t.Fatal(err)
	}
	job, _, err = s.StartWikiJob(id, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-2"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, id, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("structure: %+v", job)
	}
	result, _ = s.WikiIssues(id, "dismissed", 0, 20)
	if result["total"] != 1 {
		t.Fatal("same evidence reopened issue")
	}
	data, err := s.ExportWiki(id)
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, entry := range archive.File {
		names = append(names, entry.Name)
	}
	if len(names) != 3 || !strings.Contains(strings.Join(names, "|"), "pages/"+ids[0]+".md") {
		t.Fatalf("export: %v", names)
	}
}

// TestWikiToolContract 校验 MCP 工具发现和单库参数约束。
func TestWikiToolContract(t *testing.T) {
	s, id, _ := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
	for _, tool := range wikiMCPTools() {
		if !strings.HasPrefix(tool.Name, "wiki_") || strings.Contains(tool.Name, ".") || len(tool.Parameters) == 0 || tool.Parameters[0].Name != "knowledgeBaseId" || !tool.Parameters[0].Required {
			t.Fatalf("invalid discovery: %+v", tool)
		}
	}
	if _, _, err := s.CallWikiTool("wiki.configure", map[string]any{"knowledgeBaseId": id}); err == nil {
		t.Fatal("missing enabled accepted")
	}
	if _, _, err := s.CallWikiTool("wiki.page.list", map[string]any{}); err == nil {
		t.Fatal("empty scope accepted")
	}
	if _, _, err := s.CallWikiTool("wiki.jobs", map[string]any{"knowledgeBaseId": id, "kind": "capture", "requestKey": "bad"}); err == nil {
		t.Fatal("unverified capture accepted")
	}
	result, status, err := s.CallWikiTool("wiki.get", map[string]any{"knowledgeBaseId": id})
	if err != nil || status != 200 || result["enabled"] != true {
		t.Fatalf("get (legacy dot): %v %d %v", result, status, err)
	}
	result2, status2, err2 := s.CallWikiTool("wiki_get", map[string]any{"knowledgeBaseId": id})
	if err2 != nil || status2 != 200 || result2["enabled"] != true {
		t.Fatalf("get (underscore): %v %d %v", result2, status2, err2)
	}
}

// TestPruneOrphanWikiIssuesOnDeleteAndLint 验证删除知识页或运行体检后自动清理孤儿历史问题，同时保留关联存活事实的问题。
func TestPruneOrphanWikiIssuesOnDeleteAndLint(t *testing.T) {
	s, kbID, _ := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
	pageIDs, err := s.publishWikiPlan(kbID, "", model.WikiPlan{
		Pages: []model.WikiPageChange{{Title: "待删专题页", PageType: "question", Markdown: "临时页面"}},
	})
	if err != nil || len(pageIDs) != 1 {
		t.Fatalf("publishWikiPlan: ids=%v err=%v", pageIDs, err)
	}
	pageID := pageIDs[0]
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
			ID:        "fact-keep",
			Entity:    "编号",
			Attribute: "脱敏",
			Statement: "仅返回后 4 位",
			Status:    WikiFactStatusActive,
			Freshness: "fresh",
		})
		kb.Wiki.Issues = []model.WikiIssue{
			{ID: "issue-deleted-page", Type: "broken-link", PageIDs: []string{"wiki-missing-old"}, Status: "open", Reason: "旧页已删"},
			{ID: "issue-legacy-orphan", Type: "orphan", PageIDs: []string{pageID}, Status: "open", Reason: "没有其他知识页链接到本页"},
			{ID: "issue-live-page", Type: "broken-link", PageIDs: []string{pageID}, Status: "open", Reason: "链接目标不存在"},
			{ID: "issue-live-fact", Type: "missing-source", FactIDs: []string{"fact-keep"}, Status: "open", Reason: "事实来源异常"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 读取接口立即忽略指向已删页面的僵尸问题，只暴露仍存活的 2 条。
	overview, err := s.WikiOverview(kbID)
	if err != nil {
		t.Fatal(err)
	}
	counts := overview["counts"].(map[string]int)
	if counts["issues"] != 2 {
		t.Fatalf("expected 2 live open issues before delete, got %d", counts["issues"])
	}

	// 删除知识页时同步持久化清理孤儿问题。
	if _, err := s.DeleteDocument(kbID, pageID); err != nil {
		t.Fatalf("DeleteDocument(%s): %v", pageID, err)
	}
	kbAfterDelete, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	if len(kbAfterDelete.Wiki.Issues) != 1 || kbAfterDelete.Wiki.Issues[0].ID != "issue-live-fact" {
		t.Fatalf("expected only issue-live-fact kept after page delete, got %+v", kbAfterDelete.Wiki.Issues)
	}
	issuesResp, err := s.WikiIssues(kbID, "open", 0, 20)
	if err != nil || issuesResp["total"] != 1 {
		t.Fatalf("expected 1 open issue after delete, got %+v err=%v", issuesResp, err)
	}
}

// TestWikiLintFingerprintIgnoresUnrelatedDocumentAndPreservesNotesOnReopen 验证：
// 1. 上传或编辑无关的非 Wiki 文档不会改变已有问题的 EvidenceFingerprint，也不会重开 dismissed/resolved 问题；
// 2. 编辑问题关联的原始来源会改变指纹并重开问题，同时保留历史人工备注。
func TestWikiLintFingerprintIgnoresUnrelatedDocumentAndPreservesNotesOnReopen(t *testing.T) {
	s, kbID, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })

	pageIDs, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{
		{
			Key:        "main",
			Title:      "退款说明",
			PageType:   "question",
			Markdown:   "退款期限为七天。",
			Links:      []string{"target"},
			SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
		},
		{
			Key:      "target",
			Title:    "待删目标页",
			PageType: "question",
			Markdown: "临时目标",
		},
	}})
	if err != nil || len(pageIDs) != 2 {
		t.Fatalf("publishWikiPlan: ids=%v err=%v", pageIDs, err)
	}
	// 删除目标页制造 broken-link，并让来源保持关联在 main 页上。
	if _, err := s.DeleteDocument(kbID, pageIDs[1]); err != nil {
		t.Fatal(err)
	}

	runLint := func(key string) {
		t.Helper()
		job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: key})
		if err != nil {
			t.Fatal(err)
		}
		job = waitWikiJob(t, s, kbID, job.ID)
		if job.Status != "succeeded" {
			t.Fatalf("lint %s failed: %+v", key, job)
		}
	}

	runLint("lint-initial")
	openResp, err := s.WikiIssues(kbID, "open", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	openIssues := openResp["items"].([]model.WikiIssue)
	if len(openIssues) != 1 || openIssues[0].Type != "broken-link" {
		t.Fatalf("expected 1 open broken-link issue, got %+v", openIssues)
	}
	issueID := openIssues[0].ID
	origFingerprint := openIssues[0].EvidenceFingerprint

	manualNote := "人工复核：暂缓修复断链，等待下期改版"
	if _, err := s.UpdateWikiIssue(kbID, issueID, "dismissed", manualNote); err != nil {
		t.Fatal(err)
	}

	// 上传并编辑无关文档，不应改变问题指纹或重开已忽略问题。
	unrelated := s.AddDocument(kbID, model.Document{
		ID:              "doc-unrelated-1",
		KnowledgeBaseID: kbID,
		Name:            "无关公告.md",
		ContentChecksum: hashDocumentContent("无关内容 v1"),
	})
	runLint("lint-after-unrelated-upload")

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		for i := range kb.Documents {
			if kb.Documents[i].ID == unrelated.ID {
				kb.Documents[i].ContentChecksum = hashDocumentContent("无关内容 v2")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runLint("lint-after-unrelated-edit")

	dismissedResp, err := s.WikiIssues(kbID, "dismissed", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	dismissedIssues := dismissedResp["items"].([]model.WikiIssue)
	if len(dismissedIssues) != 1 || dismissedIssues[0].ID != issueID {
		t.Fatalf("unrelated document reopened dismissed issue: %+v", dismissedIssues)
	}
	if dismissedIssues[0].EvidenceFingerprint != origFingerprint {
		t.Fatalf("fingerprint changed on unrelated doc edit: want %s got %s", origFingerprint, dismissedIssues[0].EvidenceFingerprint)
	}
	if dismissedIssues[0].Reason != manualNote {
		t.Fatalf("manual note lost: got %q", dismissedIssues[0].Reason)
	}

	// 编辑问题关联的原始来源文档后，指纹应变化、问题重新打开且保留历史人工备注。
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		for i := range kb.Documents {
			if kb.Documents[i].ID == source.ID {
				kb.Documents[i].ContentChecksum = hashDocumentContent("退款期限改为十五天。")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	runLint("lint-after-linked-source-edit")

	reopenedResp, err := s.WikiIssues(kbID, "open", 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var reopened *model.WikiIssue
	for _, item := range reopenedResp["items"].([]model.WikiIssue) {
		if item.ID == issueID {
			copyItem := item
			reopened = &copyItem
			break
		}
	}
	if reopened == nil {
		t.Fatalf("expected issue %s to reopen after linked source edit, open issues=%+v", issueID, reopenedResp["items"])
	}
	if reopened.EvidenceFingerprint == origFingerprint {
		t.Fatalf("expected fingerprint to change after linked source edit, still %s", reopened.EvidenceFingerprint)
	}
	if !strings.Contains(reopened.Reason, manualNote) {
		t.Fatalf("expected reopened issue reason to preserve manual note %q, got %q", manualNote, reopened.Reason)
	}
}

// TestWikiSemanticLintBatches20PlusPagesWithSharedSources 验证 20+ 页共享来源文档时按 DocumentID 去重并分批完成语义体检，同时对单份超预算来源返回明确 partial 状态。
func TestWikiSemanticLintBatches20PlusPagesWithSharedSources(t *testing.T) {
	var calls atomic.Int32
	var seenPayloads []wikiLintBatchPayload
	s, kbID, _ := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		calls.Add(1)
		userMsg := req.Messages[len(req.Messages)-1].Content
		if len([]rune(userMsg)) > wikiLintMaxPromptRunes {
			t.Errorf("batch prompt exceeded %d runes: %d", wikiLintMaxPromptRunes, len([]rune(userMsg)))
		}
		var payload wikiLintBatchPayload
		if err := json.Unmarshal([]byte(userMsg), &payload); err != nil {
			t.Errorf("failed to unmarshal batch payload: %v", err)
		}
		seenPayloads = append(seenPayloads, payload)
		return `{"issues":[]}`, 200
	})

	// 共享来源约 5,000 rune；若按页面重复拼接 20 次将达到 100,000+ rune 导致超限中止。
	sharedContent := "退款期限为七天。" + strings.Repeat("共享条款正文内容", 600)
	sharedPath := filepath.Join(t.TempDir(), "shared-source.txt")
	if err := os.WriteFile(sharedPath, []byte(sharedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	sharedSource := s.AddDocument(kbID, model.Document{
		ID:              "doc-shared-large",
		KnowledgeBaseID: kbID,
		Name:            "共享大条款.txt",
		Path:            sharedPath,
		ContentChecksum: hashDocumentContent(sharedContent),
	})

	const totalPages = 22
	changes := make([]model.WikiPageChange, 0, totalPages)
	for i := 0; i < totalPages; i++ {
		changes = append(changes, model.WikiPageChange{
			Title:    fmt.Sprintf("共享来源页 %02d", i),
			PageType: "topic",
			Markdown: fmt.Sprintf("第 %02d 页总结：退款期限为七天。", i),
			SourceRefs: []model.WikiSourceRef{
				{DocumentID: sharedSource.ID, Checksum: sharedSource.ContentChecksum, Quote: "退款期限为七天。"},
				// 同一页面重复引用同一来源，也应按 DocumentID 去重。
				{DocumentID: sharedSource.ID, Checksum: sharedSource.ContentChecksum, Quote: "共享条款正文内容"},
			},
		})
	}
	if _, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: changes[:15]}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: changes[15:]}); err != nil {
		t.Fatal(err)
	}

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-22-pages", Semantic: true})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" || job.SemanticStatus != "completed" {
		t.Fatalf("expected succeeded/completed, got %+v", job)
	}
	if job.TotalPages != totalPages || job.CheckedPages != totalPages {
		t.Fatalf("expected %d/%d pages checked, got %d/%d", totalPages, totalPages, job.CheckedPages, job.TotalPages)
	}
	if job.TotalBatches < 2 || job.ProcessedBatches != job.TotalBatches || int(calls.Load()) != job.TotalBatches {
		t.Fatalf("expected >=2 completed batches, got total=%d processed=%d calls=%d", job.TotalBatches, job.ProcessedBatches, calls.Load())
	}
	for i, p := range seenPayloads {
		if len(p.Sources) != 1 {
			t.Fatalf("batch %d expected 1 deduplicated source, got %d", i, len(p.Sources))
		}
		if _, ok := p.Sources[sharedSource.ID]; !ok {
			t.Fatalf("batch %d missing deduplicated shared source %s", i, sharedSource.ID)
		}
	}

	// 单份超长来源（> 60,000 rune）即使独占批次也无法装入，应保留其余批次结果并给出明确 partial 状态。
	hugeContent := "超长条款。" + strings.Repeat("甲", 61000)
	hugePath := filepath.Join(t.TempDir(), "huge-source.txt")
	if err := os.WriteFile(hugePath, []byte(hugeContent), 0o644); err != nil {
		t.Fatal(err)
	}
	hugeSource := s.AddDocument(kbID, model.Document{
		ID:              "doc-huge-source",
		KnowledgeBaseID: kbID,
		Name:            "超长原始资料.txt",
		Path:            hugePath,
		ContentChecksum: hashDocumentContent(hugeContent),
	})
	if _, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{{
		Title:      "引用超长来源页",
		PageType:   "topic",
		Markdown:   "引用了超过 60000 字符的来源。",
		SourceRefs: []model.WikiSourceRef{{DocumentID: hugeSource.ID, Checksum: hugeSource.ContentChecksum, Quote: "超长条款。"}},
	}}}); err != nil {
		t.Fatal(err)
	}

	job2, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-oversized", Semantic: true})
	if err != nil {
		t.Fatal(err)
	}
	job2 = waitWikiJob(t, s, kbID, job2.ID)
	if job2.Status != "partial" || job2.SemanticStatus != "partial" || job2.CheckedPages != totalPages {
		t.Fatalf("expected partial with %d checked pages for oversized source, got %+v", totalPages, job2)
	}
	if !strings.Contains(job2.Error, "semantic context budget exceeded") {
		t.Fatalf("expected clear budget error, got %q", job2.Error)
	}
}

// TestWikiSemanticLintPartialBatchFailurePreservesProgress 验证前序批次成功提交后，后续批次失败会保留已提交的问题与覆盖进度。
func TestWikiSemanticLintPartialBatchFailurePreservesProgress(t *testing.T) {
	var calls atomic.Int32
	var firstBatchPageID string
	s, kbID, source := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		n := calls.Add(1)
		if n == 1 {
			body, _ := json.Marshal(map[string]any{
				"issues": []model.WikiIssue{{
					Type:    "unsupported-claim",
					PageIDs: []string{firstBatchPageID},
					Reason:  "第一批检出的无支撑结论",
				}},
			})
			return string(body), 200
		}
		return "", 503
	})

	changes := make([]model.WikiPageChange, 0, 20)
	for i := 0; i < 20; i++ {
		changes = append(changes, model.WikiPageChange{
			Title:      fmt.Sprintf("分批页 %02d", i),
			PageType:   "topic",
			Markdown:   "退款期限为七天。",
			SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
		})
	}
	ids1, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: changes[:15]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: changes[15:]}); err != nil {
		t.Fatal(err)
	}
	firstBatchPageID = ids1[0]

	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "lint-partial-batch", Semantic: true})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "partial" || job.SemanticStatus != "partial" {
		t.Fatalf("expected partial/partial, got %+v", job)
	}
	if job.CheckedPages != 15 || job.TotalBatches != 2 || job.ProcessedBatches != 1 {
		t.Fatalf("unexpected batch progress: checked=%d totalBatches=%d processedBatches=%d", job.CheckedPages, job.TotalBatches, job.ProcessedBatches)
	}
	issuesResp, err := s.WikiIssues(kbID, "open", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, issue := range issuesResp["items"].([]model.WikiIssue) {
		if issue.Type == "unsupported-claim" && len(issue.PageIDs) == 1 && issue.PageIDs[0] == firstBatchPageID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected first batch issue to be committed and preserved, got %+v", issuesResp["items"])
	}
}

// TestWikiSemanticLintFencedJSONAndTrimHelper 验证语义体检、parseWikiPlan 与 resolveWikiExtract 均支持 ```json 与裸 ``` 围栏并拒绝畸形 JSON。
func TestWikiSemanticLintFencedJSONAndTrimHelper(t *testing.T) {
	// 直接验证 parseWikiPlan 和 resolveWikiExtract 支持裸围栏和 ```json 围栏。
	for _, rawPlan := range []string{
		"```json\n{\"pages\":[]}\n```",
		"```\n{\"pages\":[]}\n```",
		"  ```JSON\r\n{\"pages\":[]}\r\n```  ",
	} {
		plan, err := parseWikiPlan(rawPlan)
		if err != nil || plan.Pages == nil {
			t.Fatalf("parseWikiPlan failed for %q: %v", rawPlan, err)
		}
	}
	for _, rawExtract := range []string{
		"```json\n[{\"claim\":\"退款期限\",\"quote\":\"退款期限为七天。\"}]\n```",
		"```\n[{\"claim\":\"退款期限\",\"quote\":\"退款期限为七天。\"}]\n```",
	} {
		if _, err := resolveWikiExtract(rawExtract, "退款期限为七天。"); err != nil {
			t.Fatalf("resolveWikiExtract failed for %q: %v", rawExtract, err)
		}
	}

	cases := []struct {
		name       string
		wrap       func(raw string) string
		wantStatus string
		wantSem    string
	}{
		{
			name:       "json-fence",
			wrap:       func(raw string) string { return "```json\n" + raw + "\n```" },
			wantStatus: "succeeded",
			wantSem:    "completed",
		},
		{
			name:       "bare-fence",
			wrap:       func(raw string) string { return "```\n" + raw + "\n```" },
			wantStatus: "succeeded",
			wantSem:    "completed",
		},
		{
			name:       "malformed-json",
			wrap:       func(string) string { return "```json\n{not-valid-json\n```" },
			wantStatus: "partial",
			wantSem:    "unavailable",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pageID string
			s, kbID, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
				raw, _ := json.Marshal(map[string]any{
					"issues": []model.WikiIssue{{
						Type:    "unsupported-claim",
						PageIDs: []string{pageID},
						Reason:  "围栏 JSON 检出的疑点",
					}},
				})
				return tc.wrap(string(raw)), 200
			})
			ids, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{{
				Title:      "围栏测试页",
				PageType:   "topic",
				Markdown:   "退款期限为七天。",
				SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
			}}})
			if err != nil {
				t.Fatal(err)
			}
			pageID = ids[0]

			job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "fence-" + tc.name, Semantic: true})
			if err != nil {
				t.Fatal(err)
			}
			job = waitWikiJob(t, s, kbID, job.ID)
			if job.Status != tc.wantStatus || job.SemanticStatus != tc.wantSem {
				t.Fatalf("case %s: want %s/%s got %+v", tc.name, tc.wantStatus, tc.wantSem, job)
			}
			if tc.wantStatus == "succeeded" {
				resp, _ := s.WikiIssues(kbID, "open", 0, 20)
				if resp["total"] != 1 {
					t.Fatalf("case %s: expected 1 saved issue, got %+v", tc.name, resp)
				}
			} else if job.Error != "invalid semantic lint response" {
				t.Fatalf("case %s: expected invalid semantic lint response, got %q", tc.name, job.Error)
			}
		})
	}
}

// TestWikiSemanticLintL1L2CoverageAndReadSetValidation 验证语义体检覆盖活跃 L2 事实与 L1 硬口径、支持 explicit-rule-conflict，并拒绝越界引用和并发变更。
func TestWikiSemanticLintL1L2CoverageAndReadSetValidation(t *testing.T) {
	var responder func(wikiLintBatchPayload) string
	s, kbID, source := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload wikiLintBatchPayload
		if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload); err != nil {
			t.Errorf("unmarshal batch payload: %v", err)
		}
		return responder(payload), 200
	})

	// 添加一个未被任何页/事实/规则引用的无关来源文档。
	unreadPath := filepath.Join(t.TempDir(), "unread-source.txt")
	unreadText := "未读来源正文。"
	if err := os.WriteFile(unreadPath, []byte(unreadText), 0o644); err != nil {
		t.Fatal(err)
	}
	unreadSource := s.AddDocument(kbID, model.Document{
		ID:              "doc-unread-source",
		KnowledgeBaseID: kbID,
		Name:            "未读来源.txt",
		Path:            unreadPath,
		ContentChecksum: hashDocumentContent(unreadText),
	})

	pageIDs, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{{
		Title:      "退款口径页",
		PageType:   "topic",
		Markdown:   "退款期限为七天。",
		SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	pageID := pageIDs[0]

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Facts = []model.WikiFact{
			{
				ID:         "fact-active-1",
				Entity:     "退款",
				Attribute:  "期限",
				Statement:  "退款期限为七天。",
				Status:     WikiFactStatusActive,
				Freshness:  "fresh",
				SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
				PageID:     pageID,
				UpdatedAt:  "2026-01-01T00:00:00Z",
			},
			{
				ID:        "fact-archived-1",
				Entity:    "退款",
				Attribute: "旧期限",
				Statement: "退款期限为三天。",
				Status:    WikiFactStatusArchived,
				Freshness: "fresh",
				UpdatedAt: "2025-01-01T00:00:00Z",
			},
		}
		kb.ExplicitRules = []model.ExplicitRule{
			{
				ID:        "rule-active-1",
				Module:    "售后",
				Title:     "退款硬口径",
				Rule:      "退款期限统一为十五天。",
				Status:    ExplicitRuleStatusActive,
				UpdatedAt: "2026-01-01T00:00:00Z",
			},
			{
				ID:        "rule-archived-1",
				Module:    "售后",
				Title:     "已归档硬口径",
				Rule:      "旧规则",
				Status:    ExplicitRuleStatusArchived,
				UpdatedAt: "2025-01-01T00:00:00Z",
			},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 正常场景：仅传入活跃 L2 事实与 L1 规则，并成功提交三类语义问题。
	responder = func(payload wikiLintBatchPayload) string {
		if len(payload.Facts) != 1 || payload.Facts[0].FactID != "fact-active-1" {
			t.Errorf("expected only active fact in payload, got %+v", payload.Facts)
		}
		if len(payload.ExplicitRules) != 1 || payload.ExplicitRules[0].RuleID != "rule-active-1" {
			t.Errorf("expected only active rule in payload, got %+v", payload.ExplicitRules)
		}
		raw, _ := json.Marshal(map[string]any{
			"issues": []model.WikiIssue{
				{
					Type:    "explicit-rule-conflict",
					FactIDs: []string{"fact-active-1"},
					RuleIDs: []string{"rule-active-1"},
					Reason:  "活跃事实（七天）与顶层硬口径（十五天）冲突",
				},
				{
					Type:    "suspected-contradiction",
					PageIDs: []string{pageID},
					FactIDs: []string{"fact-active-1"},
					Reason:  "页面与事实表述需核对",
				},
				{
					Type:       "unsupported-claim",
					FactIDs:    []string{"fact-active-1"},
					Reason:     "需要补充适用范围证据",
					SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
				},
			},
		})
		return string(raw)
	}
	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "l1l2-valid", Semantic: true})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" || job.SemanticStatus != "completed" {
		t.Fatalf("expected l1/l2 lint succeeded, got %+v", job)
	}
	issuesResp, _ := s.WikiIssues(kbID, "open", 0, 50)
	if issuesResp["total"] != 3 {
		t.Fatalf("expected 3 saved L1/L2 semantic issues, got %+v", issuesResp)
	}

	// 2. 越界引用校验：引用未读（非活跃）事实、未读（非活跃）规则、未读来源均应被拒绝。
	rejectCases := []struct {
		name      string
		issue     model.WikiIssue
		wantError string
	}{
		{
			name:      "unread-fact",
			issue:     model.WikiIssue{Type: "suspected-contradiction", FactIDs: []string{"fact-archived-1"}, Reason: "越界引用非活跃事实"},
			wantError: "semantic issue references an unread fact",
		},
		{
			name:      "unread-rule",
			issue:     model.WikiIssue{Type: "explicit-rule-conflict", FactIDs: []string{"fact-active-1"}, RuleIDs: []string{"rule-archived-1"}, Reason: "越界引用已归档规则"},
			wantError: "semantic issue references an unread rule",
		},
		{
			name: "unread-source",
			issue: model.WikiIssue{
				Type:       "unsupported-claim",
				FactIDs:    []string{"fact-active-1"},
				Reason:     "越界引用未读来源",
				SourceRefs: []model.WikiSourceRef{{DocumentID: unreadSource.ID, Checksum: unreadSource.ContentChecksum, Quote: unreadText}},
			},
			wantError: "semantic issue references an unread source",
		},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			responder = func(wikiLintBatchPayload) string {
				raw, _ := json.Marshal(map[string]any{"issues": []model.WikiIssue{tc.issue}})
				return string(raw)
			}
			j, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "reject-" + tc.name, Semantic: true})
			if err != nil {
				t.Fatal(err)
			}
			j = waitWikiJob(t, s, kbID, j.ID)
			if j.Status != "partial" || j.Error != tc.wantError {
				t.Fatalf("case %s: want partial with %q, got %+v", tc.name, tc.wantError, j)
			}
		})
	}

	// 2.1 无效疑点先纠错一次；纠错后仍无效时只丢弃该条，同批有效疑点照常保存。
	goodIssue := model.WikiIssue{Type: "suspected-contradiction", FactIDs: []string{"fact-active-1"}, RuleIDs: []string{"rule-active-1"}, Reason: "有效疑点"}
	badIssue := rejectCases[2].issue
	for _, tc := range []struct {
		name       string
		fixOnRetry bool
		wantStatus string
	}{{"retry-fixed", true, "succeeded"}, {"retry-still-bad", false, "partial"}} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error { kb.Wiki.Issues = nil; return nil }); err != nil {
				t.Fatal(err)
			}
			calls := 0
			responder = func(wikiLintBatchPayload) string {
				calls++
				issues := []model.WikiIssue{badIssue, goodIssue}
				if calls > 1 && tc.fixOnRetry {
					issues = []model.WikiIssue{goodIssue}
				}
				raw, _ := json.Marshal(map[string]any{"issues": issues})
				return string(raw)
			}
			j, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: tc.name, Semantic: true})
			if err != nil {
				t.Fatal(err)
			}
			j = waitWikiJob(t, s, kbID, j.ID)
			if j.Status != tc.wantStatus || j.CheckedPages != j.TotalPages || j.ProcessedBatches != j.TotalBatches || calls != 2 {
				t.Fatalf("want %s with full coverage after one retry, calls=%d job=%+v", tc.wantStatus, calls, j)
			}
			resp, _ := s.WikiIssues(kbID, "open", 0, 20)
			items := resp["items"].([]model.WikiIssue)
			if len(items) != 1 || items[0].Reason != goodIssue.Reason {
				t.Fatalf("expected only the grounded issue to be saved, got %+v", items)
			}
		})
	}

	// 3. 并发修改校验：模型执行期间 L2 事实或 L1 规则更新时间戳变化时拒绝提交。
	for _, kind := range []string{"fact-changed", "rule-changed"} {
		t.Run(kind, func(t *testing.T) {
			responder = func(wikiLintBatchPayload) string {
				if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
					if kind == "fact-changed" {
						kb.Wiki.Facts[0].UpdatedAt = "2026-06-01T00:00:00Z"
					} else {
						kb.ExplicitRules[0].UpdatedAt = "2026-06-01T00:00:00Z"
					}
					return nil
				}); err != nil {
					t.Error(err)
				}
				return `{"issues":[]}`
			}
			j, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: "concurrent-" + kind, Semantic: true})
			if err != nil {
				t.Fatal(err)
			}
			j = waitWikiJob(t, s, kbID, j.ID)
			wantErr := "semantic fact changed during inspection"
			if kind == "rule-changed" {
				wantErr = "semantic rule changed during inspection"
			}
			if j.Status != "partial" || j.CheckedPages != 0 || j.Error != wantErr {
				t.Fatalf("case %s: want partial with %q, got %+v", kind, wantErr, j)
			}
		})
	}
}

// TestUpdateWikiIssueRefreshesFingerprintAndReopensOnLaterEdit 验证先编辑关联页面/来源再关闭问题时刷新指纹避免下次误重开，关闭后再次编辑仍会重开并保留人工备注。
func TestUpdateWikiIssueRefreshesFingerprintAndReopensOnLaterEdit(t *testing.T) {
	for _, closeStatus := range []string{"resolved", "dismissed"} {
		t.Run(closeStatus, func(t *testing.T) {
			s, kbID, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { return `{"pages":[]}`, 200 })
			pageIDs, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{
				{
					Key:        "main",
					Title:      "退款说明",
					PageType:   "question",
					Markdown:   "退款期限为七天。",
					Links:      []string{"target"},
					SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
				},
				{
					Key:      "target",
					Title:    "待删目标",
					PageType: "question",
					Markdown: "临时目标",
				},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.DeleteDocument(kbID, pageIDs[1]); err != nil {
				t.Fatal(err)
			}

			runLint := func(key string) {
				t.Helper()
				job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "lint", RequestKey: key})
				if err != nil {
					t.Fatal(err)
				}
				job = waitWikiJob(t, s, kbID, job.ID)
				if job.Status != "succeeded" {
					t.Fatalf("lint %s failed: %+v", key, job)
				}
			}

			runLint("init-" + closeStatus)
			openResp, _ := s.WikiIssues(kbID, "open", 0, 20)
			openIssues := openResp["items"].([]model.WikiIssue)
			if len(openIssues) != 1 {
				t.Fatalf("expected 1 open issue, got %+v", openIssues)
			}
			issueID := openIssues[0].ID
			initialFP := openIssues[0].EvidenceFingerprint

			// 先编辑关联页面（提升 Revision），再关闭问题：UpdateWikiIssue 必须刷新 EvidenceFingerprint。
			if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
				for i := range kb.Documents {
					if kb.Documents[i].ID == pageIDs[0] {
						kb.Documents[i].Wiki.Revision++
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			note := "人工已修订页面并确认关闭"
			updated, err := s.UpdateWikiIssue(kbID, issueID, closeStatus, note)
			if err != nil {
				t.Fatal(err)
			}
			if updated.EvidenceFingerprint == initialFP {
				t.Fatalf("expected UpdateWikiIssue(%s) to refresh EvidenceFingerprint, still %s", closeStatus, updated.EvidenceFingerprint)
			}

			// 再次体检：因关闭时已刷新指纹，问题应保持关闭而不被误重开。
			runLint("after-close-" + closeStatus)
			closedResp, _ := s.WikiIssues(kbID, closeStatus, 0, 20)
			if closedResp["total"] != 1 {
				t.Fatalf("expected issue to stay %s after lint, got %+v", closeStatus, closedResp)
			}

			// 关闭后再次编辑关联来源：指纹再次变化，问题应重新打开并保留人工备注。
			if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
				for i := range kb.Documents {
					if kb.Documents[i].ID == source.ID {
						kb.Documents[i].ContentChecksum = hashDocumentContent("退款期限改为三十天。")
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			runLint("after-later-edit-" + closeStatus)
			reopenedResp, _ := s.WikiIssues(kbID, "open", 0, 20)
			reopenedItems := reopenedResp["items"].([]model.WikiIssue)
			var reopened *model.WikiIssue
			for _, item := range reopenedItems {
				if item.ID == issueID {
					cp := item
					reopened = &cp
					break
				}
			}
			if reopened == nil {
				t.Fatalf("expected issue %s to reopen after later source edit, open=%+v", issueID, reopenedItems)
			}
			if reopened.EvidenceFingerprint == updated.EvidenceFingerprint {
				t.Fatalf("expected reopened fingerprint to differ from closed fingerprint")
			}
			if !strings.Contains(reopened.Reason, note) {
				t.Fatalf("expected reopened reason to preserve manual note %q, got %q", note, reopened.Reason)
			}
		})
	}
}
