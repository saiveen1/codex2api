package database

import (
	"strings"
	"testing"
)

func TestPromptArchivePreviewDoesNotRejectEscapedNUL(t *testing.T) {
	body := []byte(`{"input":"before\u0000after"}`)
	preview := promptRequestTaskMetadata(body).Preview
	if preview != "before�after" || !strings.Contains(string(body), `\u0000`) {
		t.Fatalf("index not safe for SQL TEXT: %q", preview)
	}
}
