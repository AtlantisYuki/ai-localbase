package service

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"ai-localbase/internal/model"
)

func TestCanonicalizeWikiQuote(t *testing.T) {
	body := strings.Join([]string{
		"# 开放目录查询接口设计文档",
		"",
		"- 首期默认只开放\"标准档位\"分组。",
		"| 事实 | 成员姓名 `display_name`、联系手机 `contact_phone`、注册时间 `joined_at` 在主表 `member_profile` | models/member_profile.py |",
		"| 事实 | 活跃定义为 `is_enabled=1 AND account_state='ACTIVE'`；停用写 `account_state='DISABLED'` | store/member_repo.py |",
		"- 分页大小限制为 1..100，默认 20。",
	}, "\n")

	cases := []struct {
		name      string
		quote     string
		wantMatch bool
	}{
		{
			name:      "exact substring",
			quote:     "首期默认只开放\"标准档位\"分组。",
			wantMatch: true,
		},
		{
			name:      "crlf and smart quotes",
			quote:     "首期默认只开放“标准档位”分组。\r\n",
			wantMatch: true,
		},
		{
			name:      "markdown table and backticks stripped",
			quote:     "成员姓名 display_name、联系手机 contact_phone、注册时间 joined_at 在主表 member_profile",
			wantMatch: true,
		},
		{
			name:      "multi-line with ellipsis skipping middle lines",
			quote:     "首期默认只开放“标准档位”分组。\n...\n分页大小限制为 1..100，默认 20。",
			wantMatch: true,
		},
		{
			name:      "fabricated quote rejected",
			quote:     "首期开放所有分组并支持不分页导出。",
			wantMatch: false,
		},
		{
			name:      "multi-line with one fabricated line rejected",
			quote:     "首期默认只开放\"标准档位\"分组。\n同时允许无签名直接访问全部成员。",
			wantMatch: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			canonical, ok := canonicalizeWikiQuote(body, tc.quote)
			if ok != tc.wantMatch {
				t.Fatalf("canonicalizeWikiQuote ok=%v, want %v (canonical=%q)", ok, tc.wantMatch, canonical)
			}
			if ok && !strings.Contains(body, canonical) {
				t.Fatalf("canonical quote is not an exact substring of body: %q", canonical)
			}
		})
	}
}

func TestWikiCompileUsesEvidenceIDCanonicalQuoteAndSecondCorrection(t *testing.T) {
	var planCalls atomic.Int32
	var sawDiagnostic atomic.Bool
	var sawEvidenceList atomic.Bool

	s, kbID, doc := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		systemPrompt := req.Messages[0].Content
		userInput := req.Messages[len(req.Messages)-1].Content
		if strings.HasPrefix(systemPrompt, "提取") {
			return `[{"claim":"默认仅开放标准档位分组","startLine":1,"endLine":1}]`, 200
		}
		var payload struct {
			Sources []wikiSourceInput `json:"sources"`
		}
		if err := json.Unmarshal([]byte(userInput), &payload); err != nil {
			t.Fatalf("decode plan payload: %v", err)
		}
		if len(payload.Sources) == 0 || len(payload.Sources[0].Evidences) == 0 {
			t.Fatalf("expected structured evidences in segmented source, got: %+v", payload.Sources)
		}
		sawEvidenceList.Store(true)
		src := payload.Sources[0]
		evID := src.Evidences[0].EvidenceID

		call := planCalls.Add(1)
		// 前两次故意给出虚构引文，验证详细报错诊断及第 2 次纠错（第 3 次调用）通过。
		if call <= 2 {
			if call == 2 && strings.Contains(systemPrompt, "完全编造的条款") && strings.Contains(systemPrompt, "开放接口/开放分组") {
				sawDiagnostic.Store(true)
			}
			bad := model.WikiPlan{
				Pages: []model.WikiPageChange{{
					Key: "p-1", Title: "开放接口规范", PageType: "topic",
					Markdown:   "## 现行生效结论\n\n默认开放标准档位。\n\n## 历史变更与已失效口径\n\n无。",
					SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}},
				}},
				Facts: []model.WikiFactOperation{{
					Op: "add", Key: "f-1", Entity: "开放接口", Attribute: "开放分组",
					Statement:     "首期默认开放标准档位分组。",
					EffectiveDate: "2026-09-22",
					PageID:        "p-1",
					SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "完全编造的条款"}},
				}},
				Issues: []model.WikiIssue{},
			}
			b, _ := json.Marshal(bad)
			return string(b), 200
		}

		// 第 3 次调用：页面用 evidenceId，事实用带智能引号和反引号缺失的引文，均应自动对齐并发布成功。
		good := model.WikiPlan{
			Pages: []model.WikiPageChange{{
				Key: "p-1", Title: "开放接口规范", PageType: "topic",
				Markdown:   "## 现行生效结论\n\n默认开放标准档位。\n\n## 历史变更与已失效口径\n\n无。",
				SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}},
			}},
			Facts: []model.WikiFactOperation{{
				Op: "add", Key: "f-1", Entity: "开放接口", Attribute: "开放分组",
				Statement:     "首期默认开放标准档位分组。",
				EffectiveDate: "2026-09-22",
				PageID:        "p-1",
				SourceRefs:    []model.WikiSourceRef{{DocumentID: src.DocumentID, Checksum: src.Checksum, Quote: "首期默认只开放“标准档位”并由 gateway_scope_config 控制。"}},
			}},
			Issues: []model.WikiIssue{},
		}
		b, _ := json.Marshal(good)
		return string(b), 200
	})

	longBody := "| 事实 | 首期默认只开放\"标准档位\"并由 `gateway_scope_config` 控制。 |\n" + strings.Repeat("补充说明文本。", 700)
	if err := os.WriteFile(doc.Path, []byte(longBody), 0600); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{DocumentIDs: []string{doc.ID}, RequestKey: "ev-id-canonical-test"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" {
		t.Fatalf("expected job succeeded, got %+v", job)
	}
	if !sawEvidenceList.Load() || !sawDiagnostic.Load() || planCalls.Load() != 3 {
		t.Fatalf("unexpected compile flow: sawEvidence=%v sawDiagnostic=%v planCalls=%d", sawEvidenceList.Load(), sawDiagnostic.Load(), planCalls.Load())
	}
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	if len(kb.Wiki.Facts) != 1 || len(kb.Wiki.Facts[0].SourceRefs) != 1 {
		t.Fatalf("expected 1 published fact with canonical sourceRef, got %+v", kb.Wiki.Facts)
	}
	ref := kb.Wiki.Facts[0].SourceRefs[0]
	if ref.EvidenceID != "" || !strings.Contains(longBody, ref.Quote) {
		t.Fatalf("stored fact sourceRef must clear evidenceId and hold exact body excerpt: %+v", ref)
	}
}

func TestRecoverAndRetryRetireObsoleteWikiJobs(t *testing.T) {
	dir := t.TempDir()
	s := NewAppService(nil, nil, nil, model.ServerConfig{UploadDir: dir})
	t.Cleanup(func() { _ = s.Close() })
	s.wikiRunMu.Lock()
	s.wikiClosed = true
	s.wikiRunMu.Unlock()
	s.wikiWorkers.Wait()

	kbID := s.ListKnowledgeBases()[0].ID
	designPath := filepath.Join(dir, "20260922-api-设计-001-设计文档.md")
	processPath := filepath.Join(dir, "20260913-billing-逻辑-002-施工文档.md")
	if err := os.WriteFile(designPath, []byte("设计正文"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(processPath, []byte("施工过程"), 0600); err != nil {
		t.Fatal(err)
	}
	designChecksum := hashDocumentContent("设计正文")
	processChecksum := hashDocumentContent("施工过程")
	oldFP, _ := wikiJobInputFingerprint(kbID, "ingest", map[string]string{"doc-design": designChecksum}, "", "", false, "3")
	v4DesignFP, _ := wikiJobInputFingerprint(kbID, "ingest", map[string]string{"doc-design": designChecksum}, "", "", false, defaultWikiRulesVersion)
	v4ProcessFP, _ := wikiJobInputFingerprint(kbID, "ingest", map[string]string{"doc-process": processChecksum}, "", "", false, defaultWikiRulesVersion)

	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Documents = append(kb.Documents,
			model.Document{ID: "doc-design", Name: "20260922-api-设计-001-设计文档.md", Path: designPath, ContentChecksum: designChecksum},
			model.Document{ID: "doc-process", Name: "20260913-billing-逻辑-002-施工文档.md", Path: processPath, ContentChecksum: processChecksum},
		)
		kb.Wiki.Jobs = []model.WikiJob{
			{ID: "legacy-running", KnowledgeBaseID: kbID, Kind: "ingest", InputFingerprint: oldFP, DocumentIDs: []string{"doc-design"}, SourceVersions: map[string]string{"doc-design": designChecksum}, Status: "running"},
			{ID: "legacy-failed", KnowledgeBaseID: kbID, Kind: "ingest", InputFingerprint: oldFP, DocumentIDs: []string{"doc-design"}, SourceVersions: map[string]string{"doc-design": designChecksum}, Status: "failed"},
			{ID: "process-failed", KnowledgeBaseID: kbID, Kind: "ingest", RulesVersion: defaultWikiRulesVersion, InputFingerprint: v4ProcessFP, DocumentIDs: []string{"doc-process"}, SourceVersions: map[string]string{"doc-process": processChecksum}, Status: "failed"},
			{ID: "v4-failed", KnowledgeBaseID: kbID, Kind: "ingest", RulesVersion: defaultWikiRulesVersion, InputFingerprint: v4DesignFP, DocumentIDs: []string{"doc-design"}, SourceVersions: map[string]string{"doc-design": designChecksum}, Status: "failed"},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 启动恢复应自动收口旧版运行中/失败任务及过程稿失败任务，保留有效 v4 失败任务待显式重试。
	s.recoverWikiJobs()
	for _, id := range []string{"legacy-running", "legacy-failed", "process-failed"} {
		job, err := s.GetWikiJob(kbID, id)
		if err != nil || job.Status != "canceled" {
			t.Fatalf("expected obsolete job %s canceled on recovery, got %+v %v", id, job, err)
		}
	}
	v4Job, err := s.GetWikiJob(kbID, "v4-failed")
	if err != nil || v4Job.Status != "failed" {
		t.Fatalf("expected active v4 failed job preserved on recovery, got %+v %v", v4Job, err)
	}

	// 再加一条过程稿失败任务验证 RetryFailedWikiJobs 自动跳过并收口，而正常 v4 失败任务成功入队。
	if err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		kb.Wiki.Jobs = append(kb.Wiki.Jobs, model.WikiJob{
			ID: "process-failed-2", KnowledgeBaseID: kbID, Kind: "ingest", RulesVersion: defaultWikiRulesVersion,
			InputFingerprint: v4ProcessFP, DocumentIDs: []string{"doc-process"}, SourceVersions: map[string]string{"doc-process": processChecksum}, Status: "failed",
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	batchRes, err := s.RetryFailedWikiJobs(kbID)
	if err != nil || batchRes.Total != 2 || batchRes.Submitted != 1 || batchRes.Skipped != 1 || batchRes.Remaining != 0 {
		t.Fatalf("unexpected batch retry result: %+v %v", batchRes, err)
	}
	if j, _ := s.GetWikiJob(kbID, "process-failed-2"); j.Status != "canceled" {
		t.Fatalf("expected process-failed-2 auto-canceled on batch retry, got %+v", j)
	}
	if j, _ := s.GetWikiJob(kbID, "v4-failed"); j.Status != "queued" {
		t.Fatalf("expected v4-failed enqueued on batch retry, got %+v", j)
	}
}

func TestWikiMultiBatchAutoMergesPreviousPlanEvidenceAndFacts(t *testing.T) {
	var planBatches atomic.Int32
	s, kbID, doc := wikiFixture(t, func(req model.ChatCompletionRequest) (string, int) {
		if strings.HasPrefix(req.Messages[0].Content, "提取") {
			return `[{"claim":"分段完整内容","startLine":1,"endLine":1}]`, 200
		}
		var payload struct {
			Sources  []wikiSourceInput `json:"sources"`
			Previous model.WikiPlan    `json:"previousPlan"`
			Batch    int               `json:"batch"`
		}
		if err := json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &payload); err != nil {
			t.Fatalf("decode batch payload: %v", err)
		}
		b := planBatches.Add(1)
		evID := payload.Sources[0].Evidences[0].EvidenceID
		if b == 1 {
			// 第 1 批创建 2 个专题页与 1 条事实。
			plan := model.WikiPlan{
				Pages: []model.WikiPageChange{
					{Key: "shared-page", Title: "共享核心专题", PageType: "topic", Markdown: "## 现行生效结论\n\n第一批内容。\n\n## 历史变更与已失效口径\n\n无。", SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}}},
					{Key: "unchanged-page", Title: "第一批独立专题", PageType: "topic", Markdown: "## 现行生效结论\n\n独立专题内容。\n\n## 历史变更与已失效口径\n\n无。", SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}}},
				},
				Facts: []model.WikiFactOperation{{
					Op: "add", Key: "f-b1", Entity: "套餐方案", Attribute: "首批口径",
					Statement: "第一批确认的计费口径。", EffectiveDate: "2026-09-13", PageID: "shared-page",
					SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}},
				}},
				Issues: []model.WikiIssue{},
			}
			out, _ := json.Marshal(plan)
			return string(out), 200
		}
		// 后续批次确认 previousPlan 不再重复携带前批 Facts；并且故意只返回更新后的 shared-page（且不重抄前批引文）、不重吐 unchanged-page。
		if len(payload.Previous.Facts) != 0 {
			t.Fatalf("expected previousPlan.Facts cleared after moving to frozen, got %d", len(payload.Previous.Facts))
		}
		plan := model.WikiPlan{
			Pages: []model.WikiPageChange{{
				Key: "shared-page", Title: "共享核心专题", PageType: "topic",
				Markdown:   fmt.Sprintf("## 现行生效结论\n\n第 %d 批更新内容。\n\n## 历史变更与已失效口径\n\n无。", b),
				SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}},
			}},
			Facts: []model.WikiFactOperation{{
				Op: "add", Key: fmt.Sprintf("f-b%d", b), Entity: "套餐方案", Attribute: fmt.Sprintf("第%d批口径", b),
				Statement: fmt.Sprintf("第 %d 批确认的新增口径。", b), EffectiveDate: "2026-09-13", PageID: "shared-page",
				SourceRefs: []model.WikiSourceRef{{EvidenceID: evID}},
			}},
			Issues: []model.WikiIssue{},
		}
		out, _ := json.Marshal(plan)
		return string(out), 200
	})

	// 每段恰好 4000 字符（含末尾换行），确保每段第 1 行均有非空原文且拆分至少 2 批 plan。
	longText := "第一段唯一标记内容。" + strings.Repeat("甲", 3989) + "\n" +
		"第二段唯一标记内容。" + strings.Repeat("乙", 3989) + "\n" +
		"第三段唯一标记内容。" + strings.Repeat("丙", 3989) + "\n" +
		"第四段唯一标记内容。" + strings.Repeat("丁", 3989)
	if err := os.WriteFile(doc.Path, []byte(longText), 0600); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.StartWikiJob(kbID, model.WikiJobRequest{DocumentIDs: []string{doc.ID}, RequestKey: "multi-batch-preserve"})
	if err != nil {
		t.Fatal(err)
	}
	job = waitWikiJob(t, s, kbID, job.ID)
	if job.Status != "succeeded" || planBatches.Load() < 2 {
		t.Fatalf("expected multi-batch merge succeeded, got status=%s batches=%d err=%s", job.Status, planBatches.Load(), job.Error)
	}
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		t.Fatal(err)
	}
	// 2 个专题页均保留，且共享页保留了第 1 批与后续批次的全部引文，所有批次事实全部落盘不丢失。
	if len(job.ChangedPageIDs) != 2 {
		t.Fatalf("expected both pages preserved, got %+v", job.ChangedPageIDs)
	}
	if len(kb.Wiki.Facts) != int(planBatches.Load()) {
		t.Fatalf("expected %d facts across all batches, got %d", planBatches.Load(), len(kb.Wiki.Facts))
	}
	for _, d := range kb.Documents {
		if d.Wiki != nil && d.Name == "共享核心专题" {
			if len(d.Wiki.SourceRefs) < 2 {
				t.Fatalf("expected shared page to retain both batch 1 and later sourceRefs, got %+v", d.Wiki.SourceRefs)
			}
		}
	}
}
