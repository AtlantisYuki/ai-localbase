package service

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

type indexedNormRune struct {
	r     rune
	start int
	end   int
}

// canonicalizeWikiQuote 在保持零幻觉底线的前提下，将模型返回的引文对齐为原文中的精确连续子串。
// 若模型存在空白/换行差异、中英文引号差异、Markdown 行内装饰符差异，或多行摘录跳过中间行（前提是每条实质行均存在于原文），
// 返回对齐后的真实原文切片；若内容在原文中不存在则严格返回 false。
func canonicalizeWikiQuote(body, quote string) (string, bool) {
	if strings.TrimSpace(quote) == "" || body == "" {
		return "", false
	}
	normalizedNewline := strings.ReplaceAll(strings.ReplaceAll(quote, "\r\n", "\n"), "\r", "\n")
	if strings.Contains(body, normalizedNewline) {
		return normalizedNewline, true
	}
	trimmed := strings.TrimSpace(normalizedNewline)
	if trimmed != "" && strings.Contains(body, trimmed) {
		return trimmed, true
	}
	if unwrapped := unwrapWikiQuoteDelimiters(trimmed); unwrapped != "" && unwrapped != trimmed && strings.Contains(body, unwrapped) {
		return unwrapped, true
	}

	// Tier 2a：容忍连续空白、换行与中英文引号差异，严格按字符序列命中并回填原文切片。
	if matched, ok := matchNormalizedWikiQuote(body, trimmed, false, 4); ok {
		return matched, true
	}

	// Tier 2b：容忍 Markdown 行内代码/粗体/表格竖线及行首列表/标题标记，要求至少 8 个非空白字符避免误命中。
	if matched, ok := matchNormalizedWikiQuote(body, trimmed, true, 8); ok {
		return matched, true
	}

	// Tier 3：多行摘录容忍跳过中间行或使用省略号，但要求每一条实质行均能在原文中真实核验。
	if strings.Contains(trimmed, "\n") {
		if matched, ok := matchMultiLineWikiQuote(body, trimmed); ok {
			return matched, true
		}
	}
	return "", false
}

func unwrapWikiQuoteDelimiters(s string) string {
	pairs := [][2]string{
		{`"`, `"`},
		{`“`, `”`},
		{`「`, `」`},
		{"`", "`"},
	}
	for _, pair := range pairs {
		if strings.HasPrefix(s, pair[0]) && strings.HasSuffix(s, pair[1]) && len(s) > len(pair[0])+len(pair[1]) {
			inner := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, pair[0]), pair[1]))
			if inner != "" {
				return inner
			}
		}
	}
	return s
}

func normalizeWikiQuotePunctuation(r rune) rune {
	switch r {
	case '“', '”', '「', '」', '『', '』':
		return '"'
	case '‘', '’':
		return '\''
	default:
		return r
	}
}

func buildIndexedWikiRunes(text string, stripMarkdown bool) ([]indexedNormRune, int) {
	result := make([]indexedNormRune, 0, len(text))
	nonSpaceCount := 0
	pendingSpace := false
	lineStart := true

	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		next := i + size
		if r == '\n' || r == '\r' {
			if len(result) > 0 {
				pendingSpace = true
			}
			lineStart = true
			i = next
			continue
		}
		if unicode.IsSpace(r) {
			if len(result) > 0 {
				pendingSpace = true
			}
			i = next
			continue
		}
		if stripMarkdown {
			// 行首的标题、引用、无序列表符号仅在行首忽略，避免误伤日期或标识符中的连字符。
			if lineStart && (r == '#' || r == '>' || r == '-' || r == '+' || r == '*' || r == '•') {
				if next >= len(text) {
					i = next
					continue
				}
				peek, _ := utf8.DecodeRuneInString(text[next:])
				if unicode.IsSpace(peek) || peek == r {
					i = next
					continue
				}
			}
			// 表格竖线视为词边界空格，避免跨列拼接。
			if r == '|' {
				if len(result) > 0 {
					pendingSpace = true
				}
				lineStart = false
				i = next
				continue
			}
			// 行内代码反引号与强调星号忽略。
			if r == '`' || r == '*' {
				lineStart = false
				i = next
				continue
			}
		}
		lineStart = false
		if pendingSpace && len(result) > 0 {
			result = append(result, indexedNormRune{r: ' ', start: i, end: i})
		}
		pendingSpace = false
		result = append(result, indexedNormRune{
			r:     normalizeWikiQuotePunctuation(r),
			start: i,
			end:   next,
		})
		nonSpaceCount++
		i = next
	}
	return result, nonSpaceCount
}

func matchNormalizedWikiQuote(body, quote string, stripMarkdown bool, minNonSpace int) (string, bool) {
	qNorm, qNonSpace := buildIndexedWikiRunes(quote, stripMarkdown)
	if qNonSpace < minNonSpace || len(qNorm) == 0 {
		return "", false
	}
	bNorm, _ := buildIndexedWikiRunes(body, stripMarkdown)
	if len(bNorm) < len(qNorm) {
		return "", false
	}

	idx := findIndexedRuneSubslice(bNorm, qNorm)
	if idx < 0 {
		return "", false
	}
	startByte := bNorm[idx].start
	endByte := bNorm[idx+len(qNorm)-1].end
	if startByte < 0 || endByte <= startByte || endByte > len(body) {
		return "", false
	}
	// 若原文片段包含未闭合的单个行内反引号且紧跟闭合反引号，顺带补齐，保持可读且仍为精确原文切片。
	if endByte < len(body) && body[endByte] == '`' && strings.Count(body[startByte:endByte], "`")%2 == 1 {
		endByte++
	}
	matched := strings.TrimSpace(body[startByte:endByte])
	if matched == "" || !strings.Contains(body, matched) {
		return "", false
	}
	maxAllowedLen := len(quote)*3 + 96
	if !stripMarkdown {
		maxAllowedLen = len(quote)*2 + 64
	}
	if len(matched) > maxAllowedLen {
		return "", false
	}
	return matched, true
}

func findIndexedRuneSubslice(haystack, needle []indexedNormRune) int {
	nLen := len(needle)
	limit := len(haystack) - nLen
	first := needle[0].r
	for i := 0; i <= limit; i++ {
		if haystack[i].r != first {
			continue
		}
		matched := true
		for j := 1; j < nLen; j++ {
			if haystack[i+j].r != needle[j].r {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func isWikiEllipsisOrSeparatorLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return true
	}
	compact := strings.ReplaceAll(trimmed, " ", "")
	compact = strings.ReplaceAll(compact, "\t", "")
	if compact == "..." || compact == "……" || compact == "…" {
		return true
	}
	// Markdown 表格分隔行如 |---|---|---|
	stripped := strings.Trim(compact, "|:-")
	return stripped == ""
}

func countWikiNonSpaceRunes(text string) int {
	count := 0
	for _, r := range text {
		if !unicode.IsSpace(r) {
			count++
		}
	}
	return count
}

func matchMultiLineWikiQuote(body, quote string) (string, bool) {
	lines := strings.Split(quote, "\n")
	bestMatch := ""
	bestNonSpace := 0
	verifiedCount := 0

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if isWikiEllipsisOrSeparatorLine(line) {
			continue
		}
		nonSpace := countWikiNonSpaceRunes(line)
		if nonSpace < 4 {
			continue
		}
		var matched string
		var ok bool
		if strings.Contains(body, line) {
			matched, ok = line, true
		} else if m, found := matchNormalizedWikiQuote(body, line, false, 4); found {
			matched, ok = m, true
		} else if m, found := matchNormalizedWikiQuote(body, line, true, 6); found {
			matched, ok = m, true
		}
		if !ok {
			// 任一实质行无法在原文中核验，即拒绝，守住零幻觉底线。
			return "", false
		}
		verifiedCount++
		if mNonSpace := countWikiNonSpaceRunes(matched); mNonSpace > bestNonSpace {
			bestMatch = matched
			bestNonSpace = mNonSpace
		}
	}
	if verifiedCount == 0 || bestNonSpace < 8 {
		return "", false
	}
	return bestMatch, true
}

func truncateWikiErrorSnippet(text string, maxRunes int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(text)), " ")
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes]) + "..."
}

// resolveAndCanonicalizeWikiPlanSources 在进入严格校验前完成两件事：
// 1) 将模型通过 evidenceId 引用的服务端预提取证据回填为完整的 documentId/checksum/quote，并清空瞬态 evidenceId；
// 2) 对模型直接书写的 quote 尝试安全规范化对齐并回写为原文真实连续子串。
func resolveAndCanonicalizeWikiPlanSources(plan *model.WikiPlan, documents []model.Document, evidenceLookup map[string]model.WikiSourceRef) error {
	docs := make(map[string]model.Document, len(documents))
	for _, doc := range documents {
		docs[doc.ID] = doc
	}
	bodies := make(map[string]string)
	loadBody := func(docID string) (string, bool, error) {
		doc, exists := docs[docID]
		if !exists || doc.Wiki != nil {
			return "", false, nil
		}
		if body, loaded := bodies[docID]; loaded {
			return body, true, nil
		}
		body, err := util.ExtractDocumentText(doc.Path)
		if err != nil {
			return "", false, err
		}
		bodies[docID] = body
		return body, true, nil
	}

	resolveRefs := func(scope string, refs []model.WikiSourceRef) error {
		for i := range refs {
			ref := &refs[i]
			evID := strings.TrimSpace(ref.EvidenceID)
			if evID != "" {
				if resolved, ok := evidenceLookup[evID]; ok {
					ref.DocumentID = resolved.DocumentID
					ref.Checksum = resolved.Checksum
					ref.Quote = resolved.Quote
					ref.EvidenceID = ""
				} else if strings.TrimSpace(ref.DocumentID) == "" || strings.TrimSpace(ref.Quote) == "" {
					return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("%s references unknown evidenceId %q", scope, evID)}
				} else {
					ref.EvidenceID = ""
				}
			}
			if strings.TrimSpace(ref.DocumentID) == "" || strings.TrimSpace(ref.Quote) == "" {
				continue
			}
			body, exists, err := loadBody(ref.DocumentID)
			if err != nil {
				return fmt.Errorf("read source %q: %w", ref.DocumentID, err)
			}
			if !exists {
				continue
			}
			if !strings.Contains(body, ref.Quote) {
				if canonical, ok := canonicalizeWikiQuote(body, ref.Quote); ok {
					ref.Quote = canonical
				}
			}
		}
		return nil
	}

	for i := range plan.Pages {
		scope := fmt.Sprintf("page %q", strings.TrimSpace(plan.Pages[i].Title))
		if err := resolveRefs(scope, plan.Pages[i].SourceRefs); err != nil {
			return err
		}
	}
	for i := range plan.Facts {
		scope := fmt.Sprintf("fact #%d (%s/%s)", i+1, strings.TrimSpace(plan.Facts[i].Entity), strings.TrimSpace(plan.Facts[i].Attribute))
		if err := resolveRefs(scope, plan.Facts[i].SourceRefs); err != nil {
			return err
		}
	}
	for i := range plan.Issues {
		scope := fmt.Sprintf("issue #%d", i+1)
		if err := resolveRefs(scope, plan.Issues[i].SourceRefs); err != nil {
			return err
		}
	}
	return nil
}

// wikiJobObsoleteReason 判断某个 ingest 任务是否已因规则升级、过程稿过滤或被新版覆盖而淘汰。
// 仅对显式标记为 ingest 的真实任务生效；返回空串表示仍有效。
func wikiJobObsoleteReason(kb model.KnowledgeBase, job model.WikiJob) string {
	if job.Kind != "ingest" {
		return ""
	}
	if !wikiJobMatchesCurrentRules(kb, job) {
		return "规则已升级，旧版编译任务已淘汰"
	}
	if (job.Status == "failed" || job.Status == "needs_split") && len(job.DocumentIDs) > 0 {
		docs := make(map[string]model.Document, len(kb.Documents))
		for _, doc := range kb.Documents {
			docs[doc.ID] = doc
		}
		allSkipped := true
		for _, docID := range job.DocumentIDs {
			doc, exists := docs[docID]
			if !exists || !shouldSkipAutoWikiSource(doc) {
				allSkipped = false
				break
			}
		}
		if allSkipped {
			return "过程稿或非自动整理文档，旧任务已自动收口"
		}
	}
	if (job.Status == "failed" || job.Status == "needs_split") && len(job.DocumentIDs) > 0 && kb.Wiki != nil {
		existingPages, existingFacts := wikiExistingOutputs(kb)
		for _, other := range kb.Wiki.Jobs {
			if other.ID == job.ID || other.Kind != "ingest" || !wikiJobMatchesCurrentRules(kb, other) {
				continue
			}
			activeOrDone := other.Status == "running" || other.Status == "queued" ||
				(other.Status == "succeeded" && wikiJobOutputsAlive(other, existingPages, existingFacts))
			if !activeOrDone {
				continue
			}
			coversAll := true
			for _, docID := range job.DocumentIDs {
				expected := job.SourceVersions[docID]
				if expected == "" || other.SourceVersions[docID] != expected {
					coversAll = false
					break
				}
			}
			if coversAll {
				return "已有新版或进行中的任务覆盖该资料，旧失败任务已自动收口"
			}
		}
	}
	return ""
}
