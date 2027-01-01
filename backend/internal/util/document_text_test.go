package util

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/simplifiedchinese"
	xunicode "golang.org/x/text/encoding/unicode"
)

func TestSemanticChunkBasic(t *testing.T) {
	text := "第一段第一句。第一段第二句。\n\n第二段第一句。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 20
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0

	chunks := SemanticChunk(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple chunks, got %d", len(chunks))
	}
	if chunks[0] != "第一段第一句。第一段第二句。" {
		t.Fatalf("unexpected first chunk: %q", chunks[0])
	}
	if chunks[len(chunks)-1] != "第二段第一句。" {
		t.Fatalf("unexpected last chunk: %q", chunks[len(chunks)-1])
	}
}

func TestSemanticChunkOverlap(t *testing.T) {
	text := "句子一。句子二。句子三。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 6
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 2

	chunks := SemanticChunk(text, cfg)
	if len(chunks) != 3 {
		t.Fatalf("expected 3 sentence-aligned chunks, got %d: %#v", len(chunks), chunks)
	}
	if chunks[0] != "句子一。" {
		t.Fatalf("expected clean first sentence chunk without mid-word split, got %q", chunks[0])
	}
	prevTail := []rune(strings.TrimSpace(chunks[0]))
	if len(prevTail) < cfg.OverlapSize {
		t.Fatalf("expected chunk length >= overlap")
	}
	prefix := string(prevTail[len(prevTail)-cfg.OverlapSize:])
	if !strings.HasPrefix(chunks[1], prefix) {
		t.Fatalf("expected overlap prefix %q, got %q", prefix, chunks[1])
	}
	if chunks[1] != "一。 句子二。" {
		t.Fatalf("unexpected second chunk: %q", chunks[1])
	}
	if chunks[2] != "二。 句子三。" {
		t.Fatalf("unexpected third chunk: %q", chunks[2])
	}
}

func TestSemanticChunkLongSentence(t *testing.T) {
	text := strings.Repeat("很长", 40) + "。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 10
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0

	chunks := SemanticChunk(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected forced split, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		if len([]rune(chunk)) > cfg.MaxChunkSize {
			t.Fatalf("chunk %d too long: %d", i, len([]rune(chunk)))
		}
	}
}

func TestSemanticChunkMinSize(t *testing.T) {
	text := "短句。\n\n这是一个足够长的句子，用于验证最小长度过滤。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 50
	cfg.MinChunkSize = 10
	cfg.OverlapSize = 0

	chunks := SemanticChunk(text, cfg)
	if len(chunks) != 1 {
		t.Fatalf("expected short chunk to merge into neighbor, got %d: %#v", len(chunks), chunks)
	}
	if !strings.Contains(chunks[0], "短句。") {
		t.Fatalf("expected short chunk text to be preserved, got %q", chunks[0])
	}
	if !strings.Contains(chunks[0], "这是一个足够长的句子") {
		t.Fatalf("unexpected chunk: %q", chunks[0])
	}
}

func TestExtractDocumentTextFromCSV(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "customers.csv")
	content := "姓名,部门,城市\n张三,销售部,上海\n李四,技术部,杭州\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write csv: %v", err)
	}

	text, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract csv: %v", err)
	}
	if !strings.Contains(text, "文件：customers.csv。字段：姓名、部门、城市。数据行数：2。") {
		t.Fatalf("expected csv summary, got %q", text)
	}
	if !strings.Contains(text, "第2行：姓名：张三。部门：销售部。城市：上海。") {
		t.Fatalf("expected first csv row, got %q", text)
	}
}

func TestExtractDocumentTextFromXLSX(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "finance.xlsx")
	workbook := excelize.NewFile()
	defer func() { _ = workbook.Close() }()
	workbook.SetSheetName("Sheet1", "付款记录")
	if err := workbook.SetSheetRow("付款记录", "A1", &[]string{"供应商", "金额", "状态"}); err != nil {
		t.Fatalf("set xlsx header: %v", err)
	}
	if err := workbook.SetSheetRow("付款记录", "A2", &[]string{"A公司", "120000", "已完成"}); err != nil {
		t.Fatalf("set xlsx row: %v", err)
	}
	if err := workbook.SaveAs(path); err != nil {
		t.Fatalf("save xlsx: %v", err)
	}

	text, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract xlsx: %v", err)
	}
	if !strings.Contains(text, "文件：finance.xlsx。工作表：付款记录。字段：供应商、金额、状态。数据行数：1。") {
		t.Fatalf("expected xlsx summary, got %q", text)
	}
	if !strings.Contains(text, "第2行：工作表：付款记录；供应商：A公司。金额：120000。状态：已完成。") {
		t.Fatalf("expected xlsx row, got %q", text)
	}
}

// TestSemanticChunkWithSectionsTracksHeadingPath 验证分块记录起始处的标题路径：
// 以标题开头的分块取到该标题，从正文中间开始的分块沿用所在章节，代码块里的 # 不算标题。
func TestSemanticChunkWithSectionsTracksHeadingPath(t *testing.T) {
	text := strings.Join([]string{
		"# 对外员工查询接口",
		"背景说明第一句话写在这里。背景说明第二句话写在这里。",
		"## 1. 鉴权 ##",
		"调用方使用签名访问接口。签名包含时间戳。",
		"```bash",
		"# 这是代码注释，不是标题",
		"curl -X POST /api/query",
		"```",
		"### 1.1 防重放",
		"随机串在有效期内只能使用一次。",
		"## 2. 数据来源",
		"岗位来自标准岗位表。部门来自组织节点表。",
	}, "\n")
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 30
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0

	want := []struct{ text, section string }{
		{"# 对外员工查询接口\n背景说明第一句话写在这里。", "对外员工查询接口"},
		{"背景说明第二句话写在这里。\n## 1. 鉴权 ##", "对外员工查询接口"},
		{"调用方使用签名访问接口。 签名包含时间戳。\n```bash", "对外员工查询接口 > 1. 鉴权"},
		{"# 这是代码注释，不是标题", "对外员工查询接口 > 1. 鉴权"},
		{"curl -X POST /api/query\n```", "对外员工查询接口 > 1. 鉴权"},
		{"### 1.1 防重放\n随机串在有效期内只能使用一次。", "对外员工查询接口 > 1. 鉴权 > 1.1 防重放"},
		{"## 2. 数据来源\n岗位来自标准岗位表。", "对外员工查询接口 > 2. 数据来源"},
		{"部门来自组织节点表。", "对外员工查询接口 > 2. 数据来源"},
	}
	got := SemanticChunkWithSections(text, cfg)
	if len(got) != len(want) {
		t.Fatalf("expected %d chunks, got %d: %#v", len(want), len(got), got)
	}
	for index, chunk := range got {
		if chunk.Text != want[index].text || strings.Join(chunk.Headings, " > ") != want[index].section {
			t.Fatalf("chunk %d: got %q in %q, want %q in %q", index, chunk.Text, strings.Join(chunk.Headings, " > "), want[index].text, want[index].section)
		}
	}

	// 开启重叠后正文前缀会带上一块的结尾，但章节仍按分块自身的起点计算，且正文与 SemanticChunk 完全一致。
	cfg.OverlapSize = 6
	overlapped := SemanticChunkWithSections(text, cfg)
	plain := SemanticChunk(text, cfg)
	if len(overlapped) != len(want) || len(plain) != len(want) {
		t.Fatalf("overlap changed chunk count: sectioned=%d plain=%d", len(overlapped), len(plain))
	}
	for index, chunk := range overlapped {
		if chunk.Text != plain[index] {
			t.Fatalf("chunk %d text differs from SemanticChunk: %q vs %q", index, chunk.Text, plain[index])
		}
		if !strings.HasSuffix(chunk.Text, want[index].text) || strings.Join(chunk.Headings, " > ") != want[index].section {
			t.Fatalf("chunk %d with overlap: got %q in %q", index, chunk.Text, strings.Join(chunk.Headings, " > "))
		}
	}
	if overlapped[1].Text != "话写在这里。 "+want[1].text {
		t.Fatalf("expected overlap prefix on second chunk, got %q", overlapped[1].Text)
	}
}

// TestSemanticChunkWithSectionsHeadingEdgeCases 验证跳级标题、同级替换、非标题井号和无标题文本。
func TestSemanticChunkWithSectionsHeadingEdgeCases(t *testing.T) {
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 30
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0
	for _, test := range []struct {
		name, text, marker, section string
	}{
		{"skipped level", "# 总览\n### 细节\n这里描述实现细节的内容文字。", "这里描述", "总览 > 细节"},
		{"sibling replaces deeper", "# 甲\n## 甲一\n甲一的正文内容在这里结束。\n# 乙\n乙的正文内容从这里开始写。", "乙的正文", "乙"},
		{"hash without space", "#标签不是标题\n正文内容写在这里一共多少字。", "正文内容", ""},
		{"trailing hash kept", "# C#\n介绍这门语言的基本语法规则。", "介绍这门", "C#"},
		{"seven hashes", "####### 不是标题\n正文内容写在这里一共多少字。", "正文内容", ""},
		{"plain text", "没有任何标题的第一句话。没有任何标题的第二句话。没有任何标题的第三句话。", "第三句话", ""},
		{"tilde fence hides comment", "# 指南\n~~~\n# 代码注释不算标题\n~~~\n## 部署\n部署章节的正文内容写在这里。", "部署章节的正文", "指南 > 部署"},
		{"longer fence wraps shorter one", "# 指南\n````markdown\n```bash\n## 示例里的标题\n```\n````\n## 真实章节\n真实章节的正文内容写在这里。", "真实章节的正文", "指南 > 真实章节"},
		{"heading inside nested fence ignored", "# 指南\n````markdown\n```bash\n## 示例里的标题\n```\n````\n## 真实章节\n真实章节的正文内容写在这里。", "示例里的标题", "指南"},
		{"inline code line is not a fence", "# 指南\n```这是行内代码```\n## 配置\n配置章节的正文内容写在这里。", "配置章节的正文", "指南 > 配置"},
		// 分块以连续几行标题开头时，章节应推进到最内层标题；整段较短和需要切分两种路径都要覆盖。
		{"leading headings in short paragraph", "# 手册\n## 安装\n### 前置条件\n需要先装好依赖。", "需要先装好依赖", "手册 > 安装 > 前置条件"},
		{"leading headings in long paragraph", "# 手册\n## 安装\n先装依赖。然后再准备好全部的运行环境配置。最后检查各项组件的版本是否匹配。", "## 安装", "手册 > 安装"},
		{"later heading does not move chunk start", "# 手册\n正文从这里开始往下写。\n## 安装\n安装章节的内容。", "正文从这里开始", "手册"},
	} {
		t.Run(test.name, func(t *testing.T) {
			located := false
			for _, chunk := range SemanticChunkWithSections(test.text, cfg) {
				if !strings.Contains(chunk.Text, test.marker) {
					continue
				}
				located = true
				if got := strings.Join(chunk.Headings, " > "); got != test.section {
					t.Fatalf("expected section %q, got %q for %q", test.section, got, chunk.Text)
				}
			}
			if !located {
				t.Fatalf("marker %q not found", test.marker)
			}
		})
	}
	if chunks := SemanticChunkWithSections("  \n ", cfg); chunks != nil {
		t.Fatalf("expected nil for blank text, got %#v", chunks)
	}
	long := "# " + strings.Repeat("长", 200) + "\n正文内容写在这里一共多少字。"
	for _, chunk := range SemanticChunkWithSections(long, cfg) {
		for _, heading := range chunk.Headings {
			if len([]rune(heading)) > maxHeadingRunes {
				t.Fatalf("heading not truncated: %d runes", len([]rune(heading)))
			}
		}
	}
}

func TestReadAllBoundedAndCommandTimeout(t *testing.T) {
	okBytes, err := readAllBounded(strings.NewReader("hello"), 5)
	if err != nil || string(okBytes) != "hello" {
		t.Fatalf("expected exact-limit read to succeed, got %q err=%v", string(okBytes), err)
	}
	if _, err := readAllBounded(strings.NewReader("hello!"), 5); !errors.Is(err, ErrPDFExtractLimitExceeded) {
		t.Fatalf("expected ErrPDFExtractLimitExceeded, got %v", err)
	}

	shPath, lookErr := exec.LookPath("sh")
	if lookErr != nil {
		return
	}
	if _, err := runCommandBounded(context.Background(), 50*time.Millisecond, 1024, shPath, "-c", "sleep 2"); !errors.Is(err, ErrPDFExtractTimeout) {
		t.Fatalf("expected ErrPDFExtractTimeout, got %v", err)
	}
	if _, err := runCommandBounded(context.Background(), 2*time.Second, 8, shPath, "-c", "printf '0123456789'"); !errors.Is(err, ErrPDFExtractLimitExceeded) {
		t.Fatalf("expected ErrPDFExtractLimitExceeded from bounded command, got %v", err)
	}
}

func TestNormalizeChunkTextPreservesParagraphBoundaries(t *testing.T) {
	input := "\n\n  第一段第一行  \r\n第一段第二行\r\n\r\n\r\n   \n第二段内容\n\n\n第三段内容  \n\n"
	cleaned := normalizeChunkText(input)
	want := "第一段第一行\n第一段第二行\n\n第二段内容\n\n第三段内容"
	if cleaned != want {
		t.Fatalf("unexpected normalized text:\ngot:  %q\nwant: %q", cleaned, want)
	}

	paragraphs := splitParagraphs(cleaned)
	if len(paragraphs) != 3 {
		t.Fatalf("expected 3 paragraphs, got %d: %#v", len(paragraphs), paragraphs)
	}
	if paragraphs[0] != "第一段第一行\n第一段第二行" || paragraphs[1] != "第二段内容" || paragraphs[2] != "第三段内容" {
		t.Fatalf("unexpected paragraphs: %#v", paragraphs)
	}
}

func TestSplitSentencesCJKAndASCIIRules(t *testing.T) {
	cjk := "第一句没有空格。第二句感叹！第三句反问？他说：“引号应保留。”（参见“附录。”）还有吗？！继续。"
	gotCJK := splitSentences(cjk, true)
	wantCJK := []string{
		"第一句没有空格。",
		"第二句感叹！",
		"第三句反问？",
		"他说：“引号应保留。”",
		"（参见“附录。”）",
		"还有吗？！",
		"继续。",
	}
	if len(gotCJK) != len(wantCJK) {
		t.Fatalf("expected %d CJK sentences, got %d: %#v", len(wantCJK), len(gotCJK), gotCJK)
	}
	for i := range wantCJK {
		if gotCJK[i] != wantCJK[i] {
			t.Fatalf("CJK sentence %d: got %q, want %q", i, gotCJK[i], wantCJK[i])
		}
	}

	ascii := `Version v1.2.3 uses pi=3.14 on example.com. He said "Hello." (Really?) Next!`
	gotASCII := splitSentences(ascii, true)
	wantASCII := []string{
		"Version v1.2.3 uses pi=3.14 on example.com.",
		`He said "Hello."`,
		"(Really?)",
		"Next!",
	}
	if len(gotASCII) != len(wantASCII) {
		t.Fatalf("expected %d ASCII sentences, got %d: %#v", len(wantASCII), len(gotASCII), gotASCII)
	}
	for i := range wantASCII {
		if gotASCII[i] != wantASCII[i] {
			t.Fatalf("ASCII sentence %d: got %q, want %q", i, gotASCII[i], wantASCII[i])
		}
	}
}

func TestSemanticChunkChineseProseSplitsAtSentences(t *testing.T) {
	text := "向量检索依赖高质量的分块。如果中文句子不能按句号切分！那么就会被强行按固定窗口截断？这会破坏语义完整性。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 20
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0

	chunks := SemanticChunk(text, cfg)
	want := []string{
		"向量检索依赖高质量的分块。",
		"如果中文句子不能按句号切分！",
		"那么就会被强行按固定窗口截断？",
		"这会破坏语义完整性。",
	}
	if len(chunks) != len(want) {
		t.Fatalf("expected %d chunks, got %d: %#v", len(want), len(chunks), chunks)
	}
	for i := range want {
		if chunks[i] != want[i] {
			t.Fatalf("chunk %d: got %q, want %q", i, chunks[i], want[i])
		}
	}
}

func TestSemanticChunkPreservesNewlinesAcrossLines(t *testing.T) {
	text := "第一行内容。\n第二行第一句。第二行第二句。\n第三行内容非常长用来触发段落内切分逻辑。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 24
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0
	cfg.PreserveNewline = true

	chunks := SemanticChunk(text, cfg)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks, got %d: %#v", len(chunks), chunks)
	}
	wantFirst := "第一行内容。\n第二行第一句。 第二行第二句。"
	if chunks[0] != wantFirst {
		t.Fatalf("expected newline between lines and space within line:\ngot:  %q\nwant: %q", chunks[0], wantFirst)
	}
	if chunks[1] != "第三行内容非常长用来触发段落内切分逻辑。" {
		t.Fatalf("unexpected second chunk: %q", chunks[1])
	}
}

func TestSemanticChunkRetainsAndMergesShortHeadings(t *testing.T) {
	text := strings.Join([]string{
		"# 第一章",
		"",
		"第一章的正文内容足够长，用于验证短标题会被合并到对应正文。",
		"",
		"# 第二章",
		"",
		"第二章的正文内容也足够长，用于验证跨章节时短标题向前合并。",
	}, "\n")
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 60
	cfg.MinChunkSize = 15
	cfg.OverlapSize = 0

	chunks := SemanticChunkWithSections(text, cfg)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 merged chunks, got %d: %#v", len(chunks), chunks)
	}
	if !strings.Contains(chunks[0].Text, "# 第一章") || !strings.Contains(chunks[0].Text, "第一章的正文内容") {
		t.Fatalf("unexpected first chunk: %q", chunks[0].Text)
	}
	if got := strings.Join(chunks[0].Headings, " > "); got != "第一章" {
		t.Fatalf("unexpected first section: %q", got)
	}
	if !strings.Contains(chunks[1].Text, "# 第二章") || !strings.Contains(chunks[1].Text, "第二章的正文内容") {
		t.Fatalf("unexpected second chunk: %q", chunks[1].Text)
	}
	if got := strings.Join(chunks[1].Headings, " > "); got != "第二章" {
		t.Fatalf("unexpected second section: %q", got)
	}

	// 当相邻分块都已经接近 MaxChunkSize 无法合并时，短分块应原样保留而不是被静默丢弃。
	unmergeable := strings.Repeat("甲", 18) + "\n\n## 短标题\n\n" + strings.Repeat("乙", 18)
	tightCfg := DefaultSemanticChunkConfig()
	tightCfg.MaxChunkSize = 20
	tightCfg.MinChunkSize = 10
	tightCfg.OverlapSize = 0

	tightChunks := SemanticChunkWithSections(unmergeable, tightCfg)
	if len(tightChunks) != 3 {
		t.Fatalf("expected short chunk to be retained standalone, got %d: %#v", len(tightChunks), tightChunks)
	}
	if tightChunks[1].Text != "## 短标题" || strings.Join(tightChunks[1].Headings, " > ") != "短标题" {
		t.Fatalf("unexpected retained short chunk: %#v", tightChunks[1])
	}
	for i, chunk := range tightChunks {
		if len([]rune(chunk.Text)) > tightCfg.MaxChunkSize {
			t.Fatalf("chunk %d exceeded MaxChunkSize: %d > %d", i, len([]rune(chunk.Text)), tightCfg.MaxChunkSize)
		}
	}
}

// TestSemanticChunkKeepsShortSectionsSeparate 验证短章节不会与相邻章节合并，每段正文都保留自己的标题路径。
func TestSemanticChunkKeepsShortSectionsSeparate(t *testing.T) {
	long := strings.Repeat("正文", 30)
	text := "# 手册\n\n" + long + "\n\n## 负责人\n\n张三。\n\n电话一二三。\n\n## 流程\n\n" + long + "\n\n补充一句。\n\n## 附录"
	cfg := DefaultSemanticChunkConfig()
	cfg.OverlapSize = 0

	want := []SectionedChunk{
		{Text: "# 手册\n\n" + long, Headings: []string{"手册"}},
		{Text: "## 负责人\n\n张三。\n\n电话一二三。", Headings: []string{"手册", "负责人"}},
		{Text: "## 流程\n\n" + long + "\n\n补充一句。", Headings: []string{"手册", "流程"}},
		{Text: "## 附录", Headings: []string{"手册", "附录"}},
	}
	if got := SemanticChunkWithSections(text, cfg); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected chunks:\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestFixedWindowChunkCompatibility(t *testing.T) {
	text := "第一段内容。\n\n第二段内容。"
	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 8
	cfg.OverlapSize = 2

	chunks := FixedWindowChunk(text, cfg)
	if len(chunks) < 2 {
		t.Fatalf("expected multiple fixed-window chunks, got %d", len(chunks))
	}
	for i, chunk := range chunks {
		if len([]rune(chunk)) > cfg.MaxChunkSize {
			t.Fatalf("fixed chunk %d exceeded MaxChunkSize: %d", i, len([]rune(chunk)))
		}
	}
}

func TestExtractDocumentTextMarkdownRetainsManyCodeFences(t *testing.T) {
	var builder strings.Builder
	builder.WriteString("# 技术指南\n\n")
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&builder, "## 示例 %d\n\n```go\nfmt.Println(%d)\n```\n\n", i, i)
	}
	builder.WriteString("## 总结章节\n\n这是第十二个代码块之后的正文内容，用于验证后续章节标题能够被正确识别。\n")

	path := filepath.Join(t.TempDir(), "guide.md")
	if err := os.WriteFile(path, []byte(builder.String()), 0o644); err != nil {
		t.Fatalf("write markdown fixture: %v", err)
	}

	text, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract markdown: %v", err)
	}

	closingFenceCount := 0
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "```" {
			closingFenceCount++
		}
	}
	if closingFenceCount != 12 {
		t.Fatalf("expected 12 closing code fences, got %d", closingFenceCount)
	}

	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 30
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0

	chunks := SemanticChunkWithSections(text, cfg)
	foundSummary := false
	for _, chunk := range chunks {
		if strings.Contains(chunk.Text, "这是第十二个代码块之后的正文内容") {
			foundSummary = true
			if got := strings.Join(chunk.Headings, " > "); got != "技术指南 > 总结章节" {
				t.Fatalf("expected heading path %q, got %q", "技术指南 > 总结章节", got)
			}
		}
	}
	if !foundSummary {
		t.Fatalf("expected chunk after 12th code block to be present")
	}
}

func TestExtractDocumentTextMarkdownStripsOnlyLeadingUTF8BOM(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bom.md")
	content := "\uFEFF# Title\n\nBody with mid-file \uFEFF marker.\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write bom markdown: %v", err)
	}

	text, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract bom markdown: %v", err)
	}
	if strings.HasPrefix(text, "\uFEFF") {
		t.Fatalf("expected leading UTF-8 BOM to be stripped, got %q", text)
	}
	if !strings.Contains(text, "mid-file \uFEFF marker.") {
		t.Fatalf("expected mid-document U+FEFF to be preserved, got %q", text)
	}

	tracker := &headingTracker{}
	firstLine := strings.Split(text, "\n")[0]
	if !tracker.observe(firstLine) {
		t.Fatalf("expected first line %q to be detected as heading", firstLine)
	}
	if got := strings.Join(tracker.path(), " > "); got != "Title" {
		t.Fatalf("expected heading path %q, got %q", "Title", got)
	}

	cfg := DefaultSemanticChunkConfig()
	cfg.MaxChunkSize = 80
	cfg.MinChunkSize = 1
	cfg.OverlapSize = 0
	chunks := SemanticChunkWithSections(text, cfg)
	if len(chunks) == 0 || strings.Join(chunks[0].Headings, " > ") != "Title" {
		t.Fatalf("expected Title level-1 heading in chunks, got %#v", chunks)
	}
}

func TestExtractDocumentTextCSVHandlesBOMAndRaggedRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ragged.csv")
	content := "\uFEFF\"姓名\",部门\n张三\n李四,研发部,高级工程师,北京\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write ragged csv: %v", err)
	}

	text, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract ragged csv: %v", err)
	}
	if strings.Contains(text, "\uFEFF") {
		t.Fatalf("expected no BOM in extracted csv text, got %q", text)
	}
	if !strings.Contains(text, "文件：ragged.csv。字段：姓名、部门、列3、列4。数据行数：2。") {
		t.Fatalf("expected extended headers in csv summary, got %q", text)
	}
	if !strings.Contains(text, "第2行：姓名：张三。") {
		t.Fatalf("expected shorter row to be extracted, got %q", text)
	}
	if !strings.Contains(text, "第3行：姓名：李四。部门：研发部。列3：高级工程师。列4：北京。") {
		t.Fatalf("expected wider row trailing cells to be retained, got %q", text)
	}

	directLine := buildTableRowLine([]string{"姓名"}, []string{"王五", "产品部"})
	if directLine != "姓名：王五。列2：产品部。" {
		t.Fatalf("expected buildTableRowLine to retain extra cells with synthetic header, got %q", directLine)
	}
}

func TestFilterPDFWatermarkLinesAndPDFExtraction(t *testing.T) {
	var rawLines []string
	for i := 1; i <= 12; i++ {
		rawLines = append(rawLines, "CONFIDENTIAL WATERMARK")
		rawLines = append(rawLines, fmt.Sprintf("Page %d unique body line.", i))
	}
	filtered := filterPDFWatermarkLines(normalizeExtractedText(strings.Join(rawLines, "\n")))
	if strings.Contains(filtered, "CONFIDENTIAL WATERMARK") {
		t.Fatalf("expected watermark lines to be filtered, got %q", filtered)
	}
	if !strings.Contains(filtered, "Page 1 unique body line.") || !strings.Contains(filtered, "Page 12 unique body line.") {
		t.Fatalf("expected body lines to be preserved, got %q", filtered)
	}

	// 验证真实 .pdf 文件提取路径同样会过滤高频水印行。
	pdfPath := filepath.Join(t.TempDir(), "watermarked.pdf")
	if err := os.WriteFile(pdfPath, buildMinimalTestPDF(rawLines), 0o644); err != nil {
		t.Fatalf("write test pdf: %v", err)
	}

	extracted, err := ExtractDocumentText(pdfPath)
	if err != nil {
		t.Fatalf("extract test pdf: %v", err)
	}
	if strings.Contains(extracted, "CONFIDENTIAL WATERMARK") {
		t.Fatalf("expected pdf extraction to filter watermark lines, got %q", extracted)
	}
	if !strings.Contains(extracted, "Page 1 unique body line.") || !strings.Contains(extracted, "Page 12 unique body line.") {
		t.Fatalf("expected pdf extraction to preserve body lines, got %q", extracted)
	}
}

func buildMinimalTestPDF(lines []string) []byte {
	var stream bytes.Buffer
	stream.WriteString("BT\n/F1 12 Tf\n72 720 Td\n14 TL\n")
	for i, line := range lines {
		escaped := strings.NewReplacer(`\`, `\\`, `(`, `\(`, `)`, `\)`).Replace(line)
		if i == 0 {
			fmt.Fprintf(&stream, "(%s) Tj\n", escaped)
		} else {
			fmt.Fprintf(&stream, "T* (%s) Tj\n", escaped)
		}
	}
	stream.WriteString("ET\n")

	objects := []string{
		"1 0 obj\n<< /Type /Catalog /Pages 2 0 R >>\nendobj\n",
		"2 0 obj\n<< /Type /Pages /Kids [3 0 R] /Count 1 >>\nendobj\n",
		"3 0 obj\n<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R >> >> /Contents 5 0 R >>\nendobj\n",
		"4 0 obj\n<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>\nendobj\n",
		fmt.Sprintf("5 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", stream.Len(), stream.String()),
	}

	var pdfBuf bytes.Buffer
	pdfBuf.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objects)+1)
	for i, obj := range objects {
		offsets[i+1] = pdfBuf.Len()
		pdfBuf.WriteString(obj)
	}
	xrefOffset := pdfBuf.Len()
	fmt.Fprintf(&pdfBuf, "xref\n0 %d\n", len(objects)+1)
	pdfBuf.WriteString("0000000000 65535 f \n")
	for i := 1; i <= len(objects); i++ {
		fmt.Fprintf(&pdfBuf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&pdfBuf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return pdfBuf.Bytes()
}

func TestTextEditableDocumentPathAndInMemoryExtraction(t *testing.T) {
	allowed := []string{"notes.txt", "README.MD", "/tmp/data/customers.csv", "  /tmp/report.Csv  "}
	for _, p := range allowed {
		if !IsTextEditableDocumentPath(p) {
			t.Fatalf("expected %q to be text-editable", p)
		}
		if err := ValidateTextEditableDocumentPath(p); err != nil {
			t.Fatalf("expected %q to pass validation, got %v", p, err)
		}
	}

	rejected := []string{"report.pdf", "REPORT.PDF", "sheet.xlsx", "/tmp/book.XLSX", "archive.zip", "no_extension", ""}
	for _, p := range rejected {
		if IsTextEditableDocumentPath(p) {
			t.Fatalf("expected %q to be rejected as non-text-editable", p)
		}
		if err := ValidateTextEditableDocumentPath(p); err == nil {
			t.Fatalf("expected validation error for %q", p)
		}
	}

	txtExtracted, err := ExtractTextEditableDocumentContent("/tmp/note.txt", "\uFEFF第一行\r\n\r\n\r\n第二行")
	if err != nil {
		t.Fatalf("extract txt in memory: %v", err)
	}
	if txtExtracted != "第一行\n\n第二行" {
		t.Fatalf("unexpected normalized txt: %q", txtExtracted)
	}

	csvExtracted, err := ExtractTextEditableDocumentContent("/tmp/customers.csv", "姓名,城市\n张三,上海\n")
	if err != nil {
		t.Fatalf("extract csv in memory: %v", err)
	}
	if !strings.Contains(csvExtracted, "文件：customers.csv。字段：姓名、城市。数据行数：1。") ||
		!strings.Contains(csvExtracted, "第2行：姓名：张三。城市：上海。") {
		t.Fatalf("unexpected csv extracted text: %q", csvExtracted)
	}

	if _, err := ExtractTextEditableDocumentContent("/tmp/customers.csv", "姓名,城市\n\"未闭合引号,上海\n"); err == nil {
		t.Fatal("expected malformed csv to fail in-memory extraction")
	}
	if _, err := ExtractTextEditableDocumentContent("/tmp/report.pdf", "plain text"); err == nil {
		t.Fatal("expected pdf to be rejected by ExtractTextEditableDocumentContent")
	}
}



func encodeWithEncoding(t *testing.T, enc encoding.Encoding, input string) []byte {
	t.Helper()
	out, err := enc.NewEncoder().Bytes([]byte(input))
	if err != nil {
		t.Fatalf("encode text: %v", err)
	}
	return out
}

func TestExtractDocumentTextEncodingDetectionPlainTextAndCSV(t *testing.T) {
	encodings := []struct {
		name      string
		plainText string
		csvText   string
		encode    func(t *testing.T, s string) []byte
	}{
		{
			name:      "GBK",
			plainText: "# 财务制度\n\n第一条：所有报销单据需在月底前提交审核。",
			csvText:   "姓名,部门,城市\n张三,财务部,上海\n李四,技术部,杭州\n",
			encode: func(t *testing.T, s string) []byte {
				return encodeWithEncoding(t, simplifiedchinese.GBK, s)
			},
		},
		{
			name:      "GB18030",
			plainText: "# 历史档案\n\n扩展汉字测试：𠮷野家与人民币符号￥及欧元€。",
			csvText:   "姓名,备注,城市\n王五,𠮷扩展字,北京\n赵六,普通字,深圳\n",
			encode: func(t *testing.T, s string) []byte {
				return encodeWithEncoding(t, simplifiedchinese.GB18030, s)
			},
		},
		{
			name:      "UTF-16LE-BOM",
			plainText: "# 运维手册\n\n支持 UTF-16LE 编码的中文文档。",
			csvText:   "姓名,部门,城市\n周七,运维部,广州\n",
			encode: func(t *testing.T, s string) []byte {
				return encodeWithEncoding(t, xunicode.UTF16(xunicode.LittleEndian, xunicode.UseBOM), s)
			},
		},
		{
			name:      "UTF-16BE-BOM",
			plainText: "# 架构说明\n\n支持 UTF-16BE 编码的中文文档。",
			csvText:   "姓名,部门,城市\n吴八,架构部,成都\n",
			encode: func(t *testing.T, s string) []byte {
				return encodeWithEncoding(t, xunicode.UTF16(xunicode.BigEndian, xunicode.UseBOM), s)
			},
		},
		{
			name:      "UTF-8-BOM",
			plainText: "# 接口规范\n\n支持 UTF-8 BOM 中文文档。",
			csvText:   "姓名,部门,城市\n郑九,产品部,南京\n",
			encode: func(t *testing.T, s string) []byte {
				return append([]byte{0xEF, 0xBB, 0xBF}, []byte(s)...)
			},
		},
	}

	for _, tc := range encodings {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, ext := range []string{".txt", ".md"} {
				path := filepath.Join(dir, "sample"+ext)
				if err := os.WriteFile(path, tc.encode(t, tc.plainText), 0o644); err != nil {
					t.Fatalf("write %s: %v", ext, err)
				}
				got, err := ExtractDocumentText(path)
				if err != nil {
					t.Fatalf("extract %s (%s): %v", ext, tc.name, err)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("extracted %s (%s) is not valid UTF-8: %q", ext, tc.name, got)
				}
				if strings.HasPrefix(got, "\uFEFF") {
					t.Fatalf("expected leading BOM stripped for %s (%s)", ext, tc.name)
				}
				if got != tc.plainText {
					t.Fatalf("unexpected %s (%s) text:\ngot:  %q\nwant: %q", ext, tc.name, got, tc.plainText)
				}
			}

			csvPath := filepath.Join(dir, "records.csv")
			if err := os.WriteFile(csvPath, tc.encode(t, tc.csvText), 0o644); err != nil {
				t.Fatalf("write csv: %v", err)
			}
			gotCSV, err := ExtractDocumentText(csvPath)
			if err != nil {
				t.Fatalf("extract csv (%s): %v", tc.name, err)
			}
			if !utf8.ValidString(gotCSV) {
				t.Fatalf("extracted csv (%s) is not valid UTF-8: %q", tc.name, gotCSV)
			}
			if strings.Contains(gotCSV, "\uFEFF") {
				t.Fatalf("expected no BOM in csv (%s), got %q", tc.name, gotCSV)
			}
			if !strings.Contains(gotCSV, "文件：records.csv。字段：") || !strings.Contains(gotCSV, "第2行：姓名：") {
				t.Fatalf("unexpected csv (%s) output: %q", tc.name, gotCSV)
			}
		})
	}
}

func TestExtractDocumentTextUTF8StraddlingDetectSampleBoundary(t *testing.T) {
	// 构造一个有效 UTF-8 文件，使 3 字节中文字符正好跨过 64 KiB 检测样本边界。
	prefix := strings.Repeat("a", encodingDetectSampleBytes-1)
	suffix := "边界中文字符不会被误判为GB18030"
	content := prefix + suffix

	path := filepath.Join(t.TempDir(), "boundary.txt")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write boundary txt: %v", err)
	}

	got, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract boundary txt: %v", err)
	}
	if !strings.HasSuffix(got, suffix) {
		t.Fatalf("expected UTF-8 suffix %q to be preserved across sample boundary, got tail %q", suffix, got[len(got)-min(len(got), 64):])
	}
}

func TestExtractPlainTextEnforcesByteLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("甲", 100)), 0o644); err != nil {
		t.Fatalf("write large txt: %v", err)
	}

	_, err := extractPlainTextFileWithLimits(path, documentExtractLimits{maxTextBytes: 64})
	if !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected ErrDocumentExtractLimitExceeded, got %v", err)
	}
}

func TestExtractCSVEnforcesRowColumnAndByteLimits(t *testing.T) {
	dir := t.TempDir()

	// 行数超限
	rowPath := filepath.Join(dir, "many_rows.csv")
	var rowBuf strings.Builder
	rowBuf.WriteString("姓名,部门\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&rowBuf, "员工%d,研发部\n", i)
	}
	if err := os.WriteFile(rowPath, []byte(rowBuf.String()), 0o644); err != nil {
		t.Fatalf("write many_rows.csv: %v", err)
	}
	if _, err := extractCSVTextWithLimits(rowPath, documentExtractLimits{maxRows: 5}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected row limit ErrDocumentExtractLimitExceeded, got %v", err)
	}

	// 列数超限
	colPath := filepath.Join(dir, "wide.csv")
	if err := os.WriteFile(colPath, []byte("c1,c2,c3,c4,c5\n1,2,3,4,5\n"), 0o644); err != nil {
		t.Fatalf("write wide.csv: %v", err)
	}
	if _, err := extractCSVTextWithLimits(colPath, documentExtractLimits{maxCols: 3}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected column limit ErrDocumentExtractLimitExceeded, got %v", err)
	}

	// 字节数超限
	if _, err := extractCSVTextWithLimits(rowPath, documentExtractLimits{maxTextBytes: 120}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected byte limit ErrDocumentExtractLimitExceeded, got %v", err)
	}
}

func TestExtractXLSXEnforcesUnzipRowColumnAndByteLimits(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "report.xlsx")

	wb := excelize.NewFile()
	defer func() { _ = wb.Close() }()
	wb.SetSheetName("Sheet1", "明细")
	if err := wb.SetSheetRow("明细", "A1", &[]string{"编号", "项目", "金额", "备注"}); err != nil {
		t.Fatalf("set header: %v", err)
	}
	for i := 2; i <= 12; i++ {
		if err := wb.SetSheetRow("明细", fmt.Sprintf("A%d", i), &[]string{
			fmt.Sprintf("ID-%d", i),
			fmt.Sprintf("测试项目-%d", i),
			"10000",
			strings.Repeat("说明", 10),
		}); err != nil {
			t.Fatalf("set row %d: %v", i, err)
		}
	}
	if err := wb.SaveAs(path); err != nil {
		t.Fatalf("save xlsx: %v", err)
	}

	// 解压体积超限
	if _, err := extractXLSXTextWithLimits(path, documentExtractLimits{
		xlsxUnzipSizeLimit:    1024,
		xlsxUnzipXMLSizeLimit: 1024,
	}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected unzip limit ErrDocumentExtractLimitExceeded, got %v", err)
	}

	// 行数超限
	if _, err := extractXLSXTextWithLimits(path, documentExtractLimits{maxRows: 5}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected xlsx row limit ErrDocumentExtractLimitExceeded, got %v", err)
	}

	// 列数超限
	if _, err := extractXLSXTextWithLimits(path, documentExtractLimits{maxCols: 2}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected xlsx col limit ErrDocumentExtractLimitExceeded, got %v", err)
	}

	// 提取文本字节超限
	if _, err := extractXLSXTextWithLimits(path, documentExtractLimits{maxTextBytes: 256}); !errors.Is(err, ErrDocumentExtractLimitExceeded) {
		t.Fatalf("expected xlsx byte limit ErrDocumentExtractLimitExceeded, got %v", err)
	}

	// 正常限额下应成功提取且格式正确
	text, err := ExtractDocumentText(path)
	if err != nil {
		t.Fatalf("extract valid xlsx: %v", err)
	}
	if !strings.Contains(text, "文件：report.xlsx。工作表：明细。字段：编号、项目、金额、备注。数据行数：11。") {
		t.Fatalf("unexpected xlsx summary: %q", text)
	}
}

func TestPDFGoLibGuardHandlesPanicTimeoutAndMalformedPDF(t *testing.T) {
	// Panic 恢复
	if _, err := runPDFGoLibGuarded(time.Second, func() (string, error) {
		panic("simulated pdf parser panic")
	}); !errors.Is(err, ErrPDFExtractPanic) {
		t.Fatalf("expected ErrPDFExtractPanic, got %v", err)
	}

	// 超时保护
	start := time.Now()
	if _, err := runPDFGoLibGuarded(40*time.Millisecond, func() (string, error) {
		time.Sleep(500 * time.Millisecond)
		return "too late", nil
	}); !errors.Is(err, ErrPDFExtractTimeout) {
		t.Fatalf("expected ErrPDFExtractTimeout, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 400*time.Millisecond {
		t.Fatalf("expected guarded call to return promptly on timeout, took %s", elapsed)
	}

	// 损坏 PDF 文件不会崩溃进程，应返回错误
	corruptPath := filepath.Join(t.TempDir(), "corrupt.pdf")
	if err := os.WriteFile(corruptPath, []byte("%PDF-1.4\n1 0 obj\n<< /Length 999999 >>\nstream\n\x00\xffcorrupt\nendstream\nendobj\n%%EOF\n"), 0o644); err != nil {
		t.Fatalf("write corrupt pdf: %v", err)
	}
	if _, err := extractPDFTextWithGoLib(corruptPath); err == nil {
		t.Fatalf("expected error from malformed pdf")
	}
}

func TestExtractTextToleratesBadBytesAndBlankFormattedCells(t *testing.T) {
	dir := t.TempDir()
	damaged := filepath.Join(dir, "damaged.txt")
	body := strings.Repeat("知识库正文保持可读。", 20)
	if err := os.WriteFile(damaged, append([]byte(body), 0xFF), 0o600); err != nil {
		t.Fatal(err)
	}
	text, err := ExtractDocumentText(damaged)
	if err != nil || !strings.Contains(text, body) {
		t.Fatalf("expected readable UTF-8 body to survive a damaged byte, got %q, %v", text, err)
	}

	blank := filepath.Join(dir, "blank.csv")
	rows := "姓名,城市" + strings.Repeat(",", 20) + "\n" + strings.Repeat(strings.Repeat(",", 21)+"\n", 20) + "张三,上海\n"
	if err := os.WriteFile(blank, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	text, err = extractCSVTextWithLimits(blank, documentExtractLimits{maxRows: 2, maxCols: 2})
	if err != nil || !strings.Contains(text, "姓名：张三") {
		t.Fatalf("expected blank rows and columns to be ignored, got %q, %v", text, err)
	}
}

func TestReadTextFileAsUTF8DecodesGBK(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gbk.txt")
	// “中文资料” 的 GBK 编码。
	if err := os.WriteFile(path, []byte{0xD6, 0xD0, 0xCE, 0xC4, 0xD7, 0xCA, 0xC1, 0xCF}, 0o600); err != nil {
		t.Fatal(err)
	}
	if text, err := ReadTextFileAsUTF8(path); err != nil || text != "中文资料" {
		t.Fatalf("unexpected decoded text %q, %v", text, err)
	}
}
