package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

const (
	indexTargetDocument = "document"
	indexTargetFact     = "fact"
)

// indexGenerationIntent 在写入向量之前落盘，重启后据已发布指针决定清理方向。
type indexGenerationIntent struct {
	KnowledgeBaseID string
	DocumentID      string
	TargetKind      string `json:",omitempty"`
	Previous        string
	Candidate       string
	Existing        bool
	DeleteAll       bool `json:",omitempty"`
	// PreviousOnly 目标仍存在时只清理失效前的代际，避免误删正在写入、尚未发布的新代际。
	PreviousOnly bool `json:",omitempty"`
}

type invalidatedVectorTarget struct {
	TargetKind string
	DocumentID string
	Previous   string
}

// lockDocument 串行同一文档的正文改写、重建和删除，不阻塞其他文档。
func (s *AppService) lockDocument(kbID, docID string) func() {
	value, _ := s.documentLocks.LoadOrStore(kbID+"/"+docID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// AppendDocumentContent 在同一锁内读取最新正文再追加，防止两个客户端相互覆盖追加内容。
func (s *AppService) AppendDocumentContent(kbID, docID, addition string) (model.Document, error) {
	unlock := s.lockDocument(kbID, docID)
	defer unlock()
	document, err := s.GetDocument(kbID, docID)
	if err != nil {
		return model.Document{}, err
	}
	if document.Wiki != nil {
		return model.Document{}, &WikiError{409, "wiki_revision_required", "wiki pages must be changed through a versioned compilation"}
	}
	if err := validateDocumentTextEditable(document); err != nil {
		return model.Document{}, err
	}
	body, err := os.ReadFile(document.Path)
	if err != nil {
		return model.Document{}, fmt.Errorf("read document for append: %w", err)
	}
	return s.rewriteDocumentContent(kbID, docID, string(body)+addition)
}

// writeDurableJSON 原子保存恢复记录；文件同步失败不能视为已登记。
func writeDurableJSON(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	body, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(body); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// beginIndexGeneration 先登记候选代际；无状态存储的测试实例只在内存中隔离。
func (s *AppService) beginIndexGeneration(document *model.Document, existing bool) (func(), error) {
	candidate := fmt.Sprintf("%d-%s", time.Now().UnixNano(), util.NextID("gen"))
	intent := indexGenerationIntent{
		KnowledgeBaseID: document.KnowledgeBaseID,
		DocumentID:      document.ID,
		TargetKind:      indexTargetDocument,
		Previous:        document.IndexGeneration,
		Candidate:       candidate,
		Existing:        existing,
	}
	finish, err := s.beginTargetIndexGeneration(intent)
	if err != nil {
		return nil, err
	}
	document.IndexGeneration = candidate
	return finish, nil
}

// beginFactIndexGeneration 在写入 L2 原子事实向量前登记候选代际，失败或并发失效时回滚。
func (s *AppService) beginFactIndexGeneration(kbID, factID, previous string, existing bool) (string, func(), error) {
	candidate := fmt.Sprintf("%d-%s", time.Now().UnixNano(), util.NextID("gen"))
	intent := indexGenerationIntent{
		KnowledgeBaseID: kbID,
		DocumentID:      factID,
		TargetKind:      indexTargetFact,
		Previous:        previous,
		Candidate:       candidate,
		Existing:        existing,
	}
	finish, err := s.beginTargetIndexGeneration(intent)
	if err != nil {
		return "", nil, err
	}
	return candidate, finish, nil
}

func (s *AppService) beginTargetIndexGeneration(intent indexGenerationIntent) (func(), error) {
	path := ""
	if s.store != nil && s.store.Path() != "" {
		path = filepath.Join(s.store.Path()+".indexes", intent.Candidate+".json")
		if err := writeDurableJSON(path, intent); err != nil {
			return nil, fmt.Errorf("persist index intent: %w", err)
		}
	}
	return func() {
		if err := s.cleanupIndexGeneration(intent); err != nil {
			log.Printf("index cleanup pending: %v", err)
			return
		}
		if path != "" {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Printf("remove index intent: %v", err)
			}
		}
	}, nil
}

func (s *AppService) persistDeleteIntent(intent indexGenerationIntent) {
	if s.store == nil || s.store.Path() == "" {
		return
	}
	filename := fmt.Sprintf("delete-%d-%s.json", time.Now().UnixNano(), util.NextID("del"))
	path := filepath.Join(s.store.Path()+".indexes", filename)
	if err := writeDurableJSON(path, intent); err != nil {
		log.Printf("persist delete intent for %s (%s): %v", intent.DocumentID, intent.TargetKind, err)
	}
}

// cleanupInvalidatedVectors 在状态锁外清理已失效的 Wiki 页面和原子事实向量；失败或停用时落盘待恢复意图。
func (s *AppService) cleanupInvalidatedVectors(kbID string, targets []invalidatedVectorTarget) {
	if len(targets) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(targets))
	for _, target := range targets {
		if target.DocumentID == "" {
			continue
		}
		kind := target.TargetKind
		if kind == "" {
			kind = indexTargetDocument
		}
		key := kind + "\x00" + target.DocumentID
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		intent := indexGenerationIntent{
			KnowledgeBaseID: kbID,
			DocumentID:      target.DocumentID,
			TargetKind:      kind,
			Previous:        target.Previous,
			DeleteAll:       true,
			PreviousOnly:    true,
		}
		if err := s.cleanupIndexGeneration(intent); err != nil {
			log.Printf("invalidated vector cleanup pending for %s (%s): %v", intent.DocumentID, intent.TargetKind, err)
			s.persistDeleteIntent(intent)
		}
	}
}

func (s *AppService) currentTargetIndexGeneration(kbID, targetKind, targetID string) (string, bool) {
	if targetKind == indexTargetFact {
		s.state.Mu.RLock()
		defer s.state.Mu.RUnlock()
		kb, ok := s.state.KnowledgeBases[kbID]
		if !ok || kb.Wiki == nil {
			return "", false
		}
		for i := range kb.Wiki.Facts {
			if kb.Wiki.Facts[i].ID == targetID {
				return kb.Wiki.Facts[i].IndexGeneration, true
			}
		}
		return "", false
	}
	doc, err := s.GetDocument(kbID, targetID)
	if err != nil {
		return "", false
	}
	return doc.IndexGeneration, true
}

// generationFilter 兼容历史无代际字段的 points，绝不按整个文档清理新版本。
func generationFilter(docID, generation string) map[string]any {
	condition := map[string]any{"should": []any{
		map[string]any{"is_empty": map[string]any{"key": "index_generation"}},
		map[string]any{"key": "index_generation", "match": map[string]any{"value": ""}},
	}}
	if generation != "" {
		condition = map[string]any{"key": "index_generation", "match": map[string]any{"value": generation}}
	}
	return map[string]any{"must": []any{map[string]any{"key": "document_id", "match": map[string]any{"value": docID}}, condition}}
}

// cleanupIndexGeneration 以持久发布结果为准回收旧代或未发布候选；失败保留日志待恢复。
func (s *AppService) cleanupIndexGeneration(intent indexGenerationIntent) error {
	currentGen, exists := s.currentTargetIndexGeneration(intent.KnowledgeBaseID, intent.TargetKind, intent.DocumentID)
	if intent.DeleteAll {
		if s.qdrant == nil || !s.qdrant.IsEnabled() {
			return fmt.Errorf("index cleanup deferred: qdrant is disabled")
		}
		filter := map[string]any{
			"must": []any{
				map[string]any{"key": "document_id", "match": map[string]any{"value": intent.DocumentID}},
			},
		}
		if exists && intent.PreviousOnly {
			filter = generationFilter(intent.DocumentID, intent.Previous)
		}
		if exists && currentGen != "" {
			filter["must_not"] = []any{
				map[string]any{"key": "index_generation", "match": map[string]any{"value": currentGen}},
			}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := s.qdrant.doJSON(ctx, http.MethodPost, "/collections/"+url.PathEscape(s.qdrant.CollectionName(intent.KnowledgeBaseID))+"/points/delete?wait=true", map[string]any{"filter": filter})
		cancel()
		if err != nil && !isQdrantNotFound(err) {
			return err
		}
		return nil
	}

	generations := []string{intent.Candidate}
	if intent.Existing {
		generations = append(generations, intent.Previous)
	}
	pending := make([]string, 0, len(generations))
	for _, generation := range generations {
		if exists && currentGen == generation {
			continue
		}
		pending = append(pending, generation)
	}
	if len(pending) == 0 {
		return nil
	}
	if s.qdrant == nil || !s.qdrant.IsEnabled() {
		// 停用只能推迟清理，不能证明远端旧代不存在；调用方保留日志供重新启用后恢复。
		return fmt.Errorf("index cleanup deferred: qdrant is disabled")
	}
	for _, generation := range pending {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := s.qdrant.doJSON(ctx, http.MethodPost, "/collections/"+url.PathEscape(s.qdrant.CollectionName(intent.KnowledgeBaseID))+"/points/delete?wait=true", map[string]any{"filter": generationFilter(intent.DocumentID, generation)})
		cancel()
		if err != nil && !isQdrantNotFound(err) {
			return err
		}
	}
	return nil
}

// recoverIndexGenerations 启动时恢复精确清理；损坏记录和网络失败显式留痕，不删除恢复证据。
func (s *AppService) recoverIndexGenerations() {
	if s.store == nil || s.store.Path() == "" {
		return
	}
	paths, err := filepath.Glob(filepath.Join(s.store.Path()+".indexes", "*.json"))
	if err != nil {
		log.Printf("list index intents: %v", err)
		return
	}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		var intent indexGenerationIntent
		if err == nil {
			err = json.Unmarshal(body, &intent)
		}
		if err == nil && (intent.DocumentID == "" || intent.KnowledgeBaseID == "" || (!intent.DeleteAll && intent.Candidate == "")) {
			err = fmt.Errorf("invalid index intent")
		}
		if err == nil {
			err = s.cleanupIndexGeneration(intent)
		}
		if err == nil {
			err = os.Remove(path)
		}
		if err != nil {
			log.Printf("recover index cleanup %s: %v", filepath.Base(path), err)
		}
	}
}

// publishIndexedDocument 先保存候选快照再切换内存，禁止丢失知识库或重复导入后仍返回成功。
func (s *AppService) publishIndexedDocument(document, previous model.Document) (model.Document, error) {
	if guard, ok := s.indexPublishGuards.Load(document.ID); ok {
		unlock, err := guard.(func() (func(), error))()
		if err != nil {
			return model.Document{}, err
		}
		defer unlock()
	}
	err := s.commitWikiChange(document.KnowledgeBaseID, func(kb *model.KnowledgeBase) error {
		for i, current := range kb.Documents {
			if current.ID == document.ID {
				if previous.ID == "" || current.IndexGeneration != previous.IndexGeneration {
					return fmt.Errorf("document changed during indexing")
				}
				kb.Documents[i] = document
				return nil
			}
			if current.ContentChecksum == document.ContentChecksum && document.ContentChecksum != "" {
				return &DuplicateDocumentError{Existing: current}
			}
		}
		if previous.ID != "" {
			return fmt.Errorf("document deleted during indexing")
		}
		kb.Documents = append([]model.Document{document}, kb.Documents...)
		if kb.Wiki.Enabled && wikiAutoCompileReady(s.state.Config.Chat) {
			kb.Wiki.PendingSources[document.ID] = document.ContentChecksum
		}
		return nil
	})
	return document, err
}
