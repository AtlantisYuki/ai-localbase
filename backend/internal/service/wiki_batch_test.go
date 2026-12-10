package service

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"ai-localbase/internal/model"
)

// TestWikiSourceStatesCurrentVersion 验证未建任务、版本更新、排队和已整理标记，不信任残留待处理指针。
func TestWikiSourceStatesCurrentVersion(t *testing.T) {
	kb := model.KnowledgeBase{Documents: []model.Document{{ID: "new", ContentChecksum: "v1"}, {ID: "done", ContentChecksum: "v1"}, {ID: "changed", ContentChecksum: "v2"}, {ID: "active", ContentChecksum: "v1"}}, Wiki: &model.WikiState{Jobs: []model.WikiJob{
		{Kind: "ingest", Status: "succeeded", SourceVersions: map[string]string{"done": "v1", "changed": "v1"}},
		{Kind: "ingest", Status: "queued", SourceVersions: map[string]string{"active": "v1"}},
	}}}
	states := wikiSourceStates(kb)
	if states["new"] != "pending" || states["done"] != "succeeded" || states["changed"] != "pending" || states["active"] != "queued" {
		t.Fatalf("incorrect states: %v", states)
	}
}

// TestWikiBatchKeepsAttemptHistory 验证超过三次仍复用原任务，保留历史次数与进度。
func TestWikiBatchKeepsAttemptHistory(t *testing.T) {
	s, id, doc := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) { t.Error("unexpected model call"); return "{}", 200 })
	s.wikiClosed = true
	job, _, err := s.StartWikiJob(id, model.WikiJobRequest{DocumentIDs: []string{doc.ID}, RequestKey: "old"})
	if err != nil {
		t.Fatal(err)
	}
	job.Status, job.Attempt = "failed", 3
	if err := s.saveWikiJob(job); err != nil {
		t.Fatal(err)
	}
	items, err := s.StartWikiBatch(id, nil)
	if err != nil || len(items) != 1 || items[0].Error != "" || items[0].Status != "queued" || items[0].JobID != job.ID {
		t.Fatalf("failed job not resumed: %v %v", items, err)
	}
	kb, _ := s.WikiSnapshot(id)
	if len(kb.Wiki.Jobs) != 1 || kb.Wiki.Jobs[0].Attempt != 3 {
		t.Fatal("batch reset retry history")
	}
	if _, err := s.StartWikiBatch(id, []string{doc.ID, "missing"}); err == nil {
		t.Fatal("unknown document accepted")
	}
}

// TestWikiLineEvidence 保证服务端逐字读取连续行，拒绝越界和虚构引文，合并重复证据但不丢事实。
func TestWikiLineEvidence(t *testing.T) {
	body := "第一行：退款。\r\n第二行：七天。\n第三行。"
	facts, err := resolveWikiExtract(`[{"claim":"退款期限","startLine":1,"endLine":2},{"claim":"第二个事实","startLine":1,"endLine":2}]`, body)
	if err != nil || !strings.Contains(facts, "第二个事实") {
		t.Fatalf("line evidence: %s %v", facts, err)
	}
	var entries []map[string]string
	_ = json.Unmarshal([]byte(facts), &entries)
	if len(entries) != 1 || entries[0]["quote"] != "第一行：退款。\r\n第二行：七天。" {
		t.Fatalf("quote changed: %v", entries)
	}
	for _, invalid := range []string{`[{"claim":"x","startLine":0,"endLine":2}]`, `[{"claim":"x","startLine":2,"endLine":4}]`, `[{"claim":"x","quote":"虚构"}]`} {
		if _, err := resolveWikiExtract(invalid, body); err == nil {
			t.Fatalf("invalid evidence accepted: %s", invalid)
		}
	}
}

// TestWikiLargeSourceBatches 验证超过旧 60000 字符总预算的资料分批完整读到尾部，并只发布一次。
func TestWikiLargeSourceBatches(t *testing.T) {
	var batches atomic.Int32
	var sawTail atomic.Bool
	s, id, doc := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		input := req.Messages[len(req.Messages)-1].Content
		if len([]rune(input)) > 60000 {
			t.Error("unbounded compilation request")
		}
		if strings.HasPrefix(req.Messages[0].Content, "提取") {
			return `[{"claim":"段落事实","startLine":1,"endLine":1}]`, http.StatusOK
		}
		var payload struct {
			Sources  []wikiSourceInput `json:"sources"`
			Previous model.WikiPlan    `json:"previousPlan"`
		}
		if err := json.Unmarshal([]byte(input), &payload); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(input, "尾部唯一条款") {
			sawTail.Store(true)
		}
		n := batches.Add(1)
		plan := payload.Previous
		if len(plan.Pages) == 0 {
			plan.Pages = []model.WikiPageChange{{Key: "summary", Title: "长文全段摘要", PageType: "source-summary"}}
		}
		plan.Pages[0].Markdown += fmt.Sprintf("第%d批内容。\n", n)
		for _, src := range payload.Sources {
			if len(src.Evidences) == 0 {
				t.Fatalf("expected structured evidences for segmented source, got: %+v", src)
			}
			plan.Pages[0].SourceRefs = append(plan.Pages[0].SourceRefs, model.WikiSourceRef{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: src.Evidences[0].Quote[:3]})
		}
		result, _ := json.Marshal(plan)
		return string(result), 200
	})
	body := strings.Repeat("正", 68000) + "尾部唯一条款"
	if err := os.WriteFile(doc.Path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.StartWikiJob(id, model.WikiJobRequest{DocumentIDs: []string{doc.ID}, RequestKey: "large"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, id, job.ID)
	if job.Status != "succeeded" || !sawTail.Load() || batches.Load() < 4 || len(job.ChangedPageIDs) != 1 || job.TotalBatches != int(batches.Load()) || job.ProcessedBatches != int(batches.Load()) {
		t.Fatalf("incomplete large compilation: %+v batches=%d", job, batches.Load())
	}
	page, _ := s.GetDocument(id, job.ChangedPageIDs[0])
	if page.Wiki.Revision != 1 {
		t.Fatal("intermediate draft published")
	}
}

// TestWikiReadsMissingBaseline 验证模型选择目录中的未读页时补读真实正文后重新生成，错误候选不会直接发布。
func TestWikiReadsMissingBaseline(t *testing.T) {
	var calls atomic.Int32
	s, id, doc := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		var payload struct {
			Sources []wikiSourceInput `json:"sources"`
			Related []map[string]any  `json:"relatedPages"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload)
		if calls.Add(1) == 2 && (len(payload.Related) != 1 || payload.Related[0]["markdown"] != "历史有效事实") {
			t.Error("baseline was not read")
		}
		src := payload.Sources[0]
		plan := model.WikiPlan{Pages: []model.WikiPageChange{{PageID: "existing-page", BaseRevision: 1, Title: "历史主题", PageType: "topic", Markdown: "历史有效事实\n退款期限为七天。", SourceRefs: []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: src.Content}}}}}
		result, _ := json.Marshal(plan)
		return string(result), 200
	})
	path := doc.Path + ".wiki"
	if err := os.WriteFile(path, []byte("历史有效事实"), 0600); err != nil {
		t.Fatal(err)
	}
	s.AddDocument(id, model.Document{ID: "existing-page", Name: "历史主题", Path: path, Kind: "wiki", Wiki: &model.WikiPageMetadata{Revision: 1}})
	job, _, err := s.StartWikiJob(id, model.WikiJobRequest{DocumentIDs: []string{doc.ID}, RequestKey: "read-baseline"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, id, job.ID)
	if job.Status != "succeeded" || calls.Load() != 2 {
		t.Fatalf("baseline recovery: %+v calls=%d", job, calls.Load())
	}
}

// TestWikiBatchDoesNotReuseUnrelatedFailure 验证无校验值的旧资料不会误用其他资料的失败任务。
func TestWikiBatchDoesNotReuseUnrelatedFailure(t *testing.T) {
	s, id, doc := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
		t.Error("unexpected model call")
		return "{}", http.StatusOK
	})
	s.wikiClosed = true
	failed, _, err := s.StartWikiJob(id, model.WikiJobRequest{
		DocumentIDs: []string{doc.ID},
		RequestKey:  "unrelated-failure",
	})
	if err != nil {
		t.Fatal(err)
	}
	failed.Status, failed.Attempt = "failed", 3
	if err := s.saveWikiJob(failed); err != nil {
		t.Fatal(err)
	}
	legacy := doc
	legacy.ID = "legacy-without-checksum"
	legacy.ContentChecksum = ""
	s.AddDocument(id, legacy)
	items, err := s.StartWikiBatch(id, []string{legacy.ID})
	if err != nil || len(items) != 1 {
		t.Fatalf("batch result: %v %v", items, err)
	}
	if items[0].Error != "" || items[0].Status != "queued" || items[0].JobID == failed.ID {
		t.Fatalf("unrelated failed job reused: %+v", items[0])
	}
}

// TestWikiSourceStatesInvalidatesLegacyAndDeletedOutputs 验证规则升级、产物清理和过程稿历史失败都不会阻断新版批量编译。
func TestWikiSourceStatesInvalidatesLegacyAndDeletedOutputs(t *testing.T) {
	s, kbID, doc := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
		t.Error("unexpected model call")
		return "{}", http.StatusOK
	})
	s.wikiClosed = true
	doc.Name = "20261106-api-开放接口-001-设计文档.md"
	s.AddDocument(kbID, doc)

	processPath := doc.Path + ".impl.md"
	if err := os.WriteFile(processPath, []byte("施工记录 T-01"), 0600); err != nil {
		t.Fatal(err)
	}
	processDoc := model.Document{
		ID:              "doc-process",
		KnowledgeBaseID: kbID,
		Name:            "20261106-api-开放接口-002-施工文档.md",
		Path:            processPath,
		ContentChecksum: hashDocumentContent("施工记录 T-01"),
	}
	s.AddDocument(kbID, processDoc)

	deletedOutputPath := doc.Path + ".rebuilt.md"
	if err := os.WriteFile(deletedOutputPath, []byte("待重编规则文档"), 0600); err != nil {
		t.Fatal(err)
	}
	deletedOutputDoc := model.Document{
		ID:              "doc-deleted-output",
		KnowledgeBaseID: kbID,
		Name:            "20261106-api-接口规范.md",
		Path:            deletedOutputPath,
		ContentChecksum: hashDocumentContent("待重编规则文档"),
	}
	s.AddDocument(kbID, deletedOutputDoc)

	aliveFactPath := doc.Path + ".alive.md"
	if err := os.WriteFile(aliveFactPath, []byte("已生成事实文档"), 0600); err != nil {
		t.Fatal(err)
	}
	aliveFactDoc := model.Document{
		ID:              "doc-alive-fact",
		KnowledgeBaseID: kbID,
		Name:            "20261106-api-编号口径.md",
		Path:            aliveFactPath,
		ContentChecksum: hashDocumentContent("已生成事实文档"),
	}
	s.AddDocument(kbID, aliveFactDoc)

	legacyFP, err := wikiJobInputFingerprint(kbID, "ingest", map[string]string{doc.ID: doc.ContentChecksum}, "", "", false, "1")
	if err != nil {
		t.Fatal(err)
	}
	legacyProcessFP, err := wikiJobInputFingerprint(kbID, "ingest", map[string]string{processDoc.ID: processDoc.ContentChecksum}, "", "", false, "1")
	if err != nil {
		t.Fatal(err)
	}
	v4DeletedFP, err := wikiJobInputFingerprint(kbID, "ingest", map[string]string{deletedOutputDoc.ID: deletedOutputDoc.ContentChecksum}, "", "", false, defaultWikiRulesVersion)
	if err != nil {
		t.Fatal(err)
	}
	v4AliveFP, err := wikiJobInputFingerprint(kbID, "ingest", map[string]string{aliveFactDoc.ID: aliveFactDoc.ContentChecksum}, "", "", false, defaultWikiRulesVersion)
	if err != nil {
		t.Fatal(err)
	}

	err = s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		// 即使库本身已升至 v4，旧规则 v1 任务仍不得冒充当前版本已完成。
		kb.Wiki.RulesVersion = defaultWikiRulesVersion
		kb.Wiki.Facts = []model.WikiFact{{
			ID:        "fact-alive",
			Entity:    "编号",
			Attribute: "脱敏规则",
			Statement: "仅返回后 4 位",
			Status:    WikiFactStatusSuperseded,
			Freshness: "fresh",
		}}
		kb.Wiki.Jobs = []model.WikiJob{
			{
				ID:               "legacy-v1-done",
				KnowledgeBaseID:  kbID,
				Kind:             "ingest",
				RequestKey:       fmt.Sprintf("batch:%s:%s", doc.ID, doc.ContentChecksum),
				InputFingerprint: legacyFP,
				SourceVersions:   map[string]string{doc.ID: doc.ContentChecksum},
				ChangedPageIDs:   []string{"wiki-deleted-v1"},
				Status:           "succeeded",
			},
			{
				ID:               "legacy-v1-process-failed",
				KnowledgeBaseID:  kbID,
				Kind:             "ingest",
				RequestKey:       fmt.Sprintf("batch:%s:%s", processDoc.ID, processDoc.ContentChecksum),
				InputFingerprint: legacyProcessFP,
				SourceVersions:   map[string]string{processDoc.ID: processDoc.ContentChecksum},
				Status:           "failed",
			},
			{
				ID:               "v4-deleted-outputs",
				KnowledgeBaseID:  kbID,
				Kind:             "ingest",
				RequestKey:       fmt.Sprintf("batch:v%s:%s:%s", defaultWikiRulesVersion, deletedOutputDoc.ID, deletedOutputDoc.ContentChecksum),
				InputFingerprint: v4DeletedFP,
				RulesVersion:     defaultWikiRulesVersion,
				SourceVersions:   map[string]string{deletedOutputDoc.ID: deletedOutputDoc.ContentChecksum},
				ChangedPageIDs:   []string{"wiki-removed"},
				ChangedFactIDs:   []string{"fact-removed"},
				Status:           "succeeded",
			},
			{
				ID:               "v4-alive-fact",
				KnowledgeBaseID:  kbID,
				Kind:             "ingest",
				RequestKey:       fmt.Sprintf("batch:v%s:%s:%s", defaultWikiRulesVersion, aliveFactDoc.ID, aliveFactDoc.ContentChecksum),
				InputFingerprint: v4AliveFP,
				RulesVersion:     defaultWikiRulesVersion,
				SourceVersions:   map[string]string{aliveFactDoc.ID: aliveFactDoc.ContentChecksum},
				ChangedFactIDs:   []string{"fact-alive"},
				Status:           "succeeded",
			},
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	states := wikiSourceStates(kb)
	if states[doc.ID] != "pending" {
		t.Fatalf("expected legacy v1 doc to be pending, got %q", states[doc.ID])
	}
	if states[processDoc.ID] != "skipped" {
		t.Fatalf("expected process doc with legacy failure to be skipped, got %q", states[processDoc.ID])
	}
	if states[deletedOutputDoc.ID] != "pending" {
		t.Fatalf("expected doc with deleted v4 outputs to be pending, got %q", states[deletedOutputDoc.ID])
	}
	if states[aliveFactDoc.ID] != "succeeded" {
		t.Fatalf("expected doc with surviving fact to stay succeeded, got %q", states[aliveFactDoc.ID])
	}

	// 一键批量编译只提交两份真正待处理的有效资料，且不触发 request_conflict 也不复用已清理产物的旧任务。
	items, err := s.StartWikiBatch(kbID, nil)
	if err != nil {
		t.Fatalf("StartWikiBatch(nil): %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 batch items, got %+v", items)
	}
	for _, item := range items {
		if item.Error != "" || item.Status != "queued" || item.JobID == "" {
			t.Fatalf("expected fresh queued v4 job, got %+v", item)
		}
		if item.JobID == "legacy-v1-done" || item.JobID == "v4-deleted-outputs" {
			t.Fatalf("stale job reused: %+v", item)
		}
		job, getErr := s.GetWikiJob(kbID, item.JobID)
		if getErr != nil || job.RulesVersion != defaultWikiRulesVersion {
			t.Fatalf("expected new job rulesVersion=%q, got %+v err=%v", defaultWikiRulesVersion, job, getErr)
		}
	}
}

// TestWikiBatchOrdersSourcesChronologicallyOldestFirst 验证一键批量编译按业务日期升序排队，而非按上传倒序。
func TestWikiBatchOrdersSourcesChronologicallyOldestFirst(t *testing.T) {
	s, kbID, baseDoc := wikiFixture(t, func(model.ChatCompletionRequest) (string, int) {
		t.Error("unexpected model call")
		return "{}", http.StatusOK
	})
	s.wikiClosed = true
	// 移除默认夹具文档，模拟库内按上传时间倒序存放（最新在前）的真实场景。
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Documents = nil
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	specs := []struct {
		id         string
		name       string
		uploadedAt string
		body       string
	}{
		{"doc-new", "20261106-api-编号规范-summary.md", "2026-11-06T10:00:00Z", "2026-11-06 新增编号字段。"},
		{"doc-mid", "20260922-api-开放查询接口-summary.md", "2026-09-22T10:00:00Z", "2026-09-22 开放查询接口。"},
		{"doc-old", "000-产品需求文档PRD.md", "2026-07-06T10:00:00Z", "2026-07-06 初版 PRD。"},
	}
	for _, spec := range specs {
		path := baseDoc.Path + "." + spec.id + ".md"
		if err := os.WriteFile(path, []byte(spec.body), 0600); err != nil {
			t.Fatal(err)
		}
		s.AddDocument(kbID, model.Document{
			ID:              spec.id,
			KnowledgeBaseID: kbID,
			Name:            spec.name,
			Path:            path,
			UploadedAt:      spec.uploadedAt,
			ContentChecksum: hashDocumentContent(spec.body),
		})
	}
	items, err := s.StartWikiBatch(kbID, nil)
	if err != nil {
		t.Fatalf("StartWikiBatch(nil): %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("expected 3 items, got %+v", items)
	}
	gotOrder := []string{items[0].DocumentID, items[1].DocumentID, items[2].DocumentID}
	wantOrder := []string{"doc-old", "doc-mid", "doc-new"}
	for i := range wantOrder {
		if gotOrder[i] != wantOrder[i] {
			t.Fatalf("expected chronological batch order %v, got %v", wantOrder, gotOrder)
		}
	}
}
