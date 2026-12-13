package api

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadManifest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	body := `{
	  "name": "demo",
	  "schema": "app",
	  "tables": {
	    "items": {
	      "pk": "id",
	      "open_read": true,
	      "open_write": true,
	      "filterable": ["id", "name"],
	      "orderable": ["created_at"],
	      "read_roles": ["owner", "admin"],
	      "write_roles": ["owner"]
	    }
	  },
	  "buckets": {"docs": {}, "brand": {"public": true}}
	}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadManifest(path)
	if err != nil {
		t.Fatal(err)
	}
	if reg.Schema != "app" || len(reg.Tables) != 1 || len(reg.Buckets) != 2 {
		t.Fatalf("registry inesperado: %+v", reg)
	}
	def := reg.Tables["items"]
	if def.Schema != "app" || def.PK != "id" || !def.OpenRead || !def.OpenWrite {
		t.Fatalf("tabela inesperada: %+v", def)
	}
	if !def.CanReadRole(RoleOwner) || !def.CanReadRole(RoleAdmin) || def.CanReadRole(RoleMember) {
		t.Fatalf("read_roles inesperado: %+v", def.ReadRoles)
	}
	if !def.CanWriteRole(RoleOwner) || def.CanWriteRole(RoleAdmin) {
		t.Fatalf("write_roles inesperado: %+v", def.WriteRoles)
	}
	if !reg.Buckets["brand"].Public || reg.Buckets["docs"].Public {
		t.Fatal("buckets públicos incorretos")
	}
}

func TestManifestRoles(t *testing.T) {
	open := TableDef{PK: "id", OpenRead: true}
	if !open.CanReadRole(RoleMember) || !open.CanWriteRole(RoleMember) {
		t.Fatal("listas vazias deveriam liberar qualquer papel do tenant")
	}

	m := &Manifest{Name: "x", Tables: map[string]TableDef{
		"items": {
			PK: "id", OpenRead: true,
			ReadRoles:  cols("owner,admin"),
			WriteRoles: cols("owner"),
		},
	}}
	reg, err := NewRegistry(m)
	if err != nil {
		t.Fatal(err)
	}
	def := reg.Tables["items"]
	if !def.CanReadRole(RoleOwner) || !def.CanReadRole(RoleAdmin) || def.CanReadRole(RoleMember) {
		t.Fatal("read_roles não respeitado")
	}
	if !def.CanWriteRole(RoleOwner) || def.CanWriteRole(RoleAdmin) || def.CanReadRole("service") {
		t.Fatal("write_roles não respeitado")
	}

	for _, role := range []string{"root", "Owner", ""} {
		bad := &Manifest{Name: "x", Tables: map[string]TableDef{
			"items": {PK: "id", OpenRead: true, ReadRoles: []string{role}},
		}}
		if _, err := NewRegistry(bad); err == nil {
			t.Fatalf("papel inválido %q aceito", role)
		}
	}
}

func TestWarnSensitiveColumns(t *testing.T) {
	reg, err := NewRegistry(&Manifest{Name: "x", Tables: map[string]TableDef{
		"creds": {
			PK: "id", OpenRead: true, OpenWrite: true,
			Filterable: cols("id,api_token,session,status"),
		},
		"clean":   {PK: "id", OpenRead: true, Filterable: cols("id,name")},
		"catalog": {PK: "id", OpenRead: true, Filterable: cols("id,name")},
		"closed":  {PK: "id", Readable: cols("id,password_hash")},
	}})
	if err != nil {
		t.Fatal(err)
	}
	// Catálogo simulado: só "catalog" tem coluna sensível fora do manifesto.
	reg.Columns = map[string]map[string]string{
		"catalog": {"id": "uuid", "name": "text", "api_key": "text"},
		"clean":   {"id": "uuid", "name": "text"},
	}
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	WarnSensitiveColumns(reg, log)
	out := buf.String()
	if !strings.Contains(out, "creds") || !strings.Contains(out, "api_token") || !strings.Contains(out, "session") {
		t.Fatalf("aviso ausente para tabela aberta com coluna sensível: %s", out)
	}
	if !strings.Contains(out, "catalog") || !strings.Contains(out, "api_key") {
		t.Fatalf("aviso não olhou o catálogo: %s", out)
	}
	if strings.Contains(out, "clean") || strings.Contains(out, "closed") {
		t.Fatalf("avisou tabela sem coluna sensível ou fechada: %s", out)
	}
	WarnSensitiveColumns(nil, log) // não pode entrar em pânico
}

func TestManifestRejectsInvalid(t *testing.T) {
	cases := []Manifest{
		{Name: "x", Tables: map[string]TableDef{"items": {PK: ""}}},
		{Name: "x", Schema: "9bad", Tables: map[string]TableDef{}},
		{Name: "x", Tables: map[string]TableDef{"bad-name!": {PK: "id", OpenRead: true}}},
		{Name: "x", Tables: map[string]TableDef{"items": {PK: "id"}}},
		{Name: "x", Tables: map[string]TableDef{"items": {PK: "id", OpenRead: true, Filterable: []string{"bad col"}}}},
	}
	for i, c := range cases {
		if _, err := NewRegistry(&c); err == nil {
			t.Fatalf("caso %d deveria falhar", i)
		}
	}
}

func TestLoadManifestEmptyPath(t *testing.T) {
	reg, err := LoadManifest("")
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Tables) != 0 || reg.Schema != "public" {
		t.Fatalf("registry vazio inesperado: %+v", reg)
	}
}
