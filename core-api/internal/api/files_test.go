package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/postgrego/postgrego/core-api/internal/storage"
)

// newUploadTestServer monta o mínimo para exercitar o caminho de upload que
// roda antes do banco (semáforo, corpo em disco, limite de tamanho).
func newUploadTestServer(t *testing.T, maxUpload int64) *Server {
	t.Helper()
	return &Server{
		Store:     storage.New(t.TempDir()),
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		Buckets:   map[string]BucketDef{"docs": {}, "public": {Public: true}},
		MaxUpload: maxUpload,
	}
}

func uploadRequest(body string) *http.Request {
	r := httptest.NewRequest(http.MethodPut, "/api/files/docs/nota.txt", strings.NewReader(body))
	r.SetPathValue("bucket", "docs")
	r.SetPathValue("path", "nota.txt")
	// Chamadas de serviço identificam o tenant pelo header (nunca por query).
	r.Header.Set("X-Tenant-ID", "11111111-1111-1111-1111-111111111111")
	return r
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) (status int, code string) {
	t.Helper()
	var body struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("corpo não é JSON (%q): %v", rec.Body.String(), err)
	}
	return rec.Code, body.Code
}

// fillUploadSlots ocupa todos os slots e devolve o release.
func fillUploadSlots(t *testing.T) func() {
	t.Helper()
	for i := 0; i < uploadSlotsN; i++ {
		select {
		case uploadSlots <- struct{}{}:
		default:
			t.Fatalf("slot %d já estava ocupado antes do teste", i)
		}
	}
	return func() {
		for i := 0; i < uploadSlotsN; i++ {
			<-uploadSlots
		}
	}
}

func TestAcquireUploadSlotTimesOut(t *testing.T) {
	releaseAll := fillUploadSlots(t)
	prev := uploadSlotWait
	uploadSlotWait = 20 * time.Millisecond
	t.Cleanup(func() { uploadSlotWait = prev })

	start := time.Now()
	if _, err := acquireUploadSlot(context.Background()); err == nil {
		t.Fatal("esperava erro com os slots cheios")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("espera longa demais: %v", elapsed)
	}

	releaseAll()
	release, err := acquireUploadSlot(context.Background())
	if err != nil {
		t.Fatalf("slot deveria estar livre após release: %v", err)
	}
	release()

	select {
	case <-uploadSlots:
		t.Fatal("release não devolveu o slot")
	default:
	}
}

func TestUploadReturns503WhenBusy(t *testing.T) {
	s := newUploadTestServer(t, 1<<20)
	releaseAll := fillUploadSlots(t)
	defer releaseAll()
	prev := uploadSlotWait
	uploadSlotWait = 10 * time.Millisecond
	t.Cleanup(func() { uploadSlotWait = prev })

	rec := httptest.NewRecorder()
	s.uploadFile(rec, uploadRequest("conteudo"))

	status, code := errorCode(t, rec)
	if status != http.StatusServiceUnavailable || code != "upload_busy" {
		t.Fatalf("status=%d code=%q, quer 503/upload_busy", status, code)
	}
}

func TestUploadTooLargeUsesTypedError(t *testing.T) {
	s := newUploadTestServer(t, 8)
	rec := httptest.NewRecorder()
	s.uploadFile(rec, uploadRequest("0123456789"))

	status, code := errorCode(t, rec)
	if status != http.StatusRequestEntityTooLarge || code != "too_large" {
		t.Fatalf("status=%d code=%q, quer 413/too_large", status, code)
	}
	// Nada pode sobrar no volume depois do 413.
	entries, err := os.ReadDir(s.Store.Root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".upload-") {
			t.Fatalf("temporário vazou após 413: %s", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(s.Store.Root, "docs", "nota.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("blob não deveria existir após 413: %v", err)
	}
}

func TestUploadRejectsUnknownBucket(t *testing.T) {
	s := newUploadTestServer(t, 1<<20)
	r := uploadRequest("x")
	r.SetPathValue("bucket", "privado")
	rec := httptest.NewRecorder()
	s.uploadFile(rec, r)
	if status, code := errorCode(t, rec); status != http.StatusNotFound || code != "unknown_bucket" {
		t.Fatalf("status=%d code=%q, quer 404/unknown_bucket", status, code)
	}
}
