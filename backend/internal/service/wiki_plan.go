package service

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

const (
	// wikiBatchSourceRunes 收紧单批进入综合阶段的来源体积，避免长文单次 plan 生成过大 JSON 触发超时。
	wikiBatchSourceRunes = 10000
	// wikiWorkingDraftFreezeRunes 累计草稿接近该大小时提前封存当前主题组，防止多批文档尾批膨胀。
	wikiWorkingDraftFreezeRunes = 18000
	// wikiPlanBaselineLimitRunes 为已有知识页基线预留的上限，确保为 activeFacts 与指令留出余量。
	wikiPlanBaselineLimitRunes = 42000
	// wikiPlanSoftPayloadRunes 留出 4000 字符安全缓冲，避免 activeFacts 触碰 60000 字符硬上限。
	wikiPlanSoftPayloadRunes = 56000
	// wikiPlanHardPayloadRunes 单次 plan 请求体字符硬上限。
	wikiPlanHardPayloadRunes = 60000
	// wikiActiveFactsBudgetRunes 单批带入模型的活跃原子事实字符预算上限。
	wikiActiveFactsBudgetRunes = 14000
	// wikiActiveFactsMaxCount 单批带入模型的活跃原子事实数量上限。
	wikiActiveFactsMaxCount = 60
)

// compileWikiBatches 按事实段分批综合，草稿只在内存中合并，全部通过后才统一发布。
// 当前工作稿和可容纳的完整基线进入模型；较大主题保留在服务端，后续生成关联页。
// 不裁剪来源或已完成草稿，不放宽发布冲突检查，全部批次成功后才返回发布计划。
func (s *AppService) compileWikiBatches(job *model.WikiJob, config model.ChatModelConfig, kb model.KnowledgeBase, sources []wikiSourceInput, directory []map[string]any, selected map[string]bool, semanticFactRank map[string]int) (model.WikiPlan, error) {
	evidenceLookup := map[string]model.WikiSourceRef{}
	for _, source := range sources {
		for _, ev := range source.Evidences {
			evidenceLookup[ev.EvidenceID] = model.WikiSourceRef{
				DocumentID: source.DocumentID,
				Checksum:   source.Checksum,
				Quote:      ev.Quote,
			}
		}
	}
	batches := [][]wikiSourceInput{{}}
	size := 0
	for _, source := range sources {
		encoded, err := json.Marshal(source)
		if err != nil {
			return model.WikiPlan{}, err
		}
		length := utf8.RuneCount(encoded)
		if size > 0 && size+length > wikiBatchSourceRunes {
			batches = append(batches, nil)
			size = 0
		}
		batches[len(batches)-1] = append(batches[len(batches)-1], source)
		size += length
	}
	job.TotalBatches, job.ProcessedBatches = len(batches), 0
	// workingKB 仅在内存中投影已通过校验的批次草稿页与原子事实，绝不回写持久化 kb 快照。
	workingKB := cloneKnowledgeBaseForWorking(kb)
	plan := model.WikiPlan{Pages: []model.WikiPageChange{}}
	// 已完成的主题留在服务端，后续上下文只携带当前工作稿，发布时再合成整批。
	frozen := model.WikiPlan{Pages: []model.WikiPageChange{}}
	protected := map[string]map[string]any{}
	freezeDraft := func() {
		for _, page := range plan.Pages {
			id := page.PageID
			if id == "" {
				id = page.Key
			}
			protected[id] = map[string]any{"pageId": page.PageID, "key": page.Key, "title": page.Title, "reason": "已完成主题，后续内容请创建关联专题页"}
		}
		frozen.Pages = append(frozen.Pages, plan.Pages...)
		frozen.Facts = append(frozen.Facts, plan.Facts...)
		frozen.Issues = append(frozen.Issues, plan.Issues...)
		plan = model.WikiPlan{Pages: []model.WikiPageChange{}}
	}
	for batchIndex, batch := range batches {
		// 估算本批完整工作稿及其原始基线；接近预算时自动结束当前主题组。
		working, err := json.Marshal(plan)
		if err != nil {
			return plan, err
		}
		workingSize := utf8.RuneCount(working)
		for _, page := range plan.Pages {
			if page.PageID == "" {
				continue
			}
			for _, doc := range kb.Documents {
				if doc.ID == page.PageID {
					body, err := os.ReadFile(doc.Path)
					if err != nil {
						return plan, err
					}
					metadata, err := json.Marshal(doc.Wiki.SourceRefs)
					if err != nil {
						return plan, err
					}
					workingSize += utf8.RuneCount(body) + utf8.RuneCount(metadata)
				}
			}
		}
		if workingSize > wikiWorkingDraftFreezeRunes || len(plan.Pages) >= 12 {
			freezeDraft()
		}
		previous := plan
		pages := []map[string]any{}
		read := map[string]bool{}
		// 已进入草稿的页面仍携带完整原始基线；其他关联页由剩余预算决定是否预读。
		required := map[string]bool{}
		if job.TargetPageID != "" {
			required[job.TargetPageID] = true
		}
		for _, page := range previous.Pages {
			if page.PageID != "" {
				required[page.PageID] = true
			}
		}
		explicitRules := make([]map[string]any, 0)
		for _, rule := range kb.ExplicitRules {
			if rule.Status != ExplicitRuleStatusActive {
				continue
			}
			explicitRules = append(explicitRules, map[string]any{
				"ruleId":        rule.ID,
				"module":        rule.Module,
				"title":         rule.Title,
				"rule":          rule.Rule,
				"effectiveDate": rule.EffectiveDate,
			})
		}
		batchWikiRank, batchFactRank, err := s.retrieveWikiBatchRecall(kb, batch)
		if err != nil {
			return plan, err
		}
		batchSelected := make(map[string]bool, len(selected)+len(batchWikiRank))
		for id, ok := range selected {
			if ok {
				batchSelected[id] = true
			}
		}
		for id := range batchWikiRank {
			batchSelected[id] = true
		}
		effectiveFactRank := make(map[string]int, len(semanticFactRank)+len(batchFactRank))
		for id, rank := range semanticFactRank {
			effectiveFactRank[id] = rank
		}
		for id, rank := range batchFactRank {
			if prev, exists := effectiveFactRank[id]; !exists || rank < prev {
				effectiveFactRank[id] = rank
			}
		}
		payload := map[string]any{"sources": batch, "directory": directory, "relatedPages": pages, "activeFacts": []map[string]any{}, "explicitRules": explicitRules, "previousPlan": previous, "protectedPages": protected, "batch": batchIndex + 1, "batchCount": len(batches), "captureText": job.CaptureText, "targetPageId": job.TargetPageID}
		batchDocIDs := make(map[string]bool, len(batch))
		for _, src := range batch {
			batchDocIDs[src.DocumentID] = true
		}
		// refreshActiveFacts 按本批相关性及剩余容量预算裁剪 activeFacts，避免大库事实数把请求体顶爆。
		refreshActiveFacts := func() error {
			payload["activeFacts"] = []map[string]any{}
			baseEncoded, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			remaining := wikiPlanSoftPayloadRunes - utf8.RuneCount(baseEncoded)
			budget := min(wikiActiveFactsBudgetRunes, remaining)
			payload["activeFacts"] = selectWikiActiveFactsForBatch(workingKB, batch, batchDocIDs, read, batchSelected, effectiveFactRank, budget, wikiActiveFactsMaxCount)
			return nil
		}
		// loadBaseline 在发送前读完整正文；目录身份不能当作已读基线。
		loadBaseline := func(id string) error {
			if read[id] || protected[id] != nil {
				return nil
			}
			for _, doc := range kb.Documents {
				if doc.ID != id || doc.Wiki == nil {
					continue
				}
				body, err := os.ReadFile(doc.Path)
				if err != nil {
					return err
				}
				pages = append(pages, map[string]any{
					"pageId":       id,
					"title":        doc.Name,
					"baseRevision": doc.Wiki.Revision,
					"updatedAt":    doc.Wiki.UpdatedAt,
					"markdown":     string(body),
					"sourceRefs":   dedupeWikiSourceRefs(doc.Wiki.SourceRefs),
					"links":        doc.Wiki.Links,
				})
				payload["relatedPages"] = pages
				// 校验基线容量时临时置空 activeFacts，防止已有事实挤占基线页预算。
				savedFacts := payload["activeFacts"]
				payload["activeFacts"] = []map[string]any{}
				encoded, err := json.Marshal(payload)
				payload["activeFacts"] = savedFacts
				if err != nil {
					return err
				}
				if utf8.RuneCount(encoded) > wikiPlanBaselineLimitRunes {
					// 完整旧页装不下时禁止覆盖；模型用本批原始证据生成关联专题。
					pages = pages[:len(pages)-1]
					payload["relatedPages"] = pages
					protected[id] = map[string]any{"pageId": id, "title": doc.Name, "reason": "完整基线超过本批容量，保留旧页并创建关联专题页"}
					return nil
				}
				read[id] = true
				return nil
			}
			return fmt.Errorf("unknown wiki page %q", id)
		}
		for id := range required {
			if err := loadBaseline(id); err != nil {
				return plan, err
			}
		}
		// 优先加载与本批来源直接共享血缘或标题命中的已有页，其次按本批语义召回排名加载，防止无关大页抢占容量把目标合并页挤进 protectedPages。
		prioritized := make([]string, 0, len(batchSelected))
		secondary := make([]string, 0, len(batchSelected))
		for _, doc := range kb.Documents {
			if !batchSelected[doc.ID] || read[doc.ID] || doc.Wiki == nil {
				continue
			}
			direct := false
			for _, ref := range doc.Wiki.SourceRefs {
				if batchDocIDs[ref.DocumentID] {
					direct = true
					break
				}
			}
			if !direct {
				for _, src := range batch {
					if strings.Contains(src.Name, doc.Name) || strings.Contains(doc.Name, src.Name) {
						direct = true
						break
					}
				}
			}
			if direct {
				prioritized = append(prioritized, doc.ID)
			} else {
				secondary = append(secondary, doc.ID)
			}
		}
		if len(batchWikiRank) > 0 && len(secondary) > 1 {
			sort.SliceStable(secondary, func(i, j int) bool {
				ri, oki := batchWikiRank[secondary[i]]
				rj, okj := batchWikiRank[secondary[j]]
				if oki != okj {
					return oki
				}
				if oki && ri != rj {
					return ri < rj
				}
				return false
			})
		}
		for _, id := range append(prioritized, secondary...) {
			if err := loadBaseline(id); err != nil {
				return plan, err
			}
		}
		if err := refreshActiveFacts(); err != nil {
			return plan, err
		}
		instruction := wikiRules + "\n当前按批读取来源（sources 已按 documentDate 升序排列，并附 sourceRole）。当 sources 条目提供 evidences 列表时，pages 与 facts 的 sourceRefs 优先直接填写 {\"evidenceId\":\"ev-...\"}，由服务端自动回填完整 documentId、checksum 与逐字原文，无需手抄长引文；短文无 evidences 时再填写原文连续 quote。activeFacts 为与本批最相关的现行 L2 原子事实（大库已按相关性与预算筛选），explicitRules 为只读 L1 顶层硬口径（严禁改写，若矛盾必须输出 op=\"conflict\" 并附 conflictRuleId）。previousPlan 是当前主题组的已校验页面草稿：若本批修改其中页面请保留其 pageId/key 并合并正文，前序批次已核验的页面 sourceRefs、未改动的旧草稿页以及前批已提交的 facts/issues 均由服务端自动保底保留，本批只需专注输出本批新增或更新的页面与事实迁移，无需重复抄写前批事实。同业务模块优先复用 relatedPages 已有常青页原地演化，并同步在 facts 中输出精确的 add/confirm/supersede/conflict 原子事实迁移（局部变更只 supersede 被替代的单条 factId，保留其余事实 active）。protectedPages 中的页面完整保存在服务端，本批不可修改，也不要重复返回。仅 relatedPages 提供了可修改的完整基线。需要其他页面时只返回 {\"readPageIds\":[\"页面ID\"]}，读取后再输出计划。每次最多输出15页、40条事实迁移，新页面key与事实key须带本批batch编号，避免跨批同键冲突。"
		corrections, reads := 0, 0
		for {
			encoded, err := json.Marshal(payload)
			if err != nil {
				return plan, err
			}
			if utf8.RuneCount(encoded) > wikiPlanHardPayloadRunes {
				return plan, fmt.Errorf("本批目录或来源超过自动整理容量，未发布任何草稿")
			}
			job.Stage, job.TotalPages, job.CheckedPages = "plan", len(directory), len(read)
			job.TotalBatches, job.ProcessedBatches = len(batches), batchIndex
			text, err := s.wikiModelText(job, config, instruction, string(encoded))
			if err != nil {
				return plan, err
			}
			var request struct {
				ReadPageIDs []string `json:"readPageIds"`
			}
			_ = json.Unmarshal([]byte(strings.TrimSpace(text)), &request)
			candidate, validationErr := parseWikiPlan(text)
			// 模型直接返回未读页的改动时，也先补读再让它重做，绝不发布该候选结果。
			if validationErr == nil {
				for _, page := range candidate.Pages {
					identity := page.PageID
					if identity == "" {
						identity = page.Key
					}
					if protected[identity] != nil {
						validationErr = fmt.Errorf("page %q is protected; create a linked topic page with a distinct title and key", page.Title)
						break
					}
					if page.PageID != "" && !read[page.PageID] {
						request.ReadPageIDs = append(request.ReadPageIDs, page.PageID)
					}
				}
			}
			if len(request.ReadPageIDs) > 0 {
				if reads >= 2 {
					return plan, fmt.Errorf("模型连续请求额外基线，已达到本批两次补读上限")
				}
				for _, id := range request.ReadPageIDs {
					if err := loadBaseline(id); err != nil {
						return plan, err
					}
				}
				if err := refreshActiveFacts(); err != nil {
					return plan, err
				}
				reads++
				instruction += "\n请求页面的读取结果已更新：relatedPages 包含可修改的完整基线，baseRevision 使用其版本；protectedPages 标记本批不可修改的页面，请创建关联专题页。"
				continue
			}
			if validationErr == nil && len(candidate.Pages) > 15 {
				validationErr = fmt.Errorf("one source batch must produce at most 15 topic pages")
			}
			if validationErr == nil && len(candidate.Facts) > maxFactsPerBatch {
				validationErr = fmt.Errorf("one source batch must produce at most %d fact operations", maxFactsPerBatch)
			}
			if validationErr == nil {
				for _, page := range candidate.Pages {
					if page.PageID == "" && len([]rune(page.Markdown)) > 16000 {
						validationErr = fmt.Errorf("new page %q is too large; split its complete content into linked topic pages", page.Title)
						break
					}
					for _, saved := range frozen.Pages {
						if page.Title == saved.Title {
							validationErr = fmt.Errorf("page %q is already preserved; choose a distinct topic title", page.Title)
							break
						}
					}
				}
			}
			if validationErr == nil {
				validationErr = resolveAndCanonicalizeWikiPlanSources(&candidate, kb.Documents, evidenceLookup)
			}
			if validationErr == nil {
				mergeWikiPreviousPlanPages(&candidate, previous)
				validationErr = validateWikiPlanSources(candidate, kb.Documents)
			}
			candidatePageKeys := map[string]string{}
			candidateSeenPages := map[string]bool{}
			if validationErr == nil {
				for _, page := range append(append([]model.WikiPageChange{}, frozen.Pages...), candidate.Pages...) {
					id := page.PageID
					if id == "" {
						id = page.Key
					}
					if page.Key != "" {
						candidatePageKeys[page.Key] = id
					}
					if id != "" {
						candidateSeenPages[id] = true
					}
				}
			}
			if validationErr == nil && len(candidate.Facts) > 0 {
				cumulativeFacts := make([]model.WikiFactOperation, 0, len(frozen.Facts)+len(candidate.Facts))
				cumulativeFacts = append(cumulativeFacts, frozen.Facts...)
				cumulativeFacts = append(cumulativeFacts, candidate.Facts...)
				validationErr = validateWikiFactOperations(cumulativeFacts, kb, candidatePageKeys, candidateSeenPages)
			}
			if validationErr == nil && len(candidate.Issues) > 0 {
				issueCheckKB := cloneKnowledgeBaseForWorking(workingKB)
				upsertWorkingDraftPages(&issueCheckKB, candidate.Pages)
				projectWikiFactOperations(&issueCheckKB, candidate.Facts, candidatePageKeys)
				for _, issue := range candidate.Issues {
					resolved := issue
					if len(issue.PageIDs) > 0 {
						resolved.PageIDs = append([]string(nil), issue.PageIDs...)
						for i, id := range resolved.PageIDs {
							if mapped := candidatePageKeys[id]; mapped != "" {
								resolved.PageIDs[i] = mapped
							}
						}
					}
					if err := validateWikiIssue(issueCheckKB, resolved); err != nil {
						validationErr = err
						break
					}
				}
			}
			if validationErr == nil {
				for _, page := range candidate.Pages {
					if page.PageID != "" && page.BaseRevision != job.BaseRevisions[page.PageID] {
						validationErr = fmt.Errorf("page %s baseRevision must be %d", page.PageID, job.BaseRevisions[page.PageID])
						break
					}
				}
			}
			if validationErr == nil {
				for _, old := range previous.Pages {
					found := false
					for _, next := range candidate.Pages {
						if (old.PageID != "" && old.PageID == next.PageID) || (old.PageID == "" && old.Key == next.Key && old.Title == next.Title) {
							found = true
							// 前批已经验证的证据必须保留，防止合并时只剩最后一批来源。
							for _, ref := range old.SourceRefs {
								preserved := false
								for _, current := range next.SourceRefs {
									if current.DocumentID == ref.DocumentID && current.Checksum == ref.Checksum && current.Quote == ref.Quote {
										preserved = true
										break
									}
								}
								if !preserved {
									validationErr = fmt.Errorf("previousPlan page %q must retain its verified source evidence", old.Title)
									break
								}
							}
							break
						}
					}
					if !found {
						validationErr = fmt.Errorf("previousPlan page %q must be preserved", old.Title)
						break
					}
				}
			}
			if validationErr == nil {
				// 本批通过校验的页面元数据与原子事实投影到内存 workingKB，供后续批次感知；
				// 原子事实与问题直接转入服务端 frozen 累加池，不塞回 previousPlan，避免后续批次重复抄写膨胀上下文。
				upsertWorkingDraftPages(&workingKB, candidate.Pages)
				projectWikiFactOperations(&workingKB, candidate.Facts, candidatePageKeys)
				frozen.Facts = append(frozen.Facts, candidate.Facts...)
				frozen.Issues = append(frozen.Issues, candidate.Issues...)
				candidate.Facts = nil
				candidate.Issues = nil
				plan = candidate
				job.ProcessedBatches = batchIndex + 1
				if err := s.saveWikiJob(*job); err != nil {
					return plan, err
				}
				break
			}
			if business, ok := validationErr.(*WikiError); ok && business.Code != "invalid_model_evidence" && business.Code != "invalid_issue" {
				return plan, validationErr
			}
			maxCorrections := 1
			if business, ok := validationErr.(*WikiError); ok && business.Code == "invalid_model_evidence" {
				maxCorrections = 2
			}
			if corrections >= maxCorrections {
				return plan, fmt.Errorf("wiki plan still invalid after correction: %w", validationErr)
			}
			corrections++
			instruction += "\n上次输出未通过格式或来源检查：" + validationErr.Error() + "。请重点修正上述报错项（若来源含 evidences 列表，sourceRefs 请直接填写 {\"evidenceId\":\"ev-...\"} 避免手抄误差），并根据本次输入重新生成完整计划。"
		}
	}
	// 合并服务端保留的完整主题与最后工作稿，一次发布，任何失败都不发布中间结果。
	plan.Pages = append(frozen.Pages, plan.Pages...)
	plan.Facts = append(frozen.Facts, plan.Facts...)
	plan.Issues = append(frozen.Issues, plan.Issues...)
	if job.Kind == "capture" && len(job.DocumentIDs) == 0 {
		for _, page := range plan.Pages {
			if page.PageType != "question" || len(page.SourceRefs) != 0 {
				return plan, fmt.Errorf("an answer without verified sources may only create questions")
			}
		}
	}
	job.Stage = "validate"
	return plan, s.saveWikiJob(*job)
}

// selectWikiActiveFactsForBatch 按与本批来源的相关性（同源 > 已读/关联页 > 语义召回 > 实体属性词面命中 > 最新补充）筛选活跃原子事实，
// 并在字符预算与条数上限内打包，确保大知识库不会因全量 activeFacts 顶爆 60000 字符容量或拖慢单次综合。
func selectWikiActiveFactsForBatch(kb model.KnowledgeBase, batch []wikiSourceInput, batchDocIDs map[string]bool, readPages map[string]bool, selectedPages map[string]bool, semanticFactRank map[string]int, budgetRunes int, maxFacts int) []map[string]any {
	if kb.Wiki == nil || len(kb.Wiki.Facts) == 0 || budgetRunes <= 0 || maxFacts <= 0 {
		return []map[string]any{}
	}
	var batchTextBuilder strings.Builder
	for _, src := range batch {
		batchTextBuilder.WriteString(src.Name)
		batchTextBuilder.WriteByte('\n')
		batchTextBuilder.WriteString(src.searchText())
		batchTextBuilder.WriteByte('\n')
	}
	batchText := batchTextBuilder.String()
	batchTextLower := strings.ToLower(batchText)
	batchTokens := buildWikiLexicalTokenSet(batchText)

	type scoredFact struct {
		fact  model.WikiFact
		score int
	}
	candidates := make([]scoredFact, 0, len(kb.Wiki.Facts))
	for _, fact := range kb.Wiki.Facts {
		if fact.Status != WikiFactStatusActive || strings.TrimSpace(fact.ID) == "" {
			continue
		}
		// 本批来源自己的旧事实即使已过期也要交给模型确认或取代，否则原文修订后新旧口径会并存；其余过期事实不进入提示。
		fromBatch := slices.ContainsFunc(fact.SourceRefs, func(ref model.WikiSourceRef) bool { return batchDocIDs[ref.DocumentID] })
		if !fromBatch && !wikiFactUsable(kb, fact) {
			continue
		}
		score := 0
		if fromBatch {
			score = 400
		}
		if fact.PageID != "" {
			if readPages[fact.PageID] {
				score = max(score, 300)
			} else if selectedPages[fact.PageID] {
				score = max(score, 250)
			}
		}
		if rank, ok := semanticFactRank[fact.ID]; ok {
			semanticScore := 220 - rank
			if semanticScore < 160 {
				semanticScore = 160
			}
			score = max(score, semanticScore)
		}
		lexicalHits := 0
		if entity := strings.ToLower(strings.TrimSpace(fact.Entity)); utf8.RuneCountInString(entity) >= 2 && strings.Contains(batchTextLower, entity) {
			lexicalHits += 2
		}
		if attr := strings.ToLower(strings.TrimSpace(fact.Attribute)); utf8.RuneCountInString(attr) >= 2 && strings.Contains(batchTextLower, attr) {
			lexicalHits++
		}
		if lexicalHits > 0 {
			score += 80 + lexicalHits*10
		}
		if len(batchTokens) > 0 {
			tokenScore := scoreWikiFactTokenOverlap(fact, batchTokens)
			if tokenScore > 0 {
				score += tokenScore
			}
		}
		candidates = append(candidates, scoredFact{fact: fact, score: score})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].fact.EffectiveDate != candidates[j].fact.EffectiveDate {
			return candidates[i].fact.EffectiveDate > candidates[j].fact.EffectiveDate
		}
		if candidates[i].fact.UpdatedAt != candidates[j].fact.UpdatedAt {
			return candidates[i].fact.UpdatedAt > candidates[j].fact.UpdatedAt
		}
		return candidates[i].fact.ID > candidates[j].fact.ID
	})

	picked := make([]map[string]any, 0, min(len(candidates), maxFacts))
	usedRunes := 2 // JSON "[]"
	for _, item := range candidates {
		if len(picked) >= maxFacts {
			break
		}
		entry := map[string]any{
			"factId":        item.fact.ID,
			"entity":        item.fact.Entity,
			"attribute":     item.fact.Attribute,
			"statement":     item.fact.Statement,
			"effectiveDate": item.fact.EffectiveDate,
			"pageId":        item.fact.PageID,
			"sourceDocIds":  factSourceDocIDs(item.fact.SourceRefs),
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			continue
		}
		entryRunes := utf8.RuneCount(encoded) + 1
		if usedRunes+entryRunes > budgetRunes {
			if budgetRunes-usedRunes < 80 {
				break
			}
			continue
		}
		picked = append(picked, entry)
		usedRunes += entryRunes
	}
	return picked
}

var wikiLexicalEnglishStopwords = map[string]struct{}{
	"the": {}, "and": {}, "for": {}, "with": {}, "from": {}, "that": {}, "this": {},
	"are": {}, "was": {}, "were": {}, "will": {}, "have": {}, "has": {}, "had": {},
	"not": {}, "but": {}, "can": {}, "into": {}, "per": {}, "via": {}, "use": {},
	"used": {}, "all": {}, "any": {}, "its": {}, "our": {}, "you": {}, "your": {},
	"been": {}, "also": {}, "only": {}, "when": {}, "than": {}, "then": {}, "each": {},
}

// buildWikiLexicalTokenSet 复用稀疏分词器提取高区分度词元（中文 bigram 与英文/数字词），
// 过滤单汉字与常见英文虚词，避免大批量无关事实因单字巧合获得虚假得分。
func buildWikiLexicalTokenSet(text string) map[string]struct{} {
	tokens := splitSparseTokens(text)
	if len(tokens) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		if isSingleCJKToken(token) || utf8.RuneCountInString(token) < 2 {
			continue
		}
		if _, stop := wikiLexicalEnglishStopwords[token]; stop {
			continue
		}
		set[token] = struct{}{}
	}
	return set
}

func countWikiFieldTokenOverlap(text string, batchTokens map[string]struct{}) int {
	if strings.TrimSpace(text) == "" || len(batchTokens) == 0 {
		return 0
	}
	tokens := splitSparseTokens(text)
	if len(tokens) == 0 {
		return 0
	}
	matched := make(map[string]struct{}, 8)
	for _, token := range tokens {
		if isSingleCJKToken(token) || utf8.RuneCountInString(token) < 2 {
			continue
		}
		if _, ok := batchTokens[token]; ok {
			matched[token] = struct{}{}
		}
	}
	return len(matched)
}

// scoreWikiFactTokenOverlap 计算事实 Entity/Attribute/Statement 与当前批次正文的稀疏词元重合得分，
// 使同义改写、泛化文件名或同任务前批未入向量库的事实仍能获得正分进入 activeFacts。
func scoreWikiFactTokenOverlap(fact model.WikiFact, batchTokens map[string]struct{}) int {
	if len(batchTokens) == 0 {
		return 0
	}
	entityScore := min(countWikiFieldTokenOverlap(fact.Entity, batchTokens)*12, 36)
	attrScore := min(countWikiFieldTokenOverlap(fact.Attribute, batchTokens)*10, 30)
	stmtScore := min(countWikiFieldTokenOverlap(fact.Statement, batchTokens)*4, 24)
	total := entityScore + attrScore + stmtScore
	if total > 75 {
		return 75
	}
	return total
}

// dedupeWikiSourceRefs 去除同一页面内完全重复的来源引文条目，防止重复引文无限滚雪球。
func dedupeWikiSourceRefs(refs []model.WikiSourceRef) []model.WikiSourceRef {
	if len(refs) <= 1 {
		return refs
	}
	seen := make(map[string]struct{}, len(refs))
	result := make([]model.WikiSourceRef, 0, len(refs))
	for _, ref := range refs {
		key := ref.DocumentID + "|" + ref.Checksum + "|" + ref.Quote
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		result = append(result, ref)
	}
	return result
}

// mergeWikiPreviousPlanPages 在多批长文合并时由服务端保底保留前批已核验的页面证据与未改动页面：
// 1) 同页更新时自动将前批已核验的 SourceRefs 与本批 SourceRefs 合并去重，并补齐遗漏的 Key；
// 2) 模型未重复回吐的未改动前批页面自动顺延保留，避免因最后几批遗漏抄写导致整批作废。
func mergeWikiPreviousPlanPages(candidate *model.WikiPlan, previous model.WikiPlan) {
	if len(previous.Pages) == 0 {
		return
	}
	carried := make([]model.WikiPageChange, 0)
	for _, old := range previous.Pages {
		matchedIndex := -1
		for i := range candidate.Pages {
			next := candidate.Pages[i]
			if old.PageID != "" && old.PageID == next.PageID {
				matchedIndex = i
				break
			}
			if old.PageID == "" && next.PageID == "" {
				if (old.Key != "" && old.Key == next.Key) ||
					strings.EqualFold(strings.TrimSpace(old.Title), strings.TrimSpace(next.Title)) {
					matchedIndex = i
					break
				}
			}
		}
		if matchedIndex >= 0 {
			next := &candidate.Pages[matchedIndex]
			if old.PageID == "" && old.Key != "" && next.Key == "" {
				next.Key = old.Key
			}
			if old.PageID == "" && strings.TrimSpace(next.Title) == "" {
				next.Title = old.Title
			}
			mergedRefs := make([]model.WikiSourceRef, 0, len(old.SourceRefs)+len(next.SourceRefs))
			mergedRefs = append(mergedRefs, old.SourceRefs...)
			mergedRefs = append(mergedRefs, next.SourceRefs...)
			next.SourceRefs = dedupeWikiSourceRefs(mergedRefs)
			continue
		}
		carried = append(carried, old)
	}
	if len(carried) > 0 {
		candidate.Pages = append(carried, candidate.Pages...)
	}
}

// cloneKnowledgeBaseForWorking 深拷贝当前知识库快照，供 compileWikiBatches 在内存中演进草稿状态而不污染持久化快照。
func cloneKnowledgeBaseForWorking(kb model.KnowledgeBase) model.KnowledgeBase {
	cloned := cloneKnowledgeBases(map[string]model.KnowledgeBase{kb.ID: kb})[kb.ID]
	if cloned.Wiki == nil {
		cloned.Wiki = &model.WikiState{
			Enabled:        true,
			RulesVersion:   defaultWikiRulesVersion,
			PendingSources: map[string]string{},
		}
	}
	return cloned
}

// upsertWorkingDraftPages 将已校验批次中的草稿页元数据同步到内存 workingKB，使跨批问题校验可识别新建草稿页 key。
func upsertWorkingDraftPages(kb *model.KnowledgeBase, pages []model.WikiPageChange) {
	if kb == nil || len(pages) == 0 {
		return
	}
	for _, page := range pages {
		id := strings.TrimSpace(page.PageID)
		if id == "" {
			id = strings.TrimSpace(page.Key)
		}
		if id == "" {
			continue
		}
		updated := false
		for i := range kb.Documents {
			if kb.Documents[i].ID == id {
				if kb.Documents[i].Wiki != nil {
					if title := strings.TrimSpace(page.Title); title != "" {
						kb.Documents[i].Name = title
					}
					kb.Documents[i].Wiki.PageType = page.PageType
					kb.Documents[i].Wiki.Aliases = append([]string(nil), page.Aliases...)
					kb.Documents[i].Wiki.SourceRefs = dedupeWikiSourceRefs(append([]model.WikiSourceRef(nil), page.SourceRefs...))
					kb.Documents[i].Wiki.Links = append([]string(nil), page.Links...)
				}
				updated = true
				break
			}
		}
		if !updated {
			kb.Documents = append(kb.Documents, model.Document{
				ID:              id,
				KnowledgeBaseID: kb.ID,
				Name:            strings.TrimSpace(page.Title),
				Kind:            "wiki",
				Wiki: &model.WikiPageMetadata{
					PageID:     id,
					Slug:       id,
					PageType:   page.PageType,
					Aliases:    append([]string(nil), page.Aliases...),
					SourceRefs: dedupeWikiSourceRefs(append([]model.WikiSourceRef(nil), page.SourceRefs...)),
					Links:      append([]string(nil), page.Links...),
					Freshness:  "fresh",
				},
			})
		}
	}
}

// projectWikiFactOperations 以 dry-run 方式将已校验的原子事实迁移投影到内存 workingKB，
// 与 applyWikiFactOperations 保持一致的状态机转换，使用 op.Key 作为批次新增事实的稳定标识，绝不修改持久化状态。
func projectWikiFactOperations(kb *model.KnowledgeBase, ops []model.WikiFactOperation, pageKeys map[string]string) {
	if kb == nil || len(ops) == 0 {
		return
	}
	if kb.Wiki == nil {
		kb.Wiki = &model.WikiState{
			Enabled:        true,
			RulesVersion:   defaultWikiRulesVersion,
			PendingSources: map[string]string{},
		}
	}
	docs := make(map[string]model.Document, len(kb.Documents))
	for _, doc := range kb.Documents {
		docs[doc.ID] = doc
	}
	findFactIndex := func(id string) int {
		if id == "" {
			return -1
		}
		for i := range kb.Wiki.Facts {
			if kb.Wiki.Facts[i].ID == id {
				return i
			}
		}
		return -1
	}
	inferEffectiveDate := func(explicit string, refs []model.WikiSourceRef) string {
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

	now := util.NowRFC3339()
	for _, op := range ops {
		kind := strings.ToLower(strings.TrimSpace(op.Op))
		refs := dedupeWikiSourceRefs(append([]model.WikiSourceRef(nil), op.SourceRefs...))
		pageID := strings.TrimSpace(op.PageID)
		if mapped := pageKeys[pageID]; mapped != "" {
			pageID = mapped
		}
		targetID := strings.TrimSpace(op.TargetFactID)
		key := strings.TrimSpace(op.Key)
		effectiveDate := inferEffectiveDate(op.EffectiveDate, refs)

		switch kind {
		case WikiFactOpAdd:
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID:            key,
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
			})

		case WikiFactOpConfirm:
			idx := findFactIndex(targetID)
			if idx < 0 {
				continue
			}
			fact := kb.Wiki.Facts[idx]
			// 与 applyWikiFactOperations 一致，清掉原文已删除或已改版的旧引文，保留仍与当前原文一致的引文。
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

		case WikiFactOpSupersede:
			idx := findFactIndex(targetID)
			if idx < 0 {
				continue
			}
			newFact := model.WikiFact{
				ID:            key,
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

		case WikiFactOpConflict:
			ruleID := strings.TrimSpace(op.ConflictRuleID)
			reason := strings.TrimSpace(op.Reason)
			kb.Wiki.Facts = append(kb.Wiki.Facts, model.WikiFact{
				ID:             key,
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
			})
		}
	}
}
