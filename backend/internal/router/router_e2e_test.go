package router

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ai-localbase/internal/handler"
	"ai-localbase/internal/model"
	"ai-localbase/internal/service"
)

type qdrantCollectionState struct {
	points []service.QdrantPoint
}

type qdrantTestServer struct {
	mu          sync.Mutex
	collections map[string]*qdrantCollectionState
}

type embeddingTestResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
}

type chatTestResponse struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	Model   string `json:"model"`
	Choices []struct {
		Index   int `json:"index"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

func TestRouterLivenessAndJSONBodyLimit(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	live := performRequest(t, engine, http.MethodGet, "/livez", nil, "")
	if live.Code != http.StatusOK {
		t.Fatalf("expected livez 200, got %d body=%s", live.Code, live.Body.String())
	}
	ready := performRequest(t, engine, http.MethodGet, "/readyz", nil, "")
	if ready.Code != http.StatusOK {
		t.Fatalf("expected readyz 200, got %d body=%s", ready.Code, ready.Body.String())
	}

	oversized := bytes.Repeat([]byte("a"), int(defaultJSONBodyLimit)+32)
	resp := performRequest(t, engine, http.MethodPost, "/api/config/test-chat-model", bytes.NewReader(oversized), "application/json")
	if resp.Code != http.StatusRequestEntityTooLarge && resp.Code != http.StatusBadRequest {
		t.Fatalf("expected oversized JSON to be rejected, got %d body=%s", resp.Code, resp.Body.String())
	}
}

// TestWikiProgressHTTP 验证总进度经过真实路由、鉴权与分页参数校验。
func TestWikiProgressHTTP(t *testing.T) {
	engine, app, _, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	defer cleanup()
	id := app.ListKnowledgeBases()[0].ID
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/api/wiki/progress", 200},
		{"/api/wiki/progress?knowledgeBaseId=" + id + "&status=failed&limit=20", 200},
		{"/api/wiki/progress?knowledgeBaseId=missing", 404},
		{"/api/wiki/progress?offset=bad", 400},
		{"/api/wiki/progress?offset=-1", 400},
		{"/api/wiki/progress?limit=101", 400},
		{"/api/wiki/progress?status=invalid", 400},
	} {
		response := performRequest(t, engine, http.MethodGet, tc.path, nil, "")
		if response.Code != tc.status {
			t.Fatalf("%s: got %d, want %d: %s", tc.path, response.Code, tc.status, response.Body)
		}
	}
	secured, _, _, closeSecured := newTestRouterWithAccessTokenAndService(t, "progress-test-token")
	defer closeSecured()
	response := performRequest(t, secured, http.MethodGet, "/api/wiki/progress", nil, "")
	if response.Code != 401 {
		t.Fatalf("missing auth accepted: %d", response.Code)
	}
}

// TestWikiHTTPAndMCPWorkflow 通过真实 HTTP/MCP 接口验证整理、来源、体检和导出闭环。
func TestWikiHTTPAndMCPWorkflow(t *testing.T) {
	engine, app, _, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	defer cleanup()
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req model.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		var input struct {
			RelatedPages []struct {
				PageID       string `json:"pageId"`
				BaseRevision int    `json:"baseRevision"`
			} `json:"relatedPages"`
			Sources []struct {
				DocumentID string `json:"documentId"`
				Checksum   string `json:"checksum"`
				Content    string `json:"content"`
			} `json:"sources"`
		}
		_ = json.Unmarshal([]byte(req.Messages[len(req.Messages)-1].Content), &input)
		if len(input.Sources) != 1 {
			t.Error("missing source")
			w.WriteHeader(400)
			return
		}
		source := input.Sources[0]
		plan := model.WikiPlan{Pages: []model.WikiPageChange{{Title: "退款期限", PageType: "topic", Markdown: source.Content, SourceRefs: []model.WikiSourceRef{{DocumentID: source.DocumentID, Checksum: source.Checksum, Quote: source.Content}}}}}
		if len(input.RelatedPages) > 0 {
			plan.Pages[0].PageID = input.RelatedPages[0].PageID
			plan.Pages[0].BaseRevision = input.RelatedPages[0].BaseRevision
		}
		body, _ := json.Marshal(plan)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]any{"content": string(body), "role": "assistant"}}}})
	}))
	defer modelServer.Close()
	cfg := app.GetConfig()
	cfg.Chat = model.ChatConfig{Provider: "openai-compatible", BaseURL: modelServer.URL, Model: "wiki-test"}
	if _, err := app.UpdateConfig(model.ConfigUpdateRequest{Chat: cfg.Chat, Embedding: cfg.Embedding}); err != nil {
		t.Fatal(err)
	}
	id := app.ListKnowledgeBases()[0].ID
	root := "/api/knowledge-bases/" + id + "/wiki"
	if response := performRequest(t, engine, http.MethodGet, root, nil, ""); response.Code != 200 || !strings.Contains(response.Body.String(), `"enabled":true`) || !strings.Contains(response.Body.String(), `"autoCompileReady":true`) {
		t.Fatalf("default enabled: %d %s", response.Code, response.Body)
	}
	path := filepath.Join(t.TempDir(), "refund.md")
	if err := os.WriteFile(path, []byte("退款期限为七天。"), 0600); err != nil {
		t.Fatal(err)
	}
	app.AddDocument(id, model.Document{ID: "wiki-source", KnowledgeBaseID: id, Name: "退款规则", Path: path})
	request, _ := json.Marshal(map[string]any{"arguments": map[string]any{"knowledgeBaseId": id, "documentIds": []string{"wiki-source"}, "requestKey": "e2e"}})
	response := performRequest(t, engine, http.MethodPost, "/api/mcp/tools/wiki.ingest/call", bytes.NewReader(request), "application/json")
	if response.Code != 200 {
		t.Fatalf("MCP: %d %s", response.Code, response.Body)
	}
	var envelope struct {
		StructuredContent struct {
			Job model.WikiJob `json:"job"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	job := envelope.StructuredContent.Job
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		job, _ = app.GetWikiJob(id, job.ID)
		if job.Status != "queued" && job.Status != "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if job.Status != "succeeded" || len(job.ChangedPageIDs) != 1 {
		t.Fatalf("job: %+v", job)
	}
	pageID := job.ChangedPageIDs[0]
	response = performRequest(t, engine, http.MethodGet, root+"/pages/"+pageID, nil, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), "退款期限为七天") || strings.Contains(response.Body.String(), path) {
		t.Fatalf("page: %d %s", response.Code, response.Body)
	}
	checksum := job.SourceVersions["wiki-source"]
	response = performRequest(t, engine, http.MethodGet, root+"/sources/wiki-source/revisions/"+checksum+"?limit=2", nil, "")
	if response.Code != 200 || !strings.Contains(response.Body.String(), `"nextOffset":2`) {
		t.Fatalf("source: %d %s", response.Code, response.Body)
	}
	for _, target := range []string{root + "/pages?cursor=bad", root + "/pages?freshness=unknown", root + "/pages/" + pageID + "?limit=-1"} {
		if result := performRequest(t, engine, http.MethodGet, target, nil, ""); result.Code != 400 {
			t.Fatalf("invalid input accepted: %s %d", target, result.Code)
		}
	}
	response = performRequest(t, engine, http.MethodGet, root+"/export", nil, "")
	if response.Code != 200 || len(readZipEntries(t, response.Body.Bytes())) != 3 {
		t.Fatalf("export: %d", response.Code)
	}
	// 网页与 MCP 上传都沿用默认开关，无需额外调用 wiki.configure。
	for _, channel := range []string{"web", "mcp"} {
		var uploaded *httptest.ResponseRecorder
		if channel == "web" {
			uploaded = performMultipartUpload(t, engine, http.MethodPost, "/api/knowledge-bases/"+id+"/documents", "web.md", "网页退款期限为十天。")
		} else {
			uploaded = performJSONRequest(t, engine, http.MethodPost, "/api/mcp/tools/document.upload/call", map[string]any{"arguments": map[string]any{"knowledgeBaseId": id, "filename": "mcp.md", "content": "MCP退款期限为十四天。"}})
		}
		if uploaded.Code < 200 || uploaded.Code >= 300 || strings.Contains(uploaded.Body.String(), `"isError":true`) {
			t.Fatalf("%s upload: %d %s", channel, uploaded.Code, uploaded.Body)
		}
		kb, _ := app.WikiSnapshot(id)
		autoJob := kb.Wiki.Jobs[len(kb.Wiki.Jobs)-1]
		if !strings.HasPrefix(autoJob.RequestKey, "source:") {
			t.Fatalf("%s did not queue automatically: %+v", channel, autoJob)
		}
		deadline = time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			autoJob, _ = app.GetWikiJob(id, autoJob.ID)
			if autoJob.Status != "queued" && autoJob.Status != "running" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if autoJob.Status != "succeeded" {
			t.Fatalf("%s auto compilation: %+v", channel, autoJob)
		}
	}
	response = performRequest(t, engine, http.MethodPut, root, strings.NewReader(`null`), "application/json")
	if response.Code != 400 {
		t.Fatalf("null body: %d", response.Code)
	}
	response = performRequest(t, engine, http.MethodPut, root, strings.NewReader(`{"enabled":false}`), "application/json")
	if response.Code != 200 {
		t.Fatal(response.Body)
	}
	response = performRequest(t, engine, http.MethodPost, root+"/jobs", strings.NewReader(`{"kind":"ingest","documentIds":["wiki-source"],"requestKey":"disabled"}`), "application/json")
	if response.Code != 409 {
		t.Fatalf("disabled: %d %s", response.Code, response.Body)
	}
	// 浏览器验收显式启用本地夹具；普通测试不监听端口或等待人工。
	if os.Getenv("WIKI_BROWSER_CHECK") == "1" {
		_, err := app.SaveConversation(model.SaveConversationRequest{ID: "wiki-chat", Title: "退款知识验证", KnowledgeBaseID: id, Messages: []model.StoredChatMessage{{ID: "wiki-answer", Role: "assistant", Content: "退款期限为七天。", Metadata: map[string]any{"sources": []map[string]string{{"knowledgeBaseId": id, "documentId": "wiki-source", "documentName": "退款规则", "sourceChecksum": checksum, "quote": "退款期限为七天。", "pageId": pageID, "wikiRevision": "1", "kind": "source"}}}}}})
		if err != nil {
			t.Fatal(err)
		}
		server := &http.Server{Addr: "127.0.0.1:18080", Handler: engine, ReadHeaderTimeout: 5 * time.Second}
		engine.HandleFunc("/__stop", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200); go server.Close() })
		t.Log("本地浏览器夹具：http://127.0.0.1:18080")
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			t.Fatal(err)
		}
	}
}

func TestRouterConfigEndpoints(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	updatePayload := map[string]any{
		"chat": map[string]any{
			"provider":    "ollama",
			"baseUrl":     "http://chat.local/v1",
			"model":       "llama3.2",
			"apiKey":      "",
			"temperature": 0.4,
		},
		"embedding": map[string]any{
			"provider": "openai-compatible",
			"baseUrl":  "http://embed.local/v1",
			"model":    "bge-m3",
			"apiKey":   "embed-key",
		},
	}

	resp := performJSONRequest(t, engine, http.MethodPut, "/api/config", updatePayload)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var updated model.AppConfig
	decodeJSONResponse(t, resp.Body.Bytes(), &updated)
	if updated.Chat.BaseURL != "http://chat.local/v1" {
		t.Fatalf("expected chat baseUrl to be updated, got %s", updated.Chat.BaseURL)
	}
	if updated.Embedding.Model != "bge-m3" {
		t.Fatalf("expected embedding model to be updated, got %s", updated.Embedding.Model)
	}

	resp = performRequest(t, engine, http.MethodGet, "/api/config", nil, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var fetched model.AppConfig
	decodeJSONResponse(t, resp.Body.Bytes(), &fetched)
	if fetched.Chat.Temperature != 0.4 {
		t.Fatalf("expected persisted chat temperature 0.4, got %v", fetched.Chat.Temperature)
	}
	if fetched.Embedding.APIKey != "embed-key" {
		t.Fatalf("expected persisted embedding apiKey, got %s", fetched.Embedding.APIKey)
	}
}

func TestRouterRejectSensitiveStructuredUploadWithoutLocalOllama(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	updatePayload := map[string]any{
		"chat": map[string]any{
			"provider":    "openai-compatible",
			"baseUrl":     "http://chat.remote/v1",
			"model":       "gpt-test",
			"apiKey":      "chat-key",
			"temperature": 0.4,
		},
		"embedding": map[string]any{
			"provider": "openai-compatible",
			"baseUrl":  "http://embed.remote/v1",
			"model":    "bge-m3",
			"apiKey":   "embed-key",
		},
	}
	resp := performJSONRequest(t, engine, http.MethodPut, "/api/config", updatePayload)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	listResp := performRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}
	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}

	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbList.Items[0].ID),
		"sensitive.csv",
		"姓名,部门\n张三,销售部\n",
	)
	if uploadResp.Code != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}
	if !strings.Contains(uploadResp.Body.String(), "requires local ollama") {
		t.Fatalf("expected local ollama policy error, got %s", uploadResp.Body.String())
	}
}

func TestRouterKnowledgeBaseExportReturnsZip(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)

	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"export-notes.md",
		strings.Repeat("用于导出 ZIP 的 markdown 文档内容。", 20),
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	exportResp := performRequest(t, engine, http.MethodGet, fmt.Sprintf("/api/knowledge-bases/%s/export", kbID), nil, "")
	if exportResp.Code != http.StatusOK {
		t.Fatalf("expected export status 200, got %d, body=%s", exportResp.Code, exportResp.Body.String())
	}

	contentType := exportResp.Header().Get("Content-Type")
	if !strings.Contains(contentType, "application/zip") {
		t.Fatalf("expected export content type to contain application/zip, got %q", contentType)
	}

	contentDisposition := exportResp.Header().Get("Content-Disposition")
	if !strings.Contains(contentDisposition, "attachment;") || !strings.Contains(contentDisposition, ".zip") {
		t.Fatalf("expected export content disposition to contain attachment zip filename, got %q", contentDisposition)
	}

	entries := readZipEntries(t, exportResp.Body.Bytes())
	if _, ok := entries["manifest.json"]; !ok {
		t.Fatalf("expected export zip to include manifest.json, got entries=%v", mapKeys(entries))
	}

	hasDocumentMarkdown := false
	for entryPath := range entries {
		if strings.HasPrefix(entryPath, "documents/") && strings.HasSuffix(entryPath, ".md") {
			hasDocumentMarkdown = true
			break
		}
	}
	if !hasDocumentMarkdown {
		t.Fatalf("expected export zip to include documents/*.md, got entries=%v", mapKeys(entries))
	}
}

func TestRouterKnowledgeBaseExportSkipsMissingMarkdownArchive(t *testing.T) {
	engine, appService, _, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	defer cleanup()

	knowledgeBases := appService.ListKnowledgeBases()
	if len(knowledgeBases) == 0 {
		t.Fatal("expected default knowledge base")
	}
	kbID := knowledgeBases[0].ID

	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"missing-on-disk.md",
		strings.Repeat("用于制造归档文件丢失场景。", 20),
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)
	missingOnDiskMarkdownPath := mustReadMarkdownPathFromDocument(t, uploadResult.Uploaded, "uploaded document")
	if err := os.Remove(missingOnDiskMarkdownPath); err != nil {
		t.Fatalf("remove markdown archive %q to simulate missing on disk: %v", missingOnDiskMarkdownPath, err)
	}

	legacyPath := filepath.Join(t.TempDir(), "legacy-source.md")
	if err := os.WriteFile(legacyPath, []byte("遗留文档正文"), 0o644); err != nil {
		t.Fatalf("write legacy document source: %v", err)
	}
	appService.AddDocument(kbID, model.Document{
		ID:              "doc-legacy-no-markdown-archive",
		KnowledgeBaseID: kbID,
		Name:            "legacy-source.md",
		Path:            legacyPath,
		Status:          "indexed",
	})

	exportResp := performRequest(t, engine, http.MethodGet, fmt.Sprintf("/api/knowledge-bases/%s/export", kbID), nil, "")
	if exportResp.Code != http.StatusOK {
		t.Fatalf("expected export status 200, got %d, body=%s", exportResp.Code, exportResp.Body.String())
	}

	entries := readZipEntries(t, exportResp.Body.Bytes())
	manifestBytes, ok := entries["manifest.json"]
	if !ok {
		t.Fatalf("expected export zip to include manifest.json, got entries=%v", mapKeys(entries))
	}

	manifestDocuments := readManifestDocuments(t, manifestBytes)
	if len(manifestDocuments) == 0 {
		t.Fatalf("expected manifest documents to be non-empty, got %#v", manifestDocuments)
	}

	notGeneratedReason := mustFindManifestReason(t, manifestDocuments, "doc-legacy-no-markdown-archive", "legacy-source.md")
	if notGeneratedReason != "markdown archive not generated" {
		t.Fatalf("expected legacy document reason %q, got %q", "markdown archive not generated", notGeneratedReason)
	}

	missingOnDiskReason := mustFindManifestReason(t, manifestDocuments, uploadResult.Uploaded.ID, uploadResult.Uploaded.Name)
	if missingOnDiskReason != "markdown archive missing on disk" {
		t.Fatalf("expected uploaded document reason %q, got %q", "markdown archive missing on disk", missingOnDiskReason)
	}
}

func TestRouterKnowledgeBaseExportReturnsNotFoundWhenKnowledgeBaseMissing(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	resp := performRequest(t, engine, http.MethodGet, "/api/knowledge-bases/kb-not-found/export", nil, "")
	if resp.Code != http.StatusNotFound {
		t.Fatalf("expected status 404 for missing knowledge base export, got %d, body=%s", resp.Code, resp.Body.String())
	}
}

func TestRouterDeleteDocumentRemovesMarkdownArchive(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)

	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"delete-with-archive.md",
		strings.Repeat("删除文档时应该连 markdown 归档一起删掉。", 20),
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)
	if strings.TrimSpace(uploadResult.Uploaded.Path) == "" {
		t.Fatal("expected uploaded document path")
	}
	if filepath.Base(filepath.Dir(uploadResult.Uploaded.Path)) != kbID {
		t.Fatalf("expected uploaded source file to be stored under knowledge base dir %q, got %q", kbID, uploadResult.Uploaded.Path)
	}
	if strings.TrimSpace(uploadResult.Uploaded.MarkdownPath) == "" {
		t.Fatal("expected uploaded markdown archive path")
	}
	if _, err := os.Stat(uploadResult.Uploaded.MarkdownPath); err != nil {
		t.Fatalf("expected markdown archive %q to exist before deletion: %v", uploadResult.Uploaded.MarkdownPath, err)
	}

	deleteResp := performRequest(
		t,
		engine,
		http.MethodDelete,
		fmt.Sprintf("/api/knowledge-bases/%s/documents/%s", kbID, uploadResult.Uploaded.ID),
		nil,
		"",
	)
	if deleteResp.Code != http.StatusOK {
		t.Fatalf("expected delete status 200, got %d, body=%s", deleteResp.Code, deleteResp.Body.String())
	}

	if _, err := os.Stat(uploadResult.Uploaded.Path); !os.IsNotExist(err) {
		t.Fatalf("expected uploaded source file %q to be removed, got err=%v", uploadResult.Uploaded.Path, err)
	}
	if _, err := os.Stat(uploadResult.Uploaded.MarkdownPath); !os.IsNotExist(err) {
		t.Fatalf("expected markdown archive %q to be removed, got err=%v", uploadResult.Uploaded.MarkdownPath, err)
	}

	// 暂停向量删除，在同一知识库插入文档，验证删除完成后不会覆盖并发新增。
	deleteStarted := make(chan struct{})
	resumeDelete := make(chan struct{})
	qdrantHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/points/delete") {
			close(deleteStarted)
			<-resumeDelete
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"result":{"collections":[],"config":{"params":{"vectors":{"size":8,"distance":"Cosine"}}}},"status":"ok"}`)
	}))
	defer qdrantHTTP.Close()
	serverConfig := model.ServerConfig{QdrantURL: qdrantHTTP.URL, QdrantVectorSize: 8, StagingDir: filepath.Join(t.TempDir(), "staging")}
	concurrentService := service.NewAppService(service.NewQdrantService(serverConfig), service.NewAppStateStore(""), nil, serverConfig)
	concurrentKB := concurrentService.ListKnowledgeBases()[0].ID
	concurrentService.AddDocument(concurrentKB, model.Document{ID: "doc-remove", KnowledgeBaseID: concurrentKB})
	deleteResult := make(chan error, 1)
	go func() {
		_, err := concurrentService.DeleteDocument(concurrentKB, "doc-remove")
		deleteResult <- err
	}()
	select {
	case <-deleteStarted:
	case <-time.After(5 * time.Second):
		close(resumeDelete)
		t.Fatal("document deletion did not reach the vector service")
	}
	concurrentService.AddDocument(concurrentKB, model.Document{ID: "doc-keep", KnowledgeBaseID: concurrentKB})
	close(resumeDelete)
	if err := <-deleteResult; err != nil {
		t.Fatalf("concurrent document delete failed: %v", err)
	}
	remainingDocuments, err := concurrentService.GetKnowledgeBaseDocuments(concurrentKB)
	if err != nil || len(remainingDocuments) != 1 || remainingDocuments[0].ID != "doc-keep" {
		t.Fatalf("concurrent upload was overwritten: documents=%v, error=%v", remainingDocuments, err)
	}
}

func TestRouterDocumentDiagnosticsAndReindexE2E(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)
	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"diagnostics-reindex.md",
		strings.Repeat("文档详情和健康接口需要返回可验证的分块信息。", 120),
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)
	if uploadResult.Uploaded.ChunkCount == 0 || uploadResult.Uploaded.IndexedAt == "" {
		t.Fatalf("expected upload to persist index metadata, got %#v", uploadResult.Uploaded)
	}

	healthResp := performRequest(t, engine, http.MethodGet, fmt.Sprintf("/api/knowledge-bases/%s/health", kbID), nil, "")
	if healthResp.Code != http.StatusOK {
		t.Fatalf("expected health status 200, got %d, body=%s", healthResp.Code, healthResp.Body.String())
	}
	var health model.KnowledgeBaseHealthResponse
	decodeJSONResponse(t, healthResp.Body.Bytes(), &health)
	if health.Metrics.DocumentCount != 1 || health.Metrics.IndexedCount != 1 || len(health.Documents) != 1 {
		t.Fatalf("unexpected health response: %#v", health)
	}
	if health.Documents[0].NeedsReindex || health.Documents[0].ChunkCount == 0 {
		t.Fatalf("expected healthy indexed document, got %#v", health.Documents[0])
	}

	detailPath := fmt.Sprintf("/api/knowledge-bases/%s/documents/%s", kbID, uploadResult.Uploaded.ID)
	detailResp := performRequest(t, engine, http.MethodGet, detailPath, nil, "")
	if detailResp.Code != http.StatusOK {
		t.Fatalf("expected detail status 200, got %d, body=%s", detailResp.Code, detailResp.Body.String())
	}
	var detail model.DocumentDetailResponse
	decodeJSONResponse(t, detailResp.Body.Bytes(), &detail)
	if detail.Document.ID != uploadResult.Uploaded.ID || detail.Diagnostics.ChunkCount == 0 || len(detail.Chunks) == 0 {
		t.Fatalf("unexpected document detail: %#v", detail)
	}
	if detail.Chunks[0].Kind != "text" || !detail.Diagnostics.QdrantEnabled {
		t.Fatalf("expected text chunks with qdrant enabled, got %#v", detail.Diagnostics)
	}

	newContent := strings.Repeat("单文档重建后必须使用更新后的正文。", 140)
	if err := os.WriteFile(uploadResult.Uploaded.Path, []byte(newContent), 0o644); err != nil {
		t.Fatalf("rewrite uploaded source: %v", err)
	}
	reindexResp := performRequest(t, engine, http.MethodPost, detailPath+"/reindex", nil, "")
	if reindexResp.Code != http.StatusOK {
		t.Fatalf("expected reindex status 200, got %d, body=%s", reindexResp.Code, reindexResp.Body.String())
	}
	var reindexResult struct {
		Message         string         `json:"message"`
		KnowledgeBaseID string         `json:"knowledgeBaseId"`
		Document        model.Document `json:"document"`
	}
	decodeJSONResponse(t, reindexResp.Body.Bytes(), &reindexResult)
	if reindexResult.Document.ID != uploadResult.Uploaded.ID || reindexResult.Document.ChunkCount == 0 {
		t.Fatalf("unexpected reindex response: %#v", reindexResult)
	}
	if !strings.Contains(reindexResult.Document.ContentPreview, "单文档重建后必须使用更新后的正文") {
		t.Fatalf("expected updated preview, got %q", reindexResult.Document.ContentPreview)
	}

	detailResp = performRequest(t, engine, http.MethodGet, detailPath, nil, "")
	if detailResp.Code != http.StatusOK {
		t.Fatalf("expected refreshed detail status 200, got %d, body=%s", detailResp.Code, detailResp.Body.String())
	}
	decodeJSONResponse(t, detailResp.Body.Bytes(), &detail)
	if !strings.Contains(detail.RawContent, "单文档重建后必须使用更新后的正文") {
		t.Fatalf("expected refreshed raw content, got %q", detail.RawContent)
	}

	healthResp = performRequest(t, engine, http.MethodGet, fmt.Sprintf("/api/knowledge-bases/%s/health", kbID), nil, "")
	decodeJSONResponse(t, healthResp.Body.Bytes(), &health)
	if health.Metrics.DocumentCount != 1 || len(health.Documents) != 1 {
		t.Fatalf("expected reindex to replace document without duplication, got %#v", health)
	}
}

func TestRouterDocumentDiagnosticsReturnErrorsForMissingResources(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)
	tests := []struct {
		method string
		path   string
		status int
	}{
		{method: http.MethodGet, path: "/api/knowledge-bases/kb-missing/health", status: http.StatusNotFound},
		{method: http.MethodGet, path: fmt.Sprintf("/api/knowledge-bases/%s/documents/doc-missing", kbID), status: http.StatusNotFound},
		{method: http.MethodPost, path: fmt.Sprintf("/api/knowledge-bases/%s/documents/doc-missing/reindex", kbID), status: http.StatusBadRequest},
	}
	for _, test := range tests {
		resp := performRequest(t, engine, test.method, test.path, nil, "")
		if resp.Code != test.status {
			t.Fatalf("expected %s %s status %d, got %d, body=%s", test.method, test.path, test.status, resp.Code, resp.Body.String())
		}
	}
}

func TestRouterUploadRetrievalAndChatE2E(t *testing.T) {
	engine, appService, modelBaseURL, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	defer cleanup()

	listResp := performRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}
	knowledgeBaseID := kbList.Items[0].ID

	documentContent := `# Redis 核心特点

Redis 是一个开源的内存数据结构存储系统，可用作数据库、缓存和消息代理。

## 主要特性

Redis 支持字符串、哈希、列表、集合、有序集合等多种数据结构。
Redis 具有极高的读写性能，单机每秒可处理数十万次请求。
Redis 支持数据持久化，可将内存中的数据保存到磁盘，重启后恢复。
Redis 支持主从复制，可实现读写分离与高可用部署。
Redis 提供发布订阅功能，支持消息传递模式。
Redis 支持 Lua 脚本，可实现原子性复杂操作。
Redis 内置事务支持，通过 MULTI/EXEC 命令实现。
Redis 支持过期时间设置，适合用作会话缓存或临时数据存储。

## 常见应用场景

缓存加速：将热点数据存入 Redis，减少数据库压力，提升响应速度。
计数器：利用 INCR 命令实现高并发下的精确计数，如页面浏览量统计。
排行榜：使用有序集合实现实时排行榜功能，支持按分数快速查询。
分布式锁：通过 SET NX 命令实现分布式锁，保证多节点下的互斥访问。
消息队列：使用列表结构实现简单的消息队列，支持生产者消费者模式。
会话管理：将用户会话数据存入 Redis，实现跨服务器的会话共享。
`
	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", knowledgeBaseID),
		"redis-notes.md",
		documentContent,
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)
	if uploadResult.Uploaded.Status != "indexed" {
		t.Fatalf("expected uploaded document status indexed, got %s", uploadResult.Uploaded.Status)
	}
	if !strings.Contains(uploadResult.Uploaded.ContentPreview, "Redis") {
		t.Fatalf("expected content preview to contain indexed text, got %q", uploadResult.Uploaded.ContentPreview)
	}

	chatPayload := map[string]any{
		"conversationId":  "conv-e2e-1",
		"model":           "chat-test-model",
		"knowledgeBaseId": knowledgeBaseID,
		"documentId":      uploadResult.Uploaded.ID,
		"config": map[string]any{
			"provider":    "ollama",
			"baseUrl":     modelBaseURL,
			"model":       "chat-test-model",
			"apiKey":      "",
			"temperature": 0.2,
		},
		"messages": []map[string]string{{
			"role":    "user",
			"content": "请说明 Redis 的核心特点",
		}},
	}

	resp := performJSONRequest(t, engine, http.MethodPost, "/v1/chat/completions", chatPayload)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var chatResult model.ChatCompletionResponse
	decodeJSONResponse(t, resp.Body.Bytes(), &chatResult)
	if len(chatResult.Choices) == 0 {
		t.Fatal("expected chat choices")
	}
	answer := chatResult.Choices[0].Message.Content
	if !strings.Contains(answer, "Redis") {
		t.Fatalf("expected answer to mention Redis, got %q", answer)
	}

	sources, ok := chatResult.Metadata["sources"].([]any)
	if !ok || len(sources) == 0 {
		t.Fatalf("expected retrieval sources in metadata, got %#v", chatResult.Metadata["sources"])
	}

	// 同一个问题先命中有文档的知识库，再切换空库和其他文档范围，不能复用越界片段。
	appService.SetSemanticCache(service.NewSemanticCache(0, 0, 0))
	emptyKB, err := appService.CreateKnowledgeBase(model.KnowledgeBaseInput{Name: "空白资料库"})
	if err != nil {
		t.Fatalf("create empty knowledge base: %v", err)
	}
	request := model.ChatCompletionRequest{
		KnowledgeBaseID: knowledgeBaseID,
		Messages:        []model.ChatMessage{{Role: "user", Content: "请说明 Redis 的核心特点"}},
	}
	chunks, err := appService.EvaluateRetrieve(request)
	if err != nil || len(chunks) == 0 {
		t.Fatalf("warm scoped retrieval cache: chunks=%d, error=%v", len(chunks), err)
	}
	request.KnowledgeBaseID = emptyKB.ID
	chunks, err = appService.EvaluateRetrieve(request)
	if err != nil || len(chunks) != 0 {
		t.Errorf("cache crossed knowledge base scope: chunks=%d, error=%v", len(chunks), err)
	}
	request.KnowledgeBaseID = knowledgeBaseID
	request.DocumentID = "doc-without-vectors"
	chunks, err = appService.EvaluateRetrieve(request)
	if err == nil || len(chunks) != 0 {
		t.Errorf("missing document scope must fail without cached results: chunks=%d, error=%v", len(chunks), err)
	}
	// 删除文档后再次提问必须重新检索，不能继续返回仍在 TTL 内的已删除片段。
	if _, err := appService.DeleteDocument(knowledgeBaseID, uploadResult.Uploaded.ID); err != nil {
		t.Fatalf("delete cached document: %v", err)
	}
	request.DocumentID = ""
	chunks, err = appService.EvaluateRetrieve(request)
	if err != nil || len(chunks) != 0 {
		t.Errorf("cache retained deleted document: chunks=%d, error=%v", len(chunks), err)
	}
}

func TestRouterStructuredCSVCountQuestionUsesDeterministicAnswer(t *testing.T) {
	engine, modelBaseURL, cleanup := newTestRouter(t)
	defer cleanup()

	listResp := performRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}
	knowledgeBaseID := kbList.Items[0].ID

	csvContent := "姓名,性别,职称,教龄\n张三,男,高级职称,20\n李四,女,中级职称,8\n王五,男,无职称,4\n赵六,女,助教,1\n"
	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", knowledgeBaseID),
		"employees.csv",
		csvContent,
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)

	chatPayload := map[string]any{
		"conversationId":  "conv-e2e-csv-count",
		"model":           "chat-test-model",
		"knowledgeBaseId": knowledgeBaseID,
		"documentId":      uploadResult.Uploaded.ID,
		"config": map[string]any{
			"provider":    "ollama",
			"baseUrl":     modelBaseURL,
			"model":       "chat-test-model",
			"apiKey":      "",
			"temperature": 0.2,
		},
		"messages": []map[string]string{{
			"role":    "user",
			"content": "这个文档有多少名员工",
		}},
	}

	resp := performJSONRequest(t, engine, http.MethodPost, "/v1/chat/completions", chatPayload)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var chatResult model.ChatCompletionResponse
	decodeJSONResponse(t, resp.Body.Bytes(), &chatResult)
	if len(chatResult.Choices) == 0 {
		t.Fatal("expected chat choices")
	}
	answer := chatResult.Choices[0].Message.Content
	if !strings.Contains(answer, "**总记录数**：4 条") {
		t.Fatalf("expected deterministic count answer, got %q", answer)
	}
	if !strings.Contains(answer, "后端直接读取结构化文件行数") {
		t.Fatalf("expected local structured evidence note, got %q", answer)
	}
	if strings.Contains(answer, "字段：") {
		t.Fatalf("expected field list to be omitted for count question, got %q", answer)
	}
	if chatResult.Metadata["fallbackStrategy"] != "structured-data-query" {
		t.Fatalf("expected structured fallback strategy, got %#v", chatResult.Metadata)
	}
	sources, ok := chatResult.Metadata["sources"].([]any)
	if !ok || len(sources) != 1 {
		t.Fatalf("expected one structured source, got %#v", chatResult.Metadata["sources"])
	}
	source, ok := sources[0].(map[string]any)
	if !ok || source["sourceType"] != "structured-data" || source["documentId"] != uploadResult.Uploaded.ID {
		t.Fatalf("unexpected structured source metadata: %#v", sources[0])
	}

	streamPayload := map[string]any{
		"conversationId":  "conv-e2e-csv-count-stream",
		"model":           "chat-test-model",
		"knowledgeBaseId": knowledgeBaseID,
		"documentId":      uploadResult.Uploaded.ID,
		"messages": []map[string]string{{
			"role":    "user",
			"content": "这个表格有多少条员工记录",
		}},
	}
	streamResp := performJSONRequest(t, engine, http.MethodPost, "/v1/chat/completions/stream", streamPayload)
	if streamResp.Code != http.StatusOK {
		t.Fatalf("expected structured stream status 200, got %d, body=%s", streamResp.Code, streamResp.Body.String())
	}
	streamBody := streamResp.Body.String()
	if !strings.Contains(streamResp.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected event stream content type, got %q", streamResp.Header().Get("Content-Type"))
	}
	for _, expected := range []string{"event:meta", "event:chunk", "event:done", "structured-data-query", "总记录数"} {
		if !strings.Contains(streamBody, expected) {
			t.Fatalf("expected %q in structured stream body, got %q", expected, streamBody)
		}
	}
}

func TestRouterProtectedRoutesRequireBearerToken(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	rootResp := performRequest(t, engine, http.MethodGet, "/", nil, "")
	if rootResp.Code != http.StatusOK {
		t.Fatalf("expected root to remain public, got %d, body=%s", rootResp.Code, rootResp.Body.String())
	}

	healthResp := performRequest(t, engine, http.MethodGet, "/health", nil, "")
	if healthResp.Code != http.StatusOK {
		t.Fatalf("expected health to remain public, got %d, body=%s", healthResp.Code, healthResp.Body.String())
	}

	var healthBody struct {
		Status       string `json:"status"`
		AuthRequired bool   `json:"auth_required"`
	}
	decodeJSONResponse(t, healthResp.Body.Bytes(), &healthBody)
	if !healthBody.AuthRequired {
		t.Fatalf("expected /health to expose auth_required=true when access token is configured, got %#v", healthBody)
	}

	configResp := performRequest(t, engine, http.MethodGet, "/api/config", nil, "")
	if configResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected protected config route to require token, got %d, body=%s", configResp.Code, configResp.Body.String())
	}

	// 通用上传同样会写入知识库，必须在解析文件前拒绝未认证请求。
	uploadResp := performRequest(t, engine, http.MethodPost, "/upload", nil, "")
	if uploadResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected legacy upload route to require token, got %d", uploadResp.Code)
	}

	verifyResp := performRequest(t, engine, http.MethodGet, "/api/auth/verify", nil, "")
	if verifyResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected auth verify route to require token, got %d, body=%s", verifyResp.Code, verifyResp.Body.String())
	}

	chatResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/v1/chat/completions", map[string]any{
		"conversationId": "conv-auth-unauthorized",
		"messages": []map[string]string{{
			"role":    "user",
			"content": "你好",
		}},
	}, "wrong-token")
	if chatResp.Code != http.StatusUnauthorized {
		t.Fatalf("expected chat route to reject wrong token, got %d, body=%s", chatResp.Code, chatResp.Body.String())
	}
}

func TestMCPRouteRequiresBearerToken(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("expected mcp route to require bearer token with 401, got %d, body=%s", resp.Code, resp.Body.String())
	}
}

func TestAPIMCPRouteRequiresBearerToken(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performJSONRequest(t, engine, http.MethodPost, "/api/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{},
	})
	if resp.Code != http.StatusUnauthorized {
		t.Fatalf("expected api mcp route to require bearer token with 401, got %d, body=%s", resp.Code, resp.Body.String())
	}
}

func TestMCPInitializeReturnsJSONRPCResult(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "test-client",
				"version": "1.0.0",
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected authorized /mcp initialize to return 200 json-rpc result, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp map[string]any
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp["jsonrpc"] != "2.0" {
		t.Fatalf("expected jsonrpc version 2.0, got %#v", rpcResp["jsonrpc"])
	}
	if _, ok := rpcResp["result"]; !ok {
		t.Fatalf("expected json-rpc response to contain result, got %#v", rpcResp)
	}
}

func TestAPIMCPInitializeReturnsJSONRPCResult(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/api/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo": map[string]any{
				"name":    "test-client",
				"version": "1.0.0",
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected authorized /api/mcp initialize to return 200 json-rpc result, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp map[string]any
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp["jsonrpc"] != "2.0" {
		t.Fatalf("expected jsonrpc version 2.0, got %#v", rpcResp["jsonrpc"])
	}
	if _, ok := rpcResp["result"]; !ok {
		t.Fatalf("expected json-rpc response to contain result, got %#v", rpcResp)
	}
}

func TestMCPInitializedNotificationReturnsAcceptedWithoutBody(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
		"params":  map[string]any{},
	}, "app-access-token")
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected initialized notification to return 202, got %d, body=%s", resp.Code, resp.Body.String())
	}
	if strings.TrimSpace(resp.Body.String()) != "" {
		t.Fatalf("expected initialized notification response body to be empty, got %q", resp.Body.String())
	}
}

func TestAPIMCPToolCallReturnsTopLevelStructuredContent(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/api/mcp/tools/knowledge_base.create/call", map[string]any{
		"arguments": map[string]any{
			"name":        "API MCP 新知识库",
			"description": "通过 API MCP 工具调用创建的知识库",
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected api mcp tool call to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var apiResp struct {
		Name              string `json:"name"`
		StructuredContent struct {
			ID              string `json:"id"`
			KnowledgeBaseID string `json:"knowledgeBaseId"`
			Name            string `json:"name"`
			Created         bool   `json:"created"`
		} `json:"structuredContent"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &apiResp)
	if apiResp.Name != "knowledge_base.create" {
		t.Fatalf("expected response name knowledge_base.create, got %q", apiResp.Name)
	}
	if apiResp.StructuredContent.ID == "" {
		t.Fatal("expected created knowledge base id")
	}
	if apiResp.StructuredContent.KnowledgeBaseID != apiResp.StructuredContent.ID {
		t.Fatalf("expected knowledgeBaseId to equal id, got id=%q knowledgeBaseId=%q", apiResp.StructuredContent.ID, apiResp.StructuredContent.KnowledgeBaseID)
	}
	if !apiResp.StructuredContent.Created {
		t.Fatal("expected first api mcp knowledge_base.create call to create knowledge base")
	}
	if apiResp.StructuredContent.Name != "API MCP 新知识库" {
		t.Fatalf("expected created knowledge base name, got %q", apiResp.StructuredContent.Name)
	}
	if len(apiResp.Content) == 0 {
		t.Fatal("expected api mcp tool call to include content summary blocks")
	}
}

func TestMCPResourcesListReturnsKnowledgeBaseResources(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      101,
		"method":  "resources/list",
		"params":  map[string]any{},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected resources/list to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Resources []struct {
				URI string `json:"uri"`
			} `json:"resources"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected resources/list to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Resources) == 0 {
		t.Fatal("expected resources/list to return at least one resource")
	}
	if !strings.HasPrefix(rpcResp.Result.Resources[0].URI, "ai-localbase://knowledge-bases") {
		t.Fatalf("expected first resource uri to use ai-localbase knowledge base scheme, got %q", rpcResp.Result.Resources[0].URI)
	}
}

func TestMCPResourceTemplatesListReturnsKnowledgeBaseTemplate(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      102,
		"method":  "resources/templates/list",
		"params":  map[string]any{},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected resources/templates/list to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			ResourceTemplates []struct {
				URITemplate string `json:"uriTemplate"`
			} `json:"resourceTemplates"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected resources/templates/list to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.ResourceTemplates) == 0 {
		t.Fatal("expected resources/templates/list to return at least one template")
	}
	if rpcResp.Result.ResourceTemplates[0].URITemplate != "ai-localbase://knowledge-bases/{knowledgeBaseId}" {
		t.Fatalf("expected knowledge base template uri, got %q", rpcResp.Result.ResourceTemplates[0].URITemplate)
	}
}

func TestMCPResourcesReadReturnsKnowledgeBaseListJSON(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      103,
		"method":  "resources/read",
		"params": map[string]any{
			"uri": "ai-localbase://knowledge-bases",
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected resources/read to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Contents []struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"contents"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected resources/read to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Contents) == 0 {
		t.Fatal("expected resources/read to return at least one content item")
	}
	if rpcResp.Result.Contents[0].URI != "ai-localbase://knowledge-bases" {
		t.Fatalf("expected resources/read uri to match request, got %q", rpcResp.Result.Contents[0].URI)
	}
	if !strings.Contains(rpcResp.Result.Contents[0].Text, "默认知识库") {
		t.Fatalf("expected resources/read text to contain default knowledge base, got %q", rpcResp.Result.Contents[0].Text)
	}
}

func TestMCPToolsCallKnowledgeBaseListReturnsNamesAndIDs(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      104,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "knowledge_base.list",
			"arguments": map[string]any{},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected knowledge_base.list to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			StructuredContent struct {
				Items []struct {
					ID              string `json:"id"`
					KnowledgeBaseID string `json:"knowledgeBaseId"`
					Name            string `json:"name"`
					DocumentCount   int    `json:"documentCount"`
				} `json:"items"`
			} `json:"structuredContent"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected knowledge_base.list to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.StructuredContent.Items) == 0 {
		t.Fatal("expected knowledge_base.list to return at least one knowledge base")
	}
	first := rpcResp.Result.StructuredContent.Items[0]
	if first.ID == "" || first.KnowledgeBaseID != first.ID {
		t.Fatalf("expected item to include matching id and knowledgeBaseId, got %#v", first)
	}
	if first.Name == "" {
		t.Fatalf("expected item to include knowledge base name, got %#v", first)
	}
	if len(rpcResp.Result.Content) == 0 || !strings.Contains(rpcResp.Result.Content[0].Text, first.ID) || !strings.Contains(rpcResp.Result.Content[0].Text, first.Name) {
		t.Fatalf("expected text summary to include knowledge base name and id, got %#v", rpcResp.Result.Content)
	}
}

func TestMCPToolsListReturnsExpectedTools(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	expectedTools := []string{
		"chat_ask",
		"knowledge_base_search",
		"knowledge_base_create",
		"document_upload",
		"document_append",
		"document_update",
		"document_delete",
		"knowledge_base_list",
		"document_list",
		"document_detail",
		"document_summarize",
		"structured_data_query",
		"knowledge_base_health",
		"conversation_list",
		"conversation_get",
		"job_get",
		"explicit_rule_list",
		"explicit_rule_upsert",
		"explicit_rule_archive",
		"wiki_get", "wiki_configure", "wiki_ingest", "wiki_lint", "wiki_job_get", "wiki_job_retry",
		"wiki_page_list", "wiki_page_get", "wiki_source_get", "wiki_capture", "wiki_issue_list", "wiki_issue_update",
		"wiki_fact_list", "wiki_fact_get", "wiki_fact_update", "wiki_fact_promote",
	}

	// /mcp 严格返回标准 MCP 字段（name / description / inputSchema）且工具名不含点号。
	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/list",
		"params":  map[string]any{},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected /mcp tools/list to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var standardResp struct {
		JSONRPC string `json:"jsonrpc"`
		Result  struct {
			Tools []map[string]any `json:"tools"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &standardResp)
	if standardResp.Error != nil {
		t.Fatalf("expected /mcp tools/list to return result, got error=%+v", *standardResp.Error)
	}
	if standardResp.JSONRPC != "2.0" {
		t.Fatalf("expected jsonrpc version 2.0, got %q", standardResp.JSONRPC)
	}
	if len(standardResp.Result.Tools) != len(expectedTools) {
		t.Fatalf("expected %d standard tools, got %d", len(expectedTools), len(standardResp.Result.Tools))
	}
	for index, expectedName := range expectedTools {
		tool := standardResp.Result.Tools[index]
		name, _ := tool["name"].(string)
		if name != expectedName {
			t.Fatalf("expected /mcp tool %d to be %s, got %q", index+1, expectedName, name)
		}
		if strings.Contains(name, ".") {
			t.Fatalf("expected /mcp tool name %q not to contain '.'", name)
		}
		for _, forbidden := range []string{"parameters", "invocation", "response"} {
			if _, exists := tool[forbidden]; exists {
				t.Fatalf("expected /mcp tool %s not to expose non-standard field %q", name, forbidden)
			}
		}
		schema, ok := tool["inputSchema"].(map[string]any)
		if !ok || schema["type"] != "object" {
			t.Fatalf("expected /mcp tool %s to expose valid object inputSchema, got %#v", name, tool["inputSchema"])
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Fatalf("expected /mcp tool %s inputSchema.properties to be object, got %#v", name, schema["properties"])
		}
	}

	// /api/mcp 保留扩展调用元数据，便于普通 HTTP 客户端和脚本自省。
	apiResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/api/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/list",
		"params":  map[string]any{},
	}, "app-access-token")
	if apiResp.Code != http.StatusOK {
		t.Fatalf("expected /api/mcp tools/list to return 200, got %d, body=%s", apiResp.Code, apiResp.Body.String())
	}

	var rpcResp struct {
		JSONRPC string `json:"jsonrpc"`
		Result  struct {
			Tools []model.MCPTool `json:"tools"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, apiResp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected /api/mcp tools/list to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Tools) != len(expectedTools) {
		t.Fatalf("expected %d extended tools, got %d", len(expectedTools), len(rpcResp.Result.Tools))
	}
	for index, expectedName := range expectedTools {
		tool := rpcResp.Result.Tools[index]
		if tool.Name != expectedName {
			t.Fatalf("expected /api/mcp tool %d to be %s, got %q", index+1, expectedName, tool.Name)
		}
		if tool.Invocation.JSONRPC.Method != "tools/call" {
			t.Fatalf("expected tool %s to include jsonrpc tools/call invocation, got %#v", tool.Name, tool.Invocation.JSONRPC)
		}
		if tool.Invocation.JSONRPC.Params["name"] != tool.Name {
			t.Fatalf("expected tool %s jsonrpc params to include tool name, got %#v", tool.Name, tool.Invocation.JSONRPC.Params)
		}
		if tool.Invocation.HTTP.Method != http.MethodPost {
			t.Fatalf("expected tool %s to use POST api invocation, got %#v", tool.Name, tool.Invocation.HTTP)
		}
		if !strings.Contains(tool.Invocation.HTTP.Path, tool.Name) {
			t.Fatalf("expected tool %s api path to include tool name, got %q", tool.Name, tool.Invocation.HTTP.Path)
		}
		if tool.Response == nil {
			t.Fatalf("expected tool %s to include response fields", tool.Name)
		}
	}
	chatTool := rpcResp.Result.Tools[0]
	if len(chatTool.Parameters) != 5 {
		t.Fatalf("expected chat_ask to include 5 parameters, got %#v", chatTool.Parameters)
	}
	if chatTool.Parameters[0].Name != "message" || !chatTool.Parameters[0].Required {
		t.Fatalf("expected chat_ask message to be required, got %#v", chatTool.Parameters[0])
	}
	if chatTool.Parameters[1].Name != "knowledgeBaseId" || chatTool.Parameters[1].Required {
		t.Fatalf("expected chat_ask knowledgeBaseId to be optional, got %#v", chatTool.Parameters[1])
	}
	if chatTool.Parameters[4].Name != "scope" || chatTool.Parameters[4].Required {
		t.Fatalf("expected chat_ask scope to be optional, got %#v", chatTool.Parameters[4])
	}
	if len(chatTool.Response) == 0 || chatTool.Response[0].Name != "content" {
		t.Fatalf("expected chat_ask response to describe content field, got %#v", chatTool.Response)
	}
}

func TestMCPAsyncDocumentWritesAndJobGet(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	callMCPWithText := func(id int, toolName string, arguments map[string]any) (string, map[string]any, *model.JSONRPCError) {
		t.Helper()
		resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      toolName,
				"arguments": arguments,
			},
		}, "app-access-token")
		if resp.Code != http.StatusOK {
			t.Fatalf("expected %s to return 200, got %d, body=%s", toolName, resp.Code, resp.Body.String())
		}
		var rpcResp struct {
			Result struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				StructuredContent map[string]any `json:"structuredContent"`
				IsError           bool           `json:"isError"`
			} `json:"result"`
			Error *model.JSONRPCError `json:"error"`
		}
		decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
		if rpcResp.Result.IsError {
			t.Fatalf("unexpected tool isError for %s", toolName)
		}
		text := ""
		if len(rpcResp.Result.Content) > 0 {
			text = rpcResp.Result.Content[0].Text
		}
		return text, rpcResp.Result.StructuredContent, rpcResp.Error
	}
	callMCP := func(id int, toolName string, arguments map[string]any) (map[string]any, *model.JSONRPCError) {
		t.Helper()
		_, structured, rpcErr := callMCPWithText(id, toolName, arguments)
		return structured, rpcErr
	}

	waitJob := func(jobID string) map[string]any {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			res, rpcErr := callMCP(99, "job_get", map[string]any{"jobId": jobID})
			if rpcErr != nil {
				t.Fatalf("job_get failed: %+v", *rpcErr)
			}
			status, _ := res["status"].(string)
			if status == "succeeded" || status == "failed" || status == "canceled" || status == "partial-failed" {
				return res
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for job %s", jobID)
		return nil
	}

	// 1. 下划线名创建知识库
	created, rpcErr := callMCP(1, "knowledge_base_create", map[string]any{
		"name":        "异步测试库",
		"description": "验证异步上传与下划线工具名",
	})
	if rpcErr != nil {
		t.Fatalf("knowledge_base_create failed: %+v", *rpcErr)
	}
	kbID, _ := created["knowledgeBaseId"].(string)
	if kbID == "" {
		t.Fatalf("expected knowledgeBaseId, got %#v", created)
	}

	// 2. document_upload async=true -> job_get -> document_detail 验证落盘
	uploadRes, rpcErr := callMCP(2, "document_upload", map[string]any{
		"knowledgeBaseId": kbID,
		"filename":        "async-note.md",
		"content":         "# 第一版\n\n异步上传正文。",
		"async":           true,
	})
	if rpcErr != nil {
		t.Fatalf("document_upload async failed: %+v", *rpcErr)
	}
	if isAsync, _ := uploadRes["async"].(bool); !isAsync {
		t.Fatalf("expected async=true in upload response, got %#v", uploadRes)
	}
	uploadJobID, _ := uploadRes["jobId"].(string)
	if uploadJobID == "" {
		t.Fatalf("expected jobId in async upload response, got %#v", uploadRes)
	}
	uploadJobDone := waitJob(uploadJobID)
	if uploadJobDone["status"] != "succeeded" {
		t.Fatalf("expected upload job succeeded, got %#v", uploadJobDone)
	}
	jobObj := uploadJobDone["job"].(map[string]any)
	items := jobObj["items"].([]any)
	docID := items[0].(map[string]any)["documentId"].(string)
	if docID == "" {
		t.Fatalf("expected documentId in completed upload job item, got %#v", items[0])
	}

	// 3. document_append async=true -> job_get -> 校验正文已追加
	appendRes, rpcErr := callMCP(3, "document_append", map[string]any{
		"knowledgeBaseId": kbID,
		"documentId":      docID,
		"content":         "\n\n追加段：异步追加验证通过。",
		"async":           true,
	})
	if rpcErr != nil {
		t.Fatalf("document_append async failed: %+v", *rpcErr)
	}
	appendJobDone := waitJob(appendRes["jobId"].(string))
	if appendJobDone["status"] != "succeeded" {
		t.Fatalf("expected append job succeeded, got %#v", appendJobDone)
	}
	detailAfterAppend, rpcErr := callMCP(4, "document_detail", map[string]any{
		"knowledgeBaseId": kbID,
		"documentId":      docID,
	})
	if rpcErr != nil {
		t.Fatalf("document_detail after append failed: %+v", *rpcErr)
	}
	detailObj := detailAfterAppend["detail"].(map[string]any)
	if content, _ := detailObj["rawContent"].(string); !strings.Contains(content, "异步上传正文") || !strings.Contains(content, "异步追加验证通过") {
		t.Fatalf("unexpected appended content: %q", content)
	}

	// 4. document_update async=true -> job_get -> 校验正文已覆盖
	updateRes, rpcErr := callMCP(5, "document_update", map[string]any{
		"knowledgeBaseId": kbID,
		"documentId":      docID,
		"content":         "# 最终版\n\n异步覆盖后的完整内容。",
		"async":           true,
	})
	if rpcErr != nil {
		t.Fatalf("document_update async failed: %+v", *rpcErr)
	}
	updateJobDone := waitJob(updateRes["jobId"].(string))
	if updateJobDone["status"] != "succeeded" {
		t.Fatalf("expected update job succeeded, got %#v", updateJobDone)
	}
	detailTextAfterUpdate, detailAfterUpdate, rpcErr := callMCPWithText(6, "document_detail", map[string]any{
		"knowledgeBaseId": kbID,
		"documentId":      docID,
	})
	if rpcErr != nil {
		t.Fatalf("document_detail after update failed: %+v", *rpcErr)
	}
	updatedContent, _ := detailAfterUpdate["detail"].(map[string]any)["rawContent"].(string)
	if !strings.Contains(updatedContent, "异步覆盖后的完整内容") || strings.Contains(updatedContent, "异步追加验证通过") {
		t.Fatalf("unexpected updated content: %q", updatedContent)
	}
	if !strings.Contains(detailTextAfterUpdate, docID) || !strings.Contains(detailTextAfterUpdate, "异步覆盖后的完整内容") {
		t.Fatalf("expected document_detail content[0].text to include structured payload, got %q", detailTextAfterUpdate)
	}

	listText, _, rpcErr := callMCPWithText(11, "document_list", map[string]any{"knowledgeBaseId": kbID})
	if rpcErr != nil {
		t.Fatalf("document_list failed: %+v", *rpcErr)
	}
	if !strings.Contains(listText, docID) || !strings.Contains(listText, "async-note.md") {
		t.Fatalf("expected document_list content[0].text to include document id and name, got %q", listText)
	}

	jobText, _, rpcErr := callMCPWithText(12, "job_get", map[string]any{"jobId": updateRes["jobId"]})
	if rpcErr != nil {
		t.Fatalf("job_get failed: %+v", *rpcErr)
	}
	if !strings.Contains(jobText, docID) || !strings.Contains(jobText, `"status":"succeeded"`) {
		t.Fatalf("expected job_get content[0].text to include structured job payload, got %q", jobText)
	}

	// 5. 兼容旧点号名调用（knowledge_base.list / wiki.get / job.get）
	if _, rpcErr := callMCP(7, "knowledge_base.list", map[string]any{}); rpcErr != nil {
		t.Fatalf("legacy dot call knowledge_base.list failed: %+v", *rpcErr)
	}
	if _, rpcErr := callMCP(8, "wiki.get", map[string]any{"knowledgeBaseId": kbID}); rpcErr != nil {
		t.Fatalf("legacy dot call wiki.get failed: %+v", *rpcErr)
	}
	if _, rpcErr := callMCP(9, "job.get", map[string]any{"jobId": updateRes["jobId"]}); rpcErr != nil {
		t.Fatalf("legacy dot call job.get failed: %+v", *rpcErr)
	}

	// 6. 不存在的 jobId 返回错误
	if _, rpcErr := callMCP(10, "job_get", map[string]any{"jobId": "job-not-exist"}); rpcErr == nil {
		t.Fatal("expected error for unknown jobId")
	}

	// 7. knowledge_base_search 支持 scope=auto/source/wiki 与日期元数据，非法 scope 报错
	if _, rpcErr := callMCP(13, "knowledge_base_search", map[string]any{
		"knowledgeBaseId": kbID,
		"query":           "异步覆盖",
		"scope":           "bad-scope",
	}); rpcErr == nil {
		t.Fatal("expected error for invalid retrieval scope")
	}
	srcSearch, rpcErr := callMCP(14, "knowledge_base_search", map[string]any{
		"knowledgeBaseId": kbID,
		"query":           "异步覆盖",
		"scope":           "source",
	})
	if rpcErr != nil {
		t.Fatalf("source scope search failed: %+v", *rpcErr)
	}
	srcItems, _ := srcSearch["items"].([]any)
	if len(srcItems) == 0 {
		t.Fatalf("expected source scope search hits, got %#v", srcSearch)
	}
	firstHit := srcItems[0].(map[string]any)
	if firstHit["kind"] != "source" || firstHit["documentDate"] == "" || firstHit["uploadedAt"] == "" {
		t.Fatalf("expected kind/documentDate/uploadedAt metadata on search item, got %#v", firstHit)
	}
	wikiSearch, rpcErr := callMCP(15, "knowledge_base_search", map[string]any{
		"knowledgeBaseId": kbID,
		"query":           "异步覆盖",
		"scope":           "wiki",
	})
	if rpcErr != nil {
		t.Fatalf("wiki scope search failed: %+v", *rpcErr)
	}
	wikiItems, _ := wikiSearch["items"].([]any)
	if len(wikiItems) != 0 {
		t.Fatalf("expected 0 wiki hits in kb without wiki pages, got %#v", wikiItems)
	}
}

func TestMCPReadOnlyToolsReturnDocumentHealthStructuredDataAndConversations(t *testing.T) {
	engine, appService, _, cleanup := newTestRouterWithAccessTokenAndService(t, "app-access-token")
	defer cleanup()

	listResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "", "app-access-token")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected knowledge base list 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}
	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}
	knowledgeBaseID := kbList.Items[0].ID

	uploadResp := performAuthorizedMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", knowledgeBaseID),
		"mcp-readonly.csv",
		"姓名,城市,薪资\n张三,上海,100\n李四,北京,200\n王五,上海,300\n",
		"app-access-token",
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected CSV upload 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}
	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)

	conversationID := "conv-mcp-readonly"
	if _, err := appService.SaveConversation(model.SaveConversationRequest{
		ID:              conversationID,
		Title:           "MCP 只读会话",
		KnowledgeBaseID: knowledgeBaseID,
		DocumentID:      uploadResult.Uploaded.ID,
		Messages: []model.StoredChatMessage{{
			ID:        "msg-mcp-readonly",
			Role:      "user",
			Content:   "请查看结构化数据。",
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		}},
	}); err != nil {
		t.Fatalf("save conversation: %v", err)
	}

	callTool := func(id int, name string, arguments map[string]any) map[string]any {
		t.Helper()
		resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": arguments,
			},
		}, "app-access-token")
		if resp.Code != http.StatusOK {
			t.Fatalf("expected %s status 200, got %d, body=%s", name, resp.Code, resp.Body.String())
		}
		var rpcResp struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
			Error *model.JSONRPCError `json:"error"`
		}
		decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
		if rpcResp.Error != nil {
			t.Fatalf("expected %s result, got error=%+v", name, *rpcResp.Error)
		}
		if len(rpcResp.Result.Content) == 0 || strings.TrimSpace(rpcResp.Result.Content[0].Text) == "" {
			t.Fatalf("expected %s to include text content", name)
		}
		return rpcResp.Result.StructuredContent
	}

	documentList := callTool(20, "document.list", map[string]any{"knowledgeBaseId": knowledgeBaseID})
	documentItems, ok := documentList["items"].([]any)
	if !ok || len(documentItems) != 1 {
		t.Fatalf("expected one document item, got %#v", documentList)
	}

	documentDetail := callTool(21, "document.detail", map[string]any{
		"knowledgeBaseId": knowledgeBaseID,
		"documentId":      uploadResult.Uploaded.ID,
	})
	detail, ok := documentDetail["detail"].(map[string]any)
	if !ok {
		t.Fatalf("expected document detail object, got %#v", documentDetail)
	}
	detailDocument, _ := detail["document"].(map[string]any)
	if detailDocument["id"] != uploadResult.Uploaded.ID {
		t.Fatalf("expected detail document %q, got %#v", uploadResult.Uploaded.ID, detailDocument)
	}

	documentSummary := callTool(22, "document.summarize", map[string]any{
		"knowledgeBaseId": knowledgeBaseID,
		"documentId":      uploadResult.Uploaded.ID,
	})
	if strings.TrimSpace(fmt.Sprint(documentSummary["summary"])) == "" {
		t.Fatalf("expected document summary, got %#v", documentSummary)
	}
	summaryChunks, ok := documentSummary["chunks"].([]any)
	if !ok || len(summaryChunks) == 0 || len(summaryChunks) > 5 {
		t.Fatalf("expected 1-5 summary chunks, got %#v", documentSummary["chunks"])
	}

	structuredResult := callTool(23, "structured_data.query", map[string]any{
		"query":      "这个表格有多少条记录",
		"documentId": uploadResult.Uploaded.ID,
	})
	if structuredResult["matched"] != true || !strings.Contains(fmt.Sprint(structuredResult["content"]), "总记录数") {
		t.Fatalf("expected deterministic structured result, got %#v", structuredResult)
	}

	healthResult := callTool(24, "knowledge_base.health", map[string]any{"knowledgeBaseId": knowledgeBaseID})
	health, ok := healthResult["health"].(map[string]any)
	if !ok || health["knowledgeBaseId"] != knowledgeBaseID {
		t.Fatalf("expected knowledge base health, got %#v", healthResult)
	}

	conversationList := callTool(25, "conversation.list", map[string]any{})
	conversationItems, ok := conversationList["items"].([]any)
	if !ok || len(conversationItems) != 1 {
		t.Fatalf("expected one conversation, got %#v", conversationList)
	}

	conversationResult := callTool(26, "conversation.get", map[string]any{"conversationId": conversationID})
	conversation, ok := conversationResult["conversation"].(map[string]any)
	if !ok || conversation["id"] != conversationID {
		t.Fatalf("expected conversation %q, got %#v", conversationID, conversationResult)
	}
}

func TestMCPReadOnlyToolsRejectMissingRequiredScope(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	tests := []struct {
		name      string
		arguments map[string]any
	}{
		{name: "document.list", arguments: map[string]any{}},
		{name: "document.detail", arguments: map[string]any{"knowledgeBaseId": "kb-default"}},
		{name: "document.summarize", arguments: map[string]any{"documentId": "doc-missing"}},
		{name: "structured_data.query", arguments: map[string]any{"query": "有多少条记录"}},
		{name: "knowledge_base.health", arguments: map[string]any{}},
		{name: "conversation.get", arguments: map[string]any{}},
	}

	for index, test := range tests {
		resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      30 + index,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      test.name,
				"arguments": test.arguments,
			},
		}, "app-access-token")
		var rpcResp struct {
			Error *model.JSONRPCError `json:"error"`
		}
		decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
		if rpcResp.Error == nil || rpcResp.Error.Message != "invalid params" {
			t.Fatalf("expected %s invalid params error, got %#v", test.name, rpcResp.Error)
		}
	}
}

func TestMCPToolsCallChatAskReturnsContent(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      3,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "chat.ask",
			"arguments": map[string]any{
				"message": "请说明 Redis 的核心特点",
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected tools/call chat.ask to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent struct {
				Content string `json:"content"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected chat.ask to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatal("expected chat.ask to return content blocks")
	}
	if !strings.Contains(rpcResp.Result.StructuredContent.Content, "Redis") {
		t.Fatalf("expected chat.ask structured content to mention Redis, got %q", rpcResp.Result.StructuredContent.Content)
	}
}

func TestMCPToolsCallKnowledgeBaseSearchReturnsItems(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	listResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "", "app-access-token")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected knowledge base list 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}

	uploadResp := performAuthorizedMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbList.Items[0].ID),
		"redis-mcp.md",
		"# Redis\n\nRedis 是一个高性能内存数据库，支持多种数据结构。",
		"app-access-token",
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadResult model.UploadResponse
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadResult)

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      4,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "knowledge_base.search",
			"arguments": map[string]any{
				"query":           "Redis",
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadResult.Uploaded.ID,
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected knowledge_base.search to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent struct {
				Items []map[string]any `json:"items"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected knowledge_base.search to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatal("expected knowledge_base.search to return content blocks")
	}
	if len(rpcResp.Result.StructuredContent.Items) == 0 {
		t.Fatal("expected knowledge_base.search to return at least one item")
	}
	text, _ := rpcResp.Result.StructuredContent.Items[0]["text"].(string)
	if !strings.Contains(text, "Redis") {
		t.Fatalf("expected first search item to mention Redis, got %#v", rpcResp.Result.StructuredContent.Items[0])
	}
}

func TestMCPToolsCallKnowledgeBaseCreateReturnsKnowledgeBase(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "knowledge_base.create",
			"arguments": map[string]any{
				"name":        "MCP 新知识库",
				"description": "通过 MCP 创建的知识库",
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected knowledge_base.create to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent struct {
				ID              string `json:"id"`
				KnowledgeBaseID string `json:"knowledgeBaseId"`
				Name            string `json:"name"`
				Created         bool   `json:"created"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected knowledge_base.create to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatal("expected knowledge_base.create to return content blocks")
	}
	if rpcResp.Result.StructuredContent.ID == "" {
		t.Fatal("expected created knowledge base id")
	}
	if rpcResp.Result.StructuredContent.KnowledgeBaseID != rpcResp.Result.StructuredContent.ID {
		t.Fatalf("expected knowledgeBaseId to equal id, got id=%q knowledgeBaseId=%q", rpcResp.Result.StructuredContent.ID, rpcResp.Result.StructuredContent.KnowledgeBaseID)
	}
	if !rpcResp.Result.StructuredContent.Created {
		t.Fatal("expected first knowledge_base.create call to create knowledge base")
	}
	if rpcResp.Result.StructuredContent.Name != "MCP 新知识库" {
		t.Fatalf("expected created knowledge base name, got %q", rpcResp.Result.StructuredContent.Name)
	}

	resp = performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "knowledge_base.create",
			"arguments": map[string]any{
				"name":        "MCP 新知识库",
				"description": "重复创建应直接返回现有知识库",
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected repeated knowledge_base.create to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var repeatedRPCResp struct {
		Result struct {
			StructuredContent struct {
				ID              string `json:"id"`
				KnowledgeBaseID string `json:"knowledgeBaseId"`
				Created         bool   `json:"created"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &repeatedRPCResp)
	if repeatedRPCResp.Error != nil {
		t.Fatalf("expected repeated knowledge_base.create to return result, got error=%+v", *repeatedRPCResp.Error)
	}
	if repeatedRPCResp.Result.StructuredContent.Created {
		t.Fatal("expected repeated knowledge_base.create to reuse existing knowledge base")
	}
	if repeatedRPCResp.Result.StructuredContent.KnowledgeBaseID != rpcResp.Result.StructuredContent.KnowledgeBaseID {
		t.Fatalf("expected repeated knowledge base id %q, got %q", rpcResp.Result.StructuredContent.KnowledgeBaseID, repeatedRPCResp.Result.StructuredContent.KnowledgeBaseID)
	}
}

func TestMCPToolsCallDocumentUploadReturnsUploadedDocument(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	listResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "", "app-access-token")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected knowledge base list 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      8,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.upload",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"content":         "# MCP 上传文档\n\nRedis 可以作为缓存和消息代理。",
			},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected document.upload to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent model.UploadResponse `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected document.upload to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatal("expected document.upload to return content blocks")
	}
	if rpcResp.Result.StructuredContent.KnowledgeBase != kbList.Items[0].ID {
		t.Fatalf("expected uploaded knowledgeBaseId %q, got %q", kbList.Items[0].ID, rpcResp.Result.StructuredContent.KnowledgeBase)
	}
	if rpcResp.Result.StructuredContent.Uploaded.ID == "" {
		t.Fatal("expected uploaded document id")
	}
	if rpcResp.Result.StructuredContent.Uploaded.Name == "" {
		t.Fatal("expected uploaded document name to be generated")
	}
	if rpcResp.Result.StructuredContent.Uploaded.Status == "" {
		t.Fatal("expected uploaded document status")
	}
	if filepath.Base(filepath.Dir(rpcResp.Result.StructuredContent.Uploaded.Path)) != kbList.Items[0].ID {
		t.Fatalf("expected MCP uploaded source file to be stored under knowledge base dir %q, got %q", kbList.Items[0].ID, rpcResp.Result.StructuredContent.Uploaded.Path)
	}
}

func TestMCPToolsCallDocumentDeleteReturnsDeletedDocument(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	listResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "", "app-access-token")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected knowledge base list 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}

	uploadResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      9,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.upload",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"content":         "# 待删除文档\n\n这是一份待删除的 MCP 文档。",
			},
		},
	}, "app-access-token")
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected document.upload to return 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadRPCResp struct {
		Result struct {
			StructuredContent model.UploadResponse `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadRPCResp)
	if uploadRPCResp.Error != nil {
		t.Fatalf("expected document.upload to return result, got error=%+v", *uploadRPCResp.Error)
	}
	if strings.TrimSpace(uploadRPCResp.Result.StructuredContent.Uploaded.MarkdownPath) == "" {
		t.Fatal("expected uploaded markdown archive path")
	}
	if _, err := os.Stat(uploadRPCResp.Result.StructuredContent.Uploaded.MarkdownPath); err != nil {
		t.Fatalf("expected markdown archive %q to exist before MCP deletion: %v", uploadRPCResp.Result.StructuredContent.Uploaded.MarkdownPath, err)
	}

	deleteResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      10,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.delete",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadRPCResp.Result.StructuredContent.Uploaded.ID,
			},
		},
	}, "app-access-token")
	if deleteResp.Code != http.StatusOK {
		t.Fatalf("expected document.delete to return 200, got %d, body=%s", deleteResp.Code, deleteResp.Body.String())
	}

	var rpcResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent struct {
				Message         string         `json:"message"`
				KnowledgeBaseID string         `json:"knowledgeBaseId"`
				Deleted         model.Document `json:"deleted"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, deleteResp.Body.Bytes(), &rpcResp)
	if rpcResp.Error != nil {
		t.Fatalf("expected document.delete to return result, got error=%+v", *rpcResp.Error)
	}
	if len(rpcResp.Result.Content) == 0 {
		t.Fatal("expected document.delete to return content blocks")
	}
	if rpcResp.Result.StructuredContent.Message != "document deleted" {
		t.Fatalf("expected delete message 'document deleted', got %q", rpcResp.Result.StructuredContent.Message)
	}
	if rpcResp.Result.StructuredContent.KnowledgeBaseID != kbList.Items[0].ID {
		t.Fatalf("expected delete knowledgeBaseId %q, got %q", kbList.Items[0].ID, rpcResp.Result.StructuredContent.KnowledgeBaseID)
	}
	if rpcResp.Result.StructuredContent.Deleted.ID != uploadRPCResp.Result.StructuredContent.Uploaded.ID {
		t.Fatalf("expected deleted document id %q, got %q", uploadRPCResp.Result.StructuredContent.Uploaded.ID, rpcResp.Result.StructuredContent.Deleted.ID)
	}
	if _, err := os.Stat(uploadRPCResp.Result.StructuredContent.Uploaded.MarkdownPath); !os.IsNotExist(err) {
		t.Fatalf("expected markdown archive %q to be removed after MCP delete, got err=%v", uploadRPCResp.Result.StructuredContent.Uploaded.MarkdownPath, err)
	}
}

func TestMCPToolsCallDocumentAppendReturnsUpdatedDocument(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	listResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "", "app-access-token")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected knowledge base list 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}

	// 先上传初始文档，后续 append 应复用同一 documentId 并重建索引。
	uploadResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.upload",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"filename":        "append-target.md",
				"content":         "# Redis\n\n原始内容：支持字符串。",
			},
		},
	}, "app-access-token")
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected document.upload to return 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadRPCResp struct {
		Result struct {
			StructuredContent model.UploadResponse `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadRPCResp)
	if uploadRPCResp.Error != nil {
		t.Fatalf("expected document.upload to return result, got error=%+v", *uploadRPCResp.Error)
	}

	appendResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      12,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.append",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadRPCResp.Result.StructuredContent.Uploaded.ID,
				"content":         "\n\n追加内容：支持发布订阅。",
			},
		},
	}, "app-access-token")
	if appendResp.Code != http.StatusOK {
		t.Fatalf("expected document.append to return 200, got %d, body=%s", appendResp.Code, appendResp.Body.String())
	}

	var appendRPCResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent struct {
				Message         string         `json:"message"`
				KnowledgeBaseID string         `json:"knowledgeBaseId"`
				Updated         model.Document `json:"updated"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, appendResp.Body.Bytes(), &appendRPCResp)
	if appendRPCResp.Error != nil {
		t.Fatalf("expected document.append to return result, got error=%+v", *appendRPCResp.Error)
	}
	if appendRPCResp.Result.StructuredContent.Message != "document appended" {
		t.Fatalf("expected append message 'document appended', got %q", appendRPCResp.Result.StructuredContent.Message)
	}
	if appendRPCResp.Result.StructuredContent.Updated.ID != uploadRPCResp.Result.StructuredContent.Uploaded.ID {
		t.Fatalf("expected appended document id %q, got %q", uploadRPCResp.Result.StructuredContent.Uploaded.ID, appendRPCResp.Result.StructuredContent.Updated.ID)
	}
	if !strings.Contains(appendRPCResp.Result.StructuredContent.Updated.ContentPreview, "发布订阅") {
		t.Fatalf("expected appended preview to contain new content, got %q", appendRPCResp.Result.StructuredContent.Updated.ContentPreview)
	}

	// 追加后原内容和新增内容都应能从同一文档片段中检索到。
	searchOriginalResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      13,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "knowledge_base.search",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadRPCResp.Result.StructuredContent.Uploaded.ID,
				"query":           "原始内容",
			},
		},
	}, "app-access-token")
	if searchOriginalResp.Code != http.StatusOK {
		t.Fatalf("expected original search to return 200, got %d, body=%s", searchOriginalResp.Code, searchOriginalResp.Body.String())
	}

	var searchOriginalRPCResp struct {
		Result struct {
			StructuredContent struct {
				Items []map[string]any `json:"items"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, searchOriginalResp.Body.Bytes(), &searchOriginalRPCResp)
	if searchOriginalRPCResp.Error != nil {
		t.Fatalf("expected original search result, got error=%+v", *searchOriginalRPCResp.Error)
	}
	if len(searchOriginalRPCResp.Result.StructuredContent.Items) == 0 {
		t.Fatal("expected original search to return at least one item")
	}
	originalText, _ := searchOriginalRPCResp.Result.StructuredContent.Items[0]["text"].(string)
	if !strings.Contains(originalText, "原始内容") {
		t.Fatalf("expected search result to contain original text, got %#v", searchOriginalRPCResp.Result.StructuredContent.Items[0])
	}

	searchAppendResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      14,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "knowledge_base.search",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadRPCResp.Result.StructuredContent.Uploaded.ID,
				"query":           "发布订阅",
			},
		},
	}, "app-access-token")
	if searchAppendResp.Code != http.StatusOK {
		t.Fatalf("expected append search to return 200, got %d, body=%s", searchAppendResp.Code, searchAppendResp.Body.String())
	}

	var searchAppendRPCResp struct {
		Result struct {
			StructuredContent struct {
				Items []map[string]any `json:"items"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, searchAppendResp.Body.Bytes(), &searchAppendRPCResp)
	if searchAppendRPCResp.Error != nil {
		t.Fatalf("expected append search result, got error=%+v", *searchAppendRPCResp.Error)
	}
	if len(searchAppendRPCResp.Result.StructuredContent.Items) == 0 {
		t.Fatal("expected append search to return at least one item")
	}
	appendText, _ := searchAppendRPCResp.Result.StructuredContent.Items[0]["text"].(string)
	if !strings.Contains(appendText, "发布订阅") {
		t.Fatalf("expected search result to contain appended text, got %#v", searchAppendRPCResp.Result.StructuredContent.Items[0])
	}
}

func TestMCPToolsCallDocumentUpdateReturnsUpdatedDocument(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	listResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "", "app-access-token")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected knowledge base list 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}

	// 先上传旧版本文档，update 应整篇覆盖并移除旧内容检索命中。
	uploadResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      15,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.upload",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"filename":        "update-target.md",
				"content":         "# Redis\n\n旧内容：支持字符串。",
			},
		},
	}, "app-access-token")
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected document.upload to return 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	var uploadRPCResp struct {
		Result struct {
			StructuredContent model.UploadResponse `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, uploadResp.Body.Bytes(), &uploadRPCResp)
	if uploadRPCResp.Error != nil {
		t.Fatalf("expected document.upload to return result, got error=%+v", *uploadRPCResp.Error)
	}

	updateResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      16,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "document.update",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadRPCResp.Result.StructuredContent.Uploaded.ID,
				"content":         "# Redis\n\n新内容：支持有序集合。",
			},
		},
	}, "app-access-token")
	if updateResp.Code != http.StatusOK {
		t.Fatalf("expected document.update to return 200, got %d, body=%s", updateResp.Code, updateResp.Body.String())
	}

	var updateRPCResp struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			StructuredContent struct {
				Message         string         `json:"message"`
				KnowledgeBaseID string         `json:"knowledgeBaseId"`
				Updated         model.Document `json:"updated"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, updateResp.Body.Bytes(), &updateRPCResp)
	if updateRPCResp.Error != nil {
		t.Fatalf("expected document.update to return result, got error=%+v", *updateRPCResp.Error)
	}
	if updateRPCResp.Result.StructuredContent.Message != "document updated" {
		t.Fatalf("expected update message 'document updated', got %q", updateRPCResp.Result.StructuredContent.Message)
	}
	if !strings.Contains(updateRPCResp.Result.StructuredContent.Updated.ContentPreview, "有序集合") {
		t.Fatalf("expected updated preview to contain replacement text, got %q", updateRPCResp.Result.StructuredContent.Updated.ContentPreview)
	}

	searchNewResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      17,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "knowledge_base.search",
			"arguments": map[string]any{
				"knowledgeBaseId": kbList.Items[0].ID,
				"documentId":      uploadRPCResp.Result.StructuredContent.Uploaded.ID,
				"query":           "有序集合",
			},
		},
	}, "app-access-token")
	if searchNewResp.Code != http.StatusOK {
		t.Fatalf("expected update search to return 200, got %d, body=%s", searchNewResp.Code, searchNewResp.Body.String())
	}

	var searchNewRPCResp struct {
		Result struct {
			StructuredContent struct {
				Items []map[string]any `json:"items"`
			} `json:"structuredContent"`
		} `json:"result"`
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, searchNewResp.Body.Bytes(), &searchNewRPCResp)
	if searchNewRPCResp.Error != nil {
		t.Fatalf("expected update search result, got error=%+v", *searchNewRPCResp.Error)
	}
	if len(searchNewRPCResp.Result.StructuredContent.Items) == 0 {
		t.Fatal("expected update search to return at least one item")
	}
	newText, _ := searchNewRPCResp.Result.StructuredContent.Items[0]["text"].(string)
	if !strings.Contains(newText, "有序集合") {
		t.Fatalf("expected updated search result to contain new text, got %#v", searchNewRPCResp.Result.StructuredContent.Items[0])
	}
	if strings.Contains(newText, "字符串") {
		t.Fatalf("expected updated search result to exclude old text, got %#v", searchNewRPCResp.Result.StructuredContent.Items[0])
	}
}

func TestMCPUnknownMethodReturnsJSONRPCError(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "unknown/method",
		"params":  map[string]any{},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected unknown method to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error == nil {
		t.Fatal("expected unknown method to return json-rpc error")
	}
	if rpcResp.Error.Code != -32601 {
		t.Fatalf("expected unknown method error code -32601, got %d", rpcResp.Error.Code)
	}
}

func TestMCPUnknownToolReturnsJSONRPCError(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "unknown.tool",
			"arguments": map[string]any{},
		},
	}, "app-access-token")
	if resp.Code != http.StatusOK {
		t.Fatalf("expected unknown tool to return 200, got %d, body=%s", resp.Code, resp.Body.String())
	}

	var rpcResp struct {
		Error *model.JSONRPCError `json:"error"`
	}
	decodeJSONResponse(t, resp.Body.Bytes(), &rpcResp)
	if rpcResp.Error == nil {
		t.Fatal("expected unknown tool to return json-rpc error")
	}
	if rpcResp.Error.Message != "tool not found" {
		t.Fatalf("expected unknown tool error message 'tool not found', got %q", rpcResp.Error.Message)
	}
}

func TestRouterProtectedRoutesAcceptValidBearerToken(t *testing.T) {
	engine, _, cleanup := newTestRouterWithAccessToken(t, "app-access-token")
	defer cleanup()

	configResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/config", nil, "", "app-access-token")
	if configResp.Code != http.StatusOK {
		t.Fatalf("expected config route to accept valid token, got %d, body=%s", configResp.Code, configResp.Body.String())
	}

	verifyResp := performAuthorizedRequest(t, engine, http.MethodGet, "/api/auth/verify", nil, "", "app-access-token")
	if verifyResp.Code != http.StatusOK {
		t.Fatalf("expected auth verify route to accept valid token, got %d, body=%s", verifyResp.Code, verifyResp.Body.String())
	}

	var verifyBody struct {
		Status string `json:"status"`
	}
	decodeJSONResponse(t, verifyResp.Body.Bytes(), &verifyBody)
	if verifyBody.Status != "ok" {
		t.Fatalf("expected auth verify route to return status ok, got %#v", verifyBody)
	}

	chatResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/v1/chat/completions", map[string]any{
		"conversationId": "conv-auth-authorized",
		"messages": []map[string]string{{
			"role":    "user",
			"content": "请说明 Redis 的核心特点",
		}},
	}, "app-access-token")
	if chatResp.Code != http.StatusOK {
		t.Fatalf("expected chat route to accept valid token, got %d, body=%s", chatResp.Code, chatResp.Body.String())
	}

	var chatResult model.ChatCompletionResponse
	decodeJSONResponse(t, chatResp.Body.Bytes(), &chatResult)
	if len(chatResult.Choices) == 0 {
		t.Fatal("expected chat choices for authorized request")
	}
}

func TestRouterRebuildQdrantIndexRequiresConfirm(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	resp := performJSONRequest(t, engine, http.MethodPost, "/api/admin/rebuild-qdrant-index", map[string]any{
		"confirm": false,
	})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("expected rebuild without confirm to return 400, got %d, body=%s", resp.Code, resp.Body.String())
	}
}

func TestRouterRebuildQdrantIndexCreatesKBZeroFromUploads(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)
	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"restore.md",
		strings.Repeat("Redis 恢复索引验证。", 80),
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload before rebuild to return 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	rebuildResp := performJSONRequest(t, engine, http.MethodPost, "/api/admin/rebuild-qdrant-index", map[string]any{
		"confirm":           true,
		"knowledgeBaseId":   kbID,
		"knowledgeBaseName": "初始知识库",
	})
	if rebuildResp.Code != http.StatusOK {
		t.Fatalf("expected rebuild to return 200, got %d, body=%s", rebuildResp.Code, rebuildResp.Body.String())
	}

	listResp := performRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected list knowledge bases to return 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}
	var listBody struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &listBody)
	if len(listBody.Items) != 1 {
		t.Fatalf("expected one rebuilt knowledge base, got %#v", listBody.Items)
	}
	if listBody.Items[0].ID != kbID {
		t.Fatalf("expected rebuilt knowledge base %s, got %#v", kbID, listBody.Items[0])
	}
	if len(listBody.Items[0].Documents) != 1 {
		t.Fatalf("expected one rebuilt document, got %#v", listBody.Items[0].Documents)
	}
	if listBody.Items[0].Documents[0].KnowledgeBaseID != kbID {
		t.Fatalf("expected rebuilt document to belong to %s, got %#v", kbID, listBody.Items[0].Documents[0])
	}
	if listBody.Items[0].Documents[0].ContentChecksum == "" || listBody.Items[0].Documents[0].IndexGeneration == "" || listBody.Items[0].Documents[0].ChunkCount == 0 {
		t.Fatalf("expected rebuilt document metadata to be populated, got %#v", listBody.Items[0].Documents[0])
	}

	logResp := performRequest(t, engine, http.MethodGet, "/api/operation-logs?operation=rebuild_index&limit=5", nil, "")
	if logResp.Code != http.StatusOK {
		t.Fatalf("expected operation logs route to return 200, got %d, body=%s", logResp.Code, logResp.Body.String())
	}
	var logBody model.OperationLogListResponse
	decodeJSONResponse(t, logResp.Body.Bytes(), &logBody)
	if logBody.Total != 1 || len(logBody.Items) != 1 {
		t.Fatalf("expected one rebuild operation log, got total=%d items=%#v", logBody.Total, logBody.Items)
	}
	rebuildLog := logBody.Items[0]
	if rebuildLog.Operation != model.OperationRebuildIndex || rebuildLog.Status != model.OperationStatusSuccess {
		t.Fatalf("expected rebuild success log, got %#v", rebuildLog)
	}
	if rebuildLog.Source != model.OperationSourceAdminRebuild || rebuildLog.KnowledgeBaseID != kbID {
		t.Fatalf("expected admin rebuild %s log, got %#v", kbID, rebuildLog)
	}
}

func TestRouterRebuildQdrantIndexRespectsDiscoverUnregisteredFlag(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	probeResp := performJSONRequest(t, engine, http.MethodPost, "/api/admin/rebuild-qdrant-index", map[string]any{
		"confirm": true,
	})
	if probeResp.Code != http.StatusOK {
		t.Fatalf("expected initial rebuild 200, got %d, body=%s", probeResp.Code, probeResp.Body.String())
	}
	var probeBody struct {
		Result struct {
			UploadDir string `json:"uploadDir"`
		} `json:"result"`
	}
	decodeJSONResponse(t, probeResp.Body.Bytes(), &probeBody)
	if probeBody.Result.UploadDir == "" {
		t.Fatalf("expected uploadDir from rebuild result")
	}

	orphanDir := filepath.Join(probeBody.Result.UploadDir, "kb-orphan")
	if err := os.MkdirAll(orphanDir, 0o755); err != nil {
		t.Fatalf("mkdir orphan dir: %v", err)
	}
	orphanFile := filepath.Join(orphanDir, "doc-1_orphan.md")
	if err := os.WriteFile(orphanFile, []byte(strings.Repeat("孤儿目录测试内容。", 30)), 0o644); err != nil {
		t.Fatalf("write orphan file: %v", err)
	}

	// 默认不传 discoverUnregistered：仅按状态重建，不创建 kb-orphan，并将孤儿文件记入 skippedFiles。
	defaultResp := performJSONRequest(t, engine, http.MethodPost, "/api/admin/rebuild-qdrant-index", map[string]any{
		"confirm": true,
	})
	if defaultResp.Code != http.StatusOK {
		t.Fatalf("expected default rebuild 200, got %d, body=%s", defaultResp.Code, defaultResp.Body.String())
	}
	var defaultBody struct {
		Result struct {
			KnowledgeBases []model.KnowledgeBase `json:"knowledgeBases"`
			SkippedFiles   []struct {
				Path   string `json:"path"`
				Reason string `json:"reason"`
			} `json:"skippedFiles"`
		} `json:"result"`
	}
	decodeJSONResponse(t, defaultResp.Body.Bytes(), &defaultBody)
	for _, kb := range defaultBody.Result.KnowledgeBases {
		if kb.ID == "kb-orphan" {
			t.Fatalf("default rebuild should not resurrect kb-orphan, got %#v", defaultBody.Result.KnowledgeBases)
		}
	}
	if len(defaultBody.Result.SkippedFiles) != 1 || defaultBody.Result.SkippedFiles[0].Path != orphanFile {
		t.Fatalf("expected orphanFile in skippedFiles, got %#v", defaultBody.Result.SkippedFiles)
	}

	// 显式传 discoverUnregistered: true：灾难恢复模式允许导入 kb-orphan。
	recoveryResp := performJSONRequest(t, engine, http.MethodPost, "/api/admin/rebuild-qdrant-index", map[string]any{
		"confirm":              true,
		"discoverUnregistered": true,
	})
	if recoveryResp.Code != http.StatusOK {
		t.Fatalf("expected discovery rebuild 200, got %d, body=%s", recoveryResp.Code, recoveryResp.Body.String())
	}
	var recoveryBody struct {
		Result struct {
			KnowledgeBases []model.KnowledgeBase `json:"knowledgeBases"`
		} `json:"result"`
	}
	decodeJSONResponse(t, recoveryResp.Body.Bytes(), &recoveryBody)
	foundOrphan := false
	for _, kb := range recoveryBody.Result.KnowledgeBases {
		if kb.ID == "kb-orphan" && len(kb.Documents) == 1 {
			foundOrphan = true
		}
	}
	if !foundOrphan {
		t.Fatalf("expected discoverUnregistered=true to recover kb-orphan, got %#v", recoveryBody.Result.KnowledgeBases)
	}
}

func TestRouterOperationLogsIncludesUploadAndIndex(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)
	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"operation-log.md",
		strings.Repeat("操作日志验证内容。", 80),
	)
	if uploadResp.Code != http.StatusOK {
		t.Fatalf("expected upload status 200, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	logResp := performRequest(t, engine, http.MethodGet, fmt.Sprintf("/api/operation-logs?knowledgeBaseId=%s&limit=10", kbID), nil, "")
	if logResp.Code != http.StatusOK {
		t.Fatalf("expected operation logs status 200, got %d, body=%s", logResp.Code, logResp.Body.String())
	}
	var logBody model.OperationLogListResponse
	decodeJSONResponse(t, logResp.Body.Bytes(), &logBody)
	if logBody.Total < 2 {
		t.Fatalf("expected upload and index logs, got %#v", logBody)
	}

	seenUpload := false
	seenIndex := false
	correlationIDs := map[string]struct{}{}
	for _, item := range logBody.Items {
		correlationIDs[item.CorrelationID] = struct{}{}
		if item.Operation == model.OperationUploadFile && item.Status == model.OperationStatusSuccess {
			seenUpload = true
		}
		if item.Operation == model.OperationIndexDocument && item.Status == model.OperationStatusSuccess {
			seenIndex = true
		}
	}
	if !seenUpload || !seenIndex {
		t.Fatalf("expected successful upload and index logs, got %#v", logBody.Items)
	}
	if len(correlationIDs) != 1 {
		t.Fatalf("expected upload and index logs to share one correlation id, got %#v", correlationIDs)
	}
}

func TestRouterOperationLogsIncludesUploadFailure(t *testing.T) {
	engine, _, cleanup := newTestRouter(t)
	defer cleanup()

	kbID := mustListFirstKnowledgeBaseID(t, engine)
	uploadResp := performMultipartUpload(
		t,
		engine,
		http.MethodPost,
		fmt.Sprintf("/api/knowledge-bases/%s/documents", kbID),
		"unsupported.exe",
		"invalid content",
	)
	if uploadResp.Code != http.StatusBadRequest {
		t.Fatalf("expected invalid upload status 400, got %d, body=%s", uploadResp.Code, uploadResp.Body.String())
	}

	logResp := performRequest(t, engine, http.MethodGet, fmt.Sprintf("/api/operation-logs?knowledgeBaseId=%s&operation=upload_file&status=failed", kbID), nil, "")
	if logResp.Code != http.StatusOK {
		t.Fatalf("expected operation logs status 200, got %d, body=%s", logResp.Code, logResp.Body.String())
	}
	var logBody model.OperationLogListResponse
	decodeJSONResponse(t, logResp.Body.Bytes(), &logBody)
	if logBody.Total != 1 || len(logBody.Items) != 1 {
		t.Fatalf("expected one upload failure log, got %#v", logBody)
	}
	if logBody.Items[0].Stage != "validate" || logBody.Items[0].DocumentName != "unsupported.exe" {
		t.Fatalf("expected validate failure for unsupported.exe, got %#v", logBody.Items[0])
	}
}

func newTestRouter(t *testing.T) (*http.ServeMux, string, func()) {
	engine, _, modelBaseURL, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	return engine, modelBaseURL, cleanup
}

func newTestRouterWithAccessToken(t *testing.T, accessToken string) (*http.ServeMux, string, func()) {
	engine, _, modelBaseURL, cleanup := newTestRouterWithAccessTokenAndService(t, accessToken)
	return engine, modelBaseURL, cleanup
}

func newTestRouterWithAccessTokenAndService(t *testing.T, accessToken string) (*http.ServeMux, *service.AppService, string, func()) {
	t.Helper()

	uploadDir := t.TempDir()
	chatHistoryPath := filepath.Join(t.TempDir(), "chat-history.db")
	chatHistoryStore, err := service.NewSQLiteChatHistoryStore(chatHistoryPath)
	if err != nil {
		t.Fatalf("create chat history store: %v", err)
	}
	qdrantState := &qdrantTestServer{collections: map[string]*qdrantCollectionState{}}
	qdrantHTTP := httptest.NewServer(http.HandlerFunc(qdrantState.handle))
	modelHTTP := httptest.NewServer(http.HandlerFunc(handleModelAPI))

	serverConfig := model.ServerConfig{
		Port:                   "0",
		UploadDir:              uploadDir,
		StagingDir:             filepath.Join(t.TempDir(), "staging"),
		OperationLogFile:       filepath.Join(t.TempDir(), "operation-logs.db"),
		QdrantURL:              qdrantHTTP.URL,
		AccessToken:            accessToken,
		QdrantCollectionPrefix: "kb_",
		QdrantVectorSize:       8,
		QdrantDistance:         "Cosine",
		QdrantTimeoutSeconds:   5,
	}

	qdrantService := service.NewQdrantService(serverConfig)
	appService := service.NewAppService(qdrantService, service.NewAppStateStore(""), chatHistoryStore, serverConfig)
	_, err = appService.UpdateConfig(model.ConfigUpdateRequest{
		Chat: model.ChatConfig{
			Provider:    "ollama",
			BaseURL:     modelHTTP.URL,
			Model:       "chat-test-model",
			APIKey:      "",
			Temperature: 0.2,
		},
		Embedding: model.EmbeddingConfig{
			Provider: "ollama",
			BaseURL:  modelHTTP.URL,
			Model:    "embedding-test-model",
			APIKey:   "",
		},
	})
	if err != nil {
		t.Fatalf("update config: %v", err)
	}

	appHandler := handler.NewAppHandler(serverConfig, appService, service.NewLLMService())
	mcpService := service.NewMCPService(appService, service.NewLLMService())
	mcpHandler := handler.NewMCPHandler(mcpService)
	ginEngine := NewRouter(appHandler, mcpHandler, serverConfig)

	mux := http.NewServeMux()
	mux.Handle("/", ginEngine)

	cleanup := func() {
		_ = appService.Close()
		_ = chatHistoryStore.Close()
		modelHTTP.Close()
		qdrantHTTP.Close()
		_ = os.RemoveAll(uploadDir)
	}
	return mux, appService, modelHTTP.URL, cleanup
}

func (s *qdrantTestServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	writeJSON := func(status int, payload any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(payload)
	}

	requestPath := strings.TrimPrefix(r.URL.Path, "/")
	segments := strings.Split(requestPath, "/")
	if len(segments) == 0 || segments[0] != "collections" {
		writeJSON(http.StatusNotFound, map[string]any{"error": "not found"})
		return
	}

	if r.Method == http.MethodGet && len(segments) == 1 {
		collections := make([]map[string]string, 0, len(s.collections))
		for name := range s.collections {
			collections = append(collections, map[string]string{"name": name})
		}
		writeJSON(http.StatusOK, map[string]any{"result": map[string]any{"collections": collections}})
		return
	}

	if len(segments) < 2 {
		writeJSON(http.StatusNotFound, map[string]any{"error": "missing collection"})
		return
	}

	collectionName := segments[1]
	if _, ok := s.collections[collectionName]; !ok {
		s.collections[collectionName] = &qdrantCollectionState{}
	}
	collection := s.collections[collectionName]

	switch {
	case r.Method == http.MethodGet && len(segments) == 2:
		// T-05 起写入前会读取真实集合 Schema；测试桩返回 named dense+sparse 模式。
		writeJSON(http.StatusOK, map[string]any{
			"result": map[string]any{
				"config": map[string]any{
					"params": map[string]any{
						"vectors": map[string]any{
							"dense": map[string]any{"size": 8, "distance": "Cosine"},
						},
						"sparse_vectors": map[string]any{"sparse": map[string]any{}},
					},
				},
			},
		})
		return
	case r.Method == http.MethodPut && len(segments) == 2:
		writeJSON(http.StatusOK, map[string]any{"result": true})
		return
	case r.Method == http.MethodDelete && len(segments) == 2:
		delete(s.collections, collectionName)
		writeJSON(http.StatusOK, map[string]any{"result": true})
		return
	case r.Method == http.MethodPut && len(segments) == 3 && segments[2] == "points":
		var req struct {
			Points []service.QdrantPoint `json:"points"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		collection.points = append([]service.QdrantPoint(nil), req.Points...)
		writeJSON(http.StatusOK, map[string]any{"result": map[string]any{"status": "acknowledged"}})
		return
	case r.Method == http.MethodPost && len(segments) == 4 && segments[2] == "points" && segments[3] == "delete":
		var req struct {
			Filter map[string]any `json:"filter"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		filtered := make([]service.QdrantPoint, 0, len(collection.points))
		for _, point := range collection.points {
			if matchesFilter(point.Payload, req.Filter) {
				continue
			}
			filtered = append(filtered, point)
		}
		collection.points = filtered
		writeJSON(http.StatusOK, map[string]any{"result": map[string]any{"status": "acknowledged"}})
		return
	case r.Method == http.MethodPost && len(segments) == 4 && segments[2] == "points" && segments[3] == "search":
		var req struct {
			Filter map[string]any `json:"filter"`
			Limit  int            `json:"limit"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		limit := req.Limit
		if limit <= 0 {
			limit = 5
		}

		results := make([]map[string]any, 0, len(collection.points))
		for index, point := range collection.points {
			if !matchesFilter(point.Payload, req.Filter) {
				continue
			}
			results = append(results, map[string]any{
				"id":      point.ID,
				"score":   0.99 - float64(index)*0.01,
				"payload": point.Payload,
			})
			if len(results) >= limit {
				break
			}
		}
		writeJSON(http.StatusOK, map[string]any{"result": results})
		return
	default:
		writeJSON(http.StatusNotFound, map[string]any{"error": "unsupported path"})
		return
	}
}

func extractFilterConditions(raw any) []map[string]any {
	if raw == nil {
		return nil
	}
	if typed, ok := raw.([]map[string]any); ok {
		return typed
	}
	items, ok := raw.([]any)
	if !ok {
		return nil
	}
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		if condition, ok := item.(map[string]any); ok {
			result = append(result, condition)
		}
	}
	return result
}

func matchesFilter(payload map[string]any, filter map[string]any) bool {
	if len(filter) == 0 {
		return true
	}
	for _, condition := range extractFilterConditions(filter["must"]) {
		if !matchCondition(payload, condition) {
			return false
		}
	}
	for _, condition := range extractFilterConditions(filter["must_not"]) {
		if matchCondition(payload, condition) {
			return false
		}
	}
	return true
}

func matchCondition(payload map[string]any, condition map[string]any) bool {
	key, _ := condition["key"].(string)
	match, _ := condition["match"].(map[string]any)
	value := fmt.Sprint(match["value"])
	return fmt.Sprint(payload[key]) == value
}

func handleModelAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.URL.Path {
	case "/v1/embeddings":
		var req struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		response := embeddingTestResponse{}
		for index := range req.Input {
			item := struct {
				Embedding []float64 `json:"embedding"`
				Index     int       `json:"index"`
			}{
				Embedding: []float64{1, 0, 0, 0, 0, 0, 0, 0},
				Index:     index,
			}
			response.Data = append(response.Data, item)
		}
		_ = json.NewEncoder(w).Encode(response)
	// Ollama native embedding
	case "/api/embed":
		var embedReq struct {
			Input []string `json:"input"`
		}
		_ = json.NewDecoder(r.Body).Decode(&embedReq)
		embeddings := make([][]float64, len(embedReq.Input))
		for i := range embedReq.Input {
			embeddings[i] = []float64{1, 0, 0, 0, 0, 0, 0, 0}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": embeddings})
	// OpenAI-compatible chat
	case "/v1/chat/completions":
		body, _ := io.ReadAll(r.Body)
		content := "已基于检索上下文回答：Redis 是高性能内存数据库。"
		if bytes.Contains(body, []byte("这个文档有多少名员工")) && bytes.Contains(body, []byte("数据行数：4")) {
			content = "该文档中共有 4 名员工。\n统计依据：按表头下方的数据行统计，共 4 条员工记录。"
		} else if !bytes.Contains(body, []byte("Redis")) {
			content = "已收到请求，但未检测到上下文。"
		}
		response := chatTestResponse{
			ID:      "chatcmpl-test",
			Object:  "chat.completion",
			Created: 1,
			Model:   "chat-test-model",
			Choices: []struct {
				Index   int `json:"index"`
				Message struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"message"`
			}{
				{
					Index: 0,
					Message: struct {
						Role    string `json:"role"`
						Content string `json:"content"`
					}{
						Role:    "assistant",
						Content: content,
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(response)
	// Ollama native chat
	case "/api/chat":
		body, _ := io.ReadAll(r.Body)
		content := "已基于检索上下文回答：Redis 是高性能内存数据库。"
		if bytes.Contains(body, []byte("这个文档有多少名员工")) && bytes.Contains(body, []byte("数据行数：4")) {
			content = "该文档中共有 4 名员工。\n统计依据：按表头下方的数据行统计，共 4 条员工记录。"
		} else if !bytes.Contains(body, []byte("Redis")) {
			content = "已收到请求，但未检测到上下文。"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "chat-test-model",
			"message": map[string]any{
				"role":    "assistant",
				"content": content,
			},
			"done": true,
		})
	default:
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "not found"}})
	}
}

func performJSONRequest(t *testing.T, handler http.Handler, method, target string, payload any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal json request: %v", err)
	}
	return performRequest(t, handler, method, target, bytes.NewReader(body), "application/json")
}

func performAuthorizedJSONRequest(t *testing.T, handler http.Handler, method, target string, payload any, accessToken string) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal json request: %v", err)
	}
	return performAuthorizedRequest(t, handler, method, target, bytes.NewReader(body), "application/json", accessToken)
}

func performMultipartUpload(t *testing.T, handler http.Handler, method, target, filename, content string) *httptest.ResponseRecorder {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	fileWriter, err := writer.CreateFormFile("file", filepath.Base(filename))
	if err != nil {
		t.Fatalf("create multipart file: %v", err)
	}
	if _, err := fileWriter.Write([]byte(content)); err != nil {
		t.Fatalf("write multipart content: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return performRequest(t, handler, method, target, body, writer.FormDataContentType())
}

func performAuthorizedMultipartUpload(t *testing.T, handler http.Handler, method, target, filename, content, accessToken string) *httptest.ResponseRecorder {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	fileWriter, err := writer.CreateFormFile("file", filepath.Base(filename))
	if err != nil {
		t.Fatalf("create multipart file: %v", err)
	}
	if _, err := fileWriter.Write([]byte(content)); err != nil {
		t.Fatalf("write multipart content: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return performAuthorizedRequest(t, handler, method, target, body, writer.FormDataContentType(), accessToken)
}

func performRequest(t *testing.T, handler http.Handler, method, target string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	return performAuthorizedRequest(t, handler, method, target, body, contentType, "")
}

func performAuthorizedRequest(t *testing.T, handler http.Handler, method, target string, body io.Reader, contentType, accessToken string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, req)
	return resp
}

func decodeJSONResponse(t *testing.T, body []byte, target any) {
	t.Helper()
	if err := json.Unmarshal(body, target); err != nil {
		t.Fatalf("decode json response: %v, body=%s", err, string(body))
	}
}

func mustListFirstKnowledgeBaseID(t *testing.T, engine http.Handler) string {
	t.Helper()

	listResp := performRequest(t, engine, http.MethodGet, "/api/knowledge-bases", nil, "")
	if listResp.Code != http.StatusOK {
		t.Fatalf("expected list knowledge bases status 200, got %d, body=%s", listResp.Code, listResp.Body.String())
	}

	var kbList struct {
		Items []model.KnowledgeBase `json:"items"`
	}
	decodeJSONResponse(t, listResp.Body.Bytes(), &kbList)
	if len(kbList.Items) == 0 {
		t.Fatal("expected default knowledge base")
	}
	return kbList.Items[0].ID
}

func readZipEntries(t *testing.T, zipBytes []byte) map[string][]byte {
	t.Helper()

	reader, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open export zip: %v", err)
	}

	entries := make(map[string][]byte, len(reader.File))
	for _, file := range reader.File {
		fileReader, err := file.Open()
		if err != nil {
			t.Fatalf("open zip entry %q: %v", file.Name, err)
		}

		content, readErr := io.ReadAll(fileReader)
		closeErr := fileReader.Close()
		if readErr != nil {
			t.Fatalf("read zip entry %q: %v", file.Name, readErr)
		}
		if closeErr != nil {
			t.Fatalf("close zip entry %q: %v", file.Name, closeErr)
		}
		entries[file.Name] = content
	}

	return entries
}

func readManifestDocuments(t *testing.T, manifestBytes []byte) []map[string]any {
	t.Helper()

	var manifest map[string]any
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("decode manifest json: %v, manifest=%s", err, string(manifestBytes))
	}

	rawDocuments, ok := manifest["documents"]
	if !ok {
		t.Fatalf("expected manifest to include documents, got %#v", manifest)
	}

	documentList, ok := rawDocuments.([]any)
	if !ok {
		t.Fatalf("expected manifest.documents to be array, got %#v", rawDocuments)
	}

	manifestDocuments := make([]map[string]any, 0, len(documentList))
	for _, item := range documentList {
		document, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("expected manifest document item to be object, got %#v", item)
		}
		manifestDocuments = append(manifestDocuments, document)
	}
	return manifestDocuments
}

func mapKeys(data map[string][]byte) []string {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	return keys
}

func mustReadMarkdownPathFromDocument(t *testing.T, document model.Document, source string) string {
	t.Helper()

	payload, err := json.Marshal(document)
	if err != nil {
		t.Fatalf("marshal %s for markdownPath assertion: %v", source, err)
	}

	var documentMap map[string]any
	if err := json.Unmarshal(payload, &documentMap); err != nil {
		t.Fatalf("decode %s payload for markdownPath assertion: %v", source, err)
	}

	rawPath, ok := documentMap["markdownPath"]
	if !ok {
		t.Fatalf("expected %s to include markdownPath, got %#v", source, documentMap)
	}

	markdownPath, ok := rawPath.(string)
	if !ok {
		t.Fatalf("expected %s markdownPath to be string, got %#v", source, rawPath)
	}
	markdownPath = strings.TrimSpace(markdownPath)
	if markdownPath == "" {
		t.Fatalf("expected %s markdownPath to be non-empty, got %#v", source, documentMap)
	}
	return markdownPath
}

func mustFindManifestReason(t *testing.T, documents []map[string]any, expectedDocumentID, expectedDocumentName string) string {
	t.Helper()

	for _, item := range documents {
		reason, _ := item["reason"].(string)
		if strings.TrimSpace(reason) == "" {
			continue
		}

		idCandidates := []string{
			strings.TrimSpace(fmt.Sprint(item["id"])),
			strings.TrimSpace(fmt.Sprint(item["documentId"])),
		}
		nameCandidates := []string{
			strings.TrimSpace(fmt.Sprint(item["name"])),
			strings.TrimSpace(fmt.Sprint(item["filename"])),
			strings.TrimSpace(fmt.Sprint(item["documentName"])),
		}

		for _, candidate := range idCandidates {
			if candidate != "" && candidate == expectedDocumentID {
				return reason
			}
		}
		for _, candidate := range nameCandidates {
			if candidate != "" && candidate == expectedDocumentName {
				return reason
			}
		}
	}

	t.Fatalf("expected manifest to include reason for document id=%q name=%q, got %#v", expectedDocumentID, expectedDocumentName, documents)
	return ""
}

// TestWikiUploadsWithoutThirdParty 验证默认开关不使无第三方模型的网页与 MCP 上传失败。
func TestWikiUploadsWithoutThirdParty(t *testing.T) {
	engine, app, _, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	defer cleanup()
	id := app.ListKnowledgeBases()[0].ID
	web := performMultipartUpload(t, engine, http.MethodPost, "/api/knowledge-bases/"+id+"/documents", "web.md", "网页上传的资料应正常入库。")
	mcp := performJSONRequest(t, engine, http.MethodPost, "/api/mcp/tools/document.upload/call", map[string]any{"arguments": map[string]any{"knowledgeBaseId": id, "filename": "mcp.md", "content": "MCP上传的资料应正常入库。"}})
	for _, response := range []*httptest.ResponseRecorder{web, mcp} {
		if response.Code < 200 || response.Code >= 300 || strings.Contains(response.Body.String(), `"isError":true`) {
			t.Fatalf("upload: %d %s", response.Code, response.Body)
		}
	}
	kb, err := app.WikiSnapshot(id)
	view, _ := app.WikiOverview(id)
	if err != nil || !kb.Wiki.Enabled || len(kb.Documents) != 2 || len(kb.Wiki.Jobs) != 0 || len(kb.Wiki.PendingSources) != 0 || view["autoCompileReady"] != false {
		t.Fatalf("unexpected automatic work: %+v %v", view, err)
	}
}

// TestWikiTimeoutConfigAPI 验证真实配置路由的默认值、保存回读及非法 JSON 数值拒绝。
func TestWikiTimeoutConfigAPI(t *testing.T) {
	engine, app, _, cleanup := newTestRouterWithAccessTokenAndService(t, "")
	defer cleanup()
	response := performRequest(t, engine, http.MethodGet, "/api/config", nil, "")
	var cfg model.AppConfig
	if err := json.Unmarshal(response.Body.Bytes(), &cfg); err != nil || response.Code != 200 || cfg.Wiki.ModelTimeoutSeconds != 180 {
		t.Fatalf("default config: %d %s", response.Code, response.Body)
	}
	for _, value := range []any{300, 29, 1801, 30.5, "300", nil} {
		response = performJSONRequest(t, engine, http.MethodPut, "/api/config", map[string]any{
			"chat": cfg.Chat, "embedding": cfg.Embedding, "wiki": map[string]any{"modelTimeoutSeconds": value},
		})
		want := http.StatusBadRequest
		if value == 300 {
			want = http.StatusOK
		}
		if response.Code != want || app.GetConfig().Wiki.ModelTimeoutSeconds != 300 {
			t.Fatalf("value %v: %d %s", value, response.Code, response.Body)
		}
	}
	response = performRequest(t, engine, http.MethodGet, "/api/config", nil, "")
	if err := json.Unmarshal(response.Body.Bytes(), &cfg); err != nil || cfg.Wiki.ModelTimeoutSeconds != 300 {
		t.Fatalf("saved timeout not returned: %s", response.Body)
	}
}

// TestExplicitRulesAndWikiFactsHTTPAndMCPE2E 端到端验证 L1 顶层硬口径与 L2 原子事实的 HTTP/MCP 接口、
// 检索置顶返回与对话系统提示词最高优先级注入。
func TestExplicitRulesAndWikiFactsHTTPAndMCPE2E(t *testing.T) {
	var capturedSystemPrompt string
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/embeddings") {
			var req struct {
				Input []string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			data := make([]any, 0, len(req.Input))
			for i := range req.Input {
				vec := make([]float64, 8)
				vec[0] = 1
				data = append(data, map[string]any{"index": i, "embedding": vec})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			return
		}
		var chatReq model.ChatCompletionRequest
		_ = json.NewDecoder(r.Body).Decode(&chatReq)
		if len(chatReq.Messages) > 0 && chatReq.Messages[0].Role == "system" {
			capturedSystemPrompt = chatReq.Messages[0].Content
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "chatcmpl-test",
			"model": "mock-chat",
			"choices": []any{map[string]any{
				"index":   0,
				"message": map[string]any{"role": "assistant", "content": "根据顶层现行硬口径，开放平台接口账号编号仅返回后 4 位脱敏值。"},
			}},
		})
	}))
	defer mockLLM.Close()

	engine, app, _, cleanup := newTestRouterWithAccessTokenAndService(t, "secret-token")
	defer cleanup()

	cfg := app.GetConfig()
	cfg.Chat = model.ChatConfig{Provider: "openai-compatible", BaseURL: mockLLM.URL, Model: "mock-chat"}
	cfg.Embedding = model.EmbeddingConfig{Provider: "openai-compatible", BaseURL: mockLLM.URL, Model: "mock-embed"}
	if _, err := app.UpdateConfig(model.ConfigUpdateRequest{Chat: cfg.Chat, Embedding: cfg.Embedding}); err != nil {
		t.Fatalf("update config: %v", err)
	}

	kbID := app.ListKnowledgeBases()[0].ID

	// 1. HTTP 创建 L1 顶层硬口径
	createResp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/api/knowledge-bases/"+kbID+"/explicit-rules", map[string]any{
		"module":        "开放接口",
		"title":         "编号脱敏口径",
		"rule":          "开放平台接口账号编号仅返回后 4 位脱敏值，禁止返回明文。",
		"priority":      10,
		"effectiveDate": "2026-11-06",
		"confirmedBy":   "user",
	}, "secret-token")
	if createResp.Code != http.StatusCreated {
		t.Fatalf("create explicit rule failed: %d %s", createResp.Code, createResp.Body.String())
	}
	var createBody struct {
		Rule model.ExplicitRule `json:"rule"`
	}
	decodeJSONResponse(t, createResp.Body.Bytes(), &createBody)
	if createBody.Rule.ID == "" {
		t.Fatalf("missing rule id: %s", createResp.Body.String())
	}

	// 2. MCP explicit_rule_list 验证回读
	callMCP := func(id int, name string, args map[string]any) map[string]any {
		t.Helper()
		resp := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		}, "secret-token")
		if resp.Code != http.StatusOK {
			t.Fatalf("mcp %s http %d: %s", name, resp.Code, resp.Body.String())
		}
		var rpc struct {
			Result struct {
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
			Error *model.JSONRPCError `json:"error"`
		}
		decodeJSONResponse(t, resp.Body.Bytes(), &rpc)
		if rpc.Error != nil {
			t.Fatalf("mcp %s rpc error: %+v", name, *rpc.Error)
		}
		return rpc.Result.StructuredContent
	}

	listRes := callMCP(1, "explicit_rule_list", map[string]any{"knowledgeBaseId": kbID})
	if items, _ := listRes["items"].([]any); len(items) != 1 {
		t.Fatalf("expected 1 explicit rule via MCP, got %#v", listRes)
	}

	// 3. MCP knowledge_base_search 自动携带本库 L1 explicitRules
	searchRes := callMCP(2, "knowledge_base_search", map[string]any{
		"knowledgeBaseId": kbID,
		"query":           "编号脱敏",
		"scope":           "fact",
	})
	if rules, _ := searchRes["explicitRules"].([]any); len(rules) != 1 {
		t.Fatalf("expected explicitRules returned alongside search results, got %#v", searchRes)
	}

	// 4. MCP chat_ask 强制置顶注入 L1 顶层硬口径与冲突仲裁顺序
	askRes := callMCP(3, "chat_ask", map[string]any{
		"knowledgeBaseId": kbID,
		"message":         "开放平台接口账号编号如何返回？",
	})
	if !strings.Contains(capturedSystemPrompt, "顶层现行硬口径（Explicit 强约束）") || !strings.Contains(capturedSystemPrompt, "冲突仲裁顺序") || !strings.Contains(capturedSystemPrompt, "仅返回后 4 位脱敏值") {
		t.Fatalf("expected L1 explicit rule injected into system prompt, got: %s", capturedSystemPrompt)
	}
	if rules, _ := askRes["explicitRules"].([]any); len(rules) != 1 {
		t.Fatalf("expected chat_ask to return explicitRules metadata, got %#v", askRes)
	}

	// 5. MCP explicit_rule_archive 归档后不再注入
	archiveRes := callMCP(4, "explicit_rule_archive", map[string]any{
		"knowledgeBaseId": kbID,
		"ruleId":          createBody.Rule.ID,
		"reason":          "测试归档",
	})
	if ruleMap, _ := archiveRes["rule"].(map[string]any); ruleMap["status"] != "archived" {
		t.Fatalf("expected archived status, got %#v", archiveRes)
	}
	listAfterArchive := callMCP(5, "explicit_rule_list", map[string]any{"knowledgeBaseId": kbID})
	if items, _ := listAfterArchive["items"].([]any); len(items) != 0 {
		t.Fatalf("expected 0 active rules after archive, got %#v", listAfterArchive)
	}

	// 6. HTTP /wiki/facts 与 MCP wiki_fact_list 可用且返回摘要
	factsHTTP := performAuthorizedJSONRequest(t, engine, http.MethodGet, "/api/knowledge-bases/"+kbID+"/wiki/facts", nil, "secret-token")
	if factsHTTP.Code != http.StatusOK {
		t.Fatalf("wiki facts http list failed: %d %s", factsHTTP.Code, factsHTTP.Body.String())
	}
	factsMCP := callMCP(6, "wiki_fact_list", map[string]any{"knowledgeBaseId": kbID})
	if _, ok := factsMCP["summary"].(map[string]any); !ok {
		t.Fatalf("expected summary counts in wiki_fact_list, got %#v", factsMCP)
	}

	// 7. HTTP /wiki/issues/:issueId/adjudicate 路由校验参数与不存在问题单
	adjBad := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/api/knowledge-bases/"+kbID+"/wiki/issues/issue-missing/adjudicate", map[string]any{
		"reason": "缺少要点",
	}, "secret-token")
	if adjBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for adjudicate without winner/losers, got %d %s", adjBad.Code, adjBad.Body.String())
	}
	adjNotFound := performAuthorizedJSONRequest(t, engine, http.MethodPost, "/api/knowledge-bases/"+kbID+"/wiki/issues/issue-missing/adjudicate", map[string]any{
		"winnerFactId": "fact-1",
		"reason":       "不存在的问题单",
	}, "secret-token")
	if adjNotFound.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown issue adjudicate, got %d %s", adjNotFound.Code, adjNotFound.Body.String())
	}
}
