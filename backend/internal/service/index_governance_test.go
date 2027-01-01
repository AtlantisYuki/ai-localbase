package service

import (
	"errors"
	"fmt"
	"testing"

	"ai-localbase/internal/model"
	"ai-localbase/internal/util"
)

func TestFindDuplicateDocumentUsesChecksum(t *testing.T) {
	service := NewAppService(nil, NewAppStateStore(""), nil, model.ServerConfig{
		UploadDir:  t.TempDir(),
		StagingDir: t.TempDir(),
	})
	kb, err := service.CreateKnowledgeBase(model.KnowledgeBaseInput{Name: "dup-kb"})
	if err != nil {
		t.Fatalf("create knowledge base: %v", err)
	}
	checksum := hashDocumentContent("same-body")
	added := service.AddDocument(kb.ID, model.Document{
		ID:              "doc-1",
		KnowledgeBaseID: kb.ID,
		Name:            "one.md",
		ContentChecksum: checksum,
	})
	if added.ID != "doc-1" {
		t.Fatalf("unexpected added document: %#v", added)
	}

	existing, ok := service.findDuplicateDocument(kb.ID, checksum, "doc-2")
	if !ok || existing.ID != "doc-1" {
		t.Fatalf("expected duplicate of doc-1, got ok=%v %#v", ok, existing)
	}
	if _, self := service.findDuplicateDocument(kb.ID, checksum, "doc-1"); self {
		t.Fatal("reindex of the same document should not count as duplicate")
	}
	if classifyIndexErrorCode(&DuplicateDocumentError{Existing: existing}) != indexErrorDuplicate {
		t.Fatal("expected duplicate error code")
	}
}

func TestClassifyIndexErrorCodeExtractionFailures(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{
			name: "document limit exceeded direct",
			err:  util.ErrDocumentExtractLimitExceeded,
			want: indexErrorSourceUnreadable,
		},
		{
			name: "document limit exceeded wrapped",
			err:  fmt.Errorf("extract uploaded document text: %w (>100 rows)", util.ErrDocumentExtractLimitExceeded),
			want: indexErrorSourceUnreadable,
		},
		{
			name: "pdf limit exceeded wrapped",
			err:  fmt.Errorf("extract uploaded document text: %w", util.ErrPDFExtractLimitExceeded),
			want: indexErrorSourceUnreadable,
		},
		{
			name: "pdf timeout wrapped",
			err:  fmt.Errorf("extract uploaded document text: %w (1m0s)", util.ErrPDFExtractTimeout),
			want: indexErrorSourceUnreadable,
		},
		{
			name: "pdf panic wrapped",
			err:  fmt.Errorf("extract uploaded document text: %w: index out of range", util.ErrPDFExtractPanic),
			want: indexErrorSourceUnreadable,
		},
		{
			name: "unwrapped error string fallback",
			err:  errors.New("extract uploaded document text: pdf extraction panicked: runtime error"),
			want: indexErrorSourceUnreadable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyIndexErrorCode(tc.err); got != tc.want {
				t.Fatalf("classifyIndexErrorCode(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}
