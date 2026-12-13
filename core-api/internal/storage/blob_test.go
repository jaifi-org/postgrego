package storage

import (
	"bytes"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	return New(t.TempDir())
}

func mustRead(t *testing.T, s *Store, bucket, name string) string {
	t.Helper()
	f, err := s.Open(bucket, name)
	if err != nil {
		t.Fatalf("open %s/%s: %v", bucket, name, err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read %s/%s: %v", bucket, name, err)
	}
	return string(b)
}

func TestStageTooLargeIsTyped(t *testing.T) {
	s := newTestStore(t)
	_, err := s.Stage(strings.NewReader("0123456789"), 8)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("esperava ErrTooLarge, veio %v", err)
	}
	// O arquivo temporário não pode sobrar depois do erro.
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".upload-") {
			t.Fatalf("temporário vazou: %s", e.Name())
		}
	}
}

func TestStageAtLimitIsAccepted(t *testing.T) {
	s := newTestStore(t)
	body := "01234567"
	st, err := s.Stage(strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("stage no limite: %v", err)
	}
	defer st.Discard()
	if st.Size != int64(len(body)) {
		t.Fatalf("size = %d, quer %d", st.Size, len(body))
	}
	if len(st.SHA256) != 64 {
		t.Fatalf("sha inválido: %q", st.SHA256)
	}
	if _, err := hex.DecodeString(st.SHA256); err != nil {
		t.Fatalf("sha não é hex: %q", st.SHA256)
	}
}

func TestStageSHAIsStable(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Stage(strings.NewReader(""), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Discard()
	// sha256 da string vazia.
	const want = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	if st.SHA256 != want {
		t.Fatalf("sha = %q, quer %q", st.SHA256, want)
	}
}

func TestStageHead(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Stage(strings.NewReader("%PDF-1.7 conteudo"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Discard()
	head, err := st.Head(5)
	if err != nil {
		t.Fatal(err)
	}
	if string(head) != "%PDF-" {
		t.Fatalf("head = %q", head)
	}
	// Corpo menor que n não pode falhar.
	short, err := s.Stage(strings.NewReader("ab"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer short.Discard()
	head, err = short.Head(512)
	if err != nil {
		t.Fatalf("head curto: %v", err)
	}
	if string(head) != "ab" {
		t.Fatalf("head curto = %q", head)
	}
}

func TestInstallCommitReplacesBlob(t *testing.T) {
	s := newTestStore(t)
	if _, _, err := s.Save("docs", "a.txt", strings.NewReader("versao-1"), 1<<20); err != nil {
		t.Fatal(err)
	}

	st, err := s.Stage(strings.NewReader("versao-2"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	commit, rollback, err := s.Install("docs", "a.txt", st)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, s, "docs", "a.txt"); got != "versao-2" {
		t.Fatalf("blob = %q, quer versao-2", got)
	}
	// Enquanto não houver commit, a versão anterior precisa continuar no .bak.
	bak := filepath.Join(s.Root, "docs", "a.txt.bak")
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("esperava .bak antes do commit: %v", err)
	}
	commit()
	if _, err := os.Stat(bak); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("commit deveria remover o .bak, stat = %v", err)
	}
	if got := mustRead(t, s, "docs", "a.txt"); got != "versao-2" {
		t.Fatalf("blob após commit = %q", got)
	}
	_ = rollback
}

func TestInstallRollbackRestoresPreviousBlob(t *testing.T) {
	s := newTestStore(t)
	if _, _, err := s.Save("docs", "a.txt", strings.NewReader("versao-1"), 1<<20); err != nil {
		t.Fatal(err)
	}

	st, err := s.Stage(strings.NewReader("versao-2"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	commit, rollback, err := s.Install("docs", "a.txt", st)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, s, "docs", "a.txt"); got != "versao-2" {
		t.Fatalf("blob recém-instalado = %q", got)
	}
	rollback()

	if got := mustRead(t, s, "docs", "a.txt"); got != "versao-1" {
		t.Fatalf("rollback deveria restaurar versao-1, veio %q", got)
	}
	bak := filepath.Join(s.Root, "docs", "a.txt.bak")
	if _, err := os.Stat(bak); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback deveria consumir o .bak, stat = %v", err)
	}
	commit() // commit depois do rollback não pode apagar a versão restaurada
	if got := mustRead(t, s, "docs", "a.txt"); got != "versao-1" {
		t.Fatalf("commit pós-rollback mexeu no blob: %q", got)
	}
}

func TestInstallRollbackWithoutPreviousRemovesBlob(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Stage(strings.NewReader("novo"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	_, rollback, err := s.Install("docs", "novo.txt", st)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRead(t, s, "docs", "novo.txt"); got != "novo" {
		t.Fatalf("blob = %q", got)
	}
	rollback()
	if _, err := s.Open("docs", "novo.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback deveria remover o blob novo, err = %v", err)
	}
}

func TestInstallConsumesStagedFile(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Stage(strings.NewReader("x"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	tmp := st.Path
	if _, _, err := s.Install("docs", "x.txt", st); err != nil {
		t.Fatal(err)
	}
	if st.Path != "" {
		t.Fatalf("Path deveria ser consumido, veio %q", st.Path)
	}
	if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporário deveria ter sido movido, stat = %v", err)
	}
	st.Discard() // no-op
}

func TestInstallRejectsInvalidPath(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Stage(strings.NewReader("x"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Discard()
	if _, _, err := s.Install("..", "escape.txt", st); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("esperava ErrInvalidPath para bucket \"..\", veio %v", err)
	}
	if _, _, err := s.Install("docs", "", st); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("esperava ErrInvalidPath para nome vazio, veio %v", err)
	}
	if _, err := os.Stat(filepath.Dir(s.Root) + "/escape.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path traversal escapou do root: %v", err)
	}
}

// Nomes com ".." são normalizados para dentro do bucket (nunca escapam do
// root): a defesa do store é contenção, a rejeição explícita fica no handler.
func TestInstallContainsTraversalInsideBucket(t *testing.T) {
	s := newTestStore(t)
	st, err := s.Stage(strings.NewReader("x"), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Install("docs", "../escape.txt", st); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "docs", "escape.txt")); err != nil {
		t.Fatalf("esperava blob contido em docs/: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Root, "escape.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("blob vazou para o root do store: %v", err)
	}
}

func TestSaveRoundTripAndRemove(t *testing.T) {
	s := newTestStore(t)
	size, sha, err := s.Save("docs", "dir/rel.txt", bytes.NewReader([]byte("conteudo")), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if size != int64(len("conteudo")) || len(sha) != 64 {
		t.Fatalf("size=%d sha=%q", size, sha)
	}
	if got := mustRead(t, s, "docs", "dir/rel.txt"); got != "conteudo" {
		t.Fatalf("blob = %q", got)
	}
	if err := s.Remove("docs", "dir/rel.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open("docs", "dir/rel.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("esperava remoção, err = %v", err)
	}
}

func TestSaveTooLargeLeavesNoFile(t *testing.T) {
	s := newTestStore(t)
	if _, _, err := s.Save("docs", "grande.bin", strings.NewReader("0123456789"), 4); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("esperava ErrTooLarge, veio %v", err)
	}
	if _, err := s.Open("docs", "grande.bin"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("arquivo não deveria existir, err = %v", err)
	}
}
