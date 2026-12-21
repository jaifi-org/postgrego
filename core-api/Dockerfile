# core-api — build estático e runtime distroless nonroot (RFC v3.1)
#
# Imagens fixadas por digest (índice multi-arquitetura). O Dependabot abre PR
# de atualização; o digest nunca é "latest" nem tag flutuante.
#   golang:1.27.5-alpine
#   gcr.io/distroless/static-debian12:nonroot
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build

# GOFLAGS=-mod=readonly: o build falha se go.mod/go.sum precisarem mudar.
# GOTOOLCHAIN=local: compila com o Go da imagem; nunca baixa toolchain da rede.
ENV GOFLAGS=-mod=readonly \
    GOTOOLCHAIN=local \
    CGO_ENABLED=0

WORKDIR /src

# Camada de dependências separada do código, com cache de módulos do BuildKit.
# go mod verify confere o cache contra go.sum antes de qualquer compilação.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download && go mod verify

COPY . .

ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=linux go build \
      -trimpath \
      -ldflags "-s -w -X main.version=${VERSION}" \
      -o /out/core-api ./cmd/core-api

# distroless/static: sem shell, sem gerenciador de pacotes, uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

# Metadados OCI. Os ARGs são preenchidos pelo build (CI/release) e têm
# defaults seguros para builds locais.
ARG VERSION=dev
ARG REVISION=unknown
ARG CREATED=1970-01-01T00:00:00Z
ARG SOURCE=https://github.com/postgrego/postgrego
ARG LICENSES=Apache-2.0

LABEL org.opencontainers.image.title="postgrego core-api" \
      org.opencontainers.image.description="API Go do Postgrego: auth, CRUD, storage e SSE" \
      org.opencontainers.image.source="${SOURCE}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.created="${CREATED}" \
      org.opencontainers.image.licenses="${LICENSES}" \
      org.opencontainers.image.vendor="Postgrego"

COPY --from=build /out/core-api /usr/local/bin/core-api

USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/core-api"]
