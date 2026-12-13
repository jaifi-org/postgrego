package httpx

import (
	"net/http/httptest"
	"testing"
)

func TestStatusWriterUnwrap(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec}
	if got := sw.Unwrap(); got != rec {
		t.Fatalf("Unwrap = %T, quer o writer original", got)
	}
}
