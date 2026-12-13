// Package storage: BlobStore local (RFC v3.1, Bloco B14).
package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrInvalidPath = errors.New("caminho inválido")
	// ErrTooLarge sinaliza corpo acima do limite. É tipado para que o handler
	// responda 413 sem depender do texto da mensagem.
	ErrTooLarge = errors.New("upload excede o limite")
)

type Store struct {
	Root string
}

func New(root string) *Store { return &Store{Root: root} }

// resolve impede path traversal e garante que o destino fica sob Root.
func (s *Store) resolve(bucket, name string) (string, error) {
	if bucket == "" || strings.ContainsAny(bucket, `/\`) || bucket == "." || bucket == ".." {
		return "", ErrInvalidPath
	}
	clean := filepath.Clean("/" + name)
	if clean == "/" {
		return "", ErrInvalidPath
	}
	full := filepath.Join(s.Root, bucket, clean)
	rootAbs, err := filepath.Abs(filepath.Join(s.Root, bucket))
	if err != nil {
		return "", err
	}
	fullAbs, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(fullAbs, rootAbs+string(os.PathSeparator)) {
		return "", ErrInvalidPath
	}
	return fullAbs, nil
}

func (s *Store) Remove(bucket, name string) error {
	full, err := s.resolve(bucket, name)
	if err != nil {
		return err
	}
	return os.Remove(full)
}

func (s *Store) Open(bucket, name string) (*os.File, error) {
	full, err := s.resolve(bucket, name)
	if err != nil {
		return nil, err
	}
	return os.Open(full)
}

// Staged é um corpo já gravado no volume do storage, ainda fora do caminho
// final. Permite ler o upload inteiro sem prender conexão de banco e instalar o
// blob só depois das checagens de dono.
type Staged struct {
	// Path é o arquivo temporário no volume do storage (mesmo filesystem do
	// destino, para que o rename seja atômico).
	Path   string
	Size   int64
	SHA256 string
}

// Stage copia r para um arquivo temporário no volume do storage, aplicando o
// limite max. Devolve ErrTooLarge (tipado) quando o corpo excede o limite.
func (s *Store) Stage(r io.Reader, max int64) (*Staged, error) {
	if err := os.MkdirAll(s.Root, 0o750); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(s.Root, ".upload-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	keep := false
	defer func() {
		_ = tmp.Close()
		if !keep {
			_ = os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	limited := io.LimitReader(r, max+1)
	size, err := io.Copy(io.MultiWriter(tmp, h), limited)
	if err != nil {
		return nil, err
	}
	if size > max {
		return nil, ErrTooLarge
	}
	if err := tmp.Sync(); err != nil {
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := os.Chmod(tmpName, 0o640); err != nil {
		return nil, err
	}
	keep = true
	return &Staged{Path: tmpName, Size: size, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// Head devolve os primeiros n bytes do arquivo preparado (sniff de MIME).
func (st *Staged) Head(n int) ([]byte, error) {
	if st == nil || st.Path == "" || n <= 0 {
		return nil, nil
	}
	f, err := os.Open(st.Path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, n)
	read, err := io.ReadFull(f, buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, err
	}
	return buf[:read], nil
}

// Discard apaga o arquivo preparado caso ele ainda não tenha sido instalado.
// É idempotente: depois de Install (ou de um Discard anterior) vira no-op.
func (st *Staged) Discard() {
	if st == nil || st.Path == "" {
		return
	}
	_ = os.Remove(st.Path)
	st.Path = ""
}

// Install renomeia o arquivo preparado para o caminho final preservando a
// versão anterior: se já existe blob, ele vai para um irmão "<full>.bak" antes
// do rename. Devolve:
//
//   - commit: apaga o .bak (versão anterior descartada);
//   - rollback: remove o blob novo e devolve o .bak ao lugar (ou deixa o
//     caminho vazio quando não havia versão anterior).
//
// Instalar e só depois gravar os metadados evita que uma falha de banco apague
// o blob recém-gravado e perca a versão antiga junto.
func (s *Store) Install(bucket, name string, st *Staged) (commit func(), rollback func(), err error) {
	if st == nil || st.Path == "" {
		return nil, nil, ErrInvalidPath
	}
	full, err := s.resolve(bucket, name)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		return nil, nil, err
	}

	bak := full + ".bak"
	hadPrev := false
	if _, statErr := os.Stat(full); statErr == nil {
		if err := os.Rename(full, bak); err != nil {
			return nil, nil, err
		}
		hadPrev = true
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, nil, statErr
	}

	if err := os.Rename(st.Path, full); err != nil {
		if hadPrev {
			_ = os.Rename(bak, full)
		}
		return nil, nil, err
	}
	st.Path = ""

	commit = func() {
		if hadPrev {
			_ = os.Remove(bak)
		}
	}
	rollback = func() {
		_ = os.Remove(full)
		if hadPrev {
			_ = os.Rename(bak, full)
		}
	}
	return commit, rollback, nil
}

// Save grava de forma atômica (tmp no mesmo volume → rename) e devolve sha256.
// É o atalho de Stage+Install+commit para quem não precisa de rollback.
func (s *Store) Save(bucket, name string, r io.Reader, max int64) (size int64, sha string, err error) {
	st, err := s.Stage(r, max)
	if err != nil {
		return 0, "", err
	}
	defer st.Discard()
	commit, _, err := s.Install(bucket, name, st)
	if err != nil {
		return 0, "", err
	}
	commit()
	return st.Size, st.SHA256, nil
}
