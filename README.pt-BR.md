# Postgrego

O Postgrego é um template de produção para um backend **PostgreSQL 17 + Go**.
Ele implementa o subconjunto de autenticação, CRUD, storage e administração que
muitos projetos usam de um Supabase self-hosted, sem PostgREST, Studio ou
runtime JavaScript no caminho dos dados.

Ele **não substitui o Supabase sem mudanças**. Se a sua aplicação depende de
Studio, sintaxe de consulta do PostgREST, RPC genérica, Realtime, edge
functions ou storage S3, o Postgrego não a executa como está. Os não-objetivos
estão em [ROADMAP.md](ROADMAP.md).

O Postgrego não tem relação com a Supabase, Inc.

## O que é

Dois processos:

```
postgres 17  +  core-api (Go, distroless non-root)
```

- `core-api` é um binário Go único, com biblioteca padrão e `pgx`.
- O contrato do produto é um manifesto JSON: tabelas, colunas, papéis e
  buckets. O mesmo binário serve qualquer projeto; uma stack por projeto.
- PostgreSQL é a única dependência com estado. Row-level security (RLS) é a
  fronteira de tenant; a API não reimplementa essa regra em código.
- Segredos são arquivos montados em `/run/secrets`. O Postgres recebe apenas
  as senhas do banco.

## O que faz

| Área | Rotas |
|---|---|
| Auth | `POST /auth/login`, `POST /auth/refresh`, `POST /auth/logout`, `GET /auth/me`, `POST /auth/password`, `POST /auth/forgot`, `POST /auth/reset` |
| Google OAuth | `GET /auth/oauth/google/start`, `GET /auth/oauth/google/callback` |
| Dados | `GET/POST/PATCH/DELETE /api/data/{table}` e `GET/PATCH/DELETE /api/data/{table}/{id}` |
| Storage | `GET/PUT/DELETE /api/files/{bucket}/{path}`, `POST /api/files/sign/{bucket}/{path}`, `GET /signed/files/{bucket}/{path}`, `GET /public/files/{bucket}/{path}` |
| Admin | `GET/POST /admin/users`, `GET/PATCH/DELETE /admin/users/{id}`, `GET /admin/tenants/{id}/users` (somente service key) |
| Eventos | `GET /events` (SSE por tenant, experimental) |
| Saúde | `GET /health` |

Ele **não** oferece: Studio, PostgREST, RPC genérica, realtime/replay completo,
cadastro público, MFA, verificação de e-mail, S3, alta disponibilidade ou fila
de jobs.

Feito com Go 1.27 e `pgx` 5.13; as únicas dependências diretas são `pgx`,
`golang-jwt` e `x/crypto`.

## Requisitos

- Docker Engine com Compose v2
- `openssl`
- `curl`
- `bash`
- Opcional: `age` e `zstd` para backup cifrado (o bootstrap baixa um goose
  fixado e verificado por checksum)

## Início rápido

`scripts/bootstrap.sh` leva um clone limpo até uma stack no ar. Ele gera os
segredos que faltam, cria os volumes externos, ajusta o dono do storage para a
API não-root, baixa um goose verificado por checksum, sobe o Postgres, aplica as
migrations, builda e sobe o `core-api` e cria o primeiro admin. É idempotente e
nunca roda `down -v` nem apaga dados.

```bash
git clone <seu-repositório> postgrego
cd postgrego
./scripts/bootstrap.sh        # ou: make bootstrap
```

O primeiro admin é criado por `scripts/bootstrap-admin.sh` via
`POST /admin/users` com `create_tenant: true` e `role: owner`. O e-mail e a
senha são impressos **uma única vez**, e a senha não é gravada em arquivo
algum. Defina `POSTGREGO_ADMIN_EMAIL` e `POSTGREGO_ADMIN_PASSWORD` antes do
bootstrap se precisar de credenciais fixas. Outros ajustes: `POSTGREGO_PROJECT`
e `POSTGREGO_PORT`. Rodar de novo é seguro: segredos, volumes e um admin já
existente são mantidos.

O caminho manual abaixo executa a mesma sequência passo a passo, para hosts em
que você quer inspecionar ou customizar cada etapa.

### 1. Gerar segredos

```bash
mkdir -p secrets secrets-api bin
umask 077

for name in app_user service_role migrator backup_role postgres; do
  openssl rand -base64 48 | tr -dc 'A-Za-z0-9' | head -c 40 \
    > "secrets/${name}_password"
done

openssl rand -base64 48 | tr -d '\n' > secrets/jwt_secret
openssl rand -base64 48 | tr -d '\n' > secrets/service_key
```

A API roda como o usuário `nonroot` do distroless (uid 65532). Copie os
segredos necessários e ajuste dono e modo:

```bash
cp secrets/app_user_password \
   secrets/service_role_password \
   secrets/jwt_secret \
   secrets/service_key \
   secrets-api/

# OAuth é opcional. O Compose espera que o arquivo exista, mesmo vazio.
: > secrets-api/google_client_secret

chown root:65532 secrets-api/*
chmod 0440 secrets-api/*
chmod 0600 secrets/*
```

`secrets/jwt_secret` e `secrets/service_key` precisam de pelo menos 32 bytes.

### 2. Criar os volumes externos

```bash
docker volume create postgrego_pgdata
docker volume create postgrego_storage
```

Eles são `external` de propósito: `docker compose down -v` não pode apagar o
banco nem os arquivos enviados.

### 3. Baixar o goose

As migrations rodam em um container one-shot. O runner espera um binário goose
em `bin/goose`:

```bash
./scripts/fetch-goose.sh
```

O script baixa o release fixado `v3.24.1` e recusa o binário se o SHA-256
publicado não conferir. Para instalar à mão, baixe `goose_linux_x86_64` (ou
`goose_linux_arm64`) da página de release do goose para `bin/goose`, aplique
`chmod +x` e confira o checksum você mesmo; um binário sem verificação é
substituído pelo script.

### 4. Subir o Postgres

```bash
docker compose up -d postgres
docker compose logs -f postgres   # aguarde "database system is ready"
```

O `init/` roda uma vez no volume vazio e cria roles, schemas, extensões,
privilégios padrão e timeouts por role. Ele não cria tabelas de produto.

### 5. Aplicar migrations

```bash
./scripts/migrate.sh status
./scripts/migrate.sh up
```

Isso aplica `00001_core.sql`, `00002_auth.sql`, `00003_app_example.sql` e
`00004_core_api.sql`. Veja [docs/migrations.md](docs/migrations.md).

### 6. Subir a API

```bash
docker compose --profile api up -d --build core-api
docker compose exec core-api /usr/local/bin/core-api healthcheck
```

A API publica em loopback `127.0.0.1:${POSTGREGO_PORT}` (padrão `8080`) para
smoke test local, e também fica na rede de borda do Compose em `172.30.0.10`
para um proxy reverso. Do host:

```bash
export BASE_URL=http://127.0.0.1:8080
curl -sS "$BASE_URL/health"
```

Um proxy reverso na rede de borda pode usar `http://172.30.0.10:8080`. Para
remover a publicação em loopback em produção, sobrescreva o serviço em um
`docker-compose.override.yml`; mantenha a rede `edge`.

### 7. Criar o primeiro admin

`scripts/bootstrap-admin.sh` faz este passo por você (gerando uma senha
aleatória quando nenhuma é definida). Para fazer à mão: a API admin exige a
service key, não um token de usuário. Crie usuário e tenant em uma chamada:

```bash
export SERVICE_KEY="$(cat secrets/service_key)"

curl -sS -X POST "$BASE_URL/admin/users" \
  -H "Authorization: Bearer $SERVICE_KEY" \
  -H 'Content-Type: application/json' \
  -d '{
    "email": "admin@example.com",
    "password": "change-me-please",
    "email_confirm": true,
    "name": "Admin",
    "create_tenant": true,
    "role": "owner"
  }'
```

A resposta contém o usuário. O id do tenant é o id do usuário, porque
`create_tenant` cria um tenant pessoal pertencente a ele. Faça login:

```bash
curl -sS -X POST "$BASE_URL/auth/login" \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"change-me-please"}'
```

Guarde o `access_token` e o `refresh_token` da resposta. O access token dura
pouco; use o refresh token em `/auth/refresh` quando expirar.

### 8. Primeira chamada de CRUD

A migration de exemplo cria `app.items`, e o manifesto padrão expõe a tabela:

```bash
export TOKEN="<access_token do login>"

curl -sS "$BASE_URL/api/data/items?select=id,name,status&order=created_at.desc" \
  -H "Authorization: Bearer $TOKEN"

curl -sS -X POST "$BASE_URL/api/data/items" \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"name":"Primeiro item","status":"active"}'
```

`tenant_id` e `user_id` são preenchidos pelo servidor; não os envie.

## Exemplo de manifesto

`manifests/example.json` é o contrato do schema de exemplo:

```json
{
  "name": "example",
  "schema": "app",
  "tables": {
    "items": {
      "pk": "id",
      "has_user": true,
      "readable": ["id", "tenant_id", "name", "status", "user_id", "created_at", "updated_at"],
      "writable": ["name", "status"],
      "filterable": ["id", "name", "status", "user_id", "created_at"],
      "orderable": ["created_at", "name"],
      "read_roles": ["owner", "admin", "member"],
      "write_roles": ["owner", "admin"]
    }
  },
  "buckets": {
    "docs": { "public": false },
    "brand": { "public": true }
  }
}
```

- `readable` controla quais colunas podem ser selecionadas e devolvidas.
- `writable` controla quais colunas podem ser inseridas ou atualizadas.
- `filterable` e `orderable` são allowlists separadas.
- `read_roles` e `write_roles` aceitam `owner`, `admin` e `member`. Lista vazia
  significa "qualquer membro autenticado do tenant". A service key ignora essas
  listas.
- `has_user` preenche `user_id` com o id do tenant, seguindo a convenção do
  template de que o id do tenant é o id do usuário dono. Deixe desligado se os
  ids dos seus tenants não forem ids de usuário.
- `open_read` e `open_write` são atalhos opcionais que expõem todas as colunas
  existentes. São úteis em tabelas pequenas e confiáveis, e perigosos em
  tabelas com tokens, segredos ou credenciais; a API registra um aviso quando
  vê uma coluna sensível em tabela aberta.
- `service_only` marca uma tabela global sem `tenant_id`; ela só é acessível
  com a service key e `X-Tenant-ID: *`.

Referência completa: [docs/manifest.md](docs/manifest.md).

## Modelo de segurança

O Postgrego usa várias camadas; nenhuma é decorativa.

### Roles do banco

| Role | Comportamento |
|---|---|
| `migrator` | Dono dos schemas e tabelas, com `BYPASSRLS`, roda migrations. Não é usada pela API. |
| `app_user` | Sem `BYPASSRLS`, sem superusuário, timeouts curtos. É a única role usada nas consultas de dados do produto. |
| `service_role` | `BYPASSRLS`; usada por auth, admin, metadados de storage e chamadas explícitas cross-tenant do backend. |
| `backup_role` | `BYPASSRLS` e `pg_read_all_data`; usada pelo `pg_dump` para que a RLS não omita linhas em silêncio. |

Tabelas de produto precisam de `ENABLE` + `FORCE` RLS e uma policy baseada em
`app.tenant_id`. O `core-api` abre uma transação como `app_user`, define
`app.tenant_id`, `app.user_id` e `app.role` com `SET LOCAL`, e só então executa
a consulta. Sem o tenant definido, a policy não vê linha alguma.

### Tenant e papéis

O JWT contém id do usuário, id do tenant e papel. Toda requisição de dados
também verifica se o usuário existe, não está desabilitado, se o tenant está
ativo e se o vínculo ainda tem o papel alegado. O resultado fica em cache no
processo por 10 segundos; troca de senha, banimento ou exclusão via admin
invalida a entrada imediatamente.

O manifesto adiciona uma segunda checagem: `read_roles` e `write_roles` são
aplicados no handler antes do SQL. Tabelas `open_*` são opt-in explícito.

### Service key

A service key é uma credencial de backend de alto privilégio:

- Autentica `/admin/*`, leituras cross-tenant e jobs de backend.
- `X-Tenant-ID: <uuid>` limita a chamada a um tenant.
- `X-Tenant-ID: *` permite acesso cross-tenant.
- `X-User-ID: <uuid>` identifica o usuário ator numa chamada admin; ele entra na
  linha de auditoria e nunca é usado como autenticação.
- Nunca deve ir ao navegador nem ser embutida em código de cliente.

O cliente de navegador usa JWT de usuário. O `client/client.ts` opcional expõe
a opção `serviceKey` apenas para uso no servidor, e o README desse cliente diz
isso explicitamente.

### API admin

Toda rota `/admin/*` exige a service key; um JWT de usuário recebe
`403 forbidden`.

| Rota | Comportamento |
|---|---|
| `GET /admin/users` | Usuários paginados (`page`, `perPage`, máx. 1000). Com `?tenant_id=<uuid>`, lista só membros daquele tenant. |
| `POST /admin/users` | Cria usuário; com `create_tenant`, com `tenant_id` + `role`, ou sem nenhum dos dois. |
| `GET /admin/users/{id}` | Um usuário. |
| `PATCH /admin/users/{id}` | E-mail, nome, senha ou `ban_duration`. Troca de senha ou banimento apaga os refresh tokens do usuário. |
| `DELETE /admin/users/{id}` | Exclusão definitiva, exceto para dono de tenant, que retorna `409 owns_tenant`; desative esse usuário. |
| `GET /admin/tenants/{id}/users` | Mesmo filtro de vínculo do `?tenant_id=`, e cada usuário traz o `role` que tem naquele tenant. |

### Auditoria admin

Criação, atualização e exclusão gravam uma linha best-effort em
`core.audit_logs`, assim como a listagem escopada por tenant. A linha registra o
tenant, a ação (`admin.user.create`, `admin.user.update`, `admin.user.delete`,
`admin.tenant.users.list`), a entidade e o id alvo, o IP do cliente (respeitando
`CORE_API_TRUSTED_PROXIES`), o ator de `X-User-ID` e um objeto JSON `metadata`
com os campos alterados. Falha de auditoria vira warning e nunca derruba a
chamada administrativa; um evento sem tenant resolvível é descartado com
warning. A listagem global `GET /admin/users` e o `GET /admin/users/{id}` não são
auditados. `core.audit_logs` é particionada por mês e fica disponível para código
de produto e workers.

### Detalhes de auth

- argon2id com parâmetros OWASP; hashes bcrypt legados são verificados uma vez
  e regravados.
- JWT HS256 com `kid: v1`, issuer, expiração e TTL curto.
- Refresh tokens são opacos, guardados como hash SHA-256, rotacionados a cada
  uso e agrupados em famílias. Reutilizar um token já usado revoga a família.
- Troca de senha, reset de senha e banimento ou exclusão via admin apagam os
  refresh tokens do usuário.
- Login, reset de senha e início do OAuth têm rate limit em processo, com
  reserva atômica. É por processo, não compartilhado entre réplicas.
- O OAuth do Google usa cookie de state (`HttpOnly`, `SameSite=Lax`, `Secure`
  em HTTPS) e PKCE, e valida assinatura, issuer, audiência, expiração e e-mail
  verificado do ID token.

### Storage

- Os bytes ficam no volume `postgrego_storage`; os metadados ficam em
  `core.files`.
- Downloads privados são autorizados pela policy RLS de `app_user`.
- Buckets públicos são servidos em `/public/files` sem token.
- Links assinados usam HMAC sobre bucket/path com TTL máximo de uma hora
  (padrão de 60 segundos).
- Uploads são limitados por `CORE_API_MAX_UPLOAD` e rejeitados com
  `413 too_large`; corpos concorrentes são limitados por um semáforo que devolve
  `503 upload_busy`. Cada corpo vai para um arquivo temporário privado, tem o
  tipo detectado pelo conteúdo, é instalado de forma atômica e é removido se a
  gravação dos metadados falhar.
- `core.files` tem `UNIQUE(bucket, path)` global. Prefixe o caminho com o id do
  tenant se tenants diferentes puderem usar o mesmo nome de arquivo.

### SSE

`/events` é escopado por tenant e exige JWT de usuário. O produto precisa
anexar o trigger `core.notify_change()` em cada tabela que quiser publicar; o
template traz um para `app.items`. O trigger envia apenas `{schema, table, op,
id, tenant_id}`, e o hub resolve a tabela pelo manifesto antes de ler qualquer
coisa. Só é publicável a tabela que está no manifesto, tem `tenant_id` e tem
chave primária de uma coluna; as demais descartam o evento com warning.

Para cada evento o hub executa `select ... where <pk> = $1 and tenant_id = $2`,
então um NOTIFY de linha de outro tenant não devolve nada. O payload é projetado
pelo manifesto: só as colunas `readable` são emitidas, ou a linha inteira via
`to_jsonb` quando `open_read` é true. Deletes levam apenas `{"id": ...}`.

O SSE continua experimental: não há replay nem histórico, os streams são por
tenant, e **SSE com filtro de papel não está implementado** — o hub não conhece
o papel do assinante, então um `member` recebe eventos de tabelas cujo
`read_roles` exclui `member`. Para tabelas sensíveis, busque a linha por
consulta. Não anexe o trigger a tabelas com segredos.

## Configuração

A configuração é feita por variáveis de ambiente e arquivos. Os nomes têm
prefixo `CORE_API_`, `POSTGREGO_`, `SMTP_` ou `GOOGLE_`. Senhas, segredo JWT,
service key e segredo do cliente Google são lidos de `/run/secrets`, nunca de
uma variável de ambiente com valor.

| Variável | Função |
|---|---|
| `CORE_API_LISTEN` | Endereço de escuta (padrão `:8080`) |
| `CORE_API_DB_HOST`, `CORE_API_DB_PORT`, `CORE_API_DB_NAME` | Destino do banco |
| `CORE_API_DB_APP_USER`, `CORE_API_DB_SVC_USER` | Roles do banco (padrões `app_user`, `service_role`) |
| `CORE_API_APP_PASSWORD_FILE`, `CORE_API_SVC_PASSWORD_FILE` | Arquivos de senha |
| `CORE_API_JWT_SECRET_FILE`, `CORE_API_SERVICE_KEY_FILE` | Arquivos do segredo JWT e da service key |
| `CORE_API_JWT_ISSUER`, `CORE_API_JWT_TTL` | Issuer e TTL do access token |
| `CORE_API_MANIFEST` | Caminho do manifesto; vazio = só auth/admin |
| `CORE_API_STORAGE_ROOT` | Raiz dos blobs (padrão `/data/storage`) |
| `CORE_API_MAX_UPLOAD` | Limite de upload em bytes |
| `CORE_API_TRUSTED_ORIGINS`, `CORE_API_PUBLIC_URL` | Origem CORS e URL pública dos links assinados |
| `CORE_API_TRUSTED_PROXIES` | CIDRs autorizados a informar o IP do cliente |
| `CORE_API_LOGIN_MAX`, `CORE_API_LOGIN_IP_MAX`, `CORE_API_LOGIN_WINDOW` | Limites de login |
| `CORE_API_HASH_CONCURRENCY`, `CORE_API_HASH_QUEUE_TIMEOUT` | Controle de concorrência do argon2 |
| `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET_FILE` | Cliente OAuth do Google |
| `GOOGLE_OAUTH_REDIRECT_URI`, `OAUTH_APP_URL` | Callback e URL do app no OAuth |
| `SMTP_HOST`, `SMTP_PORT`, `SMTP_FROM`, `SMTP_FROM_NAME` | E-mail de reset de senha |
| `SMTP_USER`, `SMTP_PASS_FILE` | Autenticação SMTP opcional |
| `POSTGREGO_MANIFEST`, `POSTGREGO_MAX_UPLOAD`, `POSTGREGO_PUBLIC_URL`, `POSTGREGO_TRUSTED_ORIGINS`, `POSTGREGO_VERSION` | Ligações do Compose para a API |

Defina os valores de produção no `.env` ou no orquestrador. Os padrões do
Compose são placeholders de desenvolvimento (endereços `example.com`, subnet
privada e porta da API publicada em loopback).

## Operação

```bash
./scripts/bootstrap.sh            # clone limpo -> stack no ar + primeiro admin
./scripts/bootstrap-admin.sh      # cria/verifica só o primeiro admin
./scripts/fetch-goose.sh          # goose fixado e verificado por checksum
./scripts/pg.sh up | down | restart | logs | psql | psql-app | psql-mig
./scripts/migrate.sh status | up | down
./scripts/verify.sh
./scripts/test-rls.sh
./scripts/backup.sh
./scripts/backup-storage.sh
./scripts/restore-test.sh
./scripts/restore-test-storage.sh
```

`make bootstrap`, `make up`, `make migrate`, `make test` e os demais alvos do
Makefile delegam para esses scripts.

Backups exigem uma chave age. Os scripts usam `AGE_KEY` (padrão
`~/.secrets/age-postgrego.key`), `AGE_PUB` e `BACKUP_DIR`. Eles gravam um dump
cifrado e um sidecar SHA-256, usam diretório temporário privado e aplicam
retenção. **Não há cópia offsite configurada por padrão; copie a chave privada
age e os backups para outra máquina ou bucket.**

Procedimentos de restore, health check e upgrade estão em
[docs/operations.md](docs/operations.md).

## Testes

```bash
cd core-api
gofmt -l .
go vet ./...
go test ./...
```

Testes de integração são pulados a menos que `CORE_TEST_DSN` aponte para um
banco descartável:

```bash
CORE_TEST_DSN='postgres://...' go test ./...
```

Com a stack no ar, execute também:

```bash
./scripts/verify.sh
./scripts/test-rls.sh
```

`verify.sh` confere a configuração do Postgres e os privilégios das roles.
`test-rls.sh` confere que `app_user` não lê as tabelas internas de `core` e que
as policies de tenant se comportam. Nenhum dos dois substitui a revisão das
suas próprias tabelas de produto.

## Estrutura do projeto

```
postgrego/
├── docker-compose.yml       # postgres + core-api (profile api)
├── core-api/                # Go stdlib + pgx
│   ├── cmd/core-api/
│   └── internal/{api,auth,config,db,events,httpx,mail,storage}
├── client/client.ts         # cliente de navegador opcional, sem dependências
├── manifests/example.json   # contrato de dados de exemplo
├── init/                    # bootstrap único do cluster
├── migrations/              # migrations goose
├── scripts/                 # bootstrap, migrate, verify, backup, restore, manifesto
├── Makefile                 # atalhos curtos para os scripts
├── examples/curl.md         # fluxo HTTP completo
└── docs/                    # manifesto, migrations, operação
```

## Uso multi-projeto

A recomendação é **uma stack por projeto**: volume Postgres próprio,
`core-api` próprio e manifesto próprio. Use banco ou cluster separado para
projetos que exigem isolamento regulatório. Schema separa tabelas; RLS mais
uma role por projeto é o que realmente isola tenants.

Um worker Go para regra de negócio do produto é um serviço separado, do
produto, não do Postgrego.

## Contribuição

Leia [CONTRIBUTING.md](CONTRIBUTING.md), siga o
[CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) e reporte problemas de segurança por
[SECURITY.md](SECURITY.md). Contribuições são aceitas sob a Apache License 2.0
com sign-off do Developer Certificate of Origin.

## Licença

Apache License 2.0. Veja [LICENSE](LICENSE) e [NOTICE](NOTICE). Componentes de
terceiros e suas licenças estão em [THIRD-PARTY.md](THIRD-PARTY.md).

O Postgrego não tem relação com a Supabase, Inc.
