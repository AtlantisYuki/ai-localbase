package service

import (
	"fmt"
	"sort"
	"strings"

	"ai-localbase/internal/model"
)

// wikiExistingOutputs 收集当前库仍存活的知识页与原子事实 ID，用于判断历史成功任务产出是否已被清理。
func wikiExistingOutputs(kb model.KnowledgeBase) (map[string]bool, map[string]bool) {
	pages := make(map[string]bool)
	for _, doc := range kb.Documents {
		if doc.Wiki != nil {
			pages[doc.ID] = true
		}
	}
	facts := make(map[string]bool)
	if kb.Wiki != nil {
		for _, fact := range kb.Wiki.Facts {
			facts[fact.ID] = true
		}
	}
	return pages, facts
}

// wikiJobMatchesCurrentRules 判定任务是否按当前维护规则版本创建，避免规则升级前的旧任务继续冒充已完成或被误重试。
func wikiJobMatchesCurrentRules(kb model.KnowledgeBase, job model.WikiJob) bool {
	if version := strings.TrimSpace(job.RulesVersion); version != "" {
		return version == defaultWikiRulesVersion
	}
	if strings.TrimSpace(job.InputFingerprint) != "" {
		kbID := strings.TrimSpace(job.KnowledgeBaseID)
		if kbID == "" {
			kbID = kb.ID
		}
		expected, err := wikiJobInputFingerprint(kbID, job.Kind, job.SourceVersions, job.TargetPageID, job.CaptureText, job.Semantic, defaultWikiRulesVersion)
		return err == nil && job.InputFingerprint == expected
	}
	return kb.Wiki == nil || strings.TrimSpace(kb.Wiki.RulesVersion) == "" || strings.TrimSpace(kb.Wiki.RulesVersion) == defaultWikiRulesVersion
}

// wikiJobOutputsAlive 检查成功任务记录的页面或事实是否仍有存活项；无产出记录的当前版本空操作任务视为有效。
func wikiJobOutputsAlive(job model.WikiJob, existingPages, existingFacts map[string]bool) bool {
	if len(job.ChangedPageIDs) == 0 && len(job.ChangedFactIDs) == 0 {
		return true
	}
	for _, pageID := range job.ChangedPageIDs {
		if existingPages[pageID] {
			return true
		}
	}
	for _, factID := range job.ChangedFactIDs {
		if existingFacts[factID] {
			return true
		}
	}
	return false
}

// wikiSourceStates 按当前资料版本和当前规则版本计算整理状态，包含尚未创建任务的历史资料。
// 仅当前规则版本且产出仍存活的成功任务视为已整理；过程稿默认跳过，不被旧失败任务拖入待处理队列。
func wikiSourceStates(kb model.KnowledgeBase) map[string]string {
	states := map[string]string{}
	existingPages, existingFacts := wikiExistingOutputs(kb)
	for _, doc := range kb.Documents {
		if doc.Wiki != nil {
			continue
		}
		status := "pending"
		skipAuto := shouldSkipAutoWikiSource(doc)
		if kb.Wiki != nil {
			for _, job := range kb.Wiki.Jobs {
				if job.Kind != "ingest" || job.SourceVersions[doc.ID] == "" || job.SourceVersions[doc.ID] != doc.ContentChecksum {
					continue
				}
				if job.Status == "succeeded" && wikiJobMatchesCurrentRules(kb, job) && wikiJobOutputsAlive(job, existingPages, existingFacts) {
					status = "succeeded"
					break
				}
				if job.Status == "running" || job.Status == "queued" {
					status = job.Status
				}
				if !skipAuto && status == "pending" && (job.Status == "failed" || job.Status == "needs_split") && wikiJobMatchesCurrentRules(kb, job) {
					status = "failed"
				}
			}
		}
		if status == "pending" && skipAuto {
			status = "skipped"
		}
		states[doc.ID] = status
	}
	return states
}

// WikiBatchItem 返回每份资料的真实提交结果；复用历史任务不伪装成新提交。
type WikiBatchItem struct {
	DocumentID string `json:"documentId"`      // 本次选择的原始资料 ID。
	Name       string `json:"name"`            // 提交时的资料名称。
	JobID      string `json:"jobId,omitempty"` // 创建或复用的任务，跳过或失败时可为空。
	Status     string `json:"status"`          // 实际任务状态；排队不代表整理成功。
	Error      string `json:"error,omitempty"` // 单份提交失败原因，不影响其余资料提交。
}

// StartWikiBatch 将所选资料逐份排队；空列表只处理当前待整理资料。
// 保留现有幂等和累计执行记录，批量重试仅复用同规则版本的原任务及提取缓存。
func (s *AppService) StartWikiBatch(kbID string, ids []string) ([]WikiBatchItem, error) {
	kb, err := s.WikiSnapshot(kbID)
	if err != nil {
		return nil, err
	}
	if kb.Wiki != nil && !kb.Wiki.Enabled {
		return nil, &WikiError{409, "disabled", "请先开启本库自动整理"}
	}
	if !wikiAutoCompileReady(s.GetConfig().Chat) {
		return nil, &WikiError{409, "model_required", "请先配置第三方聊天模型"}
	}
	states := wikiSourceStates(kb)
	existingPages, existingFacts := wikiExistingOutputs(kb)
	documents := map[string]model.Document{}
	for _, doc := range kb.Documents {
		if doc.Wiki == nil {
			documents[doc.ID] = doc
		}
	}
	if len(ids) == 0 {
		for _, doc := range kb.Documents {
			if states[doc.ID] == "pending" || states[doc.ID] == "failed" {
				ids = append(ids, doc.ID)
			}
		}
	}
	ids = uniqueNonEmpty(ids)
	// 先校验完整范围，避免非法 ID 在已排队部分之后才被发现。
	for _, id := range ids {
		if _, ok := documents[id]; !ok {
			return nil, &WikiError{404, "not_found", "所选原始资料不存在"}
		}
	}
	// 按业务日期升序入队，确保旧版资料先于新版资料编译，自然沉淀版本覆盖演进链。
	sort.SliceStable(ids, func(i, j int) bool {
		left, right := documents[ids[i]], documents[ids[j]]
		leftDate := extractDocumentDate(left.Name, left.UploadedAt)
		rightDate := extractDocumentDate(right.Name, right.UploadedAt)
		if leftDate != rightDate {
			if leftDate == "" {
				return false
			}
			if rightDate == "" {
				return true
			}
			return leftDate < rightDate
		}
		if left.UploadedAt != right.UploadedAt {
			return left.UploadedAt < right.UploadedAt
		}
		return left.ID < right.ID
	})
	items := make([]WikiBatchItem, 0, len(ids))
	for _, id := range ids {
		doc := documents[id]
		item := WikiBatchItem{DocumentID: id, Name: doc.Name, Status: states[id]}
		if item.Status == "succeeded" || item.Status == "queued" || item.Status == "running" {
			items = append(items, item)
			continue
		}
		// 仅复用当前规则版本下该资料最近的失败任务，避免把旧规则的失败任务或过期缓存带入新版编译。
		var previous *model.WikiJob
		if kb.Wiki != nil {
			for i := len(kb.Wiki.Jobs) - 1; i >= 0; i-- {
				job := &kb.Wiki.Jobs[i]
				// 未记录当前资料版本的任务不属于该资料；空校验值不能被当作相同版本。
				version, belongsToJob := job.SourceVersions[id]
				if job.Kind == "ingest" && belongsToJob && version != "" && version == doc.ContentChecksum && (job.Status == "failed" || job.Status == "needs_split") && wikiJobMatchesCurrentRules(kb, *job) {
					previous = job
					break
				}
			}
		}
		var job model.WikiJob
		if previous != nil {
			job, err = s.GetWikiJob(kbID, previous.ID)
			if err == nil && job.Status != "queued" && job.Status != "running" && job.Status != "succeeded" {
				job, err = s.RetryWikiJob(kbID, previous.ID)
			}
		} else {
			requestKey := fmt.Sprintf("batch:v%s:%s:%s", defaultWikiRulesVersion, id, doc.ContentChecksum)
			if kb.Wiki != nil {
				rebuilds := 0
				for _, existing := range kb.Wiki.Jobs {
					if existing.Kind == "ingest" && existing.Status == "succeeded" && existing.SourceVersions[id] != "" && existing.SourceVersions[id] == doc.ContentChecksum && wikiJobMatchesCurrentRules(kb, existing) && !wikiJobOutputsAlive(existing, existingPages, existingFacts) {
						rebuilds++
					}
				}
				if rebuilds > 0 {
					requestKey = fmt.Sprintf("%s:r%d", requestKey, rebuilds)
				}
			}
			job, _, err = s.StartWikiJob(kbID, model.WikiJobRequest{Kind: "ingest", DocumentIDs: []string{id}, RequestKey: requestKey})
		}
		if err != nil {
			item.Status, item.Error = "failed", err.Error()
		} else {
			item.JobID, item.Status = job.ID, job.Status
		}
		items = append(items, item)
	}
	return items, nil
}
