package service

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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
			if job.Status != "partial" || job.CheckedPages != 0 || modelCalls.Load() != 1 || job.Error != expectedError {
				t.Fatalf("invalid evidence accepted: %+v", job)
			}
			result, _ := s.WikiIssues(id, "", 0, 100)
			for _, issue := range result["items"].([]model.WikiIssue) {
				if issue.Type == "unsupported-claim" {
					t.Fatal("invalid semantic result was saved")
				}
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
