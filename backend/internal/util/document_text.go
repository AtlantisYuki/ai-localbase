package util

import (
	"bufio"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	pdf "github.com/ledongthuc/pdf"
	"github.com/xuri/excelize/v2"
	"golang.org/x/text/encoding/simplifiedchinese"
	xunicode "golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

const (
	defaultPDFExtractTimeout     = 60 * time.Second
	maxPDFExtractTextBytes       = 20 * 1024 * 1024
	maxPDFStderrBytes            = 256 * 1024
	defaultMaxExtractTextBytes   = maxPDFExtractTextBytes
	defaultMaxExtractRows        = 100000
	defaultMaxExtractCols        = 512
	defaultXLSXUnzipSizeLimit    = 50 * 1024 * 1024
	defaultXLSXUnzipXMLSizeLimit = 16 * 1024 * 1024
	encodingDetectSampleBytes    = 64 * 1024
)

var (
	// ErrPDFExtractLimitExceeded 表示 PDF 解析输出超过安全字节上限，防止超大或异常文件耗尽内存。
	ErrPDFExtractLimitExceeded = errors.New("pdf extracted text exceeds safety limit")
	// ErrPDFExtractTimeout 表示外部 PDF 解析器在限定时间内未完成。
	ErrPDFExtractTimeout = errors.New("pdf extraction timed out")
	// ErrPDFExtractPanic 表示 Go PDF 解析库发生 panic 并已被安全捕获。
	ErrPDFExtractPanic = errors.New("pdf extraction panicked")
	// ErrDocumentExtractLimitExceeded 表示文档解析超过安全字节、行列或解压上限，防止大文件耗尽内存。
	ErrDocumentExtractLimitExceeded = errors.New("document extracted text exceeds safety limit")
)

type documentExtractLimits struct {
	maxTextBytes          int64
	maxRows               int
	maxCols               int
	xlsxUnzipSizeLimit    int64
	xlsxUnzipXMLSizeLimit int64
}

func defaultDocumentExtractLimits() documentExtractLimits {
	return documentExtractLimits{
		maxTextBytes:          defaultMaxExtractTextBytes,
		maxRows:               defaultMaxExtractRows,
		maxCols:               defaultMaxExtractCols,
		xlsxUnzipSizeLimit:    defaultXLSXUnzipSizeLimit,
		xlsxUnzipXMLSizeLimit: defaultXLSXUnzipXMLSizeLimit,
	}
}

func (l documentExtractLimits) normalized() documentExtractLimits {
	defaults := defaultDocumentExtractLimits()
	if l.maxTextBytes <= 0 {
		l.maxTextBytes = defaults.maxTextBytes
	}
	if l.maxRows <= 0 {
		l.maxRows = defaults.maxRows
	}
	if l.maxCols <= 0 {
		l.maxCols = defaults.maxCols
	}
	if l.xlsxUnzipSizeLimit <= 0 {
		l.xlsxUnzipSizeLimit = defaults.xlsxUnzipSizeLimit
	}
	if l.xlsxUnzipXMLSizeLimit <= 0 {
		l.xlsxUnzipXMLSizeLimit = defaults.xlsxUnzipXMLSizeLimit
	}
	if l.xlsxUnzipXMLSizeLimit > l.xlsxUnzipSizeLimit {
		l.xlsxUnzipXMLSizeLimit = l.xlsxUnzipSizeLimit
	}
	return l
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 || b.buf.Len() >= b.limit {
		return len(p), nil
	}
	remaining := b.limit - b.buf.Len()
	if len(p) > remaining {
		_, _ = b.buf.Write(p[:remaining])
		return len(p), nil
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	return b.buf.String()
}

func IsTextEditableDocumentPath(path string) bool {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".txt", ".md", ".csv":
		return true
	default:
		return false
	}
}

func ValidateTextEditableDocumentPath(path string) error {
	if IsTextEditableDocumentPath(path) {
		return nil
	}
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(path)))
	if ext == "" {
		return fmt.Errorf("direct text rewrite is only supported for .txt, .md, and .csv documents (got unknown file type)")
	}
	return fmt.Errorf("direct text rewrite is only supported for .txt, .md, and .csv documents (got %s)", ext)
}

func ExtractTextEditableDocumentContent(path, content string) (string, error) {
	if err := ValidateTextEditableDocumentPath(path); err != nil {
		return "", err
	}
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".txt", ".md":
		return extractPlainTextFromReader(strings.NewReader(content), defaultDocumentExtractLimits())
	case ".csv":
		return extractCSVTextFromReader(filepath.Base(path), strings.NewReader(content), defaultDocumentExtractLimits())
	default:
		return "", ValidateTextEditableDocumentPath(path)
	}
}

// ReadTextFileAsUTF8 按检测到的编码读取可直接改写的文本文件，避免把 UTF-8 新内容拼到 GBK/UTF-16 原文后面产生混合编码。
func ReadTextFileAsUTF8(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	reader, err := newDecodedUTF8Reader(file)
	if err != nil {
		return "", fmt.Errorf("detect text encoding: %w", err)
	}
	content, err := readAllBoundedWithLimitErr(reader, defaultMaxExtractTextBytes, ErrDocumentExtractLimitExceeded)
	return string(content), err
}

func ExtractDocumentText(path string) (string, error) {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".txt", ".md":
		return extractPlainTextFile(path)
	case ".pdf":
		return extractPDFText(path)
	case ".csv":
		return extractCSVText(path)
	case ".xlsx":
		return extractXLSXText(path)
	default:
		return "", fmt.Errorf("unsupported file type: %s", ext)
	}
}

func BuildContentPreviewFromText(text string) string {
	cleaned := normalizePreviewText(text)
	if cleaned == "" {
		return "文档内容为空或暂不支持预览"
	}

	runes := []rune(cleaned)
	if len(runes) > 120 {
		return string(runes[:120]) + "..."
	}

	return cleaned
}

func normalizePreviewText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.ReplaceAll(text, "\u0000", "")

	lines := strings.Split(text, "\n")
	cleanedLines := make([]string, 0, len(lines))
	inCodeBlock := false

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		if strings.HasPrefix(trimmed, "```") {
			inCodeBlock = !inCodeBlock
			continue
		}

		if inCodeBlock {
			continue
		}

		if isMarkdownTableSeparator(trimmed) {
			continue
		}

		trimmed = stripMarkdownDecoration(trimmed)
		trimmed = strings.TrimSpace(trimmed)
		if trimmed == "" {
			continue
		}

		cleanedLines = append(cleanedLines, trimmed)
	}

	joined := strings.Join(cleanedLines, " ")
	joined = strings.Join(strings.Fields(joined), " ")
	joined = strings.TrimSpace(joined)
	if joined == "" {
		return ""
	}

	return joined
}

func stripMarkdownDecoration(line string) string {
	line = strings.TrimSpace(line)
	line = regexp.MustCompile(`^#{1,6}\s*`).ReplaceAllString(line, "")
	line = regexp.MustCompile(`^>+\s*`).ReplaceAllString(line, "")
	line = regexp.MustCompile(`^[-*+]\s+`).ReplaceAllString(line, "")
	line = regexp.MustCompile(`^\d+[.)]\s+`).ReplaceAllString(line, "")
	line = regexp.MustCompile(`^[-=]{3,}$`).ReplaceAllString(line, "")
	line = strings.ReplaceAll(line, "|", " ")
	line = strings.ReplaceAll(line, "`", "")
	return strings.TrimSpace(line)
}

func isMarkdownTableSeparator(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" || !strings.Contains(line, "|") {
		return false
	}

	compact := strings.ReplaceAll(line, "|", "")
	compact = strings.ReplaceAll(compact, ":", "")
	compact = strings.ReplaceAll(compact, "-", "")
	compact = strings.TrimSpace(compact)
	return compact == ""
}

func extractPlainTextFile(path string) (string, error) {
	return extractPlainTextFileWithLimits(path, defaultDocumentExtractLimits())
}

func extractPlainTextFileWithLimits(path string, limits documentExtractLimits) (string, error) {
	limits = limits.normalized()
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return extractPlainTextFromReader(file, limits)
}

func extractPlainTextFromReader(r io.Reader, limits documentExtractLimits) (string, error) {
	limits = limits.normalized()
	decodedReader, err := newDecodedUTF8Reader(r)
	if err != nil {
		return "", fmt.Errorf("detect text encoding: %w", err)
	}

	content, err := readAllBoundedWithLimitErr(decodedReader, limits.maxTextBytes, ErrDocumentExtractLimitExceeded)
	if err != nil {
		return "", fmt.Errorf("read text file: %w", err)
	}

	return normalizeExtractedText(string(content)), nil
}

func extractPDFText(path string) (string, error) {
	// 优先使用 pdftotext（poppler），对中文 PDF 支持更好；触发超时或体积上限时直接返回错误，不再回退消耗内存。
	text, err := extractPDFTextWithPdftotext(path)
	if err == nil && strings.TrimSpace(text) != "" {
		return text, nil
	}
	if errors.Is(err, ErrPDFExtractLimitExceeded) || errors.Is(err, ErrPDFExtractTimeout) {
		return "", err
	}

	// 回退到 Go 库
	return extractPDFTextWithGoLib(path)
}

func extractPDFTextWithPdftotext(path string) (string, error) {
	pdftotextPath, err := exec.LookPath("pdftotext")
	if err != nil {
		return "", fmt.Errorf("pdftotext not found")
	}
	text, err := runCommandBounded(context.Background(), defaultPDFExtractTimeout, maxPDFExtractTextBytes, pdftotextPath, "-enc", "UTF-8", "-layout", path, "-")
	if err != nil {
		return "", err
	}
	return filterPDFWatermarkLines(text), nil
}

func runCommandBounded(parent context.Context, timeout time.Duration, maxBytes int64, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return "", fmt.Errorf("%s stdout pipe: %w", filepath.Base(name), err)
	}
	stderr := &limitedBuffer{limit: maxPDFStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s start: %w", filepath.Base(name), err)
	}

	content, readErr := readAllBounded(stdoutPipe, maxBytes)
	if errors.Is(readErr, ErrPDFExtractLimitExceeded) {
		cancel()
		_ = cmd.Wait()
		return "", readErr
	}
	waitErr := cmd.Wait()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("%w (%s)", ErrPDFExtractTimeout, timeout)
	}
	if readErr != nil {
		return "", fmt.Errorf("%s read stdout: %w", filepath.Base(name), readErr)
	}
	if waitErr != nil {
		return "", fmt.Errorf("%s: %w: %s", filepath.Base(name), waitErr, strings.TrimSpace(stderr.String()))
	}
	return normalizeExtractedText(string(content)), nil
}

func readAllBounded(reader io.Reader, maxBytes int64) ([]byte, error) {
	return readAllBoundedWithLimitErr(reader, maxBytes, ErrPDFExtractLimitExceeded)
}

func readAllBoundedWithLimitErr(reader io.Reader, maxBytes int64, limitErr error) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = maxPDFExtractTextBytes
	}
	if limitErr == nil {
		limitErr = ErrDocumentExtractLimitExceeded
	}
	content, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(content)) > maxBytes {
		return nil, fmt.Errorf("%w (>%d bytes)", limitErr, maxBytes)
	}
	return content, nil
}

type limitedStreamReader struct {
	reader    io.Reader
	remaining int64
	limitErr  error
}

func newLimitedStreamReader(r io.Reader, maxBytes int64, limitErr error) *limitedStreamReader {
	return &limitedStreamReader{
		reader:    r,
		remaining: maxBytes,
		limitErr:  limitErr,
	}
}

func (l *limitedStreamReader) Read(p []byte) (int, error) {
	if l.remaining < 0 {
		return 0, l.limitErr
	}
	if int64(len(p)) > l.remaining+1 {
		p = p[:l.remaining+1]
	}
	n, err := l.reader.Read(p)
	l.remaining -= int64(n)
	if l.remaining < 0 {
		return 0, fmt.Errorf("%w (stream bytes limit exceeded)", l.limitErr)
	}
	return n, err
}

type pdfExtractResult struct {
	text string
	err  error
}

func runPDFGoLibGuarded(timeout time.Duration, fn func() (string, error)) (string, error) {
	if timeout <= 0 {
		timeout = defaultPDFExtractTimeout
	}
	resultCh := make(chan pdfExtractResult, 1)
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				resultCh <- pdfExtractResult{
					err: fmt.Errorf("%w: %v", ErrPDFExtractPanic, recovered),
				}
			}
		}()
		text, err := fn()
		resultCh <- pdfExtractResult{text: text, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case res := <-resultCh:
		return res.text, res.err
	case <-timer.C:
		return "", fmt.Errorf("%w (%s)", ErrPDFExtractTimeout, timeout)
	}
}

func extractPDFTextWithGoLib(path string) (string, error) {
	return runPDFGoLibGuarded(defaultPDFExtractTimeout, func() (string, error) {
		return extractPDFTextWithGoLibRaw(path)
	})
}

func extractPDFTextWithGoLibRaw(path string) (string, error) {
	file, reader, err := pdf.Open(path)
	if err != nil {
		return "", fmt.Errorf("open pdf: %w", err)
	}
	defer file.Close()

	plainTextReader, err := reader.GetPlainText()
	if err != nil {
		return "", fmt.Errorf("extract pdf text: %w", err)
	}

	content, err := readAllBounded(plainTextReader, maxPDFExtractTextBytes)
	if err != nil {
		return "", fmt.Errorf("read pdf text: %w", err)
	}

	return filterPDFWatermarkLines(normalizeExtractedText(string(content))), nil
}

func extractCSVText(path string) (string, error) {
	return extractCSVTextWithLimits(path, defaultDocumentExtractLimits())
}

func extractCSVTextWithLimits(path string, limits documentExtractLimits) (string, error) {
	limits = limits.normalized()
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	return extractCSVTextFromReader(filepath.Base(path), file, limits)
}

func extractCSVTextFromReader(fileName string, r io.Reader, limits documentExtractLimits) (string, error) {
	limits = limits.normalized()
	decodedReader, err := newDecodedUTF8Reader(r)
	if err != nil {
		return "", fmt.Errorf("detect csv encoding: %w", err)
	}

	// 限制解码后输入流字节上限，防止超长单行/单单元格在 csv.Reader.Read 阶段耗尽内存。
	rawCap := limits.maxTextBytes * 2
	if rawCap < limits.maxTextBytes {
		rawCap = limits.maxTextBytes
	}
	reader := csv.NewReader(newLimitedStreamReader(decodedReader, rawCap, ErrDocumentExtractLimitExceeded))
	reader.FieldsPerRecord = -1

	state := &tableExtractState{}
	text, err := streamDelimitedTableText(fileName, "", limits, state, func() ([]string, bool, error) {
		record, readErr := reader.Read()
		if errors.Is(readErr, io.EOF) {
			return nil, false, nil
		}
		if readErr != nil {
			return nil, false, fmt.Errorf("read csv: %w", readErr)
		}
		return record, true, nil
	})
	if err != nil {
		return "", err
	}

	return normalizeExtractedText(text), nil
}

func extractXLSXText(path string) (string, error) {
	return extractXLSXTextWithLimits(path, defaultDocumentExtractLimits())
}

func extractXLSXTextWithLimits(path string, limits documentExtractLimits) (string, error) {
	limits = limits.normalized()
	workbook, err := excelize.OpenFile(path, excelize.Options{
		UnzipSizeLimit:    limits.xlsxUnzipSizeLimit,
		UnzipXMLSizeLimit: limits.xlsxUnzipXMLSizeLimit,
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unzip size") {
			return "", fmt.Errorf("open xlsx: %w: %v", ErrDocumentExtractLimitExceeded, err)
		}
		return "", fmt.Errorf("open xlsx: %w", err)
	}
	defer func() { _ = workbook.Close() }()

	sheets := workbook.GetSheetList()
	sections := make([]string, 0, len(sheets))
	state := &tableExtractState{}
	fileName := filepath.Base(path)
	for _, sheet := range sheets {
		text, err := extractXLSXSheetText(workbook, fileName, sheet, limits, state)
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if len(sections) > 0 {
			state.totalBytes += 2 // "\n\n" section separator
			if state.totalBytes > limits.maxTextBytes {
				return "", fmt.Errorf("%w (>%d bytes)", ErrDocumentExtractLimitExceeded, limits.maxTextBytes)
			}
		}
		sections = append(sections, text)
	}

	return normalizeExtractedText(strings.Join(sections, "\n\n")), nil
}

func extractXLSXSheetText(workbook *excelize.File, fileName, sheet string, limits documentExtractLimits, state *tableExtractState) (string, error) {
	rows, err := workbook.Rows(sheet)
	if err != nil {
		return "", fmt.Errorf("read xlsx sheet %s: %w", sheet, err)
	}
	defer func() { _ = rows.Close() }()

	text, err := streamDelimitedTableText(fileName, sheet, limits, state, func() ([]string, bool, error) {
		if !rows.Next() {
			if rowErr := rows.Error(); rowErr != nil {
				return nil, false, fmt.Errorf("read xlsx sheet %s: %w", sheet, rowErr)
			}
			return nil, false, nil
		}
		row, colErr := rows.Columns()
		if colErr != nil {
			return nil, false, fmt.Errorf("read xlsx sheet %s: %w", sheet, colErr)
		}
		return row, true, nil
	})
	if err != nil {
		return "", err
	}
	return text, nil
}

type tableExtractState struct {
	totalRows  int
	totalBytes int64
}

func streamDelimitedTableText(
	fileName, sheetName string,
	limits documentExtractLimits,
	state *tableExtractState,
	nextRow func() ([]string, bool, error),
) (string, error) {
	limits = limits.normalized()
	if state == nil {
		state = &tableExtractState{}
	}

	var (
		hasHeader    bool
		headerRow    []string
		headers      []string
		maxCols      int
		dataRowCount int
		bodyBuilder  strings.Builder
	)

	for {
		row, ok, err := nextRow()
		if err != nil {
			return "", err
		}
		if !ok {
			break
		}

		// Excel 整行整列设置格式会带出大量空白单元格，只按有内容的行列计数，避免误拒正常表格。
		if !rowHasContent(row) {
			continue
		}
		state.totalRows++
		if state.totalRows > limits.maxRows {
			return "", fmt.Errorf("%w (>%d rows)", ErrDocumentExtractLimitExceeded, limits.maxRows)
		}
		trimmed := trimTrailingEmptyCells(row)
		if len(trimmed) > limits.maxCols {
			return "", fmt.Errorf("%w (>%d columns)", ErrDocumentExtractLimitExceeded, limits.maxCols)
		}
		if !hasHeader {
			hasHeader = true
			headerRow = trimmed
			maxCols = len(headerRow)
			headers = normalizeTableHeadersWithWidth(headerRow, maxCols)
			continue
		}

		if len(trimmed) > maxCols {
			maxCols = len(trimmed)
			headers = normalizeTableHeadersWithWidth(headerRow, maxCols)
		}
		dataRowCount++
		line := buildTableRowLine(headers, trimmed)
		if line == "" {
			continue
		}
		if sheetName != "" {
			fmt.Fprintf(&bodyBuilder, "第%d行：工作表：%s；%s\n", dataRowCount+1, sheetName, line)
		} else {
			fmt.Fprintf(&bodyBuilder, "第%d行：%s\n", dataRowCount+1, line)
		}
		if state.totalBytes+int64(bodyBuilder.Len()) > limits.maxTextBytes {
			return "", fmt.Errorf("%w (>%d bytes)", ErrDocumentExtractLimitExceeded, limits.maxTextBytes)
		}
	}

	if !hasHeader {
		return "", nil
	}

	headers = normalizeTableHeadersWithWidth(headerRow, maxCols)
	var summaryBuilder strings.Builder
	if sheetName != "" {
		fmt.Fprintf(&summaryBuilder, "文件：%s。工作表：%s。字段：%s。数据行数：%d。\n", fileName, sheetName, strings.Join(headers, "、"), dataRowCount)
	} else {
		fmt.Fprintf(&summaryBuilder, "文件：%s。字段：%s。数据行数：%d。\n", fileName, strings.Join(headers, "、"), dataRowCount)
	}

	result := strings.TrimSpace(summaryBuilder.String() + bodyBuilder.String())
	state.totalBytes += int64(len(result))
	if state.totalBytes > limits.maxTextBytes {
		return "", fmt.Errorf("%w (>%d bytes)", ErrDocumentExtractLimitExceeded, limits.maxTextBytes)
	}
	return result, nil
}

func buildDelimitedTableText(fileName, sheetName string, rows [][]string) string {
	nonEmptyRows := make([][]string, 0, len(rows))
	for _, row := range rows {
		if !rowHasContent(row) {
			continue
		}
		nonEmptyRows = append(nonEmptyRows, trimTrailingEmptyCells(row))
	}
	if len(nonEmptyRows) == 0 {
		return ""
	}

	maxCols := maxTableWidth(nonEmptyRows)
	headers := normalizeTableHeadersWithWidth(nonEmptyRows[0], maxCols)
	dataRows := nonEmptyRows[1:]
	builder := &strings.Builder{}
	if sheetName != "" {
		fmt.Fprintf(builder, "文件：%s。工作表：%s。字段：%s。数据行数：%d。\n", fileName, sheetName, strings.Join(headers, "、"), len(dataRows))
	} else {
		fmt.Fprintf(builder, "文件：%s。字段：%s。数据行数：%d。\n", fileName, strings.Join(headers, "、"), len(dataRows))
	}

	for index, row := range dataRows {
		line := buildTableRowLine(headers, row)
		if line == "" {
			continue
		}
		if sheetName != "" {
			fmt.Fprintf(builder, "第%d行：工作表：%s；%s\n", index+2, sheetName, line)
			continue
		}
		fmt.Fprintf(builder, "第%d行：%s\n", index+2, line)
	}

	return strings.TrimSpace(builder.String())
}

func normalizeTableHeaders(row []string) []string {
	return normalizeTableHeadersWithWidth(row, len(row))
}

func normalizeTableHeadersWithWidth(row []string, width int) []string {
	if width < len(row) {
		width = len(row)
	}
	headers := make([]string, width)
	for index := 0; index < width; index++ {
		header := ""
		if index < len(row) {
			header = strings.TrimSpace(row[index])
		}
		if header == "" {
			header = fmt.Sprintf("列%d", index+1)
		}
		headers[index] = header
	}
	return headers
}

func maxTableWidth(rows [][]string) int {
	maxCols := 0
	for _, row := range rows {
		if len(row) > maxCols {
			maxCols = len(row)
		}
	}
	return maxCols
}

func buildTableRowLine(headers, row []string) string {
	colCount := len(headers)
	if len(row) > colCount {
		colCount = len(row)
	}
	parts := make([]string, 0, colCount)
	for index := 0; index < colCount; index++ {
		value := ""
		if index < len(row) {
			value = strings.TrimSpace(row[index])
		}
		if value == "" {
			continue
		}
		header := ""
		if index < len(headers) {
			header = strings.TrimSpace(headers[index])
		}
		if header == "" {
			header = fmt.Sprintf("列%d", index+1)
		}
		parts = append(parts, fmt.Sprintf("%s：%s。", header, value))
	}
	return strings.Join(parts, "")
}

func rowHasContent(row []string) bool {
	for _, cell := range row {
		if strings.TrimSpace(cell) != "" {
			return true
		}
	}
	return false
}

func trimTrailingEmptyCells(row []string) []string {
	last := len(row) - 1
	for last >= 0 {
		if strings.TrimSpace(row[last]) != "" {
			break
		}
		last--
	}
	if last < 0 {
		return []string{}
	}
	trimmed := make([]string, last+1)
	copy(trimmed, row[:last+1])
	return trimmed
}

const utf8BOM = "\uFEFF"

var (
	utf8BOMBytes    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOMBytes = []byte{0xFF, 0xFE}
	utf16BEBOMBytes = []byte{0xFE, 0xFF}
)

func stripLeadingUTF8BOM(text string) string {
	return strings.TrimPrefix(text, utf8BOM)
}

func stripLeadingUTF8BOMReader(r io.Reader) io.Reader {
	br := bufio.NewReader(r)
	prefix, err := br.Peek(len(utf8BOMBytes))
	if err == nil && bytes.Equal(prefix, utf8BOMBytes) {
		_, _ = br.Discard(len(utf8BOMBytes))
	}
	return br
}

// newDecodedUTF8Reader 检测文本流编码并返回 UTF-8 解码读取器：
// 优先识别 UTF-8 / UTF-16LE / UTF-16BE BOM；无 BOM 时若样本为合法 UTF-8 则原样透传，否则按 GB18030（兼容 GBK）解码。
func newDecodedUTF8Reader(r io.Reader) (io.Reader, error) {
	sample := make([]byte, encodingDetectSampleBytes)
	n, err := io.ReadFull(r, sample)
	eof := false
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			eof = true
		} else {
			return nil, err
		}
	}
	sample = sample[:n]

	var fullReader io.Reader
	if eof {
		fullReader = bytes.NewReader(sample)
	} else {
		fullReader = io.MultiReader(bytes.NewReader(sample), r)
	}

	switch {
	case len(sample) >= len(utf8BOMBytes) && bytes.Equal(sample[:len(utf8BOMBytes)], utf8BOMBytes):
		trimmed := sample[len(utf8BOMBytes):]
		if eof {
			return bytes.NewReader(trimmed), nil
		}
		return io.MultiReader(bytes.NewReader(trimmed), r), nil
	case len(sample) >= len(utf16LEBOMBytes) && bytes.Equal(sample[:len(utf16LEBOMBytes)], utf16LEBOMBytes):
		return transform.NewReader(fullReader, xunicode.UTF16(xunicode.LittleEndian, xunicode.ExpectBOM).NewDecoder()), nil
	case len(sample) >= len(utf16BEBOMBytes) && bytes.Equal(sample[:len(utf16BEBOMBytes)], utf16BEBOMBytes):
		return transform.NewReader(fullReader, xunicode.UTF16(xunicode.BigEndian, xunicode.ExpectBOM).NewDecoder()), nil
	case isValidUTF8Sample(sample, eof) || isMostlyUTF8Sample(sample):
		return fullReader, nil
	default:
		return transform.NewReader(fullReader, simplifiedchinese.GB18030.NewDecoder()), nil
	}
}

// isMostlyUTF8Sample 识别仅夹杂少量坏字节的 UTF-8 文本；整份按 GB18030 解码会把原本可读的正文全部变成乱码。
func isMostlyUTF8Sample(sample []byte) bool {
	valid, invalid := 0, 0
	for len(sample) > 0 {
		r, size := utf8.DecodeRune(sample)
		if r == utf8.RuneError && size == 1 {
			invalid++
		} else if size > 1 {
			valid++
		}
		sample = sample[size:]
	}
	return valid > invalid*10
}

func isValidUTF8Sample(sample []byte, eof bool) bool {
	if !eof && len(sample) > 0 {
		// 样本在固定字节处截断时，可能切开末尾一个多字节 UTF-8 字符；回退最多 3 字节跳过不完整字符，避免误判为 GB18030。
		limit := len(sample) - utf8.UTFMax + 1
		if limit < 0 {
			limit = 0
		}
		for i := len(sample) - 1; i >= limit; i-- {
			if utf8.RuneStart(sample[i]) {
				if !utf8.FullRune(sample[i:]) {
					sample = sample[:i]
				}
				break
			}
		}
	}
	return utf8.Valid(sample)
}

func normalizeExtractedText(text string) string {
	text = stripLeadingUTF8BOM(text)
	text = strings.ReplaceAll(text, "\u0000", "")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")

	lines := strings.Split(text, "\n")
	cleanedLines := make([]string, 0, len(lines))
	blankLineCount := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			blankLineCount++
			if blankLineCount > 1 {
				continue
			}
			cleanedLines = append(cleanedLines, "")
			continue
		}
		blankLineCount = 0
		cleanedLines = append(cleanedLines, line)
	}

	return strings.TrimSpace(strings.Join(cleanedLines, "\n"))
}

func filterPDFWatermarkLines(text string) string {
	if text == "" {
		return ""
	}

	lines := strings.Split(text, "\n")

	// 统计每行出现次数，过滤高频重复行（水印）
	lineCount := make(map[string]int, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			lineCount[trimmed]++
		}
	}
	totalNonBlank := len(lineCount)
	// 若某行出现次数超过总不重复行数的 5%（且至少出现 10 次），视为水印行
	watermarkThreshold := totalNonBlank / 20
	if watermarkThreshold < 10 {
		watermarkThreshold = 10
	}

	cleanedLines := make([]string, 0, len(lines))
	blankLineCount := 0
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			blankLineCount++
			if blankLineCount > 1 {
				continue
			}
			cleanedLines = append(cleanedLines, "")
			continue
		}
		// 过滤水印行
		if lineCount[line] >= watermarkThreshold {
			continue
		}
		blankLineCount = 0
		cleanedLines = append(cleanedLines, line)
	}

	return strings.TrimSpace(strings.Join(cleanedLines, "\n"))
}

// SemanticChunkConfig 语义切分配置
// MaxChunkSize 默认 512
// MinChunkSize 默认 50
// OverlapSize 默认 50
// PreserveNewline 默认 true
// 说明：ChunkText 会在 cfg 中为 0 的字段填充默认值
// 以便兼容调用方只传部分配置。
type SemanticChunkConfig struct {
	MaxChunkSize    int
	MinChunkSize    int
	OverlapSize     int
	PreserveNewline bool
}

// DefaultSemanticChunkConfig 返回默认配置
func DefaultSemanticChunkConfig() SemanticChunkConfig {
	return SemanticChunkConfig{
		MaxChunkSize:    512,
		MinChunkSize:    50,
		OverlapSize:     50,
		PreserveNewline: true,
	}
}

// ChunkStrategy 切分策略
// ChunkStrategyFixed: 固定窗口
// ChunkStrategySemantic: 语义边界
// 默认使用语义切分
type ChunkStrategy int

const (
	ChunkStrategyFixed ChunkStrategy = iota
	ChunkStrategySemantic
)

// ChunkText 统一切分入口
// strategy: 切分策略，默认使用语义切分
func ChunkText(text string, strategy ChunkStrategy, cfg SemanticChunkConfig) []string {
	switch strategy {
	case ChunkStrategyFixed:
		return FixedWindowChunk(text, cfg)
	case ChunkStrategySemantic:
		fallthrough
	default:
		return SemanticChunk(text, cfg)
	}
}

// FixedWindowChunk 固定窗口切分（兼容原有逻辑）
func FixedWindowChunk(text string, cfg SemanticChunkConfig) []string {
	cleaned := normalizeChunkText(text)
	if cleaned == "" {
		return nil
	}

	cfg = normalizeSemanticChunkConfig(cfg)
	runes := []rune(cleaned)
	if len(runes) <= cfg.MaxChunkSize {
		return []string{cleaned}
	}

	chunks := make([]string, 0)
	step := cfg.MaxChunkSize - cfg.OverlapSize
	if step <= 0 {
		step = cfg.MaxChunkSize
	}

	for start := 0; start < len(runes); start += step {
		end := start + cfg.MaxChunkSize
		if end > len(runes) {
			end = len(runes)
		}

		chunk := strings.TrimSpace(string(runes[start:end]))
		if chunk != "" {
			chunks = append(chunks, chunk)
		}

		if end == len(runes) {
			break
		}
	}

	return chunks
}

// SemanticChunk 按语义边界切分文本
// 切分优先级：段落边界（双换行）> 句子边界（。！？.!?）> 单换行 > 固定窗口
// 支持中英文混合文本
// 返回切分后的 chunk 列表
func SemanticChunk(text string, cfg SemanticChunkConfig) []string {
	sectioned := SemanticChunkWithSections(text, cfg)
	if sectioned == nil {
		return nil
	}
	chunks := make([]string, 0, len(sectioned))
	for _, chunk := range sectioned {
		chunks = append(chunks, chunk.Text)
	}
	return chunks
}

// SectionedChunk 是带章节路径的分块；Headings 为分块起始处生效的 Markdown 标题，由外到内排列。
type SectionedChunk struct {
	Text     string
	Headings []string
}

// SemanticChunkWithSections 与 SemanticChunk 使用同一切分规则，并记录每个分块起始位置所属的标题路径。
// 分块正文不因标题而改变。分块以标题行开头时，路径取到这些标题为止；
// 跨多个章节的分块只记录起点所在章节，后续标题仍保留在正文中，向量化时本来就能看到。
func SemanticChunkWithSections(text string, cfg SemanticChunkConfig) []SectionedChunk {
	cleaned := normalizeChunkText(text)
	if cleaned == "" {
		return nil
	}

	cfg = normalizeSemanticChunkConfig(cfg)
	paragraphs := splitParagraphs(cleaned)
	chunks := make([]pendingChunk, 0, len(paragraphs))
	tracker := &headingTracker{}

	for _, paragraph := range paragraphs {
		paragraph = strings.TrimSpace(paragraph)
		if paragraph == "" {
			continue
		}

		// 即使整段不需要切分也要走一遍标题跟踪，后续段落才能继承正确的章节。
		segments := tracker.segments(paragraph)
		if runeCount(paragraph) <= cfg.MaxChunkSize {
			var headings []string
			headingOnly := len(segments) > 0
			for _, segment := range segments {
				headings = segment.headings
				if !segment.isHeading {
					headingOnly = false
					break
				}
			}
			chunks = append(chunks, pendingChunk{text: paragraph, headings: headings, headingOnly: headingOnly})
			continue
		}

		current := ""
		var currentHeadings []string
		// leadingHeadings 表示当前分块到目前为止只有标题行，章节路径还可以继续向内推进。
		leadingHeadings := false
		currentLineIndex := -1
		for _, segment := range segments {
			trimmed := strings.TrimSpace(segment.text)
			if trimmed == "" {
				continue
			}

			if current != "" {
				separator := " "
				if cfg.PreserveNewline && segment.lineIndex != currentLineIndex {
					separator = "\n"
				}
				candidate := current + separator + trimmed
				if runeCount(candidate) <= cfg.MaxChunkSize {
					current = candidate
					currentLineIndex = segment.lineIndex
					if leadingHeadings {
						currentHeadings, leadingHeadings = segment.headings, segment.isHeading
					}
					continue
				}
				chunks = append(chunks, pendingChunk{text: current, headings: currentHeadings, headingOnly: leadingHeadings})
			}

			current, currentHeadings, leadingHeadings, currentLineIndex = trimmed, segment.headings, segment.isHeading, segment.lineIndex
			if runeCount(current) > cfg.MaxChunkSize {
				forced := forceWindowSplit(current, cfg.MaxChunkSize)
				for _, piece := range forced[:len(forced)-1] {
					chunks = append(chunks, pendingChunk{text: piece, headings: currentHeadings, headingOnly: leadingHeadings})
				}
				current = forced[len(forced)-1]
			}
		}

		if current != "" {
			chunks = append(chunks, pendingChunk{text: current, headings: currentHeadings, headingOnly: leadingHeadings})
		}
	}

	merged := mergeShortChunks(chunks, cfg.MinChunkSize, cfg.MaxChunkSize, cfg.PreserveNewline)

	texts := make([]string, len(merged))
	for i, chunk := range merged {
		texts[i] = chunk.Text
	}
	// 重叠只改写正文前缀，数量与顺序不变，章节仍按原分块起点计算。
	texts = applyOverlap(texts, cfg.OverlapSize)

	result := make([]SectionedChunk, 0, len(merged))
	for i, chunk := range merged {
		trimmed := strings.TrimSpace(texts[i])
		if trimmed == "" {
			continue
		}
		result = append(result, SectionedChunk{Text: trimmed, Headings: chunk.Headings})
	}
	return result
}

type pendingChunk struct {
	text        string
	headings    []string
	headingOnly bool
}

// mergeShortChunks 把短于 minSize 的分块并入同章节的相邻分块；没有合适的相邻分块时原样保留，不丢弃内容。
func mergeShortChunks(chunks []pendingChunk, minSize, maxSize int, preserveNewline bool) []SectionedChunk {
	cleaned := make([]pendingChunk, 0, len(chunks))
	for _, chunk := range chunks {
		trimmed := strings.TrimSpace(chunk.text)
		if trimmed == "" {
			continue
		}
		cleaned = append(cleaned, pendingChunk{
			text:        trimmed,
			headings:    chunk.headings,
			headingOnly: chunk.headingOnly,
		})
	}
	if minSize <= 0 || len(cleaned) <= 1 {
		out := make([]SectionedChunk, len(cleaned))
		for i, chunk := range cleaned {
			out[i] = SectionedChunk{Text: chunk.text, Headings: chunk.headings}
		}
		return out
	}

	sep := " "
	if preserveNewline {
		sep = "\n\n"
	}
	sepLen := runeCount(sep)

	canMerge := func(a, b pendingChunk) bool {
		return maxSize <= 0 || runeCount(a.text)+sepLen+runeCount(b.text) <= maxSize
	}

	merged := make([]pendingChunk, 0, len(cleaned))
	for i := 0; i < len(cleaned); i++ {
		curr := cleaned[i]
		if runeCount(curr.text) >= minSize {
			merged = append(merged, curr)
			continue
		}

		// 只在同一章节内合并，避免相邻章节的正文挂到错误的标题路径下；纯标题分块归入它后面的正文。
		mergeNext := i+1 < len(cleaned) && canMerge(curr, cleaned[i+1]) &&
			(curr.headingOnly || slices.Equal(curr.headings, cleaned[i+1].headings))
		mergePrev := !mergeNext && !curr.headingOnly && len(merged) > 0 && canMerge(merged[len(merged)-1], curr) &&
			slices.Equal(merged[len(merged)-1].headings, curr.headings)

		if mergeNext {
			nextHeadings := curr.headings
			nextHeadingOnly := false
			if curr.headingOnly {
				nextHeadings = cleaned[i+1].headings
				nextHeadingOnly = cleaned[i+1].headingOnly
			}
			cleaned[i+1] = pendingChunk{
				text:        curr.text + sep + cleaned[i+1].text,
				headings:    nextHeadings,
				headingOnly: nextHeadingOnly,
			}
			continue
		}
		if mergePrev {
			last := &merged[len(merged)-1]
			last.text = last.text + sep + curr.text
			last.headingOnly = false
			continue
		}
		merged = append(merged, curr)
	}

	result := make([]SectionedChunk, len(merged))
	for i, chunk := range merged {
		result[i] = SectionedChunk{Text: chunk.text, Headings: chunk.headings}
	}
	return result
}

const maxHeadingRunes = 80

// 结尾的 # 只有在前面有空白时才算闭合标记，避免把 “C#” 这类标题截断。
var markdownHeadingPattern = regexp.MustCompile(`^(#{1,6})\s+(.*?)(?:\s+#+)?\s*$`)

type headedSegment struct {
	text      string
	headings  []string
	isHeading bool
	lineIndex int
}

// headingTracker 按行维护 Markdown 标题栈；围栏代码块内以 # 开头的行是注释，不算标题。
type headingTracker struct {
	fenceChar byte
	fenceLen  int
	stack     [6]string
}

// segments 把段落切成句子，并为每个句子附上所在行的标题路径；切句结果与 splitSentences 按换行切分一致。
func (t *headingTracker) segments(paragraph string) []headedSegment {
	var out []headedSegment
	for lineIndex, line := range strings.Split(paragraph, "\n") {
		isHeading := t.observe(line)
		headings := t.path()
		for _, sentence := range splitSentences(line, true) {
			out = append(out, headedSegment{text: sentence, headings: headings, isHeading: isHeading, lineIndex: lineIndex})
		}
	}
	return out
}

// observe 更新围栏状态和标题栈，并返回该行是否为标题行。
func (t *headingTracker) observe(line string) bool {
	line = strings.TrimSpace(line)
	if char, length, rest := parseFence(line); length > 0 {
		switch {
		case t.fenceLen == 0:
			// 反引号围栏的说明文字里不能再出现反引号，否则这一行是行内代码而不是围栏。
			if char != '`' || !strings.Contains(rest, "`") {
				t.fenceChar, t.fenceLen = char, length
				return false
			}
		case char == t.fenceChar && length >= t.fenceLen && strings.TrimSpace(rest) == "":
			// 只有同种字符、长度不短于开头且不带说明文字的行才能结束围栏。
			t.fenceLen = 0
			return false
		}
	}
	if t.fenceLen > 0 {
		return false
	}

	match := markdownHeadingPattern.FindStringSubmatch(line)
	if match == nil {
		return false
	}
	title := strings.TrimSpace(match[2])
	if title == "" {
		return false
	}
	if runes := []rune(title); len(runes) > maxHeadingRunes {
		title = string(runes[:maxHeadingRunes])
	}
	level := len(match[1])
	t.stack[level-1] = title
	for deeper := level; deeper < len(t.stack); deeper++ {
		t.stack[deeper] = ""
	}
	return true
}

// path 返回当前标题栈的快照；跳级标题（如 # 后直接 ###）中缺失的层级被省略。
func (t *headingTracker) path() []string {
	var path []string
	for _, title := range t.stack {
		if title != "" {
			path = append(path, title)
		}
	}
	return path
}

// parseFence 识别行首连续三个以上的 ` 或 ~，返回围栏字符、长度及其后的内容；不是围栏时长度为 0。
func parseFence(line string) (byte, int, string) {
	if line == "" || (line[0] != '`' && line[0] != '~') {
		return 0, 0, ""
	}
	length := 0
	for length < len(line) && line[length] == line[0] {
		length++
	}
	if length < 3 {
		return 0, 0, ""
	}
	return line[0], length, line[length:]
}

func normalizeSemanticChunkConfig(cfg SemanticChunkConfig) SemanticChunkConfig {
	defaults := DefaultSemanticChunkConfig()
	if cfg.MaxChunkSize <= 0 {
		cfg.MaxChunkSize = defaults.MaxChunkSize
	}
	if cfg.MinChunkSize <= 0 {
		cfg.MinChunkSize = defaults.MinChunkSize
	}
	if cfg.OverlapSize < 0 {
		cfg.OverlapSize = defaults.OverlapSize
	}
	if !cfg.PreserveNewline {
		cfg.PreserveNewline = defaults.PreserveNewline
	}
	return cfg
}

func normalizeChunkText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	cleanedLines := make([]string, 0, len(lines))
	lastBlank := true
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if !lastBlank {
				cleanedLines = append(cleanedLines, "")
				lastBlank = true
			}
			continue
		}
		cleanedLines = append(cleanedLines, line)
		lastBlank = false
	}
	return strings.TrimSpace(strings.Join(cleanedLines, "\n"))
}

func splitParagraphs(text string) []string {
	re := regexp.MustCompile("\\n{2,}")
	parts := re.Split(text, -1)
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		result = append(result, trimmed)
	}
	if len(result) == 0 {
		return []string{text}
	}
	return result
}

func splitSentences(text string, preserveNewline bool) []string {
	runes := []rune(text)
	var out []string
	start := 0
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if preserveNewline && r == '\n' {
			segment := strings.TrimSpace(string(runes[start : i+1]))
			if segment != "" {
				out = append(out, segment)
			}
			start = i + 1
			continue
		}

		isCJK := isCJKSentencePunctuation(r)
		if !isCJK && !isASCIISentencePunctuation(r) {
			continue
		}

		end := i
		if isCJK {
			for end+1 < len(runes) && isCJKSentencePunctuation(runes[end+1]) {
				end++
			}
		}
		for end+1 < len(runes) && isClosingQuoteOrBracket(runes[end+1]) {
			end++
		}

		if !isCJK {
			next := rune(0)
			if end+1 < len(runes) {
				next = runes[end+1]
			}
			if next != 0 && !isSentenceBoundaryAfter(next) {
				continue
			}
		}

		segment := strings.TrimSpace(string(runes[start : end+1]))
		if segment != "" {
			out = append(out, segment)
		}
		i = end
		start = end + 1
	}

	tail := strings.TrimSpace(string(runes[start:]))
	if tail != "" {
		out = append(out, tail)
	}
	return out
}

func isCJKSentencePunctuation(r rune) bool {
	switch r {
	case '。', '！', '？':
		return true
	default:
		return false
	}
}

func isASCIISentencePunctuation(r rune) bool {
	switch r {
	case '.', '!', '?':
		return true
	default:
		return false
	}
}

func isClosingQuoteOrBracket(r rune) bool {
	switch r {
	case '”', '’', '」', '』', '》', '〉', '】', '）', '〕', '〗', '"', '\'', ')', ']', '}':
		return true
	default:
		return false
	}
}

func isSentenceBoundaryAfter(next rune) bool {
	if next == '\n' || next == '\t' || next == '\r' || next == ' ' {
		return true
	}
	return unicode.IsSpace(next)
}

func forceWindowSplit(text string, maxSize int) []string {
	runes := []rune(text)
	if maxSize <= 0 || len(runes) <= maxSize {
		return []string{text}
	}
	parts := make([]string, 0)
	for start := 0; start < len(runes); start += maxSize {
		end := start + maxSize
		if end > len(runes) {
			end = len(runes)
		}
		parts = append(parts, strings.TrimSpace(string(runes[start:end])))
		if end == len(runes) {
			break
		}
	}
	return parts
}

func applyOverlap(chunks []string, overlap int) []string {
	if len(chunks) == 0 || overlap <= 0 {
		return chunks
	}
	result := make([]string, len(chunks))
	copy(result, chunks)
	for i := 0; i < len(result)-1; i++ {
		current := []rune(result[i])
		if len(current) == 0 {
			continue
		}
		start := len(current) - overlap
		if start < 0 {
			start = 0
		}
		prefix := strings.TrimSpace(string(current[start:]))
		if prefix == "" {
			continue
		}
		next := strings.TrimSpace(result[i+1])
		if next == "" {
			continue
		}
		result[i+1] = prefix + " " + next
	}
	return result
}

func runeCount(text string) int {
	return len([]rune(text))
}
