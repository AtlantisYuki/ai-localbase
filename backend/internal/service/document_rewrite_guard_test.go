package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/xuri/excelize/v2"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

func createTestXLSXFile(t *testing.T, path string) []byte {
	t.Helper()
	workbook := excelize.NewFile()
	defer func() { _ = workbook.Close() }()
	workbook.SetSheetName("Sheet1", "清单")
	if err := workbook.SetSheetRow("清单", "A1", &[]string{"名称", "状态"}); err != nil {
		t.Fatalf("set xlsx header: %v", err)
	}
	if err := workbook.SetSheetRow("清单", "A2", &[]string{"条目一", "正常"}); err != nil {
		t.Fatalf("set xlsx row: %v", err)
	}
	if err := workbook.SaveAs(path); err != nil {
		t.Fatalf("save xlsx: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read xlsx bytes: %v", err)
	}
	return raw
}

func TestTextOnlyRewriteGuardRejectsBinaryDocumentsByteForByte(t *testing.T) {
	dir := t.TempDir()
	svc := NewAppService(nil, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{
		UploadDir:  dir,
		StagingDir: filepath.Join(dir, "staging"),
	})
	defer svc.Close()
	configureFixtureEmbedding(t, svc)
	svc.qdrant = fixtureWritableQdrant(t, 8)
	mcp := NewMCPService(svc, nil)
	kbID := svc.ListKnowledgeBases()[0].ID

	pdfPath := filepath.Join(dir, "report.pdf")
	pdfOriginal := []byte("%PDF-1.4\n%binary-payload-guard-test\x00\x01\x02\n%%EOF\n")
	if err := os.WriteFile(pdfPath, pdfOriginal, 0o644); err != nil {
		t.Fatalf("write pdf: %v", err)
	}
	pdfDoc := svc.AddDocument(kbID, model.Document{
		ID:              "doc-binary-pdf",
		KnowledgeBaseID: kbID,
		Name:            "report.pdf",
		Path:            pdfPath,
		Size:            int64(len(pdfOriginal)),
		SizeLabel:       util.FormatFileSize(int64(len(pdfOriginal))),
		Status:          "indexed",
	})

	xlsxPath := filepath.Join(dir, "sheet.xlsx")
	xlsxOriginal := createTestXLSXFile(t, xlsxPath)
	xlsxDoc := svc.AddDocument(kbID, model.Document{
		ID:              "doc-binary-xlsx",
		KnowledgeBaseID: kbID,
		Name:            "sheet.xlsx",
		Path:            xlsxPath,
		Size:            int64(len(xlsxOriginal)),
		SizeLabel:       util.FormatFileSize(int64(len(xlsxOriginal))),
		Status:          "indexed",
	})

	binPath := filepath.Join(dir, "unknown.bin")
	binOriginal := []byte{0xde, 0xad, 0xbe, 0xef}
	if err := os.WriteFile(binPath, binOriginal, 0o644); err != nil {
		t.Fatalf("write bin: %v", err)
	}
	binDoc := svc.AddDocument(kbID, model.Document{
		ID:              "doc-binary-unknown",
		KnowledgeBaseID: kbID,
		Name:            "unknown.bin",
		Path:            binPath,
		Size:            int64(len(binOriginal)),
		SizeLabel:       util.FormatFileSize(int64(len(binOriginal))),
		Status:          "indexed",
	})

	cases := []struct {
		name     string
		doc      model.Document
		original []byte
	}{
		{name: "pdf", doc: pdfDoc, original: pdfOriginal},
		{name: "xlsx", doc: xlsxDoc, original: xlsxOriginal},
		{name: "unknown", doc: binDoc, original: binOriginal},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.AppendDocumentContent(kbID, tc.doc.ID, "\n追加内容"); err == nil {
				t.Fatalf("expected AppendDocumentContent to reject %s", tc.name)
			}
			if _, err := svc.RewriteDocumentContent(kbID, tc.doc.ID, "覆盖内容"); err == nil {
				t.Fatalf("expected RewriteDocumentContent to reject %s", tc.name)
			}
			if _, err := svc.StartDocumentWriteJob(kbID, tc.doc.ID, documentWriteOpAppend, "\n异步追加"); err == nil {
				t.Fatalf("expected StartDocumentWriteJob(append) to reject %s", tc.name)
			}
			if _, err := svc.StartDocumentWriteJob(kbID, tc.doc.ID, documentWriteOpUpdate, "异步覆盖"); err == nil {
				t.Fatalf("expected StartDocumentWriteJob(update) to reject %s", tc.name)
			}
			if _, err := mcp.CallDocumentAppend(map[string]any{
				"knowledgeBaseId": kbID,
				"documentId":      tc.doc.ID,
				"content":         "\nMCP同步追加",
				"async":           false,
			}); err == nil {
				t.Fatalf("expected CallDocumentAppend(sync) to reject %s", tc.name)
			}
			if _, err := mcp.CallDocumentAppend(map[string]any{
				"knowledgeBaseId": kbID,
				"documentId":      tc.doc.ID,
				"content":         "\nMCP异步追加",
				"async":           true,
			}); err == nil {
				t.Fatalf("expected CallDocumentAppend(async) to reject %s", tc.name)
			}
			if _, err := mcp.CallDocumentUpdate(map[string]any{
				"knowledgeBaseId": kbID,
				"documentId":      tc.doc.ID,
				"content":         "MCP同步覆盖",
				"async":           false,
			}); err == nil {
				t.Fatalf("expected CallDocumentUpdate(sync) to reject %s", tc.name)
			}
			if _, err := mcp.CallDocumentUpdate(map[string]any{
				"knowledgeBaseId": kbID,
				"documentId":      tc.doc.ID,
				"content":         "MCP异步覆盖",
				"async":           true,
			}); err == nil {
				t.Fatalf("expected CallDocumentUpdate(async) to reject %s", tc.name)
			}

			gotBytes, err := os.ReadFile(tc.doc.Path)
			if err != nil {
				t.Fatalf("read %s after rejected writes: %v", tc.name, err)
			}
			if !bytes.Equal(gotBytes, tc.original) {
				t.Fatalf("%s file bytes modified on disk after rejected writes", tc.name)
			}
		})
	}

	svc.jobsMu.Lock()
	queuedJobs := len(svc.jobs)
	svc.jobsMu.Unlock()
	if queuedJobs != 0 {
		t.Fatalf("expected 0 queued jobs after rejected binary writes, got %d", queuedJobs)
	}
}

func TestRewriteAndAppendCSVUsesCanonicalTableText(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var upsertedChunkTexts []string

	qdrantServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"result":{"config":{"params":{"vectors":{"size":8,"distance":"Cosine"}}}}}`))
			return
		}
		if r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/points") {
			var payload struct {
				Points []struct {
					Payload struct {
						Text string `json:"text"`
					} `json:"payload"`
				} `json:"points"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err == nil {
				mu.Lock()
				for _, pt := range payload.Points {
					upsertedChunkTexts = append(upsertedChunkTexts, pt.Payload.Text)
				}
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"result":{"status":"completed"},"status":"ok"}`))
			return
		}
		_, _ = w.Write([]byte(`{"result":{"status":"ok"},"status":"ok"}`))
	}))
	defer qdrantServer.Close()

	svc := NewAppService(nil, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{
		UploadDir:  dir,
		StagingDir: filepath.Join(dir, "staging"),
	})
	defer svc.Close()
	configureFixtureEmbedding(t, svc)
	svc.qdrant = NewQdrantService(model.ServerConfig{QdrantURL: qdrantServer.URL, QdrantVectorSize: 8})
	kbID := svc.ListKnowledgeBases()[0].ID

	csvPath := filepath.Join(dir, "customers.csv")
	initialCSV := "姓名,部门,城市\n张三,销售部,上海\n"
	if err := os.WriteFile(csvPath, []byte(initialCSV), 0o644); err != nil {
		t.Fatalf("write initial csv: %v", err)
	}
	indexed, err := svc.IndexDocument(model.Document{
		ID:              "doc-csv-canonical",
		KnowledgeBaseID: kbID,
		Name:            "customers.csv",
		Path:            csvPath,
		Size:            int64(len([]byte(initialCSV))),
		SizeLabel:       util.FormatFileSize(int64(len([]byte(initialCSV)))),
		Status:          "processing",
	})
	if err != nil {
		t.Fatalf("index initial csv: %v", err)
	}

	// Clear captured chunks from initial indexing.
	mu.Lock()
	upsertedChunkTexts = nil
	mu.Unlock()

	rewrittenCSV := "姓名,部门,城市\n李四,技术部,杭州\n"
	updated, err := svc.RewriteDocumentContent(kbID, indexed.ID, rewrittenCSV)
	if err != nil {
		t.Fatalf("rewrite csv: %v", err)
	}
	if updated.Size != int64(len([]byte(rewrittenCSV))) || updated.SizeLabel != util.FormatFileSize(updated.Size) {
		t.Fatalf("expected size=%d (%s), got size=%d (%s)", len([]byte(rewrittenCSV)), util.FormatFileSize(int64(len([]byte(rewrittenCSV)))), updated.Size, updated.SizeLabel)
	}
	wantSummary := "文件：customers.csv。字段：姓名、部门、城市。数据行数：1。"
	wantRow := "第2行：姓名：李四。部门：技术部。城市：杭州。"
	if !strings.Contains(updated.ContentPreview, wantSummary) || !strings.Contains(updated.ContentPreview, wantRow) {
		t.Fatalf("expected canonical table preview, got %q", updated.ContentPreview)
	}
	archiveBytes, err := os.ReadFile(updated.MarkdownPath)
	if err != nil {
		t.Fatalf("read markdown archive: %v", err)
	}
	archiveText := string(archiveBytes)
	if !strings.Contains(archiveText, wantSummary) || !strings.Contains(archiveText, wantRow) {
		t.Fatalf("expected canonical table markdown archive, got %q", archiveText)
	}
	if strings.Contains(archiveText, "李四,技术部,杭州") {
		t.Fatalf("markdown archive should store extracted table text, not raw CSV: %q", archiveText)
	}
	mu.Lock()
	rewriteChunks := strings.Join(upsertedChunkTexts, "\n")
	upsertedChunkTexts = nil
	mu.Unlock()
	if !strings.Contains(rewriteChunks, wantSummary) || !strings.Contains(rewriteChunks, wantRow) {
		t.Fatalf("expected canonical table chunks upserted to Qdrant, got %q", rewriteChunks)
	}
	if strings.Contains(rewriteChunks, "李四,技术部,杭州") {
		t.Fatalf("vector chunks should contain extracted table text, not raw CSV: %q", rewriteChunks)
	}

	// Now test AppendDocumentContent on the CSV file.
	addition := "王五,产品部,深圳\n"
	appended, err := svc.AppendDocumentContent(kbID, indexed.ID, addition)
	if err != nil {
		t.Fatalf("append csv: %v", err)
	}
	expectedCombinedBytes := []byte(rewrittenCSV + addition)
	if appended.Size != int64(len(expectedCombinedBytes)) {
		t.Fatalf("expected appended size=%d, got %d", len(expectedCombinedBytes), appended.Size)
	}
	wantAppendedSummary := "文件：customers.csv。字段：姓名、部门、城市。数据行数：2。"
	wantAppendedRow := "第3行：姓名：王五。部门：产品部。城市：深圳。"
	if !strings.Contains(appended.ContentPreview, wantAppendedSummary) {
		t.Fatalf("expected canonical appended preview, got %q", appended.ContentPreview)
	}
	archiveAfterAppend, err := os.ReadFile(appended.MarkdownPath)
	if err != nil {
		t.Fatalf("read markdown archive after append: %v", err)
	}
	if !strings.Contains(string(archiveAfterAppend), wantAppendedSummary) || !strings.Contains(string(archiveAfterAppend), wantAppendedRow) {
		t.Fatalf("expected canonical appended markdown archive, got %q", string(archiveAfterAppend))
	}
	mu.Lock()
	appendChunks := strings.Join(upsertedChunkTexts, "\n")
	mu.Unlock()
	if !strings.Contains(appendChunks, wantAppendedSummary) || !strings.Contains(appendChunks, wantAppendedRow) {
		t.Fatalf("expected canonical appended vector chunks, got %q", appendChunks)
	}
}

func TestRewriteAndAppendRejectDuplicateDocumentWithoutTouchingDisk(t *testing.T) {
	dir := t.TempDir()
	svc := NewAppService(nil, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{
		UploadDir:  dir,
		StagingDir: filepath.Join(dir, "staging"),
	})
	defer svc.Close()
	configureFixtureEmbedding(t, svc)
	svc.qdrant = fixtureWritableQdrant(t, 8)
	kbID := svc.ListKnowledgeBases()[0].ID

	pathA := filepath.Join(dir, "doc-a.txt")
	contentA := "文档甲的唯一正文内容。"
	if err := os.WriteFile(pathA, []byte(contentA), 0o644); err != nil {
		t.Fatalf("write doc-a: %v", err)
	}
	docA, err := svc.IndexDocument(model.Document{
		ID:              "doc-dup-a",
		KnowledgeBaseID: kbID,
		Name:            "doc-a.txt",
		Path:            pathA,
		Status:          "processing",
	})
	if err != nil {
		t.Fatalf("index doc-a: %v", err)
	}

	pathB := filepath.Join(dir, "doc-b.txt")
	contentB := "文档乙的原始正文内容。"
	if err := os.WriteFile(pathB, []byte(contentB), 0o644); err != nil {
		t.Fatalf("write doc-b: %v", err)
	}
	docB, err := svc.IndexDocument(model.Document{
		ID:              "doc-dup-b",
		KnowledgeBaseID: kbID,
		Name:            "doc-b.txt",
		Path:            pathB,
		Status:          "processing",
	})
	if err != nil {
		t.Fatalf("index doc-b: %v", err)
	}

	// Rewriting doc-b to match doc-a must return DuplicateDocumentError and keep doc-b unchanged on disk.
	_, err = svc.RewriteDocumentContent(kbID, docB.ID, contentA)
	var dupErr *DuplicateDocumentError
	if !errors.As(err, &dupErr) {
		t.Fatalf("expected DuplicateDocumentError, got %v", err)
	}
	if dupErr.Existing.ID != docA.ID {
		t.Fatalf("expected duplicate existing ID %q, got %q", docA.ID, dupErr.Existing.ID)
	}
	diskB, err := os.ReadFile(pathB)
	if err != nil {
		t.Fatalf("read doc-b: %v", err)
	}
	if string(diskB) != contentB {
		t.Fatalf("expected doc-b on disk to remain %q, got %q", contentB, string(diskB))
	}

	// Appending to doc-c so its combined text matches doc-a must also fail with DuplicateDocumentError without touching disk.
	pathC := filepath.Join(dir, "doc-c.txt")
	contentC := "文档甲的唯一"
	if err := os.WriteFile(pathC, []byte(contentC), 0o644); err != nil {
		t.Fatalf("write doc-c: %v", err)
	}
	docC, err := svc.IndexDocument(model.Document{
		ID:              "doc-dup-c",
		KnowledgeBaseID: kbID,
		Name:            "doc-c.txt",
		Path:            pathC,
		Status:          "processing",
	})
	if err != nil {
		t.Fatalf("index doc-c: %v", err)
	}
	_, err = svc.AppendDocumentContent(kbID, docC.ID, "正文内容。")
	dupErr = nil
	if !errors.As(err, &dupErr) || dupErr.Existing.ID != docA.ID {
		t.Fatalf("expected DuplicateDocumentError referencing %q on append, got %v", docA.ID, err)
	}
	diskC, err := os.ReadFile(pathC)
	if err != nil {
		t.Fatalf("read doc-c: %v", err)
	}
	if string(diskC) != contentC {
		t.Fatalf("expected doc-c on disk to remain %q, got %q", contentC, string(diskC))
	}

	// Rewriting doc-a with its own content must still succeed (exclude self).
	if _, err := svc.RewriteDocumentContent(kbID, docA.ID, contentA); err != nil {
		t.Fatalf("expected self-rewrite to succeed, got %v", err)
	}
}

func TestRewriteRejectsMalformedCSVWithoutTouchingDisk(t *testing.T) {
	dir := t.TempDir()
	svc := NewAppService(nil, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{
		UploadDir:  dir,
		StagingDir: filepath.Join(dir, "staging"),
	})
	defer svc.Close()
	configureFixtureEmbedding(t, svc)
	svc.qdrant = fixtureWritableQdrant(t, 8)
	kbID := svc.ListKnowledgeBases()[0].ID

	csvPath := filepath.Join(dir, "broken.csv")
	originalCSV := "姓名,城市\n张三,上海\n"
	if err := os.WriteFile(csvPath, []byte(originalCSV), 0o644); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	doc, err := svc.IndexDocument(model.Document{
		ID:              "doc-csv-malformed",
		KnowledgeBaseID: kbID,
		Name:            "broken.csv",
		Path:            csvPath,
		Status:          "processing",
	})
	if err != nil {
		t.Fatalf("index csv: %v", err)
	}

	if _, err := svc.RewriteDocumentContent(kbID, doc.ID, "姓名,城市\n\"未闭合,北京\n"); err == nil {
		t.Fatal("expected malformed csv rewrite to fail")
	}
	diskBytes, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("read csv: %v", err)
	}
	if string(diskBytes) != originalCSV {
		t.Fatalf("expected original csv to remain unchanged on disk, got %q", string(diskBytes))
	}
}

func TestRewriteGuardPreservesWikiPageProtection(t *testing.T) {
	dir := t.TempDir()
	svc := NewAppService(nil, NewAppStateStore(filepath.Join(dir, "state.json")), nil, model.ServerConfig{
		UploadDir:  dir,
		StagingDir: filepath.Join(dir, "staging"),
	})
	defer svc.Close()
	kbID := svc.ListKnowledgeBases()[0].ID

	wikiPath := filepath.Join(dir, "wiki-page.md")
	if err := os.WriteFile(wikiPath, []byte("# Wiki Page\n"), 0o644); err != nil {
		t.Fatalf("write wiki page: %v", err)
	}
	wikiDoc := svc.AddDocument(kbID, model.Document{
		ID:              "doc-wiki-protected",
		KnowledgeBaseID: kbID,
		Name:            "wiki-page.md",
		Path:            wikiPath,
		Status:          "indexed",
		Wiki:            &model.WikiPageMetadata{},
	})

	checkWikiErr := func(op string, err error) {
		t.Helper()
		var wikiErr *WikiError
		if !errors.As(err, &wikiErr) || wikiErr.Status != 409 || wikiErr.Code != "wiki_revision_required" {
			t.Fatalf("%s: expected 409 wiki_revision_required, got %v", op, err)
		}
	}

	_, err := svc.RewriteDocumentContent(kbID, wikiDoc.ID, "direct edit")
	checkWikiErr("RewriteDocumentContent", err)

	_, err = svc.AppendDocumentContent(kbID, wikiDoc.ID, "\ndirect append")
	checkWikiErr("AppendDocumentContent", err)

	_, err = svc.StartDocumentWriteJob(kbID, wikiDoc.ID, documentWriteOpUpdate, "async edit")
	checkWikiErr("StartDocumentWriteJob", err)
}

func TestMCPDocumentWriteToolDescriptionsSpecifyPlainTextFormats(t *testing.T) {
	svc := NewAppService(nil, NewAppStateStore(""), nil, model.ServerConfig{})
	defer svc.Close()
	mcp := NewMCPService(svc, nil)

	tools := mcp.ToolsList()
	checked := map[string]bool{}
	for _, tool := range tools {
		if tool.Name != "document_append" && tool.Name != "document_update" {
			continue
		}
		checked[tool.Name] = true
		for _, ext := range []string{".txt", ".md", ".csv"} {
			if !strings.Contains(tool.Description, ext) {
				t.Fatalf("expected MCP tool %q description to mention %s, got %q", tool.Name, ext, tool.Description)
			}
		}
	}
	if !checked["document_append"] || !checked["document_update"] {
		t.Fatalf("expected both document_append and document_update tools, checked=%v", checked)
	}
}
