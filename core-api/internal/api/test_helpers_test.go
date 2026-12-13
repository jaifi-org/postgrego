package api

// testRegistry é o contrato mínimo usado pelos testes unitários. Não contém
// nomes de produto: apenas tabelas/colunas genéricas do fixture.
func testRegistry() *Registry {
	m := &Manifest{
		Name:   "test",
		Schema: "public",
		Tables: map[string]TableDef{
			"items": {
				PK:         "id",
				HasUser:    true,
				Readable:   cols("id,tenant_id,user_id,name,email,status,notes,created_at,updated_at"),
				Writable:   cols("name,email,status,notes"),
				Filterable: cols("id,name,email,status,created_at,updated_at,user_id"),
				Orderable:  cols("name,created_at,updated_at"),
			},
			"orders": {
				PK:         "id",
				HasUser:    true,
				Readable:   cols("id,tenant_id,user_id,item_id,name,created_at"),
				Writable:   cols("name"),
				Filterable: cols("id,name,item_id,created_at"),
				Orderable:  cols("created_at"),
			},
		},
		Buckets: map[string]BucketDef{"docs": {}, "public": {Public: true}},
	}
	r, err := NewRegistry(m)
	if err != nil {
		panic(err)
	}
	return r
}
