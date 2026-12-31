package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ai-localbase/internal/model"

	"github.com/xuri/excelize/v2"
)

func TestTryBuildStructuredDataAnswerCountAndPreview(t *testing.T) {
	service := newStructuredAnswerTestService(t)

	countContent, sources, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-users",
		Messages:   []model.ChatMessage{{Role: "user", Content: "这个文档有几名员工"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected structured count answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(countContent, "**总记录数**：3 条") {
		t.Fatalf("unexpected count answer: %q", countContent)
	}
	if len(sources) != 1 || sources[0]["sourceType"] != "structured-data" {
		t.Fatalf("unexpected structured sources: %#v", sources)
	}

	previewContent, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-users",
		Messages:   []model.ChatMessage{{Role: "user", Content: "展示当前文档的数据表格"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected structured preview answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(previewContent, "|姓名|城市|薪资|年龄|") || !strings.Contains(previewContent, "|张三|上海|24000|45|") {
		t.Fatalf("unexpected preview answer: %q", previewContent)
	}
}

func TestTryBuildStructuredDataAnswerFilter(t *testing.T) {
	service := newStructuredAnswerTestService(t)
	content, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-users",
		Messages:   []model.ChatMessage{{Role: "user", Content: "筛选城市是上海的数据"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected structured filter answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(content, "**总数**：2 条") || !strings.Contains(content, "|王五|上海|7000|25|") {
		t.Fatalf("unexpected filter answer: %q", content)
	}
	if strings.Contains(content, "|李四|北京|18000|30|") {
		t.Fatalf("unexpected non-matching row: %q", content)
	}
}

func TestTryBuildStructuredDataAnswerExtremumAverageAndGroup(t *testing.T) {
	service := newStructuredAnswerTestService(t)
	tests := []struct {
		question string
		want     []string
	}{
		{question: "薪资最高的是谁", want: []string{"**数值**：24000", "|张三|上海|24000|45|"}},
		{question: "薪资最低的是谁", want: []string{"**数值**：7000", "|王五|上海|7000|25|"}},
		{question: "平均薪资是多少", want: []string{"**有效记录数**：3 条", "**平均值**：16333.33"}},
		{question: "按城市统计分布", want: []string{"|上海|2|", "|北京|1|"}},
	}
	for _, test := range tests {
		content, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
			DocumentID: "doc-users",
			Messages:   []model.ChatMessage{{Role: "user", Content: test.question}},
		})
		if err != nil || !ok {
			t.Fatalf("expected structured answer for %q, ok=%v err=%v", test.question, ok, err)
		}
		for _, expected := range test.want {
			if !strings.Contains(content, expected) {
				t.Fatalf("expected %q in answer for %q, got %q", expected, test.question, content)
			}
		}
	}
}

func TestTryBuildStructuredDataAnswerAcrossKnowledgeBaseDocuments(t *testing.T) {
	service := newStructuredAnswerTestService(t)
	dir := filepath.Dir(service.state.KnowledgeBases["kb-1"].Documents[0].Path)
	secondPath := filepath.Join(dir, "more-users.csv")
	if err := os.WriteFile(secondPath, []byte("姓名,城市,薪资,年龄\n赵六,深圳,32000,36\n"), 0o644); err != nil {
		t.Fatalf("write second csv fixture: %v", err)
	}

	kb := service.state.KnowledgeBases["kb-1"]
	kb.Documents = append(kb.Documents, model.Document{
		ID:              "doc-more-users",
		KnowledgeBaseID: "kb-1",
		Name:            "more-users.csv",
		Path:            secondPath,
	})
	service.state.KnowledgeBases["kb-1"] = kb

	content, sources, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-1",
		Messages:        []model.ChatMessage{{Role: "user", Content: "谁的工资最高"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected knowledge base structured answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(content, "**数值**：32000") || !strings.Contains(content, "|赵六|深圳|32000|36|") {
		t.Fatalf("unexpected cross-document answer: %q", content)
	}
	if len(sources) != 2 {
		t.Fatalf("expected two structured sources, got %#v", sources)
	}

	if _, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		Messages: []model.ChatMessage{{Role: "user", Content: "谁的工资最高"}},
	}); err != nil || ok {
		t.Fatalf("expected unscoped multi-document query to fall through, ok=%v err=%v", ok, err)
	}
}

func TestTryBuildStructuredDataAnswerSupportsXLSX(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sales.xlsx")
	workbook := excelize.NewFile()
	sheet := workbook.GetSheetName(0)
	if err := workbook.SetSheetRow(sheet, "A1", &[]any{"产品", "金额"}); err != nil {
		t.Fatalf("write xlsx headers: %v", err)
	}
	if err := workbook.SetSheetRow(sheet, "A2", &[]any{"A", 10}); err != nil {
		t.Fatalf("write xlsx row A: %v", err)
	}
	if err := workbook.SetSheetRow(sheet, "A3", &[]any{"B", 20}); err != nil {
		t.Fatalf("write xlsx row B: %v", err)
	}
	if err := workbook.SaveAs(path); err != nil {
		t.Fatalf("save xlsx fixture: %v", err)
	}
	if err := workbook.Close(); err != nil {
		t.Fatalf("close xlsx fixture: %v", err)
	}

	service := &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-xlsx": {
			ID: "kb-xlsx",
			Documents: []model.Document{{
				ID:              "doc-sales",
				KnowledgeBaseID: "kb-xlsx",
				Name:            "sales.xlsx",
				Path:            path,
			}},
		},
	}}}
	content, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-sales",
		Messages:   []model.ChatMessage{{Role: "user", Content: "平均金额是多少"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected xlsx structured answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(content, "**平均值**：15") {
		t.Fatalf("unexpected xlsx average answer: %q", content)
	}
}

func TestTryBuildStructuredDataAnswerFallsThroughOrReturnsParseError(t *testing.T) {
	service := newStructuredAnswerTestService(t)
	if _, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-users",
		Messages:   []model.ChatMessage{{Role: "user", Content: "请总结这个文件"}},
	}); err != nil || ok {
		t.Fatalf("expected ambiguous question to fall through, ok=%v err=%v", ok, err)
	}

	invalidPath := filepath.Join(t.TempDir(), "invalid.csv")
	if err := os.WriteFile(invalidPath, []byte("姓名,城市\n\"未闭合,上海\n"), 0o644); err != nil {
		t.Fatalf("write invalid csv fixture: %v", err)
	}
	service.state.KnowledgeBases["kb-1"] = model.KnowledgeBase{
		ID: "kb-1",
		Documents: []model.Document{{
			ID:              "doc-invalid",
			KnowledgeBaseID: "kb-1",
			Name:            "invalid.csv",
			Path:            invalidPath,
		}},
	}
	if _, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-invalid",
		Messages:   []model.ChatMessage{{Role: "user", Content: "展示表格数据"}},
	}); err == nil || !ok {
		t.Fatalf("expected structured parse error with handled intent, ok=%v err=%v", ok, err)
	}
}

func TestTryBuildStructuredDataAnswerMultiTableFilterExcludesTablesWithoutColumn(t *testing.T) {
	dir := t.TempDir()
	employeesPath := filepath.Join(dir, "employees.csv")
	productsPath := filepath.Join(dir, "products.csv")
	if err := os.WriteFile(employeesPath, []byte("姓名,部门,薪资\n张三,研发,24000\n李四,市场,18000\n"), 0o644); err != nil {
		t.Fatalf("write employees csv fixture: %v", err)
	}
	if err := os.WriteFile(productsPath, []byte("产品,价格\n产品A,100\n产品B,200\n"), 0o644); err != nil {
		t.Fatalf("write products csv fixture: %v", err)
	}

	service := &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-multi": {
			ID:   "kb-multi",
			Name: "多表知识库",
			Documents: []model.Document{
				{ID: "doc-employees", KnowledgeBaseID: "kb-multi", Name: "employees.csv", Path: employeesPath},
				{ID: "doc-products", KnowledgeBaseID: "kb-multi", Name: "products.csv", Path: productsPath},
			},
		},
	}}}

	content, sources, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-multi",
		Messages:        []model.ChatMessage{{Role: "user", Content: "筛选部门 = 研发的数据"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected structured filter answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(content, "**总数**：1 条") || !strings.Contains(content, "|张三|研发|24000|") {
		t.Fatalf("unexpected filter answer: %q", content)
	}
	for _, unexpected := range []string{"李四", "产品A", "产品B"} {
		if strings.Contains(content, unexpected) {
			t.Fatalf("expected unrelated row %q to be excluded, got %q", unexpected, content)
		}
	}
	if len(sources) != 1 || sources[0]["documentId"] != "doc-employees" {
		t.Fatalf("expected only matched document in sources, got %#v", sources)
	}

	for _, missingColQuery := range []string{"筛选地区 = 华东的数据", "过滤地区为华东的数据"} {
		zeroContent, zeroSources, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
			KnowledgeBaseID: "kb-multi",
			Messages:        []model.ChatMessage{{Role: "user", Content: missingColQuery}},
		})
		if err != nil || !ok {
			t.Fatalf("expected zero-match structured filter answer for %q, ok=%v err=%v", missingColQuery, ok, err)
		}
		if !strings.Contains(zeroContent, "**命中数量**：0 条") {
			t.Fatalf("expected zero matched rows for %q, got %q", missingColQuery, zeroContent)
		}
		for _, leaked := range []string{"张三", "李四", "产品A", "产品B"} {
			if strings.Contains(zeroContent, leaked) {
				t.Fatalf("expected no leaked row %q for %q, got %q", leaked, missingColQuery, zeroContent)
			}
		}
		if len(zeroSources) != 0 {
			t.Fatalf("expected empty sources when zero rows match for %q, got %#v", missingColQuery, zeroSources)
		}
	}
}

func TestTryBuildStructuredDataAnswerMultiSheetXLSXFilterExcludesSheetsWithoutColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "company.xlsx")
	workbook := excelize.NewFile()
	defaultSheet := workbook.GetSheetName(0)
	if err := workbook.SetSheetName(defaultSheet, "员工表"); err != nil {
		t.Fatalf("rename sheet: %v", err)
	}
	if err := workbook.SetSheetRow("员工表", "A1", &[]any{"姓名", "部门", "薪资"}); err != nil {
		t.Fatalf("write 员工表 headers: %v", err)
	}
	if err := workbook.SetSheetRow("员工表", "A2", &[]any{"王五", "研发", 22000}); err != nil {
		t.Fatalf("write 员工表 row 1: %v", err)
	}
	if err := workbook.SetSheetRow("员工表", "A3", &[]any{"赵六", "财务", 15000}); err != nil {
		t.Fatalf("write 员工表 row 2: %v", err)
	}
	if _, err := workbook.NewSheet("预算表"); err != nil {
		t.Fatalf("create 预算表 sheet: %v", err)
	}
	if err := workbook.SetSheetRow("预算表", "A1", &[]any{"项目", "预算"}); err != nil {
		t.Fatalf("write 预算表 headers: %v", err)
	}
	if err := workbook.SetSheetRow("预算表", "A2", &[]any{"服务器", 50000}); err != nil {
		t.Fatalf("write 预算表 row 1: %v", err)
	}
	if err := workbook.SaveAs(path); err != nil {
		t.Fatalf("save xlsx fixture: %v", err)
	}
	if err := workbook.Close(); err != nil {
		t.Fatalf("close xlsx fixture: %v", err)
	}

	service := &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-xlsx": {
			ID: "kb-xlsx",
			Documents: []model.Document{{
				ID:              "doc-company",
				KnowledgeBaseID: "kb-xlsx",
				Name:            "company.xlsx",
				Path:            path,
			}},
		},
	}}}

	content, sources, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		DocumentID: "doc-company",
		Messages:   []model.ChatMessage{{Role: "user", Content: "筛选部门 = 研发的记录"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected xlsx filter answer, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(content, "**总数**：1 条") || !strings.Contains(content, "|王五|研发|22000|") {
		t.Fatalf("unexpected xlsx filter answer: %q", content)
	}
	for _, unexpected := range []string{"赵六", "服务器", "50000"} {
		if strings.Contains(content, unexpected) {
			t.Fatalf("expected sheet without filter column to be excluded (%q), got %q", unexpected, content)
		}
	}
	if len(sources) != 1 || sources[0]["documentId"] != "doc-company" {
		t.Fatalf("expected matched workbook source, got %#v", sources)
	}
}

func TestTryBuildStructuredDataAnswerMixedKnowledgeBaseRouting(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "员工表.csv")
	mdPath := filepath.Join(dir, "security.md")
	if err := os.WriteFile(csvPath, []byte("姓名,部门,薪资\n张三,研发,24000\n李四,市场,18000\n"), 0o644); err != nil {
		t.Fatalf("write csv fixture: %v", err)
	}
	if err := os.WriteFile(mdPath, []byte("# 系统核心安全设计\n用户认证数据流通过网关校验。\n"), 0o644); err != nil {
		t.Fatalf("write md fixture: %v", err)
	}

	service := &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-mixed": {
			ID:   "kb-mixed",
			Name: "混合知识库",
			Documents: []model.Document{
				{ID: "doc-security", KnowledgeBaseID: "kb-mixed", Name: "security.md", Path: mdPath},
				{ID: "doc-employees", KnowledgeBaseID: "kb-mixed", Name: "员工表.csv", Path: csvPath},
			},
		},
	}}}

	proseQuestions := []string{
		"列出系统的核心安全设计",
		"用户认证数据流是怎样的",
		"展示系统的安全架构数据",
		"总共有多少条记录",
	}
	for _, question := range proseQuestions {
		if _, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
			KnowledgeBaseID: "kb-mixed",
			Messages:        []model.ChatMessage{{Role: "user", Content: question}},
		}); err != nil || ok {
			t.Fatalf("expected prose question %q in mixed KB to fall through to RAG, ok=%v err=%v", question, ok, err)
		}
		if _, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
			Messages: []model.ChatMessage{{Role: "user", Content: question}},
		}); err != nil || ok {
			t.Fatalf("expected unscoped prose question %q with mixed KB to fall through to RAG, ok=%v err=%v", question, ok, err)
		}
	}

	countContent, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-mixed",
		Messages:        []model.ChatMessage{{Role: "user", Content: "员工表有多少条记录"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected grounded count query in mixed KB to succeed, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(countContent, "**总记录数**：2 条") {
		t.Fatalf("unexpected grounded count answer: %q", countContent)
	}

	columnPreview, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-mixed",
		Messages:        []model.ChatMessage{{Role: "user", Content: "展示部门和薪资数据"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected column-grounded preview in mixed KB to succeed, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(columnPreview, "|张三|研发|24000|") {
		t.Fatalf("unexpected column-grounded preview: %q", columnPreview)
	}

	pinnedPreview, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-mixed",
		DocumentID:      "doc-employees",
		Messages:        []model.ChatMessage{{Role: "user", Content: "展示前20条数据"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected pinned structured document preview in mixed KB to succeed, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(pinnedPreview, "|张三|研发|24000|") {
		t.Fatalf("unexpected pinned preview answer: %q", pinnedPreview)
	}
}

func TestTryBuildStructuredDataAnswerMixedKnowledgeBaseSheetGrounding(t *testing.T) {
	dir := t.TempDir()
	xlsxPath := filepath.Join(dir, "report.xlsx")
	mdPath := filepath.Join(dir, "guide.md")
	if err := os.WriteFile(mdPath, []byte("# 使用手册\n"), 0o644); err != nil {
		t.Fatalf("write md fixture: %v", err)
	}

	workbook := excelize.NewFile()
	defaultSheet := workbook.GetSheetName(0)
	if err := workbook.SetSheetName(defaultSheet, "研发人员"); err != nil {
		t.Fatalf("rename sheet: %v", err)
	}
	if err := workbook.SetSheetRow("研发人员", "A1", &[]any{"姓名", "薪资"}); err != nil {
		t.Fatalf("write headers: %v", err)
	}
	if err := workbook.SetSheetRow("研发人员", "A2", &[]any{"张三", 24000}); err != nil {
		t.Fatalf("write row: %v", err)
	}
	if err := workbook.SaveAs(xlsxPath); err != nil {
		t.Fatalf("save xlsx fixture: %v", err)
	}
	if err := workbook.Close(); err != nil {
		t.Fatalf("close xlsx fixture: %v", err)
	}

	service := &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-mixed-xlsx": {
			ID: "kb-mixed-xlsx",
			Documents: []model.Document{
				{ID: "doc-guide", KnowledgeBaseID: "kb-mixed-xlsx", Name: "guide.md", Path: mdPath},
				{ID: "doc-report", KnowledgeBaseID: "kb-mixed-xlsx", Name: "report.xlsx", Path: xlsxPath},
			},
		},
	}}}

	content, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-mixed-xlsx",
		Messages:        []model.ChatMessage{{Role: "user", Content: "研发人员有多少条记录"}},
	})
	if err != nil || !ok {
		t.Fatalf("expected sheet-grounded count query to succeed, ok=%v err=%v", ok, err)
	}
	if !strings.Contains(content, "**总记录数**：1 条") {
		t.Fatalf("unexpected sheet-grounded count answer: %q", content)
	}
}

func TestTryBuildStructuredDataAnswerTabularOnlyKBAndMCPDirectCall(t *testing.T) {
	dir := t.TempDir()
	employeesPath := filepath.Join(dir, "employees.csv")
	productsPath := filepath.Join(dir, "products.csv")
	mdPath := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(employeesPath, []byte("姓名,部门,薪资\n张三,研发,24000\n"), 0o644); err != nil {
		t.Fatalf("write employees csv: %v", err)
	}
	if err := os.WriteFile(productsPath, []byte("产品,价格\n产品A,100\n"), 0o644); err != nil {
		t.Fatalf("write products csv: %v", err)
	}
	if err := os.WriteFile(mdPath, []byte("# 备注\n"), 0o644); err != nil {
		t.Fatalf("write md fixture: %v", err)
	}

	appService := &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-tabular": {
			ID: "kb-tabular",
			Documents: []model.Document{
				{ID: "doc-emp", KnowledgeBaseID: "kb-tabular", Name: "employees.csv", Path: employeesPath},
				{ID: "doc-prod", KnowledgeBaseID: "kb-tabular", Name: "products.csv", Path: productsPath},
			},
		},
		"kb-mixed": {
			ID: "kb-mixed",
			Documents: []model.Document{
				{ID: "doc-notes", KnowledgeBaseID: "kb-mixed", Name: "notes.md", Path: mdPath},
				{ID: "doc-emp-mixed", KnowledgeBaseID: "kb-mixed", Name: "employees.csv", Path: employeesPath},
				{ID: "doc-prod-mixed", KnowledgeBaseID: "kb-mixed", Name: "products.csv", Path: productsPath},
			},
		},
	}}}

	countContent, _, ok, err := appService.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
		KnowledgeBaseID: "kb-tabular",
		Messages:        []model.ChatMessage{{Role: "user", Content: "总共有多少条记录"}},
	})
	if err != nil || !ok || !strings.Contains(countContent, "**总记录数**：2 条") {
		t.Fatalf("expected tabular-only KB count to stay deterministic, ok=%v err=%v content=%q", ok, err, countContent)
	}

	mcpService := &MCPService{appService: appService}
	previewResp, err := mcpService.CallStructuredDataQuery(map[string]any{
		"knowledgeBaseId": "kb-mixed",
		"query":           "展示前20条数据",
	})
	if err != nil {
		t.Fatalf("MCP CallStructuredDataQuery preview failed: %v", err)
	}
	if matched, _ := previewResp["matched"].(bool); !matched {
		t.Fatalf("expected MCP CallStructuredDataQuery to stay deterministic in mixed KB, got %#v", previewResp)
	}

	filterResp, err := mcpService.CallStructuredDataQuery(map[string]any{
		"knowledgeBaseId": "kb-mixed",
		"query":           "筛选部门 = 研发的数据",
	})
	if err != nil {
		t.Fatalf("MCP CallStructuredDataQuery filter failed: %v", err)
	}
	if matched, _ := filterResp["matched"].(bool); !matched {
		t.Fatalf("expected MCP filter query to match, got %#v", filterResp)
	}
	filterContent, _ := filterResp["content"].(string)
	if !strings.Contains(filterContent, "|张三|研发|24000|") || strings.Contains(filterContent, "产品A") {
		t.Fatalf("expected MCP filter query to exclude unrelated table rows, got %q", filterContent)
	}
	filterSources, _ := filterResp["sources"].([]map[string]string)
	if len(filterSources) != 1 || filterSources[0]["documentId"] != "doc-emp-mixed" {
		t.Fatalf("expected MCP filter query to cite only matched document, got %#v", filterSources)
	}
}

// TestTryBuildStructuredDataAnswerOrdinaryQuestionsFallThrough 验证普通提问不会被当成筛选条件并误答为零条结果。
func TestTryBuildStructuredDataAnswerOrdinaryQuestionsFallThrough(t *testing.T) {
	service := newStructuredAnswerTestService(t)
	for _, question := range []string{"查询哪些员工是经理", "代码里 status=1 是什么意思", "接口返回 code=500 怎么处理"} {
		_, _, ok, err := service.TryBuildStructuredDataAnswer(model.ChatCompletionRequest{
			DocumentID: "doc-users",
			Messages:   []model.ChatMessage{{Role: "user", Content: question}},
		})
		if err != nil || ok {
			t.Fatalf("expected %q to fall through, ok=%v err=%v", question, ok, err)
		}
	}
}

func newStructuredAnswerTestService(t *testing.T) *AppService {
	t.Helper()
	path := filepath.Join(t.TempDir(), "users.csv")
	content := strings.Join([]string{
		"姓名,城市,薪资,年龄",
		"张三,上海,24000,45",
		"李四,北京,18000,30",
		"王五,上海,7000,25",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write csv fixture: %v", err)
	}

	return &AppService{state: &model.AppState{KnowledgeBases: map[string]model.KnowledgeBase{
		"kb-1": {
			ID:   "kb-1",
			Name: "测试知识库",
			Documents: []model.Document{{
				ID:              "doc-users",
				KnowledgeBaseID: "kb-1",
				Name:            "users.csv",
				Path:            path,
			}},
		},
	}}}
}
