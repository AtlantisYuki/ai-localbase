package service

import (
	"math"
	"testing"

	"ai-localbase/internal/model"
)

func TestAssessCitationSupportRequiresAnswerSpecificEvidence(t *testing.T) {
	sources := []map[string]string{
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-unrelated",
			"documentName":    "部署说明.md",
			"chunkId":         "chunk-unrelated",
			"snippet":         "系统部署参数、缓存策略和服务端口。",
		},
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-related",
			"documentName":    "学校简介.md",
			"chunkId":         "chunk-related",
			"evidenceId":      "ev-related",
			"snippet":         "示例学校成立于 1893 年，现有 12 个校区。",
		},
	}

	report := AssessCitationSupport(
		"示例学校的成立时间是什么？",
		"示例学校成立于 1893 年。",
		sources,
		"kb-1",
		"",
	)
	if report.Status != "supported" || report.Coverage != 1 {
		t.Fatalf("expected fully supported answer, got %+v", report)
	}
	if len(report.SupportedSources) != 1 || report.SupportedSources[0]["documentId"] != "doc-related" {
		t.Fatalf("expected only related evidence source, got %#v", report.SupportedSources)
	}
}

func TestAssessCitationSupportReturnsMinimalClaimEvidence(t *testing.T) {
	sources := []map[string]string{{
		"knowledgeBaseId": "kb-1",
		"documentId":      "doc-school",
		"documentName":    "学校简介.md",
		"chunkId":         "chunk-school",
		"evidenceId":      "ev-school",
		"snippet":         "文档说明：该文件还包含校园交通和招生流程。\n示例学校成立于 1893 年。\n附录介绍其他学校的历史。",
	}}

	report := AssessCitationSupport(
		"示例学校的成立时间是什么？",
		"示例学校成立于 1893 年。",
		sources,
		"kb-1",
		"",
	)
	if report.Status != "supported" || len(report.SupportedSources) != 1 {
		t.Fatalf("expected supported claim with one source, got %+v", report)
	}

	excerpt := report.SupportedSources[0]["citationSnippet"]
	if excerpt != "示例学校成立于 1893 年。" {
		t.Fatalf("expected minimal citation snippet, got %q", excerpt)
	}
	if len(report.Claims) != 1 || len(report.Claims[0].EvidenceSnippets) != 1 || report.Claims[0].EvidenceSnippets[0] != excerpt {
		t.Fatalf("expected claim-level evidence snippet, got %+v", report.Claims)
	}
}

func TestAssessCitationSupportSelectsTableRowsAndCrossSentenceEvidence(t *testing.T) {
	sources := []map[string]string{
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-table",
			"documentName":    "教师信息.csv",
			"chunkId":         "chunk-table",
			"evidenceId":      "ev-table",
			"snippet":         "|姓名|职称|薪资|\n|---|---|---|\n|张三|高级职称|24000|\n|李四|中级职称|18000|",
		},
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-text",
			"documentName":    "学校简介.md",
			"chunkId":         "chunk-text",
			"evidenceId":      "ev-text",
			"snippet":         "学校位于示例城市。\n学校创建于 1893 年。",
		},
	}

	tableReport := AssessCitationSupport(
		"谁的薪资最高？",
		"张三的薪资最高，为 24000。",
		sources,
		"kb-1",
		"doc-table",
	)
	if tableReport.Status != "supported" || len(tableReport.SupportedSources) != 1 {
		t.Fatalf("expected table claim to be supported by one source, got %+v", tableReport)
	}
	if got := tableReport.SupportedSources[0]["citationSnippet"]; got != "|张三|高级职称|24000|" {
		t.Fatalf("expected table row citation, got %q", got)
	}

	textReport := AssessCitationSupport(
		"学校的创建时间和所在城市是什么？",
		"学校创建于 1893 年，位于示例城市。",
		sources,
		"kb-1",
		"doc-text",
	)
	if textReport.Status != "supported" || len(textReport.Claims) != 1 {
		t.Fatalf("expected cross-sentence claim to be supported, got %+v", textReport)
	}
	if got := textReport.SupportedSources[0]["citationSnippet"]; got != "学校位于示例城市。\n学校创建于 1893 年。" {
		t.Fatalf("expected both supporting sentences in source order, got %q", got)
	}
}

func TestAssessCitationSupportDetectsPartialClaimsAndNumericConflicts(t *testing.T) {
	sources := []map[string]string{{
		"knowledgeBaseId": "kb-1",
		"documentId":      "doc-1",
		"documentName":    "学校简介.md",
		"chunkId":         "chunk-1",
		"evidenceId":      "ev-1",
		"snippet":         "示例学校成立于 1893 年。",
	}}

	report := AssessCitationSupport(
		"示例学校的成立时间和校长是谁？",
		"示例学校成立于 1893 年。校长是成员甲。",
		sources,
		"kb-1",
		"",
	)
	if report.Status != "partial" || report.ClaimCount != 2 || report.SupportedClaimCount != 1 {
		t.Fatalf("expected one of two claims to be supported, got %+v", report)
	}

	conflict := AssessCitationSupport(
		"示例学校的成立时间是什么？",
		"示例学校成立于 1994 年。",
		sources,
		"kb-1",
		"",
	)
	if conflict.Status != "unsupported" || len(conflict.SupportedSources) != 0 {
		t.Fatalf("expected conflicting numeric claim to be rejected, got %+v", conflict)
	}
}

func TestAssessCitationSupportMarksAbstentionAndScopesSources(t *testing.T) {
	sources := []map[string]string{{
		"knowledgeBaseId": "kb-other",
		"documentId":      "doc-other",
		"documentName":    "其他文档.md",
		"chunkId":         "chunk-other",
		"snippet":         "负责人是成员甲。",
	}}

	report := AssessCitationSupport("负责人是谁？", "无法确认该问题，暂无可靠证据。", sources, "kb-1", "")
	if report.Status != "abstained" || report.ClaimCount != 0 || len(report.SupportedSources) != 0 {
		t.Fatalf("expected abstention without citations, got %+v", report)
	}

	report = AssessCitationSupport("负责人是谁？", "负责人是成员甲。", sources, "kb-1", "")
	if report.Status != "unsupported" || len(report.SupportedSources) != 0 {
		t.Fatalf("expected out-of-scope source to be rejected, got %+v", report)
	}
}

func TestParseEvidenceScore(t *testing.T) {
	cases := []struct {
		input string
		want  float64
	}{
		{input: "0.8500", want: 0.85},
		{input: "0.7000", want: 0.70},
		{input: "0", want: 0},
		{input: "1", want: 1},
		{input: " 0.425 ", want: 0.425},
		{input: "", want: 0},
		{input: "   ", want: 0},
		{input: "not-a-number", want: 0},
		{input: "NaN", want: 0},
		{input: "+Inf", want: 0},
		{input: "-Inf", want: 0},
		{input: "1e500", want: 0},
		{input: "-0.25", want: 0},
		{input: "1.75", want: 1},
	}
	for _, tc := range cases {
		got := parseEvidenceScore(tc.input)
		if math.IsNaN(got) || math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("parseEvidenceScore(%q) = %v, want %v", tc.input, got, tc.want)
		}
	}
}

func TestAssessCitationSupportSupportsWikiAndFactPrimarySourceRefs(t *testing.T) {
	rag := NewRagService()

	t.Run("wiki primary source only", func(t *testing.T) {
		_, sources := rag.BuildContext([]RetrievedChunk{
			{
				DocumentChunk: DocumentChunk{
					ID:              "wiki-chunk-1",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "wiki-refund",
					DocumentName:    "退款政策页",
					Kind:            "wiki",
					WikiRevision:    2,
					Text:            "本页整理了售后退款的基本流程。",
					SourceRefs: []model.WikiSourceRef{
						{
							DocumentID: "doc-origin-1",
							Checksum:   "chk-origin-1",
							Anchor:     "clause-4",
							Quote:      "退款审核通过后 7 个工作日内原路退回至支付账户。",
						},
					},
				},
				Score: 0.88,
			},
		})

		report := AssessCitationSupport(
			"退款多久原路退回？",
			"退款审核通过后 7 个工作日内原路退回至支付账户。",
			sources,
			"kb-1",
			"",
		)
		if report.Status != "supported" || report.Coverage != 1 {
			t.Fatalf("expected wiki primary-source quote to support claim, got %+v", report)
		}
		if len(report.SupportedSources) != 1 || report.SupportedSources[0]["kind"] != "source" || report.SupportedSources[0]["documentId"] != "doc-origin-1" {
			t.Fatalf("expected primary-source entry in SupportedSources, got %#v", report.SupportedSources)
		}
	})

	t.Run("fact primary source only", func(t *testing.T) {
		_, sources := rag.BuildContext([]RetrievedChunk{
			{
				DocumentChunk: DocumentChunk{
					ID:              "fact-chunk-1",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "fact-port",
					DocumentName:    "网关端口事实",
					Kind:            "fact",
					Text:            "网关配置说明。",
					SourceRefs: []model.WikiSourceRef{
						{
							DocumentID: "doc-ops-1",
							Checksum:   "chk-ops-1",
							Anchor:     "port-table",
							Quote:      "生产环境网关监听端口为 8443。",
						},
					},
				},
				Score: 0.81,
			},
		})

		report := AssessCitationSupport(
			"生产环境网关监听端口是多少？",
			"生产环境网关监听端口为 8443。",
			sources,
			"kb-1",
			"",
		)
		if report.Status != "supported" || report.Coverage != 1 {
			t.Fatalf("expected fact primary-source quote to support claim, got %+v", report)
		}
		if len(report.SupportedSources) != 1 || report.SupportedSources[0]["kind"] != "source" || report.SupportedSources[0]["factId"] != "fact-port" {
			t.Fatalf("expected fact primary-source entry in SupportedSources, got %#v", report.SupportedSources)
		}
	})

	t.Run("parent chunk and primary source coexist without chunkId collision", func(t *testing.T) {
		_, sources := rag.BuildContext([]RetrievedChunk{
			{
				DocumentChunk: DocumentChunk{
					ID:              "wiki-chunk-2",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "wiki-sla",
					DocumentName:    "SLA 规范",
					Kind:            "wiki",
					WikiRevision:    1,
					Text:            "核心网关可用性目标为 99.95%。",
					SourceRefs: []model.WikiSourceRef{
						{
							DocumentID: "doc-sla-origin",
							Checksum:   "chk-sla-1",
							Anchor:     "sec-2",
							Quote:      "故障响应时间不超过 15 分钟。",
						},
					},
				},
				Score: 0.91,
			},
		})

		report := AssessCitationSupport(
			"SLA 可用性目标和故障响应时间是多少？",
			"核心网关可用性目标为 99.95%。故障响应时间不超过 15 分钟。",
			sources,
			"kb-1",
			"",
		)
		if report.Status != "supported" || report.SupportedClaimCount != 2 {
			t.Fatalf("expected both claims supported, got %+v", report)
		}
		if len(report.SupportedSources) != 2 {
			t.Fatalf("expected both parent wiki chunk and primary-source entry in SupportedSources, got %#v", report.SupportedSources)
		}
	})

	t.Run("duplicate SourceRefs across pages deduplicate by deterministic chunkId", func(t *testing.T) {
		sharedRef := model.WikiSourceRef{
			DocumentID: "doc-shared",
			Checksum:   "chk-shared",
			Anchor:     "sec-shared",
			Quote:      "年度审计报告于 2026 年发布。",
		}
		_, sources := rag.BuildContext([]RetrievedChunk{
			{
				DocumentChunk: DocumentChunk{
					ID:              "wiki-a",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "page-a",
					DocumentName:    "页面A",
					Kind:            "wiki",
					WikiRevision:    1,
					Text:            "摘要A",
					SourceRefs:      []model.WikiSourceRef{sharedRef},
				},
				Score: 0.80,
			},
			{
				DocumentChunk: DocumentChunk{
					ID:              "wiki-b",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "page-b",
					DocumentName:    "页面B",
					Kind:            "wiki",
					WikiRevision:    1,
					Text:            "摘要B",
					SourceRefs:      []model.WikiSourceRef{sharedRef},
				},
				Score: 0.85,
			},
		})

		report := AssessCitationSupport(
			"年度审计报告什么时候发布？",
			"年度审计报告于 2026 年发布。",
			sources,
			"kb-1",
			"",
		)
		if report.Status != "supported" || len(report.SupportedSources) != 1 {
			t.Fatalf("expected duplicate SourceRef to deduplicate to 1 SupportedSource, got %+v", report)
		}
	})
}

func TestAssessCitationSupportPrefersHigherLexicalMatchOverRetrievalScore(t *testing.T) {
	sources := []map[string]string{
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-high-score",
			"documentName":    "高召回分片段.md",
			"chunkId":         "chunk-high-score",
			"score":           "0.8500",
			"snippet":         "apollo 2026",
		},
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-high-lexical",
			"documentName":    "高词项匹配片段.md",
			"chunkId":         "chunk-high-lexical",
			"score":           "0.7000",
			"snippet":         "apollo gateway latency 2026",
		},
	}

	report := AssessCitationSupport(
		"apollo release?",
		"apollo gateway latency 2026",
		sources,
		"kb-1",
		"",
	)
	if report.Status != "supported" || len(report.SupportedSources) != 1 {
		t.Fatalf("expected single best source, got %+v", report)
	}
	if got := report.SupportedSources[0]["chunkId"]; got != "chunk-high-lexical" {
		t.Fatalf("expected higher lexical match source chunk-high-lexical to outrank higher retrieval score, got %q", got)
	}

	// Tie-breaker: when matched term counts are identical, higher parsed float score wins.
	tieSources := []map[string]string{
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-low-tie",
			"documentName":    "低分并列.md",
			"chunkId":         "chunk-low-tie",
			"score":           "0.7000",
			"snippet":         "apollo gateway latency 2026",
		},
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-high-tie",
			"documentName":    "高分并列.md",
			"chunkId":         "chunk-high-tie",
			"score":           "0.8500",
			"snippet":         "apollo gateway latency 2026",
		},
	}
	tieReport := AssessCitationSupport(
		"apollo release?",
		"apollo gateway latency 2026",
		tieSources,
		"kb-1",
		"",
	)
	if tieReport.Status != "supported" || len(tieReport.SupportedSources) != 1 {
		t.Fatalf("expected single tie-broken source, got %+v", tieReport)
	}
	if got := tieReport.SupportedSources[0]["chunkId"]; got != "chunk-high-tie" {
		t.Fatalf("expected higher parsed float score chunk-high-tie to win tie-break, got %q", got)
	}
}

func TestAssessCitationSupportKeepsStrictCompletenessCheck(t *testing.T) {
	malformed := []map[string]string{
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-1",
			"chunkId":         "chunk-1",
			"snippet":         "示例学校成立于 1893 年。",
			// missing documentName
		},
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-2",
			"documentName":    "学校简介.md",
			"snippet":         "示例学校成立于 1893 年。",
			// missing chunkId
		},
		{
			"knowledgeBaseId": "kb-1",
			"documentId":      "doc-3",
			"documentName":    "学校简介.md",
			"chunkId":         "chunk-3",
			"quote":           "示例学校成立于 1893 年。",
			// missing snippet
		},
	}

	report := AssessCitationSupport(
		"示例学校的成立时间是什么？",
		"示例学校成立于 1893 年。",
		malformed,
		"kb-1",
		"",
	)
	if report.Status != "unsupported" || len(report.SupportedSources) != 0 {
		t.Fatalf("expected malformed sources to be rejected strictly, got %+v", report)
	}
}

func TestAssessCitationSupportOrderedListsAndLeadingNumericFacts(t *testing.T) {
	sources := []map[string]string{{
		"knowledgeBaseId": "kb-1",
		"documentId":      "doc-release",
		"documentName":    "发布说明.md",
		"chunkId":         "chunk-release",
		"evidenceId":      "ev-release",
		"snippet":         "系统支持离线导入。\n系统支持增量同步。\n系统支持权限隔离。\n2026 年发布新版本，核心可用性目标为 99.95%，圆周率示例值为 3.14。",
	}}

	orderedAnswer := "1. 系统支持离线导入。\n2) 系统支持增量同步。\n3、系统支持权限隔离。"
	report := AssessCitationSupport(
		"系统支持哪些能力？",
		orderedAnswer,
		sources,
		"kb-1",
		"",
	)
	if report.Status != "supported" || report.ClaimCount != 3 || report.SupportedClaimCount != 3 || report.Coverage != 1 {
		t.Fatalf("expected ordered list claims to be fully supported, got %+v", report)
	}
	if len(report.SupportedSources) != 1 || report.SupportedSources[0]["documentId"] != "doc-release" {
		t.Fatalf("expected supporting source to be retained, got %#v", report.SupportedSources)
	}

	// Genuine leading numeric facts must remain intact rather than being stripped as list markers.
	leadingNumericAnswer := "2026 年发布新版本。\n99.95% 是核心可用性目标。\n3.14 是圆周率示例值。"
	leadingReport := AssessCitationSupport(
		"发布说明中的关键数字是什么？",
		leadingNumericAnswer,
		sources,
		"kb-1",
		"",
	)
	if leadingReport.Status != "supported" || leadingReport.ClaimCount != 3 || leadingReport.SupportedClaimCount != 3 {
		t.Fatalf("expected leading numeric facts to remain supported, got %+v", leadingReport)
	}

	// Conflicting leading numeric facts must still be detected as numeric conflicts.
	leadingConflict := AssessCitationSupport(
		"发布说明中的关键数字是什么？",
		"2027 年发布新版本。\n99.90% 是核心可用性目标。\n3.15 是圆周率示例值。",
		sources,
		"kb-1",
		"",
	)
	if leadingConflict.Status != "unsupported" || leadingConflict.SupportedClaimCount != 0 || len(leadingConflict.SupportedSources) != 0 {
		t.Fatalf("expected conflicting leading numeric facts to be rejected, got %+v", leadingConflict)
	}
}

func TestCitationAnchorsTrimsTrailingPunctuationAndPreservesInternal(t *testing.T) {
	got := citationAnchors("1. 2: 3- 4/ 发布于 2026. 完成率 100%: 可用性 99.95%，日期 2026-01-01，时间 12:30.")
	want := []string{"2026", "100%", "99.95%", "2026-01-01", "12:30"}
	if len(got) != len(want) {
		t.Fatalf("citationAnchors() = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("citationAnchors()[%d] = %q, want %q (full=%#v)", i, got[i], want[i], got)
		}
	}

	sources := []map[string]string{{
		"knowledgeBaseId": "kb-1",
		"documentId":      "doc-metrics",
		"documentName":    "指标说明.md",
		"chunkId":         "chunk-metrics",
		"evidenceId":      "ev-metrics",
		"snippet":         "年度报告发布于 2026 年，覆盖率 100%，SLA 目标 99.95%，上线日期 2026-01-01，维护窗口 12:30。",
	}}

	punctuatedReport := AssessCitationSupport(
		"年度报告和指标情况是什么？",
		"年度报告发布于 2026. 覆盖率 100%: SLA 目标 99.95%，上线日期 2026-01-01，维护窗口 12:30.",
		sources,
		"kb-1",
		"",
	)
	if punctuatedReport.Status != "supported" || punctuatedReport.Coverage != 1 || len(punctuatedReport.SupportedSources) != 1 {
		t.Fatalf("expected punctuated numeric anchors to be supported, got %+v", punctuatedReport)
	}

	conflictReport := AssessCitationSupport(
		"年度报告发布年份是什么？",
		"年度报告发布于 2025. 覆盖率 95%:",
		sources,
		"kb-1",
		"",
	)
	if conflictReport.Status != "unsupported" || len(conflictReport.SupportedSources) != 0 {
		t.Fatalf("expected genuine numeric conflict with trailing punctuation to be rejected, got %+v", conflictReport)
	}
}

func TestAssessCitationSupportDirectWikiAndFactScopedPrimarySources(t *testing.T) {
	rag := NewRagService()

	t.Run("direct wiki page query retains kind=source via pageId", func(t *testing.T) {
		_, sources := rag.BuildContext([]RetrievedChunk{
			{
				DocumentChunk: DocumentChunk{
					ID:              "wiki-chunk-scoped",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "wiki-refund",
					DocumentName:    "退款政策页",
					Kind:            "wiki",
					WikiRevision:    3,
					Text:            "本页整理了售后退款的基本流程。",
					SourceRefs: []model.WikiSourceRef{
						{
							DocumentID: "doc-origin-1",
							Checksum:   "chk-origin-1",
							Anchor:     "clause-4",
							Quote:      "退款审核通过后 7 个工作日内原路退回至支付账户。",
						},
					},
				},
				Score: 0.90,
			},
		})

		report := AssessCitationSupport(
			"退款多久原路退回？",
			"退款审核通过后 7 个工作日内原路退回至支付账户。",
			sources,
			"kb-1",
			"wiki-refund",
		)
		if report.Status != "supported" || report.Coverage != 1 {
			t.Fatalf("expected direct wiki page query to be supported via primary source, got %+v", report)
		}
		if len(report.SupportedSources) != 1 || report.SupportedSources[0]["kind"] != "source" || report.SupportedSources[0]["pageId"] != "wiki-refund" {
			t.Fatalf("expected kind=source entry with pageId=wiki-refund, got %#v", report.SupportedSources)
		}

		// Cross-KB source with the same pageId must still be blocked.
		crossKB := AssessCitationSupport(
			"退款多久原路退回？",
			"退款审核通过后 7 个工作日内原路退回至支付账户。",
			sources,
			"kb-other",
			"wiki-refund",
		)
		if crossKB.Status != "unsupported" || len(crossKB.SupportedSources) != 0 {
			t.Fatalf("expected cross-KB primary source to remain blocked, got %+v", crossKB)
		}

		// Unrelated documentID must not match.
		otherDoc := AssessCitationSupport(
			"退款多久原路退回？",
			"退款审核通过后 7 个工作日内原路退回至支付账户。",
			sources,
			"kb-1",
			"wiki-other",
		)
		if otherDoc.Status != "unsupported" || len(otherDoc.SupportedSources) != 0 {
			t.Fatalf("expected unrelated documentID to reject primary source, got %+v", otherDoc)
		}
	})

	t.Run("direct fact query retains kind=source via factId", func(t *testing.T) {
		_, sources := rag.BuildContext([]RetrievedChunk{
			{
				DocumentChunk: DocumentChunk{
					ID:              "fact-chunk-scoped",
					KnowledgeBaseID: "kb-1",
					DocumentID:      "fact-port",
					DocumentName:    "网关端口事实",
					Kind:            "fact",
					Text:            "网关配置说明。",
					SourceRefs: []model.WikiSourceRef{
						{
							DocumentID: "doc-ops-1",
							Checksum:   "chk-ops-1",
							Anchor:     "port-table",
							Quote:      "生产环境网关监听端口为 8443。",
						},
					},
				},
				Score: 0.85,
			},
		})

		report := AssessCitationSupport(
			"生产环境网关监听端口是多少？",
			"生产环境网关监听端口为 8443。",
			sources,
			"kb-1",
			"fact-port",
		)
		if report.Status != "supported" || report.Coverage != 1 {
			t.Fatalf("expected direct fact query to be supported via primary source, got %+v", report)
		}
		if len(report.SupportedSources) != 1 || report.SupportedSources[0]["kind"] != "source" || report.SupportedSources[0]["factId"] != "fact-port" {
			t.Fatalf("expected kind=source entry with factId=fact-port, got %#v", report.SupportedSources)
		}
	})
}

func TestAssessCitationSupportKeepsLeadingEnumeratedNumbers(t *testing.T) {
	sources := []map[string]string{{
		"knowledgeBaseId": "kb-1",
		"documentId":      "doc-gateway",
		"documentName":    "网关部署.md",
		"chunkId":         "chunk-gateway",
		"evidenceId":      "ev-gateway",
		"snippet":         "10、20 号机房部署了网关服务。\n2026 年网关服务完成升级。",
	}}
	for _, tc := range []struct {
		answer string
		want   string
	}{
		{"10、20 号机房部署了网关服务。", "supported"},
		{"30、20 号机房部署了网关服务。", "unsupported"},
		{"- 30、 20 号机房部署了网关服务。", "unsupported"},
		{"1. 30、20 号机房部署了网关服务。", "unsupported"},
		{"1、10、20 号机房部署了网关服务。", "supported"},
		{"1、2026 年网关服务完成升级。", "supported"},
		{"12、网关服务完成升级。", "supported"},
	} {
		report := AssessCitationSupport("哪些机房部署网关服务？", tc.answer, sources, "kb-1", "")
		if report.Status != tc.want {
			t.Errorf("answer %q: status = %q, want %q (%+v)", tc.answer, report.Status, tc.want, report)
		}
	}
}
