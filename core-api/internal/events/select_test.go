package events

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
)

func testHub() *Hub {
	return NewHub(nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func TestSelectSQLProjectsReadableColumns(t *testing.T) {
	info := TableInfo{
		TenantScoped: true,
		PK:           "id",
		Readable:     []string{"id", "name", "created_at"},
	}
	sql, ok := selectSQL(info, "app", "items")
	if !ok {
		t.Fatal("selectSQL recusou tabela tenant-scoped com colunas legíveis")
	}
	want := `select jsonb_build_object('id', t."id", 'name', t."name", 'created_at', t."created_at")::text` +
		` from "app"."items" t where "id" = $1 and "tenant_id" = $2`
	if sql != want {
		t.Fatalf("sql inesperado:\n got: %s\nwant: %s", sql, want)
	}
}

func TestSelectSQLOpenReadUsesWholeRow(t *testing.T) {
	info := TableInfo{TenantScoped: true, PK: "id", OpenRead: true}
	sql, ok := selectSQL(info, "app", "items")
	if !ok {
		t.Fatal("selectSQL recusou tabela open_read")
	}
	want := `select to_jsonb(t)::text from "app"."items" t where "id" = $1 and "tenant_id" = $2`
	if sql != want {
		t.Fatalf("sql inesperado:\n got: %s\nwant: %s", sql, want)
	}
}

func TestSelectSQLRejectsUnsafeTables(t *testing.T) {
	cases := []struct {
		name string
		info TableInfo
	}{
		{"global table", TableInfo{TenantScoped: false, PK: "id", Readable: []string{"id"}}},
		{"composite pk", TableInfo{TenantScoped: true, PK: "id", NoSingle: true, Readable: []string{"id"}}},
		{"empty pk", TableInfo{TenantScoped: true, Readable: []string{"id"}}},
		{"empty readable", TableInfo{TenantScoped: true, PK: "id"}},
		{"invalid column", TableInfo{TenantScoped: true, PK: "id", Readable: []string{"id", `name" , t."password_hash`}}},
		{"invalid pk", TableInfo{TenantScoped: true, PK: `id; drop table x`, Readable: []string{"id"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if sql, ok := selectSQL(tc.info, "app", "items"); ok {
				t.Fatalf("selectSQL aceitou tabela insegura: %s", sql)
			}
		})
	}
}

func TestSelectSQLRejectsInvalidIdentifiers(t *testing.T) {
	info := TableInfo{TenantScoped: true, PK: "id", Readable: []string{"id"}}
	for _, pair := range [][2]string{{"app", "items; drop table app.items"}, {`app"`, "items"}} {
		if sql, ok := selectSQL(info, pair[0], pair[1]); ok {
			t.Fatalf("selectSQL aceitou identificador inválido: %s", sql)
		}
	}
}

func TestHandleDropsEventsWithoutManifestEntry(t *testing.T) {
	payload := []byte(`{"schema":"app","table":"secrets","op":"INSERT","id":"1","tenant_id":"t1"}`)
	cases := []struct {
		name     string
		resolver func(schema, table string) (TableInfo, bool)
	}{
		{"nil resolver", nil},
		{"unlisted table", func(schema, table string) (TableInfo, bool) {
			return TableInfo{}, false
		}},
		{"global table", func(schema, table string) (TableInfo, bool) {
			return TableInfo{TenantScoped: false, PK: "id", Readable: []string{"id"}}, true
		}},
		{"composite pk", func(schema, table string) (TableInfo, bool) {
			return TableInfo{TenantScoped: true, PK: "id", NoSingle: true, Readable: []string{"id"}}, true
		}},
		{"empty readable", func(schema, table string) (TableInfo, bool) {
			return TableInfo{TenantScoped: true, PK: "id"}, true
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := testHub()
			h.Resolver = tc.resolver
			ch, cancel := h.Subscribe("t1")
			defer cancel()
			// Pool nulo: qualquer tentativa de buscar a linha entraria em pânico.
			h.handle(context.Background(), payload)
			select {
			case body := <-ch:
				t.Fatalf("evento inesperado: %s", body)
			default:
			}
		})
	}
}

func TestHandleDropsEventWithoutTenant(t *testing.T) {
	h := testHub()
	h.Resolver = func(schema, table string) (TableInfo, bool) {
		return TableInfo{TenantScoped: true, PK: "id", OpenRead: true}, true
	}
	ch, cancel := h.Subscribe("t1")
	defer cancel()
	h.handle(context.Background(), []byte(`{"schema":"app","table":"items","op":"INSERT","id":"1"}`))
	select {
	case body := <-ch:
		t.Fatalf("evento inesperado: %s", body)
	default:
	}
}

func TestHandleDeleteOnlySendsID(t *testing.T) {
	h := testHub()
	h.Resolver = func(schema, table string) (TableInfo, bool) {
		return TableInfo{TenantScoped: true, PK: "id", Readable: []string{"id"}}, true
	}
	ch, cancel := h.Subscribe("t1")
	defer cancel()
	// DELETE não busca a linha: pool nulo não deve ser tocado.
	h.handle(context.Background(), []byte(`{"schema":"app","table":"items","op":"DELETE","id":"abc","tenant_id":"t1"}`))
	var body []byte
	select {
	case body = <-ch:
	default:
		t.Fatal("DELETE não propagado")
	}
	var w Wire
	if err := json.Unmarshal(body, &w); err != nil {
		t.Fatalf("wire inválido: %v", err)
	}
	if w.Schema != "app" || w.Table != "items" || w.EventType != "DELETE" {
		t.Fatalf("wire inesperado: %+v", w)
	}
	if string(w.Old) != `{"id":"abc"}` {
		t.Fatalf("old inesperado: %s", w.Old)
	}
	if len(w.New) != 0 && string(w.New) != "null" {
		t.Fatalf("DELETE não deve trazer new: %s", w.New)
	}
}
