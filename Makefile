# Postgrego — atalhos de operação. Todos delegam para scripts/ (sem lógica aqui).
#
#   make bootstrap   # clone limpo -> segredos, volumes, migrations, API, admin
#   make up          # sobe Postgres + core-api
#   make psql        # psql como superusuário
#   make test        # go test/vet + testes de RLS
#   make clean       # derruba containers/rede (volumes NUNCA são removidos)

SHELL := /bin/bash
.DEFAULT_GOAL := help

# Acompanha o projeto do ambiente ou do .env (mesma precedência do Compose).
PROJECT := $(if $(POSTGREGO_PROJECT),$(POSTGREGO_PROJECT),$(or $(shell sed -n 's/^[[:space:]]*POSTGREGO_PROJECT[[:space:]]*=[[:space:]]*//p' .env 2>/dev/null | tail -n 1),postgrego))
export PG_CONTAINER ?= $(PROJECT)-postgres

.PHONY: help bootstrap up up-db up-api down logs psql migrate verify test backup restore-test demo clean

help:
	@echo "uso: make <alvo>"
	@echo
	@echo "  bootstrap     prepara segredos/volumes, migrations, core-api e admin"
	@echo "  up            sobe Postgres + core-api (profile api)"
	@echo "  down          derruba a stack (volumes preservados)"
	@echo "  logs          acompanha os logs do Postgres"
	@echo "  psql          psql como superusuário"
	@echo "  migrate       aplica as migrations (goose up)"
	@echo "  verify        verifica configuração do cluster"
	@echo "  test          go test/vet + teste de isolamento (RLS)"
	@echo "  backup        pg_dump cifrado com age"
	@echo "  restore-test  restaura o último dump em um Postgres descartável"
	@echo "  demo          bootstrap idempotente + resumo do ambiente"
	@echo "  clean         derruba containers/rede; NÃO remove volumes"
	@echo
	@echo "projeto atual: $(PROJECT)"

bootstrap:
	./scripts/bootstrap.sh

up:
	./scripts/pg.sh up

up-db:
	./scripts/pg.sh up-db

up-api:
	./scripts/pg.sh up-api

down:
	./scripts/pg.sh down

logs:
	./scripts/pg.sh logs

psql:
	./scripts/pg.sh psql

migrate:
	./scripts/migrate.sh up

verify:
	./scripts/verify.sh

test:
	cd core-api && go test ./... && go vet ./...
	./scripts/test-rls.sh

backup:
	./scripts/backup.sh

restore-test:
	./scripts/restore-test.sh $(DUMP)

demo:
	./scripts/bootstrap.sh
	@echo
	@echo "Demo pronta. Endpoints:"
	@echo "  saúde:  http://127.0.0.1:$${POSTGREGO_PORT:-8080}/health"
	@echo "  login:  POST http://127.0.0.1:$${POSTGREGO_PORT:-8080}/auth/login"
	@echo "  dados:  GET  http://127.0.0.1:$${POSTGREGO_PORT:-8080}/api/data/items"
	@echo "Use o e-mail/senha impressos pelo bootstrap-admin (acima) para autenticar."

clean:
	./scripts/pg.sh down
	@echo "containers e rede removidos; volumes $(PROJECT)_pgdata e $(PROJECT)_storage preservados."
