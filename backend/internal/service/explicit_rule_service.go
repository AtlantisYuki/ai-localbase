package service

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

const (
	ExplicitRuleStatusActive   = "active"
	ExplicitRuleStatusArchived = "archived"

	maxActiveExplicitRulesPerKB = 50
	maxExplicitRuleTitleRunes   = 120
	maxExplicitRuleBodyRunes    = 600
	maxExplicitRuleModuleRunes  = 80
)

// commitKnowledgeBaseMutation 在保存锁与状态锁内原子更新单个知识库并落盘，不强制开启 Wiki。
func (s *AppService) commitKnowledgeBaseMutation(kbID string, change func(*model.KnowledgeBase) error) error {
	s.stateSaveMu.Lock()
	defer s.stateSaveMu.Unlock()
	s.state.Mu.Lock()
	defer s.state.Mu.Unlock()
	if _, ok := s.state.KnowledgeBases[kbID]; !ok {
		return &WikiError{404, "not_found", "knowledge base not found"}
	}
	candidate := cloneKnowledgeBases(s.state.KnowledgeBases)
	kb := candidate[kbID]
	if err := change(&kb); err != nil {
		return err
	}
	candidate[kbID] = kb
	candidate = cloneKnowledgeBases(candidate)
	if s.store != nil {
		if err := s.store.Save(persistentAppState{Config: s.state.Config, KnowledgeBases: candidate}); err != nil {
			return fmt.Errorf("persist knowledge base state: %w", err)
		}
	}
	s.state.KnowledgeBases = candidate
	s.retrievalRevision.Add(1)
	return nil
}

// ListExplicitRules 按状态、模块和关键词筛选知识库的 L1 顶层硬口径。
// status 默认为 active；传 all 可审计包含已归档的全部条目。
func (s *AppService) ListExplicitRules(kbID, status, module, query string) ([]model.ExplicitRule, error) {
	kb, err := s.WikiSnapshot(strings.TrimSpace(kbID))
	if err != nil {
		return nil, err
	}
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = ExplicitRuleStatusActive
	}
	if !slices.Contains([]string{ExplicitRuleStatusActive, ExplicitRuleStatusArchived, "all"}, status) {
		return nil, &WikiError{400, "invalid_status", "status must be active, archived, or all"}
	}
	moduleFilter := strings.ToLower(strings.TrimSpace(module))
	queryFilter := strings.ToLower(strings.TrimSpace(query))

	items := make([]model.ExplicitRule, 0, len(kb.ExplicitRules))
	for _, rule := range kb.ExplicitRules {
		if status != "all" && rule.Status != status {
			continue
		}
		if moduleFilter != "" && !strings.Contains(strings.ToLower(rule.Module), moduleFilter) {
			continue
		}
		if queryFilter != "" {
			haystack := strings.ToLower(strings.Join([]string{rule.ID, rule.Module, rule.Title, rule.Rule}, " "))
			if !strings.Contains(haystack, queryFilter) {
				continue
			}
		}
		items = append(items, rule)
	}
	sortExplicitRules(items)
	return items, nil
}

// UpsertExplicitRule 显式创建或修订单条 L1 顶层硬口径；支持指定 supersedesId 原子替换旧规则。
func (s *AppService) UpsertExplicitRule(kbID string, req model.ExplicitRuleUpsertRequest) (model.ExplicitRule, bool, error) {
	kbID = strings.TrimSpace(kbID)
	req.ID = strings.TrimSpace(req.ID)
	req.Module = strings.TrimSpace(req.Module)
	req.Title = strings.TrimSpace(req.Title)
	req.Rule = strings.TrimSpace(req.Rule)
	req.EffectiveDate = strings.TrimSpace(req.EffectiveDate)
	req.ConfirmedBy = strings.TrimSpace(req.ConfirmedBy)
	req.SupersedesID = strings.TrimSpace(req.SupersedesID)

	if req.Title == "" || req.Rule == "" {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", "title and rule are required"}
	}
	if utf8.RuneCountInString(req.Title) > maxExplicitRuleTitleRunes {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", fmt.Sprintf("title exceeds %d characters", maxExplicitRuleTitleRunes)}
	}
	if utf8.RuneCountInString(req.Rule) > maxExplicitRuleBodyRunes {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", fmt.Sprintf("rule exceeds %d characters; keep explicit rules concise", maxExplicitRuleBodyRunes)}
	}
	if utf8.RuneCountInString(req.Module) > maxExplicitRuleModuleRunes {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", fmt.Sprintf("module exceeds %d characters", maxExplicitRuleModuleRunes)}
	}
	if req.EffectiveDate != "" && !reISOFileDate.MatchString(req.EffectiveDate) {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", "effectiveDate must be YYYY-MM-DD"}
	}
	if req.EffectiveDate != "" && len(req.EffectiveDate) != 10 {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", "effectiveDate must be YYYY-MM-DD"}
	}
	if req.ID != "" && req.SupersedesID != "" && req.ID == req.SupersedesID {
		return model.ExplicitRule{}, false, &WikiError{400, "invalid_rule", "rule cannot supersede itself"}
	}

	sourceDocIDs := uniqueNonEmpty(req.SourceDocIDs)
	var saved model.ExplicitRule
	created := false

	err := s.commitKnowledgeBaseMutation(kbID, func(kb *model.KnowledgeBase) error {
		if len(sourceDocIDs) > 0 {
			docSet := make(map[string]bool, len(kb.Documents))
			for _, doc := range kb.Documents {
				if doc.Wiki == nil {
					docSet[doc.ID] = true
				}
			}
			for _, docID := range sourceDocIDs {
				if !docSet[docID] {
					return &WikiError{404, "not_found", fmt.Sprintf("source document %q not found in knowledge base", docID)}
				}
			}
		}

		supersedeIdx := -1
		if req.SupersedesID != "" {
			for i := range kb.ExplicitRules {
				if kb.ExplicitRules[i].ID == req.SupersedesID {
					supersedeIdx = i
					break
				}
			}
			if supersedeIdx < 0 {
				return &WikiError{404, "not_found", fmt.Sprintf("superseded rule %q not found", req.SupersedesID)}
			}
		}

		now := util.NowRFC3339()
		effectiveDate := req.EffectiveDate
		if effectiveDate == "" {
			effectiveDate = time.Now().UTC().Format("2006-01-02")
		}
		confirmedBy := req.ConfirmedBy
		if confirmedBy == "" {
			confirmedBy = "user"
		}

		if req.ID != "" {
			targetIdx := -1
			for i := range kb.ExplicitRules {
				if kb.ExplicitRules[i].ID == req.ID {
					targetIdx = i
					break
				}
			}
			if targetIdx < 0 {
				return &WikiError{404, "not_found", "explicit rule not found"}
			}
			if kb.ExplicitRules[targetIdx].Status != ExplicitRuleStatusActive {
				activeCount := countActiveExplicitRules(kb.ExplicitRules, supersedeIdx)
				if activeCount >= maxActiveExplicitRulesPerKB {
					return &WikiError{409, "rule_limit_reached", fmt.Sprintf("active explicit rules limit (%d) reached; archive outdated rules first", maxActiveExplicitRulesPerKB)}
				}
			}
			existing := kb.ExplicitRules[targetIdx]
			existing.Module = req.Module
			existing.Title = req.Title
			existing.Rule = req.Rule
			existing.Priority = req.Priority
			if req.EffectiveDate != "" {
				existing.EffectiveDate = req.EffectiveDate
			} else if existing.EffectiveDate == "" {
				existing.EffectiveDate = effectiveDate
			}
			if req.SourceDocIDs != nil {
				existing.SourceDocIDs = sourceDocIDs
			}
			existing.ConfirmedBy = confirmedBy
			if req.SupersedesID != "" {
				existing.SupersedesID = req.SupersedesID
			}
			existing.Status = ExplicitRuleStatusActive
			existing.ArchiveReason = ""
			existing.UpdatedAt = now
			kb.ExplicitRules[targetIdx] = existing
			saved = existing
		} else {
			activeCount := countActiveExplicitRules(kb.ExplicitRules, supersedeIdx)
			if activeCount >= maxActiveExplicitRulesPerKB {
				return &WikiError{409, "rule_limit_reached", fmt.Sprintf("active explicit rules limit (%d) reached; archive outdated rules first", maxActiveExplicitRulesPerKB)}
			}
			saved = model.ExplicitRule{
				ID:            util.NextID("rule"),
				Module:        req.Module,
				Title:         req.Title,
				Rule:          req.Rule,
				Status:        ExplicitRuleStatusActive,
				Priority:      req.Priority,
				EffectiveDate: effectiveDate,
				SourceDocIDs:  sourceDocIDs,
				ConfirmedBy:   confirmedBy,
				SupersedesID:  req.SupersedesID,
				CreatedAt:     now,
				UpdatedAt:     now,
			}
			kb.ExplicitRules = append(kb.ExplicitRules, saved)
			created = true
		}

		if supersedeIdx >= 0 && kb.ExplicitRules[supersedeIdx].Status == ExplicitRuleStatusActive {
			kb.ExplicitRules[supersedeIdx].Status = ExplicitRuleStatusArchived
			kb.ExplicitRules[supersedeIdx].ArchiveReason = fmt.Sprintf("已被规则 %s 替代", saved.ID)
			kb.ExplicitRules[supersedeIdx].UpdatedAt = now
		}
		return nil
	})
	if err != nil {
		return model.ExplicitRule{}, false, err
	}
	return saved, created, nil
}

// ArchiveExplicitRule 显式停用或归档单条 L1 顶层硬口径，保留历史记录与停用原因。
func (s *AppService) ArchiveExplicitRule(kbID, ruleID, reason string) (model.ExplicitRule, error) {
	kbID = strings.TrimSpace(kbID)
	ruleID = strings.TrimSpace(ruleID)
	reason = strings.TrimSpace(reason)
	if ruleID == "" || reason == "" {
		return model.ExplicitRule{}, &WikiError{400, "invalid_input", "ruleId and reason are required"}
	}
	var archived model.ExplicitRule
	err := s.commitKnowledgeBaseMutation(kbID, func(kb *model.KnowledgeBase) error {
		for i := range kb.ExplicitRules {
			if kb.ExplicitRules[i].ID == ruleID {
				kb.ExplicitRules[i].Status = ExplicitRuleStatusArchived
				kb.ExplicitRules[i].ArchiveReason = reason
				kb.ExplicitRules[i].UpdatedAt = util.NowRFC3339()
				archived = kb.ExplicitRules[i]
				return nil
			}
		}
		return &WikiError{404, "not_found", "explicit rule not found"}
	})
	if err != nil {
		return model.ExplicitRule{}, err
	}
	return archived, nil
}

// BuildExplicitRulesContextForSources 按范围防污染规则组装 L1 顶层硬口径上下文与可追溯引用。
// 规则：普通无库聊天零注入；指定库/文档仅注入本库；全库检索仅注入本次检索实际命中的知识库，避免跨系统串味。
func (s *AppService) BuildExplicitRulesContextForSources(req model.ChatCompletionRequest, retrievalSources []map[string]string) (string, []model.ExplicitRule, []map[string]string, error) {
	if s == nil {
		return "", nil, nil, nil
	}
	normalized, err := s.NormalizeKnowledgeRequest(req)
	if err != nil {
		return "", nil, nil, err
	}
	if normalized.KnowledgeScope == KnowledgeScopeNone {
		return "", nil, nil, nil
	}

	targetKBIDs := []string{}
	switch {
	case strings.TrimSpace(normalized.KnowledgeBaseID) != "":
		targetKBIDs = []string{strings.TrimSpace(normalized.KnowledgeBaseID)}
	case strings.TrimSpace(normalized.DocumentID) != "":
		ids, resolveErr := s.resolveRetrievalKnowledgeBaseIDs(normalized)
		if resolveErr != nil {
			return "", nil, nil, resolveErr
		}
		targetKBIDs = ids
	default:
		// 全库模式启用防跨系统串味护栏：仅注入本次检索实际命中的知识库硬口径。
		seen := map[string]bool{}
		for _, src := range retrievalSources {
			kbID := strings.TrimSpace(src["knowledgeBaseId"])
			if kbID == "" || seen[kbID] {
				continue
			}
			seen[kbID] = true
			targetKBIDs = append(targetKBIDs, kbID)
		}
		sort.Strings(targetKBIDs)
	}
	if len(targetKBIDs) == 0 {
		return "", nil, nil, nil
	}

	rules := make([]model.ExplicitRule, 0)
	ruleKBMap := make(map[string]string)
	s.state.Mu.RLock()
	for _, kbID := range targetKBIDs {
		kb, ok := s.state.KnowledgeBases[kbID]
		if !ok || len(kb.ExplicitRules) == 0 {
			continue
		}
		kbRules := make([]model.ExplicitRule, 0, len(kb.ExplicitRules))
		for _, rule := range kb.ExplicitRules {
			if rule.Status != ExplicitRuleStatusActive {
				continue
			}
			copied := rule
			copied.SourceDocIDs = append([]string(nil), rule.SourceDocIDs...)
			kbRules = append(kbRules, copied)
			ruleKBMap[copied.ID] = kbID
		}
		sortExplicitRules(kbRules)
		rules = append(rules, kbRules...)
	}
	s.state.Mu.RUnlock()

	if len(rules) == 0 {
		return "", nil, nil, nil
	}
	text, sources := FormatExplicitRulesContext(rules, ruleKBMap)
	return text, rules, sources, nil
}

// FormatExplicitRulesContext 将活跃 L1 顶层硬口径格式化为最高优先级提示块与引用条目。
func FormatExplicitRulesContext(rules []model.ExplicitRule, ruleKBMap map[string]string) (string, []map[string]string) {
	if len(rules) == 0 {
		return "", nil
	}
	lines := make([]string, 0, len(rules)+2)
	lines = append(lines,
		"以下为本知识库经人工确认的顶层现行硬口径（L1 Explicit 强约束，最高权威）。",
		"冲突仲裁顺序：当前对话明确指示 > 顶层现行硬口径（Explicit） > 现行原子事实（Fact）与知识页（Wiki） > 原始历史文档。若下方文档片段与本节硬口径矛盾，必须以本节口径为准并明确提醒存在待核实差异：",
	)
	sources := make([]map[string]string, 0, len(rules))
	for _, rule := range rules {
		headerParts := []string{rule.ID}
		if rule.Module != "" {
			headerParts = append(headerParts, rule.Module)
		}
		if rule.EffectiveDate != "" {
			headerParts = append(headerParts, "生效:"+rule.EffectiveDate)
		}
		line := fmt.Sprintf("- [%s] %s：%s", strings.Join(headerParts, "|"), rule.Title, rule.Rule)
		if len(rule.SourceDocIDs) > 0 {
			line += fmt.Sprintf("（来源：%s）", strings.Join(rule.SourceDocIDs, ", "))
		}
		lines = append(lines, line)

		kbID := ruleKBMap[rule.ID]
		docName := rule.Title
		if rule.Module != "" {
			docName = rule.Module + " · " + rule.Title
		}
		entry := map[string]string{
			"knowledgeBaseId": kbID,
			"documentId":      rule.ID,
			"documentName":    docName,
			"section":         rule.Module,
			"chunkId":         rule.ID,
			"score":           "1.0000",
			"kind":            "explicit_rule",
			"quote":           rule.Rule,
			"snippet":         rule.Title + "：" + rule.Rule,
			"chunkIndex":      "1",
		}
		if rule.EffectiveDate != "" {
			entry["documentDate"] = rule.EffectiveDate
		}
		if rule.UpdatedAt != "" {
			entry["uploadedAt"] = rule.UpdatedAt
		}
		sources = append(sources, entry)
	}
	return strings.Join(lines, "\n"), sources
}

func countActiveExplicitRules(rules []model.ExplicitRule, excludeIdx int) int {
	count := 0
	for i, rule := range rules {
		if i == excludeIdx {
			continue
		}
		if rule.Status == ExplicitRuleStatusActive {
			count++
		}
	}
	return count
}

func sortExplicitRules(items []model.ExplicitRule) {
	sort.Slice(items, func(i, j int) bool {
		if items[i].Status != items[j].Status {
			return items[i].Status == ExplicitRuleStatusActive
		}
		if items[i].Priority != items[j].Priority {
			return items[i].Priority > items[j].Priority
		}
		if items[i].Module != items[j].Module {
			return items[i].Module < items[j].Module
		}
		if items[i].EffectiveDate != items[j].EffectiveDate {
			return items[i].EffectiveDate > items[j].EffectiveDate
		}
		if items[i].UpdatedAt != items[j].UpdatedAt {
			return items[i].UpdatedAt > items[j].UpdatedAt
		}
		return items[i].ID < items[j].ID
	})
}
