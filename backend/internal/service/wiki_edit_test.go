package service

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"ai-localbase/internal/model"
)

// TestWikiManualEdit 验证人工修改独立发布、历史保留、落盘恢复及索引失败回执。
func TestWikiManualEdit(t *testing.T) {
	s, kbID, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
		t.Error("人工编辑不应调用聊天模型")
		return "", 500
	})
	ids, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{{
		Title: "退款说明", PageType: "topic", Markdown: "原版退款说明。",
		SourceRefs: []model.WikiSourceRef{{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	pageID := ids[0]
	input := WikiPageEdit{BaseRevision: 1, Title: "退款办理说明", Markdown: "# 退款办理\n\n退款期限为七天。😀"}
	result, err := s.EditWikiPage(kbID, pageID, input)
	if err != nil || result.Revision != 2 || !result.Indexed {
		t.Fatalf("edit: %+v %v", result, err)
	}
	old, err := s.WikiPageContent(kbID, pageID, 1, 0, 0)
	if err != nil || old["markdown"] != "原版退款说明。" || old["title"] != "退款说明" {
		t.Fatalf("history: %+v %v", old, err)
	}
	reloaded := NewAppService(nil, s.store, nil, s.serverConfig)
	t.Cleanup(func() { _ = reloaded.Close() })
	current, err := reloaded.WikiPageContent(kbID, pageID, 0, 0, 0)
	if err != nil || current["markdown"] != input.Markdown || current["revision"] != 2 {
		t.Fatalf("reload: %+v %v", current, err)
	}
	for _, tc := range []struct {
		name, page string
		edit       WikiPageEdit
		status     int
	}{
		{"旧基线", pageID, input, 409},
		{"缺失页面", "missing", input, 404},
		{"空正文", pageID, WikiPageEdit{BaseRevision: 2, Title: "标题", Markdown: " "}, 400},
		{"缺少基线", pageID, WikiPageEdit{Title: "标题", Markdown: "正文"}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.EditWikiPage(kbID, tc.page, tc.edit)
			var wikiErr *WikiError
			if !errors.As(err, &wikiErr) || wikiErr.Status != tc.status {
				t.Fatalf("expected %d: %v", tc.status, err)
			}
		})
	}
	// 外部向量服务不可用时正文仍已发布，回执不能诱导重复保存。
	failed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2]}]}`))
	}))
	defer failed.Close()
	s.state.Config.Embedding.BaseURL = failed.URL
	input.BaseRevision, input.Markdown = 2, "人工补充后的正文。"
	result, err = s.EditWikiPage(kbID, pageID, input)
	if err != nil || result.Revision != 3 || result.Indexed || result.IndexError == "" {
		t.Fatalf("index failure: %+v %v", result, err)
	}
	current, err = s.WikiPageContent(kbID, pageID, 0, 0, 0)
	if err != nil || current["markdown"] != input.Markdown {
		t.Fatalf("saved body lost: %+v %v", current, err)
	}
	// 来源过期时沿用发布校验，不能因人工编辑绕过证据版本约束。
	source.ContentChecksum = "changed"
	if _, err := s.ReplaceDocument(kbID, source); err != nil {
		t.Fatal(err)
	}
	input.BaseRevision = 3
	if _, err := s.EditWikiPage(kbID, pageID, input); err == nil {
		t.Fatal("changed source accepted")
	}
}

// TestWikiManualEditSourceRefRepair 验证人工编辑可修复 stale / missing-source 知识页并恢复为 fresh，同时保持证据校验约束。
func TestWikiManualEditSourceRefRepair(t *testing.T) {
	s, kbID, source := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
		t.Error("人工编辑不应调用聊天模型")
		return "", 500
	})

	// 创建第二个原始资料，便于测试多来源删减修复。
	dir := t.TempDir()
	secondBody := "特殊商品退款期限为十五天。"
	secondPath := filepath.Join(dir, "special-refund.md")
	if err := os.WriteFile(secondPath, []byte(secondBody), 0600); err != nil {
		t.Fatal(err)
	}
	secondSource := s.AddDocument(kbID, model.Document{
		ID:              "src-second",
		KnowledgeBaseID: kbID,
		Name:            "special-refund.md",
		Path:            secondPath,
		ContentChecksum: hashDocumentContent(secondBody),
	})

	ids, err := s.publishWikiPlan(kbID, "", model.WikiPlan{Pages: []model.WikiPageChange{{
		Title:    "退款说明",
		PageType: "topic",
		Markdown: "原版退款说明。",
		SourceRefs: []model.WikiSourceRef{
			{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限为七天。"},
			{DocumentID: secondSource.ID, Checksum: secondSource.ContentChecksum, Quote: "特殊商品退款期限为十五天。"},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	pageID := ids[0]

	// 1. 更新来源内容，使知识页变为 stale。
	revisedBody := "新版规则：退款期限已调整为十四天。"
	if err := os.WriteFile(source.Path, []byte(revisedBody), 0600); err != nil {
		t.Fatal(err)
	}
	source.ContentChecksum = hashDocumentContent(revisedBody)
	if _, err := s.ReplaceDocument(kbID, source); err != nil {
		t.Fatal(err)
	}

	// 1a. 未提交 SourceRefs 时仍拒绝并返回 409 source_changed。
	_, err = s.EditWikiPage(kbID, pageID, WikiPageEdit{
		BaseRevision: 1,
		Title:        "退款说明",
		Markdown:     "尝试不修来源直接保存。",
	})
	var wikiErr *WikiError
	if !errors.As(err, &wikiErr) || wikiErr.Status != http.StatusConflict || wikiErr.Code != "source_changed" {
		t.Fatalf("expected 409 source_changed without SourceRefs, got %v", err)
	}

	// 1b. 非 question 页面提交空 SourceRefs 仍被拒绝（400 missing_evidence）。
	_, err = s.EditWikiPage(kbID, pageID, WikiPageEdit{
		BaseRevision: 1,
		Title:        "退款说明",
		Markdown:     "空来源不应发布为 topic。",
		SourceRefs:   []model.WikiSourceRef{},
	})
	if !errors.As(err, &wikiErr) || wikiErr.Status != http.StatusBadRequest || wikiErr.Code != "missing_evidence" {
		t.Fatalf("expected 400 missing_evidence for non-question empty SourceRefs, got %v", err)
	}

	// 1c. 提交过期 checksum 或错误 quote 仍被校验拒绝。
	_, err = s.EditWikiPage(kbID, pageID, WikiPageEdit{
		BaseRevision: 1,
		Title:        "退款说明",
		Markdown:     "错误引文不应发布。",
		SourceRefs: []model.WikiSourceRef{
			{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "不存在的引文"},
		},
	})
	if !errors.As(err, &wikiErr) || wikiErr.Status != http.StatusConflict || wikiErr.Code != "invalid_evidence" {
		t.Fatalf("expected 409 invalid_evidence for bad quote, got %v", err)
	}

	// 1d. 提交更新后的有效 SourceRefs，修复成功：Revision 递增、Freshness 恢复 fresh、完成重新索引。
	repairedRefs := []model.WikiSourceRef{
		{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限已调整为十四天。"},
		{DocumentID: secondSource.ID, Checksum: secondSource.ContentChecksum, Quote: "特殊商品退款期限为十五天。"},
	}
	res, err := s.EditWikiPage(kbID, pageID, WikiPageEdit{
		BaseRevision: 1,
		Title:        "退款说明（修订）",
		Markdown:     "标准订单退款期限为十四天，特殊商品为十五天。",
		SourceRefs:   repairedRefs,
	})
	if err != nil || res.Revision != 2 || !res.Indexed {
		t.Fatalf("expected stale page repair to succeed and re-index, got res=%+v err=%v", res, err)
	}
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	var page model.Document
	for _, doc := range kb.Documents {
		if doc.ID == pageID {
			page = doc
			break
		}
	}
	if page.Wiki == nil || page.Wiki.Freshness != "fresh" || page.Wiki.Revision != 2 || page.Wiki.IndexedRevision != 2 {
		t.Fatalf("expected repaired page to be fresh and indexed at rev 2, got %+v", page.Wiki)
	}

	// 2. 删除其中一个来源文档，页面变为 missing-source；提交裁剪后的有效 SourceRefs 恢复 fresh。
	if _, err := s.DeleteDocument(kbID, secondSource.ID); err != nil {
		t.Fatal(err)
	}
	res, err = s.EditWikiPage(kbID, pageID, WikiPageEdit{
		BaseRevision: 2,
		Title:        "退款说明（仅保留有效来源）",
		Markdown:     "标准订单退款期限为十四天。",
		SourceRefs: []model.WikiSourceRef{
			{DocumentID: source.ID, Checksum: source.ContentChecksum, Quote: "退款期限已调整为十四天。"},
		},
	})
	if err != nil || res.Revision != 3 || !res.Indexed {
		t.Fatalf("expected pruned SourceRefs repair to succeed, got res=%+v err=%v", res, err)
	}

	// 3. 删除最后一个来源文档，页面变为 missing-source；改为 PageType="question" 且空 SourceRefs 后发布为 fresh question 页。
	if _, err := s.DeleteDocument(kbID, source.ID); err != nil {
		t.Fatal(err)
	}
	res, err = s.EditWikiPage(kbID, pageID, WikiPageEdit{
		BaseRevision: 3,
		Title:        "待核实：退款说明",
		Markdown:     "所有原始来源均已删除，待业务重新确认退款期限。",
		PageType:     "question",
		SourceRefs:   []model.WikiSourceRef{},
	})
	if err != nil || res.Revision != 4 || !res.Indexed {
		t.Fatalf("expected missing-source to question recovery to succeed, got res=%+v err=%v", res, err)
	}
	kb, err = s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	page = model.Document{}
	for _, doc := range kb.Documents {
		if doc.ID == pageID {
			page = doc
			break
		}
	}
	if page.Wiki == nil || page.Wiki.PageType != "question" || page.Wiki.Freshness != "fresh" || len(page.Wiki.SourceRefs) != 0 || page.Wiki.Revision != 4 || page.Wiki.IndexedRevision != 4 {
		t.Fatalf("expected fresh question page with empty SourceRefs at rev 4, got %+v", page.Wiki)
	}
}
