package service

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

// persistedIndexJob 把任务、取消标记、上传文档映射与单文档写入载荷一并保存。
type persistedIndexJob struct {
	Job       model.IndexJob
	UploadIDs []string
	Canceled  bool
	Documents map[string]model.Document
	WriteOp   *documentWriteJobSpec `json:"writeOp,omitempty"`
}

func writeDurableBytes(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// indexJobDir 与应用状态分开保存，Wiki 快照不会覆盖普通导入检查点。
func (s *AppService) indexJobDir() string {
	if s.store != nil && s.store.Path() != "" {
		return s.store.Path() + ".jobs"
	}
	return filepath.Join(s.staging.dir, "jobs")
}

// saveIndexJobLocked 调用方持有任务锁，成功返回才允许继续执行下一条。
func (s *AppService) saveIndexJobLocked(state *indexJobState) error {
	return writeDurableJSON(filepath.Join(s.indexJobDir(), state.job.ID+".json"), persistedIndexJob{
		Job:       cloneIndexJob(state.job),
		UploadIDs: state.uploadIDs,
		Canceled:  state.canceled,
		Documents: state.documents,
		WriteOp:   state.writeOp,
	})
}

// launchIndexJob 与 Close 共用锁，保证 Wait 不与新任务 Add 竞争。
func (s *AppService) launchIndexJob(state *indexJobState) error {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	if s.jobsClosed {
		return fmt.Errorf("index service is closing")
	}
	state.mu.Lock()
	if state.running {
		state.mu.Unlock()
		return fmt.Errorf("index job is already running")
	}
	state.running = true
	state.mu.Unlock()
	s.jobsWorkers.Add(1)
	go func() {
		defer s.jobsWorkers.Done()
		defer func() { state.mu.Lock(); state.running = false; state.mu.Unlock() }()
		s.runIndexJob(state)
	}()
	return nil
}

// recoverIndexJobs 恢复检查点，running 仅重做未确认条目，取消与终态绝不自动复活。
func (s *AppService) recoverIndexJobs() {
	paths, err := filepath.Glob(filepath.Join(s.indexJobDir(), "*.json"))
	if err != nil {
		log.Printf("list index jobs: %v", err)
		return
	}
	for _, path := range paths {
		body, err := os.ReadFile(path)
		var stored persistedIndexJob
		if err == nil {
			err = json.Unmarshal(body, &stored)
		}
		if err == nil && (stored.Job.ID == "" || filepath.Base(path) != stored.Job.ID+".json" || (stored.Documents == nil && stored.WriteOp == nil)) {
			err = fmt.Errorf("invalid index checkpoint")
		}
		if err != nil {
			log.Printf("recover index job %s: %v", filepath.Base(path), err)
			continue
		}
		if stored.Documents == nil {
			stored.Documents = map[string]model.Document{}
		}
		util.ObserveID(stored.Job.ID)
		for _, doc := range stored.Documents {
			util.ObserveID(doc.ID)
		}
		state := &indexJobState{
			job:       &stored.Job,
			uploadIDs: stored.UploadIDs,
			canceled:  stored.Canceled,
			documents: stored.Documents,
			writeOp:   stored.WriteOp,
		}
		s.jobsMu.Lock()
		s.jobs[state.job.ID] = state
		s.jobsMu.Unlock()
		if !state.canceled && (state.job.Status == indexJobQueued || state.job.Status == indexJobRunning) {
			if err := s.launchIndexJob(state); err != nil {
				log.Printf("resume index job: %v", err)
			}
		}
	}
}

// indexJobCheckpoint 发生持久化错误时停止任务，保留旧磁盘检查点供重启恢复。
func (s *AppService) indexJobCheckpoint(state *indexJobState) bool {
	if err := s.saveIndexJobLocked(state); err != nil {
		state.job.Status = indexJobFailed
		state.job.CurrentFileName = "检查点保存失败：" + err.Error()
		log.Printf("persist index job %s: %v", state.job.ID, err)
		return false
	}
	return true
}

// indexStagedJobUpload 使用稳定文档 ID 跨越“发布成功、检查点未写”的崩溃窗口。
func (s *AppService) indexStagedJobUpload(state *indexJobState, kbID, uploadID string) model.IndexJobItem {
	document := state.documents[uploadID]
	item := model.IndexJobItem{UploadID: uploadID, FileName: document.Name}
	if existing, err := s.GetDocument(kbID, document.ID); err == nil {
		if existing.Path != document.Path {
			item.ErrorCode, item.Error = indexErrorFailed, "checkpoint document identity conflicts with existing document"
			return item
		}
		item.Success, item.DocumentID = true, existing.ID
		return item
	}
	err := s.staging.claimUploads([]string{uploadID}, state.job.ID)
	copyAttempted := false
	if err == nil {
		copyAttempted = true
		err = s.staging.copyForJob(uploadID, state.job.ID, document.Path)
	}
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(document.Path)
		if err == nil {
			document.Size = info.Size()
			document.SizeLabel = util.FormatFileSize(info.Size())
		}
	}
	if err == nil {
		// 取消和最终发布共享任务锁，取消先发生时不允许发布候选文档。
		s.indexPublishGuards.Store(document.ID, func() (func(), error) {
			state.mu.Lock()
			if state.canceled {
				state.mu.Unlock()
				return nil, fmt.Errorf("index job canceled")
			}
			return state.mu.Unlock, nil
		})
		defer s.indexPublishGuards.Delete(document.ID)
		_, err = s.IndexDocumentWithLog(document, model.OperationSourceWeb, state.job.ID)
	}
	if err != nil {
		if copyAttempted && isPathWithinDir(s.serverConfig.UploadDir, document.Path) {
			_ = os.Remove(document.Path)
		}
		item.ErrorCode, item.Error = classifyIndexErrorCode(err), err.Error()
		return item
	}
	item.Success, item.DocumentID = true, document.ID
	return item
}

// runDocumentWriteJob 执行单文档追加或覆盖的后台重建任务，并在完成后清理持久化载荷。
func (s *AppService) runDocumentWriteJob(state *indexJobState) {
	state.mu.Lock()
	if state.canceled {
		state.mu.Unlock()
		return
	}
	if len(state.job.Items) > 0 {
		state.job.CurrentFileName = ""
		if state.job.Failed == 0 {
			state.job.Status = indexJobSucceeded
		} else {
			state.job.Status = indexJobFailed
		}
		state.job.UpdatedAt = util.NowRFC3339()
		s.indexJobCheckpoint(state)
		state.mu.Unlock()
		return
	}
	spec := *state.writeOp
	kbID := state.job.KnowledgeBaseID
	state.job.Status = indexJobRunning
	state.job.CurrentFileName = spec.FileName
	state.job.UpdatedAt = util.NowRFC3339()
	if !s.indexJobCheckpoint(state) {
		state.mu.Unlock()
		return
	}
	state.mu.Unlock()

	payload, err := os.ReadFile(spec.PayloadPath)
	if err == nil {
		switch spec.Operation {
		case documentWriteOpAppend:
			current, getErr := s.GetDocument(kbID, spec.DocumentID)
			if getErr != nil {
				err = getErr
			} else if spec.ExpectedGeneration != "" && current.IndexGeneration != spec.ExpectedGeneration {
				err = fmt.Errorf("document changed before append execution; verify content before retrying")
			} else {
				_, err = s.AppendDocumentContent(kbID, spec.DocumentID, string(payload))
			}
		case documentWriteOpUpdate:
			_, err = s.RewriteDocumentContent(kbID, spec.DocumentID, string(payload))
		default:
			err = fmt.Errorf("unsupported document write operation: %s", spec.Operation)
		}
	}

	item := model.IndexJobItem{
		UploadID:   spec.Operation,
		FileName:   spec.FileName,
		DocumentID: spec.DocumentID,
		Success:    err == nil,
	}
	if err != nil {
		item.ErrorCode = classifyIndexErrorCode(err)
		item.Error = err.Error()
	}

	state.mu.Lock()
	defer state.mu.Unlock()
	state.job.Items = append(state.job.Items, item)
	state.job.Completed = len(state.job.Items)
	state.job.CurrentFileName = ""
	if item.Success {
		state.job.Status = indexJobSucceeded
		state.job.Error = ""
	} else {
		state.job.Failed = 1
		state.job.Error = item.Error
		if state.canceled {
			state.job.Status = indexJobCanceled
		} else {
			state.job.Status = indexJobFailed
		}
	}
	state.job.UpdatedAt = util.NowRFC3339()
	if s.indexJobCheckpoint(state) && item.Success {
		_ = os.Remove(spec.PayloadPath)
	}
}
