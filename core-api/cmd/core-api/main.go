// core-api: API HTTP do Postgrego (RFC v3.1).
//
// Binário único, stdlib + pgx, sem frameworks. Handlers explícitos, RLS como
// autoridade de isolamento e storage local atômico.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/postgrego/postgrego/core-api/internal/api"
	"github.com/postgrego/postgrego/core-api/internal/auth"
	"github.com/postgrego/postgrego/core-api/internal/config"
	"github.com/postgrego/postgrego/core-api/internal/db"
	"github.com/postgrego/postgrego/core-api/internal/events"
	"github.com/postgrego/postgrego/core-api/internal/httpx"
	"github.com/postgrego/postgrego/core-api/internal/mail"
	"github.com/postgrego/postgrego/core-api/internal/storage"
)

var version = "dev"

func main() {
	slog.SetDefault(newLogger())
	log := slog.Default()

	// Subcomando usado pelo HEALTHCHECK do container (distroless não tem curl).
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := healthcheck(); err != nil {
			os.Exit(1)
		}
		return
	}

	if err := run(log); err != nil {
		log.Error("encerrando", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	database, err := db.Open(ctx, cfg.AppDSN(), cfg.SvcDSN())
	if err != nil {
		return err
	}
	defer database.Close()

	registry, err := api.LoadManifest(cfg.ManifestPath)
	if err != nil {
		return err
	}
	if err := api.ValidateCatalog(ctx, database, registry); err != nil {
		return err
	}
	types, err := api.LoadTypes(ctx, database, registry.Schemas())
	if err != nil {
		return err
	}
	// Com o catálogo em mãos, o aviso de coluna sensível cobre tanto o
	// manifesto quanto as colunas reais das tabelas abertas. Não falha o boot.
	registry.Columns = types
	api.WarnSensitiveColumns(registry, log)
	log.Info("manifesto de dados",
		"name", registry.Name,
		"schema", registry.Schema,
		"tables", len(registry.Tables),
		"buckets", len(registry.Buckets),
	)

	hub := events.NewHub(database.Svc, log)
	// O hub só propaga eventos de tabelas do manifesto, com tenant_id, e
	// projeta a linha nas colunas legíveis (não serializa a linha inteira).
	hub.Resolver = func(schema, table string) (events.TableInfo, bool) {
		def, ok := registry.Tables[table]
		if !ok || def.Schema != schema {
			return events.TableInfo{}, false
		}
		return events.TableInfo{
			TenantScoped: !def.ServiceOnly,
			PK:           def.PK,
			Readable:     def.Readable,
			OpenRead:     def.OpenRead,
			NoSingle:     def.NoSingle,
		}, true
	}
	go hub.Run(ctx, database.SvcDSN())

	jwt := auth.NewManager(cfg.JWTSecret, cfg.JWTIssuer, cfg.JWTTTL)
	trusted, err := httpx.ParseCIDRs(cfg.TrustedProxies)
	if err != nil {
		return err
	}
	srv := &api.Server{
		DB: database,
		Auth: auth.NewService(database, jwt,
			auth.WithHashConcurrency(cfg.HashConcurrency),
			auth.WithHashQueueTimeout(cfg.HashQueueTimeout),
		),
		LoginLimiter:   auth.NewLoginLimiter(cfg.LoginMax, cfg.LoginIPMax, cfg.LoginWindow),
		ResetLimiter:   auth.NewLoginLimiter(3, 10, 15*time.Minute),
		OAuthLimiter:   auth.NewLoginLimiter(0, 30, 15*time.Minute),
		TrustedProxies: trusted,
		JWT:            jwt,
		Store:          storage.New(cfg.StorageRoot),
		Service:        cfg.ServiceToken,
		Tables:         registry.Tables,
		Buckets:        registry.Buckets,
		Events:         hub,
		PublicBase:     cfg.PublicBase,
		Log:            log,
		Types:          types,
		MaxUpload:      cfg.MaxUpload,
		Version:        version,
		OAuth: &api.OAuthConfig{
			ClientID:     cfg.GoogleClientID,
			ClientSecret: cfg.GoogleClientSecret,
			RedirectURI:  cfg.GoogleOAuthRedirect,
			AppURL:       cfg.OAuthAppURL,
			AuthURL:      cfg.GoogleAuthURL,
			TokenURL:     cfg.GoogleTokenURL,
			JWKSURL:      cfg.GoogleJWKSURL,
			Keys:         api.NewKeySet(cfg.GoogleJWKSURL),
		},
		Mail: mail.New(mail.Config{
			Host:     cfg.SMTPHost,
			Port:     cfg.SMTPPort,
			User:     cfg.SMTPUser,
			Pass:     cfg.SMTPPass,
			From:     cfg.SMTPFrom,
			FromName: cfg.SMTPFromName,
		}),
		AppURL: cfg.OAuthAppURL,
	}

	handler := httpx.Chain(srv.Routes(),
		httpx.Recover(log),
		httpx.Logger(log),
		httpx.CORS(cfg.TrustedOrigin),
	)

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("core-api iniciado", "addr", cfg.ListenAddr, "version", version)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Info("desligando")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

// healthcheck consulta o próprio /health (usado pelo HEALTHCHECK do Compose).
func healthcheck() error {
	addr := os.Getenv("CORE_API_LISTEN")
	if addr == "" {
		addr = ":8080"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("http://" + addr + "/health")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("health retornou " + resp.Status)
	}
	return nil
}

func newLogger() *slog.Logger {
	level := slog.LevelInfo
	if os.Getenv("CORE_API_DEBUG") != "" {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
}
