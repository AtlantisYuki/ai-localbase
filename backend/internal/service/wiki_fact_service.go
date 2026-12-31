package service

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

const (
	WikiFactStatusActive     = "active"
	WikiFactStatusSuperseded = "superseded"
	WikiFactStatusConflict   = "conflict"
	WikiFactStatusArchived   = "archived"

	WikiFactOpAdd       = "add"
	WikiFactOpConfirm   = "confirm"
	WikiFactOpSupersede = "supersede"
	WikiFactOpConflict  = "conflict"

	maxFactEntityRunes    = 100
	maxFactAttributeRunes = 120
	maxFactStatementRunes = 800
	maxFactsPerBatch      = 40
)

// wikiFactUsable 校验原子事实是否处于活跃、新鲜且全部来源仍存在且版本一致的状态。
func wikiFactUsable(kb model.KnowledgeBase, fact model.WikiFact) bool {
	if kb.Wiki == nil || !kb.Wiki.Enabled || fact.Status != WikiFactStatusActive || fact.Freshness != "fresh" || len(fact.SourceRefs) == 0 {
		return false
	}
	for _, ref := range fact.SourceRefs {
		found := false
		for _, doc := range kb.Documents {
			if doc.ID == ref.DocumentID && doc.Wiki == nil && doc.ContentChecksum == ref.Checksum {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// inferWikiFactEffectiveDate 优先采用模型显式给出的生效日期，其次从来源文档日期推断，最后回退当天 UTC 日期。
func inferWikiFactEffectiveDate(explicit string, refs []model.WikiSourceRef, docs map[string]model.Document) string {
	if date := strings.TrimSpace(explicit); date != "" {
		return date
	}
	latest := ""
	for _, ref := range refs {
		if doc, ok := docs[ref.DocumentID]; ok {
			if candidate := extractDocumentDate(doc.Name, doc.UploadedAt); candidate > latest {
				latest = candidate
			}
		}
	}
	if latest != "" {
		return latest
	}
	return time.Now().UTC().Format("2006-01-02")
}

// validateWikiFactOperations 校验模型提出的原子事实迁移与全部逐字来源证据。
func validateWikiFactOperations(ops []model.WikiFactOperation, kb model.KnowledgeBase, pageKeys map[string]string, seenPages map[string]bool) error {
	if len(ops) == 0 {
		return nil
	}
	docs := make(map[string]model.Document, len(kb.Documents))
	for _, doc := range kb.Documents {
		docs[doc.ID] = doc
	}
	existingFacts := make(map[string]model.WikiFact)
	if kb.Wiki != nil {
		for _, fact := range kb.Wiki.Facts {
			existingFacts[fact.ID] = fact
		}
	}
	activeRules := make(map[string]bool, len(kb.ExplicitRules))
	for _, rule := range kb.ExplicitRules {
		if rule.Status == ExplicitRuleStatusActive {
			activeRules[rule.ID] = true
		}
	}

	bodies := map[string]string{}
	batchKeys := map[string]bool{}
	batchEffectiveDates := map[string]string{}
	supersededInBatch := map[string]bool{}

	for index, op := range ops {
		kind := strings.ToLower(strings.TrimSpace(op.Op))
		if !slices.Contains([]string{WikiFactOpAdd, WikiFactOpConfirm, WikiFactOpSupersede, WikiFactOpConflict}, kind) {
			return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact operation %d has invalid op %q", index+1, op.Op)}
		}
		if len(op.SourceRefs) == 0 {
			return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact operation %d requires at least one verified sourceRef", index+1)}
		}
		if date := strings.TrimSpace(op.EffectiveDate); date != "" && (!reISOFileDate.MatchString(date) || len(date) != 10) {
			return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact operation %d effectiveDate must be YYYY-MM-DD", index+1)}
		}
		effectiveDate := inferWikiFactEffectiveDate(op.EffectiveDate, op.SourceRefs, docs)
		if key := strings.TrimSpace(op.Key); key != "" {
			if batchKeys[key] {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("duplicate fact key %q", key)}
			}
			batchKeys[key] = true
			batchEffectiveDates[key] = effectiveDate
		}
		if pageID := strings.TrimSpace(op.PageID); pageID != "" {
			resolvedPage := pageID
			if mapped := pageKeys[pageID]; mapped != "" {
				resolvedPage = mapped
			}
			if !seenPages[resolvedPage] && docs[resolvedPage].Wiki == nil {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact operation %d references unknown page %q", index+1, pageID)}
			}
		}

		entity := strings.TrimSpace(op.Entity)
		attribute := strings.TrimSpace(op.Attribute)
		statement := strings.TrimSpace(op.Statement)
		if kind != WikiFactOpConfirm {
			if entity == "" || attribute == "" || statement == "" {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact operation %d requires entity, attribute and statement", index+1)}
			}
		}
		if utf8.RuneCountInString(entity) > maxFactEntityRunes || utf8.RuneCountInString(attribute) > maxFactAttributeRunes || utf8.RuneCountInString(statement) > maxFactStatementRunes {
			return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact operation %d exceeds text length limit", index+1)}
		}

		targetID := strings.TrimSpace(op.TargetFactID)
		switch kind {
		case WikiFactOpAdd:
			if targetID != "" {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("add fact operation %d must not set targetFactId", index+1)}
			}
		case WikiFactOpConfirm:
			if targetID == "" {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("confirm fact operation %d requires targetFactId", index+1)}
			}
			if !batchKeys[targetID] {
				target, ok := existingFacts[targetID]
				if !ok || target.Status != WikiFactStatusActive {
					return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("confirm targetFactId %q is missing or not active", targetID)}
				}
			}
			if supersededInBatch[targetID] {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("cannot confirm fact %q already superseded in batch", targetID)}
			}
		case WikiFactOpSupersede:
			if targetID == "" {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("supersede fact operation %d requires targetFactId", index+1)}
			}
			targetDate := ""
			if !batchKeys[targetID] {
				target, ok := existingFacts[targetID]
				if !ok || target.Status != WikiFactStatusActive {
					return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("supersede targetFactId %q is missing or not active", targetID)}
				}
				targetDate = strings.TrimSpace(target.EffectiveDate)
			} else {
				targetDate = strings.TrimSpace(batchEffectiveDates[targetID])
			}
			if targetDate != "" && effectiveDate != "" && effectiveDate < targetDate {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("supersede fact operation %d effectiveDate %q is older than target fact %q effectiveDate %q; use conflict instead", index+1, effectiveDate, targetID, targetDate)}
			}
			if supersededInBatch[targetID] {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact %q is superseded more than once in one batch", targetID)}
			}
			supersededInBatch[targetID] = true
		case WikiFactOpConflict:
			ruleID := strings.TrimSpace(op.ConflictRuleID)
			if ruleID != "" && !activeRules[ruleID] {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("conflictRuleId %q is missing or not active", ruleID)}
			}
			if targetID != "" && !batchKeys[targetID] {
				if _, ok := existingFacts[targetID]; !ok {
					return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("conflict targetFactId %q not found", targetID)}
				}
			}
			if ruleID == "" && targetID == "" && strings.TrimSpace(op.Reason) == "" {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("conflict fact operation %d requires conflictRuleId, targetFactId, or reason", index+1)}
			}
		}

		for _, ref := range dedupeWikiSourceRefs(op.SourceRefs) {
			source, exists := docs[ref.DocumentID]
			if !exists || source.Wiki != nil || source.ContentChecksum != ref.Checksum {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact source %q is missing or its checksum is invalid", ref.DocumentID)}
			}
			body, loaded := bodies[ref.DocumentID]
			if !loaded {
				var err error
				body, err = util.ExtractDocumentText(source.Path)
				if err != nil {
					return fmt.Errorf("read fact source %q: %w", ref.DocumentID, err)
				}
				bodies[ref.DocumentID] = body
			}
			if hashDocumentContent(body) != ref.Checksum {
				return &WikiError{409, "source_changed", fmt.Sprintf("fact source %q content has changed", ref.DocumentID)}
			}
			if strings.TrimSpace(ref.Quote) == "" || !strings.Contains(body, ref.Quote) {
				return &WikiError{422, "invalid_model_evidence", fmt.Sprintf("fact source %q quote is not an exact excerpt (fact #%d %s/%s, quote=%q)", ref.DocumentID, index+1, strings.TrimSpace(op.Entity), strings.TrimSpace(op.Attribute), truncateWikiErrorSnippet(ref.Quote, 80))}
			}
		}
	}
	return nil
}

// applyWikiFactOperations 在发布锁内执行原子事实状态迁移并记录伴生冲突告警；绝不修改 L1 顶层硬口径。
func applyWikiFactOperations(kb *model.KnowledgeBase, ops []model.WikiFactOperation, pageKeys map[string]string, seenPages map[string]bool) ([]string, map[string]string, error) {
	if len(ops) == 0 {
		return nil, map[string]string{}, nil
	}
	if err := validateWikiFactOperations(ops, *kb, pageKeys, seenPages); err != nil {
		return nil, nil, err
	}
	docs := make(map[string]model.Document, len(kb.Documents))
	for _, doc := range kb.Documents {
		docs[doc.ID] = doc
	}
	findFactIndex := func(id string) int {
		for i := range kb.Wiki.Facts {
			if kb.Wiki.Facts[i].ID == id {
				return i
			}
		}
		return -1
	}
	now := util.NowRFC3339()
	keyToID := map[string]string{}
	changed := make([]string, 0, len(ops)*2)
	changedSet := map[string]bool{}
	markChanged := func(id string) {
		if id != "" && !changedSet[id] {
			changedSet[id] = true
			changed = append(changed, id)
		}
	}

	for _, op := range ops {
		kind := strings.ToLower(strings.TrimSpace(op.Op))
		refs := dedupeWikiSourceRefs(op.SourceRefs)
		pageID := strings.TrimSpace(op.PageID)
		if mapped := pageKeys[pageID]; mapped != "" {
			pageID = mapped
		}
		targetID := strings.TrimSpace(op.TargetFactID)
		if mapped := keyToID[targetID]; mapped != "" {
			targetID = mapped
		}
		effectiveDate := inferWikiFactEffectiveDate(op.EffectiveDate, refs, docs)

		switch kind {
		case WikiFactOpAdd:
			fact := model.WikiFact{
				ID:            util.NextID("fact"),
				Entity:        strings.TrimSpace(op.Entity),
				Attribute:     strings.TrimSpace(op.Attribute),
				Statement:     strings.TrimSpace(op.Statement),
				Status:        WikiFactStatusActive,
				Freshness:     "fresh",
				EffectiveDate: effectiveDate,
				SourceRefs:    refs,
				PageID:        pageID,
				CreatedAt:     now,
				UpdatedAt:     now,
			}
			kb.Wiki.Facts = append(kb.Wiki.Facts, fact)
			if key := strings.TrimSpace(op.Key); key != "" {
				keyToID[key] = fact.ID
			}
			markChanged(fact.ID)

		case WikiFactOpConfirm:
			idx := findFactIndex(targetID)
			if idx < 0 {
				return nil, nil, &WikiError{409, "conflict", fmt.Sprintf("confirm target fact %q disappeared before publication", targetID)}
			}
			fact := kb.Wiki.Facts[idx]
			// 清掉原文已删除或已改版的旧引文，否则要点会一直被判为不可用；仍与当前原文一致的引文全部保留。
			retained := make([]model.WikiSourceRef, 0, len(fact.SourceRefs)+len(refs))
			for _, existing := range fact.SourceRefs {
				doc, exists := docs[existing.DocumentID]
				if !exists || doc.Wiki != nil || existing.Checksum != doc.ContentChecksum {
					continue
				}
				retained = append(retained, existing)
			}
			fact.SourceRefs = dedupeWikiSourceRefs(append(retained, refs...))
			fact.Freshness = "fresh"
			if pageID != "" && fact.PageID == "" {
				fact.PageID = pageID
			}
			if effectiveDate > fact.EffectiveDate {
				fact.EffectiveDate = effectiveDate
			}
			fact.UpdatedAt = now
			kb.Wiki.Facts[idx] = fact
			markChanged(fact.ID)

		case WikiFactOpSupersede:
			idx := findFactIndex(targetID)
			if idx < 0 || kb.Wiki.Facts[idx].Status != WikiFactStatusActive {
				return nil, nil, &WikiError{409, "conflict", fmt.Sprintf("supersede target fact %q is no longer active", targetID)}
			}
			targetDate := strings.TrimSpace(kb.Wiki.Facts[idx].EffectiveDate)
			if targetDate != "" && effectiveDate != "" && effectiveDate < targetDate {
				return nil, nil, &WikiError{422, "invalid_model_evidence", fmt.Sprintf("supersede effectiveDate %q is older than target fact %q effectiveDate %q; use conflict instead", effectiveDate, targetID, targetDate)}
			}
			newFact := model.WikiFact{
				ID:            util.NextID("fact"),
				Entity:        strings.TrimSpace(op.Entity),
				Attribute:     strings.TrimSpace(op.Attribute),
				Statement:     strings.TrimSpace(op.Statement),
				Status:        WikiFactStatusActive,
				Freshness:     "fresh",
				EffectiveDate: effectiveDate,
				SupersedesID:  targetID,
				SourceRefs:    refs,
				PageID:        pageID,
				CreatedAt:     now,
				UpdatedAt:     now,
			}
			if newFact.PageID == "" {
				newFact.PageID = kb.Wiki.Facts[idx].PageID
			}
			kb.Wiki.Facts[idx].Status = WikiFactStatusSuperseded
			kb.Wiki.Facts[idx].SupersededBy = newFact.ID
			kb.Wiki.Facts[idx].SupersededAt = effectiveDate
			kb.Wiki.Facts[idx].UpdatedAt = now
			kb.Wiki.Facts = append(kb.Wiki.Facts, newFact)
			if key := strings.TrimSpace(op.Key); key != "" {
				keyToID[key] = newFact.ID
			}
			markChanged(targetID)
			markChanged(newFact.ID)

		case WikiFactOpConflict:
			ruleID := strings.TrimSpace(op.ConflictRuleID)
			reason := strings.TrimSpace(op.Reason)
			if reason == "" {
				if ruleID != "" {
					reason = fmt.Sprintf("新资料事实与 L1 顶层硬口径 %s 冲突，已拦截自动覆盖并待人工裁决", ruleID)
				} else {
					reason = "发现多版本口径矛盾且无法确定覆盖关系，待人工裁决"
				}
			}
			conflictFact := model.WikiFact{
				ID:             util.NextID("fact"),
				Entity:         strings.TrimSpace(op.Entity),
				Attribute:      strings.TrimSpace(op.Attribute),
				Statement:      strings.TrimSpace(op.Statement),
				Status:         WikiFactStatusConflict,
				Freshness:      "fresh",
				EffectiveDate:  effectiveDate,
				ConflictRuleID: ruleID,
				ResolutionNote: reason,
				SourceRefs:     refs,
				PageID:         pageID,
				CreatedAt:      now,
				UpdatedAt:      now,
			}
			kb.Wiki.Facts = append(kb.Wiki.Facts, conflictFact)
			if key := strings.TrimSpace(op.Key); key != "" {
				keyToID[key] = conflictFact.ID
			}
			markChanged(conflictFact.ID)

			issueType := "suspected-contradiction"
			severity := "warning"
			factIDs := []string{conflictFact.ID}
			if targetID != "" {
				factIDs = append(factIDs, targetID)
			}
			var ruleIDs []string
			if ruleID != "" {
				issueType = "explicit-rule-conflict"
				severity = "high"
				ruleIDs = []string{ruleID}
			}
			var pageIDs []string
			if pageID != "" {
				pageIDs = []string{pageID}
			}
			mergeWikiIssue(kb, model.WikiIssue{
				Type:       issueType,
				PageIDs:    pageIDs,
				FactIDs:    factIDs,
				RuleIDs:    ruleIDs,
				SourceRefs: refs,
				Severity:   severity,
				Reason:     reason,
			})
		}
	}
	return changed, keyToID, nil
}

// syncWikiFactIndexes 按最新状态同步 L2 原子事实在 Qdrant 中的向量索引：
// active 且 fresh 的事实原子写入新代际并清理旧代际；superseded/conflict/archived 事实立即移出向量库。
func (s *AppService) syncWikiFactIndexes(kbID string, factIDs []string) error {
	for _, factID := range uniqueNonEmpty(factIDs) {
		if err := s.syncSingleWikiFactIndex(kbID, factID); err != nil {
			return err
		}
	}
	return nil
}

func (s *AppService) syncSingleWikiFactIndex(kbID, factID string) error {
	unlock := s.lockDocument(kbID, factID)
	defer unlock()

	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		return err
	}
	var target *model.WikiFact
	if kb.Wiki != nil {
		for i := range kb.Wiki.Facts {
			if kb.Wiki.Facts[i].ID == factID {
				copyFact := kb.Wiki.Facts[i]
				target = &copyFact
				break
			}
		}
	}

	if target == nil || !wikiFactUsable(kb, *target) {
		if err := s.deleteDocumentChunks(kbID, factID); err != nil {
			return err
		}
		if target != nil && target.IndexGeneration != "" {
			return s.commitWikiChange(kbID, func(current *model.KnowledgeBase) error {
				for i := range current.Wiki.Facts {
					if current.Wiki.Facts[i].ID == factID {
						current.Wiki.Facts[i].IndexGeneration = ""
						break
					}
				}
				return nil
			})
		}
		return nil
	}

	oldGen := target.IndexGeneration
	newGen := fmt.Sprintf("%d-%s", time.Now().UnixNano(), util.NextID("gen"))
	chunk := buildWikiFactChunk(kbID, *target, newGen)

	if s.qdrant != nil && s.qdrant.IsEnabled() {
		vectors, err := s.rag.EmbedTextsFresh(context.Background(), s.currentEmbeddingConfig(), chunkEmbeddingTexts([]DocumentChunk{chunk}), s.qdrantVectorSize())
		if err != nil {
			return err
		}
		if err := s.upsertDocumentChunks(kbID, []DocumentChunk{chunk}, vectors); err != nil {
			return err
		}
	}

	now := util.NowRFC3339()
	if err := s.commitWikiChange(kbID, func(current *model.KnowledgeBase) error {
		for i := range current.Wiki.Facts {
			if current.Wiki.Facts[i].ID == factID {
				if current.Wiki.Facts[i].Status != WikiFactStatusActive {
					return nil
				}
				current.Wiki.Facts[i].IndexGeneration = newGen
				current.Wiki.Facts[i].IndexedAt = now
				return nil
			}
		}
		return nil
	}); err != nil {
		return err
	}

	if s.qdrant != nil && s.qdrant.IsEnabled() && oldGen != "" && oldGen != newGen {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = s.qdrant.doJSON(ctx, http.MethodPost, "/collections/"+url.PathEscape(s.qdrant.CollectionName(kbID))+"/points/delete?wait=true", map[string]any{"filter": generationFilter(factID, oldGen)})
	}
	return nil
}

func buildWikiFactChunk(kbID string, fact model.WikiFact, indexGeneration string) DocumentChunk {
	name := strings.TrimSpace(fact.Entity)
	if attr := strings.TrimSpace(fact.Attribute); attr != "" {
		if name != "" {
			name += " · " + attr
		} else {
			name = attr
		}
	}
	return DocumentChunk{
		IndexGeneration:  indexGeneration,
		Kind:             "fact",
		SourceRefs:       fact.SourceRefs,
		ID:               fact.ID + "-chunk-0",
		KnowledgeBaseID:  kbID,
		DocumentID:       fact.ID,
		DocumentName:     name,
		Section:          fact.Entity,
		Text:             fact.Statement,
		Index:            0,
		UploadedAt:       fact.UpdatedAt,
		DocumentDate:     fact.EffectiveDate,
		FactEntity:       fact.Entity,
		FactAttribute:    fact.Attribute,
		FactSupersedesID: fact.SupersedesID,
	}
}

// WikiFacts 分页浏览本库 L2 原子事实；status 缺省返回 active，支持查看 superseded/conflict/archived/all。
func (s *AppService) WikiFacts(kbID, status, entity, query string, offset, limit int) (map[string]any, error) {
	status = strings.ToLower(strings.TrimSpace(status))
	if status == "" {
		status = WikiFactStatusActive
	}
	if !slices.Contains([]string{WikiFactStatusActive, WikiFactStatusSuperseded, WikiFactStatusConflict, WikiFactStatusArchived, "all"}, status) {
		return nil, &WikiError{400, "invalid_status", "invalid fact status"}
	}
	if offset < 0 || limit < 0 || limit > 100 {
		return nil, &WikiError{400, "invalid_page", "invalid cursor or limit"}
	}
	if limit == 0 {
		limit = 20
	}
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		return nil, err
	}
	entityFilter := strings.ToLower(strings.TrimSpace(entity))
	queryFilter := strings.ToLower(strings.TrimSpace(query))

	summary := map[string]int{
		WikiFactStatusActive:     0,
		WikiFactStatusSuperseded: 0,
		WikiFactStatusConflict:   0,
		WikiFactStatusArchived:   0,
	}
	items := []model.WikiFact{}
	if kb.Wiki != nil {
		for _, fact := range kb.Wiki.Facts {
			summary[fact.Status]++
			if status != "all" && fact.Status != status {
				continue
			}
			if entityFilter != "" && !strings.Contains(strings.ToLower(fact.Entity), entityFilter) {
				continue
			}
			if queryFilter != "" {
				haystack := strings.ToLower(strings.Join([]string{fact.ID, fact.Entity, fact.Attribute, fact.Statement}, " "))
				if !strings.Contains(haystack, queryFilter) {
					continue
				}
			}
			items = append(items, fact)
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Status != items[j].Status {
			return factStatusOrder(items[i].Status) < factStatusOrder(items[j].Status)
		}
		if items[i].Entity != items[j].Entity {
			return items[i].Entity < items[j].Entity
		}
		if items[i].Attribute != items[j].Attribute {
			return items[i].Attribute < items[j].Attribute
		}
		if items[i].EffectiveDate != items[j].EffectiveDate {
			return items[i].EffectiveDate > items[j].EffectiveDate
		}
		return items[i].ID < items[j].ID
	})
	if offset > len(items) {
		return nil, &WikiError{400, "invalid_page", "cursor exceeds fact count"}
	}
	end := min(offset+limit, len(items))
	next := ""
	if end < len(items) {
		next = strconv.Itoa(end)
	}
	return map[string]any{
		"items":      items[offset:end],
		"total":      len(items),
		"nextCursor": next,
		"summary":    summary,
	}, nil
}

// WikiFactDetail 读取单条 L2 原子事实及其演进链（前序被替代事实、后序替代事实、冲突的顶层规则）。
func (s *AppService) WikiFactDetail(kbID, factID string) (map[string]any, error) {
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		return nil, err
	}
	if kb.Wiki == nil {
		return nil, &WikiError{404, "not_found", "wiki fact not found"}
	}
	byID := make(map[string]model.WikiFact, len(kb.Wiki.Facts))
	for _, fact := range kb.Wiki.Facts {
		byID[fact.ID] = fact
	}
	fact, ok := byID[strings.TrimSpace(factID)]
	if !ok {
		return nil, &WikiError{404, "not_found", "wiki fact not found"}
	}
	missing := []string{}
	for _, ref := range fact.SourceRefs {
		exists := false
		for _, doc := range kb.Documents {
			if doc.ID == ref.DocumentID && doc.Wiki == nil {
				exists = true
				break
			}
		}
		if !exists {
			missing = append(missing, ref.DocumentID)
		}
	}
	result := map[string]any{
		"fact":           fact,
		"missingSources": missing,
	}
	if fact.SupersedesID != "" {
		if prev, exists := byID[fact.SupersedesID]; exists {
			result["supersedes"] = prev
		}
	}
	if fact.SupersededBy != "" {
		if next, exists := byID[fact.SupersededBy]; exists {
			result["supersededBy"] = next
		}
	}
	if fact.ConflictRuleID != "" {
		for _, rule := range kb.ExplicitRules {
			if rule.ID == fact.ConflictRuleID {
				result["conflictRule"] = rule
				break
			}
		}
	}
	return result, nil
}

// UpdateWikiFact 人工裁决、修正或停用单条 L2 原子事实，并即时同步其向量索引。
func (s *AppService) UpdateWikiFact(kbID, factID, status, reason, statement, entity, attribute, effectiveDate string) (model.WikiFact, error) {
	factID = strings.TrimSpace(factID)
	status = strings.ToLower(strings.TrimSpace(status))
	reason = strings.TrimSpace(reason)
	statement = strings.TrimSpace(statement)
	entity = strings.TrimSpace(entity)
	attribute = strings.TrimSpace(attribute)
	effectiveDate = strings.TrimSpace(effectiveDate)

	if factID == "" || reason == "" {
		return model.WikiFact{}, &WikiError{400, "invalid_input", "factId and reason are required"}
	}
	if status != "" && !slices.Contains([]string{WikiFactStatusActive, WikiFactStatusSuperseded, WikiFactStatusConflict, WikiFactStatusArchived}, status) {
		return model.WikiFact{}, &WikiError{400, "invalid_status", "invalid fact status"}
	}
	if effectiveDate != "" && (!reISOFileDate.MatchString(effectiveDate) || len(effectiveDate) != 10) {
		return model.WikiFact{}, &WikiError{400, "invalid_input", "effectiveDate must be YYYY-MM-DD"}
	}
	if utf8.RuneCountInString(entity) > maxFactEntityRunes || utf8.RuneCountInString(attribute) > maxFactAttributeRunes || utf8.RuneCountInString(statement) > maxFactStatementRunes {
		return model.WikiFact{}, &WikiError{400, "invalid_input", "fact field exceeds length limit"}
	}

	var updated model.WikiFact
	err := s.commitWikiChange(kbID, func(kb *model.KnowledgeBase) error {
		for i := range kb.Wiki.Facts {
			if kb.Wiki.Facts[i].ID != factID {
				continue
			}
			fact := &kb.Wiki.Facts[i]
			prevStatus := fact.Status
			if status != "" {
				fact.Status = status
			}
			if statement != "" {
				fact.Statement = statement
			}
			if entity != "" {
				fact.Entity = entity
			}
			if attribute != "" {
				fact.Attribute = attribute
			}
			if effectiveDate != "" {
				fact.EffectiveDate = effectiveDate
			}
			fact.ResolutionNote = reason
			fact.UpdatedAt = util.NowRFC3339()
			updated = *fact
			if prevStatus == WikiFactStatusConflict && (fact.Status == WikiFactStatusActive || fact.Status == WikiFactStatusArchived || fact.Status == WikiFactStatusSuperseded) {
				for j := range kb.Wiki.Issues {
					issue := &kb.Wiki.Issues[j]
					if issue.Status != "open" {
						continue
					}
					if issue.Type != "explicit-rule-conflict" && issue.Type != "suspected-contradiction" {
						continue
					}
					if !slices.Contains(issue.FactIDs, fact.ID) {
						continue
					}
					issue.Status = "resolved"
					issue.Reason = reason
					issue.EvidenceFingerprint = wikiIssueEvidenceFingerprint(*kb, *issue)
				}
			}
			return nil
		}
		return &WikiError{404, "not_found", "wiki fact not found"}
	})
	if err != nil {
		return model.WikiFact{}, err
	}
	if err := s.syncWikiFactIndexes(kbID, []string{factID}); err != nil {
		return updated, err
	}
	if detail, detailErr := s.WikiFactDetail(kbID, factID); detailErr == nil {
		if latest, ok := detail["fact"].(model.WikiFact); ok {
			updated = latest
		}
	}
	return updated, nil
}

// PromoteWikiFactToExplicitRule 将一条已验证且活跃的 L2 原子事实一键升格为 L1 顶层现行硬口径。
func (s *AppService) PromoteWikiFactToExplicitRule(kbID, factID, module, title string, priority int, confirmedBy, supersedesRuleID string) (model.ExplicitRule, model.WikiFact, bool, error) {
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		return model.ExplicitRule{}, model.WikiFact{}, false, err
	}
	if kb.Wiki == nil {
		return model.ExplicitRule{}, model.WikiFact{}, false, &WikiError{404, "not_found", "wiki fact not found"}
	}
	var target *model.WikiFact
	for i := range kb.Wiki.Facts {
		if kb.Wiki.Facts[i].ID == strings.TrimSpace(factID) {
			copyFact := kb.Wiki.Facts[i]
			target = &copyFact
			break
		}
	}
	if target == nil {
		return model.ExplicitRule{}, model.WikiFact{}, false, &WikiError{404, "not_found", "wiki fact not found"}
	}
	if target.Status != WikiFactStatusActive || target.Freshness != "fresh" {
		return model.ExplicitRule{}, model.WikiFact{}, false, &WikiError{409, "fact_not_active", "only active and fresh facts can be promoted to explicit rules"}
	}

	if strings.TrimSpace(module) == "" {
		module = target.Entity
	}
	if strings.TrimSpace(title) == "" {
		title = target.Attribute
	}
	if strings.TrimSpace(confirmedBy) == "" {
		confirmedBy = "fact-promotion"
	}
	sourceDocIDs := make([]string, 0, len(target.SourceRefs))
	for _, ref := range target.SourceRefs {
		if ref.DocumentID != "" {
			sourceDocIDs = append(sourceDocIDs, ref.DocumentID)
		}
	}
	ruleBody := target.Statement
	if utf8.RuneCountInString(ruleBody) > maxExplicitRuleBodyRunes {
		runes := []rune(ruleBody)
		ruleBody = string(runes[:maxExplicitRuleBodyRunes])
	}
	rule, created, err := s.UpsertExplicitRule(kbID, model.ExplicitRuleUpsertRequest{
		Module:        module,
		Title:         title,
		Rule:          ruleBody,
		Priority:      priority,
		EffectiveDate: target.EffectiveDate,
		SourceDocIDs:  sourceDocIDs,
		ConfirmedBy:   confirmedBy,
		SupersedesID:  supersedesRuleID,
	})
	if err != nil {
		return model.ExplicitRule{}, *target, false, err
	}
	return rule, *target, created, nil
}

func factStatusOrder(status string) int {
	switch status {
	case WikiFactStatusActive:
		return 0
	case WikiFactStatusConflict:
		return 1
	case WikiFactStatusSuperseded:
		return 2
	default:
		return 3
	}
}

func factSourceDocIDs(refs []model.WikiSourceRef) []string {
	if len(refs) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(refs))
	ids := make([]string, 0, len(refs))
	for _, ref := range refs {
		id := strings.TrimSpace(ref.DocumentID)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}
