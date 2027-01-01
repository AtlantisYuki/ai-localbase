package service

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

const (
	defaultRebuildKnowledgeBaseID   = "kb-0"
	defaultRebuildKnowledgeBaseName = "初始知识库"
)

// ErrRebuildConfirmationRequired 表示恢复接口缺少显式确认，调用方必须主动传 confirm=true。
var ErrRebuildConfirmationRequired = fmt.Errorf("rebuild qdrant index requires confirm=true")

// ErrRebuildKnowledgeBaseNotFound 表示默认按状态重建指定知识库时，目标知识库未在应用状态中登记。
var ErrRebuildKnowledgeBaseNotFound = fmt.Errorf("knowledge base not found")

// RebuildQdrantIndexRequest 描述从 uploads 重建 Qdrant 索引的受控请求。
type RebuildQdrantIndexRequest struct {
	Confirm              bool
	KnowledgeBaseID      string
	KnowledgeBaseName    string
	IncludeArchives      bool
	DiscoverUnregistered bool
}

// RebuildQdrantIndexResult 汇总恢复结果，供 API 和脚本输出核对。
type RebuildQdrantIndexResult struct {
	KnowledgeBase      model.KnowledgeBase   `json:"knowledgeBase"`
	KnowledgeBases     []model.KnowledgeBase `json:"knowledgeBases,omitempty"`
	IndexedDocuments   int                   `json:"indexedDocuments"`
	SkippedFiles       []RebuildSkippedFile  `json:"skippedFiles"`
	DeletedCollections []string              `json:"deletedCollections"`
	StateBackupPath    string                `json:"stateBackupPath,omitempty"`
	UploadDir          string                `json:"uploadDir"`
}

// RebuildSkippedFile 记录恢复过程中未导入的文件和原因。
type RebuildSkippedFile struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type rebuildDocumentLookup struct {
	byKBAndPath map[string]map[string]model.Document
	byPath      map[string]model.Document
}

func newRebuildDocumentLookup(previous map[string]model.KnowledgeBase) rebuildDocumentLookup {
	lookup := rebuildDocumentLookup{
		byKBAndPath: make(map[string]map[string]model.Document, len(previous)),
		byPath:      map[string]model.Document{},
	}
	for kbID, kb := range previous {
		kbMap := make(map[string]model.Document, len(kb.Documents)*2)
		for _, doc := range kb.Documents {
			for _, key := range rebuildPathKeys(doc.Path) {
				if _, exists := kbMap[key]; !exists {
					kbMap[key] = doc
				}
				if _, exists := lookup.byPath[key]; !exists {
					lookup.byPath[key] = doc
				}
			}
		}
		lookup.byKBAndPath[kbID] = kbMap
	}
	return lookup
}

func (l rebuildDocumentLookup) find(kbID, path string) (model.Document, bool) {
	keys := rebuildPathKeys(path)
	if kbMap, ok := l.byKBAndPath[kbID]; ok {
		for _, key := range keys {
			if doc, found := kbMap[key]; found {
				return doc, true
			}
		}
	}
	for _, key := range keys {
		if doc, found := l.byPath[key]; found {
			return doc, true
		}
	}
	return model.Document{}, false
}

func rebuildPathKeys(path string) []string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return nil
	}
	cleaned := filepath.Clean(trimmed)
	keys := []string{cleaned}
	if abs, err := filepath.Abs(cleaned); err == nil && abs != cleaned {
		keys = append(keys, abs)
	}
	return keys
}

// RebuildQdrantIndexFromUploads 按知识库隔离重建 Qdrant 索引；指定 KnowledgeBaseID 时仅重建目标库，否则按目录重建全部知识库。
func (s *AppService) RebuildQdrantIndexFromUploads(ctx context.Context, req RebuildQdrantIndexRequest) (RebuildQdrantIndexResult, error) {
	startedAt := time.Now().UTC()
	correlationID := util.NextID("op")
	targetKBID := strings.TrimSpace(req.KnowledgeBaseID)
	requestedKBName := strings.TrimSpace(req.KnowledgeBaseName)
	scopedRebuild := targetKBID != ""

	logKBID := targetKBID
	if logKBID == "" {
		logKBID = defaultRebuildKnowledgeBaseID
	}
	logKBName := requestedKBName
	if logKBName == "" && !scopedRebuild {
		logKBName = defaultRebuildKnowledgeBaseName
	}

	if !req.Confirm {
		if s != nil {
			s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "confirm", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{}, ErrRebuildConfirmationRequired, nil)
		}
		return RebuildQdrantIndexResult{}, ErrRebuildConfirmationRequired
	}
	if s == nil {
		return RebuildQdrantIndexResult{}, fmt.Errorf("app service is nil")
	}
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		err := fmt.Errorf("qdrant is not enabled")
		s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "qdrant_check", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{}, err, nil)
		return RebuildQdrantIndexResult{}, err
	}

	uploadDir := strings.TrimSpace(s.serverConfig.UploadDir)
	if uploadDir == "" {
		err := fmt.Errorf("upload dir is empty")
		s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "upload_dir", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{}, err, nil)
		return RebuildQdrantIndexResult{}, err
	}

	backupPath, err := s.backupStateFile()
	if err != nil {
		s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "backup_state", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
			UploadDir: uploadDir,
		}, err, nil)
		return RebuildQdrantIndexResult{}, err
	}

	if s.rag != nil {
		s.rag.ClearEmbeddingCache()
	}

	s.state.Mu.RLock()
	previousKBs := cloneKnowledgeBases(s.state.KnowledgeBases)
	s.state.Mu.RUnlock()

	if scopedRebuild && !req.DiscoverUnregistered {
		if _, exists := previousKBs[targetKBID]; !exists {
			notFoundErr := fmt.Errorf("%w: %s", ErrRebuildKnowledgeBaseNotFound, targetKBID)
			s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "validate_kb", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
				StateBackupPath: backupPath,
				UploadDir:       uploadDir,
			}, notFoundErr, map[string]any{
				"includeArchives":      req.IncludeArchives,
				"discoverUnregistered": req.DiscoverUnregistered,
			})
			return RebuildQdrantIndexResult{}, notFoundErr
		}
	}

	// 登记状态为空多半是状态文件丢失；此时清空集合会得到空索引，必须先拒绝并提示改用磁盘恢复。
	if !scopedRebuild && !req.DiscoverUnregistered && len(previousKBs) == 0 {
		emptyErr := fmt.Errorf("%w: no registered knowledge bases, set discoverUnregistered=true to recover from uploads", ErrRebuildKnowledgeBaseNotFound)
		s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "validate_kb", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
			StateBackupPath: backupPath,
			UploadDir:       uploadDir,
		}, emptyErr, nil)
		return RebuildQdrantIndexResult{}, emptyErr
	}

	docLookup := newRebuildDocumentLookup(previousKBs)
	sanitizedToKBID := make(map[string]string, len(previousKBs))
	for id := range previousKBs {
		sanitized := util.SanitizeFilename(id)
		if _, exists := sanitizedToKBID[sanitized]; !exists {
			sanitizedToKBID[sanitized] = id
		}
	}

	var deletedCollections []string
	if scopedRebuild {
		deletedCollections, err = s.deleteTargetQdrantCollection(ctx, targetKBID)
	} else {
		deletedCollections, err = s.deleteOwnedQdrantCollections(ctx)
	}
	if err != nil {
		s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "delete_collections", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
			DeletedCollections: deletedCollections,
			StateBackupPath:    backupPath,
			UploadDir:          uploadDir,
		}, err, nil)
		return RebuildQdrantIndexResult{}, err
	}

	var filesByKB map[string][]string
	discoveredCount := 0
	var targetKBIDs []string
	allSkipped := make([]RebuildSkippedFile, 0)

	if scopedRebuild {
		files, discoverErr := discoverUploadFilesForKnowledgeBase(uploadDir, targetKBID, req.IncludeArchives)
		if discoverErr != nil {
			s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "discover_files", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
				DeletedCollections: deletedCollections,
				StateBackupPath:    backupPath,
				UploadDir:          uploadDir,
			}, discoverErr, map[string]any{
				"includeArchives":      req.IncludeArchives,
				"discoverUnregistered": req.DiscoverUnregistered,
			})
			return RebuildQdrantIndexResult{}, discoverErr
		}
		discoveredCount = len(files)
		targetKBIDs = []string{targetKBID}
		if req.DiscoverUnregistered {
			filesByKB = map[string][]string{targetKBID: files}
			assignKnownRebuildFiles(filesByKB, previousKBs, targetKBIDs)
		} else {
			filesByKB, allSkipped = selectRegisteredRebuildFiles(files, previousKBs, targetKBIDs)
		}
	} else {
		files, discoverErr := discoverUploadFiles(uploadDir, req.IncludeArchives)
		if discoverErr != nil {
			s.recordRebuildIndexLog(correlationID, logKBID, logKBName, "discover_files", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
				DeletedCollections: deletedCollections,
				StateBackupPath:    backupPath,
				UploadDir:          uploadDir,
			}, discoverErr, map[string]any{
				"includeArchives":      req.IncludeArchives,
				"discoverUnregistered": req.DiscoverUnregistered,
			})
			return RebuildQdrantIndexResult{}, discoverErr
		}
		discoveredCount = len(files)
		if req.DiscoverUnregistered {
			filesByKB = groupUploadFilesByKnowledgeBase(uploadDir, files, sanitizedToKBID)

			kbIDSet := map[string]struct{}{}
			previousIDs := make([]string, 0, len(previousKBs))
			for id := range previousKBs {
				kbIDSet[id] = struct{}{}
				previousIDs = append(previousIDs, id)
			}
			assignKnownRebuildFiles(filesByKB, previousKBs, previousIDs)
			for id := range filesByKB {
				kbIDSet[id] = struct{}{}
			}
			if len(kbIDSet) == 0 {
				kbIDSet[defaultRebuildKnowledgeBaseID] = struct{}{}
			}
			targetKBIDs = make([]string, 0, len(kbIDSet))
			for id := range kbIDSet {
				targetKBIDs = append(targetKBIDs, id)
			}
			sort.Strings(targetKBIDs)
		} else {
			targetKBIDs = make([]string, 0, len(previousKBs))
			for id := range previousKBs {
				targetKBIDs = append(targetKBIDs, id)
			}
			sort.Strings(targetKBIDs)
			filesByKB, allSkipped = selectRegisteredRebuildFiles(files, previousKBs, targetKBIDs)
		}
	}

	rebuiltMap := make(map[string]model.KnowledgeBase, len(targetKBIDs))
	rebuiltList := make([]model.KnowledgeBase, 0, len(targetKBIDs))
	totalIndexed := 0
	usedDocIDs := map[string]struct{}{}
	if scopedRebuild {
		for id, kb := range previousKBs {
			if id == targetKBID {
				continue
			}
			for _, doc := range kb.Documents {
				if trimmed := strings.TrimSpace(doc.ID); trimmed != "" {
					usedDocIDs[trimmed] = struct{}{}
				}
			}
		}
	}
	nextDocSequence := nextRebuildDocumentSequence(previousKBs)

	for _, id := range targetKBIDs {
		if err := s.qdrant.EnsureCollection(ctx, id); err != nil {
			wrappedErr := fmt.Errorf("ensure rebuild collection %s: %w", id, err)
			s.recordRebuildIndexLog(correlationID, id, logKBName, "ensure_collection", model.OperationStatusFailed, startedAt, RebuildQdrantIndexResult{
				DeletedCollections: deletedCollections,
				StateBackupPath:    backupPath,
				UploadDir:          uploadDir,
			}, wrappedErr, nil)
			return RebuildQdrantIndexResult{}, wrappedErr
		}

		documents, skipped := s.rebuildDocumentsFromFiles(ctx, id, filesByKB[id], docLookup, usedDocIDs, &nextDocSequence)
		allSkipped = append(allSkipped, skipped...)
		totalIndexed += len(documents)
		documents = append(documents, carryOverRebuildDocuments(previousKBs[id].Documents, documents, skipped)...)

		nameOverride := ""
		if scopedRebuild || id == defaultRebuildKnowledgeBaseID {
			nameOverride = requestedKBName
		}
		kb := buildRebuiltKnowledgeBase(id, nameOverride, previousKBs[id], documents)
		rebuiltMap[id] = kb
		rebuiltList = append(rebuiltList, kb)
	}

	primaryKB := selectPrimaryRebuiltKnowledgeBase(rebuiltList, targetKBID)
	result := RebuildQdrantIndexResult{
		KnowledgeBase:      primaryKB,
		KnowledgeBases:     rebuiltList,
		IndexedDocuments:   totalIndexed,
		SkippedFiles:       allSkipped,
		DeletedCollections: deletedCollections,
		StateBackupPath:    backupPath,
		UploadDir:          uploadDir,
	}

	finalLogKBID := primaryKB.ID
	finalLogKBName := primaryKB.Name

	s.stateSaveMu.Lock()
	s.state.Mu.Lock()
	var candidate map[string]model.KnowledgeBase
	if scopedRebuild {
		candidate = cloneKnowledgeBases(s.state.KnowledgeBases)
		candidate[targetKBID] = rebuiltMap[targetKBID]
		candidate = cloneKnowledgeBases(candidate)
	} else {
		candidate = cloneKnowledgeBases(rebuiltMap)
	}
	var saveErr error
	if s.store != nil {
		saveErr = s.store.Save(persistentAppState{
			Config:         s.state.Config,
			KnowledgeBases: candidate,
		})
	}
	if saveErr == nil {
		s.state.KnowledgeBases = candidate
		syncIDCounterFromState(s.state)
		s.retrievalRevision.Add(1)
	}
	s.state.Mu.Unlock()
	s.stateSaveMu.Unlock()

	if saveErr != nil {
		wrappedErr := fmt.Errorf("save rebuilt app state: %w", saveErr)
		s.recordRebuildIndexLog(correlationID, finalLogKBID, finalLogKBName, "save_state", model.OperationStatusFailed, startedAt, result, wrappedErr, map[string]any{
			"includeArchives":      req.IncludeArchives,
			"discoverUnregistered": req.DiscoverUnregistered,
			"discoveredFiles":      discoveredCount,
		})
		return RebuildQdrantIndexResult{}, wrappedErr
	}

	indexedPages, derivedSkipped := s.reindexDerivedKnowledge(targetKBIDs)
	result.IndexedDocuments += indexedPages
	allSkipped = append(allSkipped, derivedSkipped...)
	result.SkippedFiles = allSkipped
	s.state.Mu.RLock()
	latestKBs := cloneKnowledgeBases(s.state.KnowledgeBases)
	s.state.Mu.RUnlock()
	for i, kb := range rebuiltList {
		rebuiltList[i] = latestKBs[kb.ID]
	}
	result.KnowledgeBase = selectPrimaryRebuiltKnowledgeBase(rebuiltList, targetKBID)

	status := model.OperationStatusSuccess
	if len(allSkipped) > 0 {
		status = model.OperationStatusPartialSuccess
	}
	s.recordRebuildIndexLog(correlationID, finalLogKBID, finalLogKBName, "complete", status, startedAt, result, nil, map[string]any{
		"includeArchives":      req.IncludeArchives,
		"discoverUnregistered": req.DiscoverUnregistered,
		"discoveredFiles":      discoveredCount,
	})
	return result, nil
}

// selectRegisteredRebuildFiles 仅按已持久化状态选择待重建文件，并将磁盘上未登记的文件记录为跳过项。
func selectRegisteredRebuildFiles(discovered []string, previous map[string]model.KnowledgeBase, targetKBIDs []string) (map[string][]string, []RebuildSkippedFile) {
	known := map[string]struct{}{}
	for _, kb := range previous {
		for _, doc := range kb.Documents {
			for _, key := range append(rebuildPathKeys(doc.Path), rebuildPathKeys(doc.MarkdownPath)...) {
				known[key] = struct{}{}
			}
		}
	}
	skipped := make([]RebuildSkippedFile, 0)
	for _, path := range discovered {
		registered := false
		for _, key := range rebuildPathKeys(path) {
			if _, ok := known[key]; ok {
				registered = true
				break
			}
		}
		if !registered {
			skipped = append(skipped, RebuildSkippedFile{
				Path:   path,
				Reason: "unregistered file on disk",
			})
		}
	}
	filesByKB := make(map[string][]string, len(targetKBIDs))
	for _, id := range targetKBIDs {
		for _, doc := range previous[id].Documents {
			if doc.Wiki == nil && strings.TrimSpace(doc.Path) != "" {
				filesByKB[id] = append(filesByKB[id], doc.Path)
			}
		}
		sort.Strings(filesByKB[id])
	}
	return filesByKB, skipped
}

// assignKnownRebuildFiles 以重建前的登记为准分配文件：已登记的文件只归原知识库，
// 避免旧版直接存放在 uploads 根目录的资料被误迁到 kb-0；未登记的文件仍按目录归属。
func assignKnownRebuildFiles(filesByKB map[string][]string, previous map[string]model.KnowledgeBase, targetKBIDs []string) {
	known := map[string]struct{}{}
	for _, kb := range previous {
		for _, doc := range kb.Documents {
			for _, key := range append(rebuildPathKeys(doc.Path), rebuildPathKeys(doc.MarkdownPath)...) {
				known[key] = struct{}{}
			}
		}
	}
	for id, files := range filesByKB {
		unregistered := make([]string, 0, len(files))
		for _, path := range files {
			registered := false
			for _, key := range rebuildPathKeys(path) {
				if _, ok := known[key]; ok {
					registered = true
				}
			}
			if !registered {
				unregistered = append(unregistered, path)
			}
		}
		if len(unregistered) == 0 {
			delete(filesByKB, id)
			continue
		}
		filesByKB[id] = unregistered
	}
	for _, id := range targetKBIDs {
		for _, doc := range previous[id].Documents {
			if doc.Wiki == nil && strings.TrimSpace(doc.Path) != "" {
				filesByKB[id] = append(filesByKB[id], doc.Path)
			}
		}
		sort.Strings(filesByKB[id])
	}
}

// nextRebuildDocumentSequence 让新登记的文件从已有最大编号之后取号，不占用其他文档的 ID，避免知识页引用错位。
func nextRebuildDocumentSequence(previous map[string]model.KnowledgeBase) int {
	next := 1
	for _, kb := range previous {
		for _, doc := range kb.Documents {
			if sequence, err := strconv.Atoi(strings.TrimPrefix(doc.ID, "doc-")); err == nil && sequence >= next {
				next = sequence + 1
			}
		}
	}
	return next
}

// carryOverRebuildDocuments 保留本次没有重建出来的文档：知识页等待重新索引，失败的原始资料标记原因，都不能从知识库消失。
func carryOverRebuildDocuments(previous, rebuilt []model.Document, skipped []RebuildSkippedFile) []model.Document {
	done := make(map[string]struct{}, len(rebuilt))
	for _, doc := range rebuilt {
		done[doc.ID] = struct{}{}
	}
	reasons := make(map[string]string, len(skipped))
	for _, item := range skipped {
		reasons[item.Path] = item.Reason
	}
	carried := make([]model.Document, 0)
	for _, doc := range previous {
		if _, ok := done[doc.ID]; ok {
			continue
		}
		doc.IndexGeneration, doc.ChunkCount, doc.IndexedAt = "", 0, ""
		if doc.Wiki != nil {
			page := *doc.Wiki
			page.IndexedRevision = 0
			doc.Wiki, doc.Status = &page, "processing"
		} else {
			doc.Status, doc.IndexErrorCode = "failed", "index_failed"
			doc.IndexError = reasons[doc.Path]
			if doc.IndexError == "" {
				doc.IndexError = "source file is unavailable"
			}
		}
		carried = append(carried, doc)
	}
	return carried
}

// reindexDerivedKnowledge 集合清空后重新写入知识页与原子事实的向量；单条失败记入跳过列表，不中断其余内容。
func (s *AppService) reindexDerivedKnowledge(kbIDs []string) (int, []RebuildSkippedFile) {
	indexed := 0
	skipped := make([]RebuildSkippedFile, 0)
	for _, kbID := range kbIDs {
		s.state.Mu.RLock()
		kb := cloneKnowledgeBases(map[string]model.KnowledgeBase{kbID: s.state.KnowledgeBases[kbID]})[kbID]
		s.state.Mu.RUnlock()
		for _, doc := range kb.Documents {
			if doc.Wiki == nil {
				continue
			}
			if _, err := s.indexWikiPage(kbID, doc.ID); err != nil {
				skipped = append(skipped, RebuildSkippedFile{Path: doc.Path, Reason: "index wiki page: " + err.Error()})
				continue
			}
			indexed++
		}
		if kb.Wiki == nil {
			continue
		}
		for _, fact := range kb.Wiki.Facts {
			if !wikiFactUsable(kb, fact) {
				continue
			}
			if err := s.syncSingleWikiFactIndex(kbID, fact.ID); err != nil {
				skipped = append(skipped, RebuildSkippedFile{Path: fact.ID, Reason: "index wiki fact: " + err.Error()})
			}
		}
	}
	return indexed, skipped
}

func buildRebuiltKnowledgeBase(kbID string, nameOverride string, previous model.KnowledgeBase, documents []model.Document) model.KnowledgeBase {
	kb := previous
	kb.ID = kbID
	kb.Documents = documents

	if strings.TrimSpace(nameOverride) != "" {
		kb.Name = strings.TrimSpace(nameOverride)
	} else if strings.TrimSpace(kb.Name) == "" {
		if kbID == defaultRebuildKnowledgeBaseID {
			kb.Name = defaultRebuildKnowledgeBaseName
		} else {
			kb.Name = kbID
		}
	}

	if strings.TrimSpace(kb.Description) == "" {
		kb.Description = "从 backend/data/uploads 重建的知识库"
	}
	if strings.TrimSpace(kb.CreatedAt) == "" {
		kb.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return kb
}

func selectPrimaryRebuiltKnowledgeBase(rebuilt []model.KnowledgeBase, targetKBID string) model.KnowledgeBase {
	if len(rebuilt) == 0 {
		return model.KnowledgeBase{}
	}
	if targetKBID != "" {
		for _, kb := range rebuilt {
			if kb.ID == targetKBID {
				return kb
			}
		}
	}
	for _, kb := range rebuilt {
		if kb.ID == defaultRebuildKnowledgeBaseID {
			return kb
		}
	}
	return rebuilt[0]
}

func (s *AppService) recordRebuildIndexLog(correlationID string, kbID string, kbName string, stage string, status string, startedAt time.Time, result RebuildQdrantIndexResult, rebuildErr error, extraMetadata map[string]any) {
	if s == nil {
		return
	}
	finishedAt := time.Now().UTC()
	message := "重建索引完成"
	errText := ""
	if rebuildErr != nil {
		message = "重建索引失败"
		errText = rebuildErr.Error()
	} else if status == model.OperationStatusPartialSuccess {
		message = "重建索引部分完成"
	}

	rebuiltKBIDs := make([]string, 0, len(result.KnowledgeBases))
	for _, kb := range result.KnowledgeBases {
		rebuiltKBIDs = append(rebuiltKBIDs, kb.ID)
	}

	metadata := map[string]any{
		"indexedDocuments":          result.IndexedDocuments,
		"skippedFiles":              result.SkippedFiles,
		"skippedFileCount":          len(result.SkippedFiles),
		"deletedCollections":        result.DeletedCollections,
		"rebuiltKnowledgeBaseCount": len(result.KnowledgeBases),
		"rebuiltKnowledgeBaseIds":   rebuiltKBIDs,
		"stateBackupPath":           result.StateBackupPath,
		"uploadDir":                 result.UploadDir,
	}
	for key, value := range extraMetadata {
		metadata[key] = value
	}

	s.RecordOperationLog(model.OperationLogEntry{
		CorrelationID:     correlationID,
		Operation:         model.OperationRebuildIndex,
		Source:            model.OperationSourceAdminRebuild,
		Status:            status,
		KnowledgeBaseID:   strings.TrimSpace(kbID),
		KnowledgeBaseName: strings.TrimSpace(kbName),
		Stage:             stage,
		Message:           message,
		Error:             errText,
		Metadata:          metadata,
		StartedAt:         startedAt.Format(time.RFC3339),
		FinishedAt:        finishedAt.Format(time.RFC3339),
		DurationMs:        finishedAt.Sub(startedAt).Milliseconds(),
		CreatedAt:         finishedAt.Format(time.RFC3339),
	})
}

func (s *AppService) rebuildDocumentsFromFiles(
	ctx context.Context,
	kbID string,
	files []string,
	lookup rebuildDocumentLookup,
	usedDocIDs map[string]struct{},
	nextDocSequence *int,
) ([]model.Document, []RebuildSkippedFile) {
	documents := make([]model.Document, 0, len(files))
	skipped := make([]RebuildSkippedFile, 0)

	for _, path := range files {
		prevDoc, hasPrev := lookup.find(kbID, path)
		docID := allocateRebuildDocumentID(prevDoc, hasPrev, usedDocIDs, nextDocSequence)
		document, skip, ok := s.rebuildDocumentFromFile(ctx, kbID, docID, path, prevDoc, hasPrev)
		if !ok {
			delete(usedDocIDs, docID)
			skipped = append(skipped, skip)
			continue
		}
		documents = append(documents, document)
	}

	return documents, skipped
}

func allocateRebuildDocumentID(prevDoc model.Document, hasPrev bool, usedDocIDs map[string]struct{}, nextSequence *int) string {
	if hasPrev {
		candidate := strings.TrimSpace(prevDoc.ID)
		if candidate != "" {
			if _, exists := usedDocIDs[candidate]; !exists {
				usedDocIDs[candidate] = struct{}{}
				return candidate
			}
		}
	}
	for {
		candidate := fmt.Sprintf("doc-%d", *nextSequence)
		*nextSequence++
		if _, exists := usedDocIDs[candidate]; !exists {
			usedDocIDs[candidate] = struct{}{}
			return candidate
		}
	}
}

func (s *AppService) rebuildDocumentFromFile(
	ctx context.Context,
	kbID string,
	docID string,
	path string,
	prevDoc model.Document,
	hasPrev bool,
) (model.Document, RebuildSkippedFile, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return model.Document{}, RebuildSkippedFile{Path: path, Reason: "stat file: " + err.Error()}, false
	}
	if info.IsDir() {
		return model.Document{}, RebuildSkippedFile{Path: path, Reason: "is directory"}, false
	}

	content, err := util.ExtractDocumentText(path)
	if err != nil {
		return model.Document{}, RebuildSkippedFile{Path: path, Reason: "extract text: " + err.Error()}, false
	}

	displayName := originalUploadName(path)
	uploadedAt := util.NowRFC3339()
	if hasPrev {
		if strings.TrimSpace(prevDoc.Name) != "" {
			displayName = prevDoc.Name
		}
		if strings.TrimSpace(prevDoc.UploadedAt) != "" {
			uploadedAt = prevDoc.UploadedAt
		}
	}

	checksum := hashDocumentContent(content)
	generation := fmt.Sprintf("%d-%s", time.Now().UnixNano(), util.NextID("gen"))

	document := model.Document{
		ID:              docID,
		KnowledgeBaseID: kbID,
		Name:            displayName,
		Size:            info.Size(),
		SizeLabel:       util.FormatFileSize(info.Size()),
		UploadedAt:      uploadedAt,
		Status:          "processing",
		Path:            path,
		ContentPreview:  util.BuildContentPreviewFromText(content),
		ContentChecksum: checksum,
		IndexGeneration: generation,
		Kind:            prevDoc.Kind,
		SourceRevisions: prevDoc.SourceRevisions,
	}

	markdownPath, err := s.writeMarkdownArchive(document, content)
	if err != nil {
		return model.Document{}, RebuildSkippedFile{Path: path, Reason: err.Error()}, false
	}
	document.MarkdownPath = markdownPath

	chunks := s.rag.BuildDocumentChunks(document, content)
	if len(chunks) == 0 {
		document.Status = "ready"
		document.ChunkCount = 0
		document.IndexedAt = util.NowRFC3339()
		return document, RebuildSkippedFile{}, true
	}

	vectors, err := s.rag.EmbedTexts(ctx, s.currentEmbeddingConfig(), chunkEmbeddingTexts(chunks), s.qdrantVectorSize())
	if err != nil {
		_ = os.Remove(markdownPath)
		return model.Document{}, RebuildSkippedFile{Path: path, Reason: "embed chunks: " + err.Error()}, false
	}
	if err := s.upsertDocumentChunks(kbID, chunks, vectors); err != nil {
		_ = os.Remove(markdownPath)
		return model.Document{}, RebuildSkippedFile{Path: path, Reason: err.Error()}, false
	}

	document.Status = "indexed"
	document.ContentPreview = previewFromChunks(chunks)
	document.ChunkCount = len(chunks)
	document.IndexedAt = util.NowRFC3339()
	return document, RebuildSkippedFile{}, true
}

func (s *AppService) deleteTargetQdrantCollection(ctx context.Context, kbID string) ([]string, error) {
	collections, err := s.qdrant.ListCollections(ctx)
	if err != nil {
		return nil, fmt.Errorf("list qdrant collections: %w", err)
	}

	target := s.qdrant.CollectionName(kbID)
	for _, collection := range collections {
		if collection == target {
			if err := s.qdrant.DeleteCollectionByName(ctx, target); err != nil {
				return []string{target}, fmt.Errorf("delete qdrant collection %s: %w", target, err)
			}
			return []string{target}, nil
		}
	}
	return []string{}, nil
}

func (s *AppService) deleteOwnedQdrantCollections(ctx context.Context) ([]string, error) {
	collections, err := s.qdrant.ListCollections(ctx)
	if err != nil {
		return nil, fmt.Errorf("list qdrant collections: %w", err)
	}

	prefix := strings.TrimSpace(s.serverConfig.QdrantCollectionPrefix)
	targets := make([]string, 0, len(collections))
	for _, collection := range collections {
		if prefix == "" || strings.HasPrefix(collection, prefix) {
			targets = append(targets, collection)
		}
	}
	sort.Strings(targets)

	for _, collection := range targets {
		if err := s.qdrant.DeleteCollectionByName(ctx, collection); err != nil {
			return targets, fmt.Errorf("delete qdrant collection %s: %w", collection, err)
		}
	}
	return targets, nil
}

func (s *AppService) backupStateFile() (string, error) {
	if s == nil || s.store == nil || strings.TrimSpace(s.store.Path()) == "" {
		return "", nil
	}

	sourcePath := s.store.Path()
	content, err := os.ReadFile(sourcePath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read app state for backup: %w", err)
	}

	backupPath := fmt.Sprintf("%s.bak-%s", sourcePath, time.Now().UTC().Format("20060102150405"))
	if err := os.WriteFile(backupPath, content, 0o600); err != nil {
		return "", fmt.Errorf("write app state backup: %w", err)
	}
	return backupPath, nil
}

func discoverUploadFiles(root string, includeArchives bool) ([]string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, fmt.Errorf("upload dir is empty")
	}

	files := make([]string, 0)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			// 知识页与来源版本是派生产物，即使包含归档也不能反向当作新资料。
			if path == filepath.Join(root, "wiki") {
				return filepath.SkipDir
			}
			if !includeArchives && path != root && isMarkdownArchivePath(root, path) {
				return filepath.SkipDir
			}
			return nil
		}
		if !isSupportedRebuildFile(path) {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan upload dir: %w", err)
	}
	sort.Strings(files)
	return files, nil
}

func discoverUploadFilesForKnowledgeBase(root string, kbID string, includeArchives bool) ([]string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, fmt.Errorf("upload dir is empty")
	}

	files := make([]string, 0)
	seen := map[string]struct{}{}
	appendFile := func(path string) {
		if !isSupportedRebuildFile(path) {
			return
		}
		if _, exists := seen[path]; exists {
			return
		}
		seen[path] = struct{}{}
		files = append(files, path)
	}

	kbDir := util.KnowledgeBaseUploadDir(root, kbID)
	if info, err := os.Stat(kbDir); err == nil && info.IsDir() {
		walkErr := filepath.WalkDir(kbDir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if path != kbDir && entry.Name() == "wiki" {
					return filepath.SkipDir
				}
				if !includeArchives && path != kbDir && entry.Name() == "md" {
					return filepath.SkipDir
				}
				return nil
			}
			appendFile(path)
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("scan knowledge base upload dir: %w", walkErr)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("stat knowledge base upload dir: %w", err)
	}

	// 兼容旧版直接落在 uploads 根目录的上传文件，归属 kb-0。
	if kbID == defaultRebuildKnowledgeBaseID {
		entries, err := os.ReadDir(root)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("scan root upload dir: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			appendFile(filepath.Join(root, entry.Name()))
		}
	}

	if includeArchives {
		archiveKBDir := filepath.Join(root, "md", util.SanitizeFilename(kbID))
		if info, err := os.Stat(archiveKBDir); err == nil && info.IsDir() {
			walkErr := filepath.WalkDir(archiveKBDir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					return nil
				}
				appendFile(path)
				return nil
			})
			if walkErr != nil {
				return nil, fmt.Errorf("scan markdown archive dir: %w", walkErr)
			}
		} else if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("stat markdown archive dir: %w", err)
		}

		if kbID == defaultRebuildKnowledgeBaseID {
			mdRoot := filepath.Join(root, "md")
			entries, err := os.ReadDir(mdRoot)
			if err != nil && !os.IsNotExist(err) {
				return nil, fmt.Errorf("scan markdown archive root: %w", err)
			}
			for _, entry := range entries {
				if entry.IsDir() {
					continue
				}
				appendFile(filepath.Join(mdRoot, entry.Name()))
			}
		}
	}

	sort.Strings(files)
	return files, nil
}

func groupUploadFilesByKnowledgeBase(root string, files []string, sanitizedToKBID map[string]string) map[string][]string {
	grouped := map[string][]string{}
	resolveKBID := func(folder string) string {
		if id, ok := sanitizedToKBID[folder]; ok && strings.TrimSpace(id) != "" {
			return id
		}
		return folder
	}

	for _, path := range files {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			grouped[defaultRebuildKnowledgeBaseID] = append(grouped[defaultRebuildKnowledgeBaseID], path)
			continue
		}
		parts := strings.Split(filepath.ToSlash(rel), "/")
		var kbID string
		switch {
		case len(parts) <= 1:
			kbID = defaultRebuildKnowledgeBaseID
		case parts[0] == "md":
			if len(parts) >= 3 {
				kbID = resolveKBID(parts[1])
			} else {
				kbID = defaultRebuildKnowledgeBaseID
			}
		default:
			kbID = resolveKBID(parts[0])
		}
		grouped[kbID] = append(grouped[kbID], path)
	}
	return grouped
}

func isMarkdownArchivePath(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	parts := strings.Split(filepath.ToSlash(relative), "/")
	return len(parts) > 0 && parts[0] == "md"
}

func isSupportedRebuildFile(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".txt", ".md", ".pdf", ".csv", ".xlsx":
		return true
	default:
		return false
	}
}

func originalUploadName(path string) string {
	name := filepath.Base(path)
	underscore := strings.Index(name, "_")
	if underscore <= 0 || underscore == len(name)-1 {
		return name
	}
	prefix := name[:underscore]
	if isNumericPrefix(prefix) {
		return name[underscore+1:]
	}
	if strings.HasPrefix(prefix, "doc-") && isNumericPrefix(strings.TrimPrefix(prefix, "doc-")) {
		return name[underscore+1:]
	}
	return name
}

func isNumericPrefix(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
