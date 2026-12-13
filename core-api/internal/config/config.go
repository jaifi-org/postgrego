// Package config carrega a configuração do core-api a partir de arquivos de
// segredo montados em /run/secrets (nunca de variáveis de ambiente com senha).
package config

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr string
	DBHost     string
	DBPort     string
	DBName     string

	AppUser     string
	AppPassword string
	SvcUser     string
	SvcPassword string

	JWTSecret []byte
	JWTIssuer string
	JWTTTL    time.Duration

	// ServiceToken autentica o backend do produto (jobs, webhooks, storage
	// cross-tenant). Nunca vai ao navegador.
	ServiceToken []byte

	StorageRoot string
	// ManifestPath aponta para o contrato de dados do projeto (JSON). Vazio =
	// core-api só com auth/admin (sem tabelas de produto).
	ManifestPath  string
	MaxUpload     int64
	TrustedOrigin []string
	PublicBase    string

	// Login e proteção do argon2.
	LoginMax         int
	LoginIPMax       int
	LoginWindow      time.Duration
	HashConcurrency  int
	HashQueueTimeout time.Duration
	TrustedProxies   []string

	// OAuth (Google)
	GoogleClientID      string
	GoogleClientSecret  string
	GoogleOAuthRedirect string
	OAuthAppURL         string
	GoogleAuthURL       string
	GoogleTokenURL      string
	GoogleJWKSURL       string

	// SMTP (recuperação de senha)
	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPass     string
	SMTPFrom     string
	SMTPFromName string
}

func Load() (*Config, error) {
	c := &Config{
		ListenAddr:          env("CORE_API_LISTEN", ":8080"),
		DBHost:              env("CORE_API_DB_HOST", "postgres"),
		DBPort:              env("CORE_API_DB_PORT", "5432"),
		DBName:              env("CORE_API_DB_NAME", "postgres"),
		AppUser:             env("CORE_API_DB_APP_USER", "app_user"),
		SvcUser:             env("CORE_API_DB_SVC_USER", "service_role"),
		JWTIssuer:           env("CORE_API_JWT_ISSUER", "postgrego"),
		JWTTTL:              envDuration("CORE_API_JWT_TTL", 15*time.Minute),
		StorageRoot:         env("CORE_API_STORAGE_ROOT", "/data/storage"),
		ManifestPath:        env("CORE_API_MANIFEST", ""),
		PublicBase:          strings.TrimRight(env("CORE_API_PUBLIC_URL", ""), "/"),
		MaxUpload:           envInt64("CORE_API_MAX_UPLOAD", 64<<20),
		LoginMax:            envInt("CORE_API_LOGIN_MAX", 5),
		LoginIPMax:          envInt("CORE_API_LOGIN_IP_MAX", 30),
		LoginWindow:         envDuration("CORE_API_LOGIN_WINDOW", 15*time.Minute),
		HashConcurrency:     envInt("CORE_API_HASH_CONCURRENCY", 2),
		HashQueueTimeout:    envDuration("CORE_API_HASH_QUEUE_TIMEOUT", 2*time.Second),
		TrustedProxies:      splitCSV(env("CORE_API_TRUSTED_PROXIES", "172.30.0.0/24")),
		GoogleClientID:      env("GOOGLE_CLIENT_ID", ""),
		GoogleOAuthRedirect: env("GOOGLE_OAUTH_REDIRECT_URI", ""),
		OAuthAppURL:         strings.TrimRight(env("OAUTH_APP_URL", "http://localhost:8080"), "/"),
		GoogleAuthURL:       env("GOOGLE_AUTH_URL", "https://accounts.google.com/o/oauth2/v2/auth"),
		GoogleTokenURL:      env("GOOGLE_TOKEN_URL", "https://oauth2.googleapis.com/token"),
		GoogleJWKSURL:       env("CORE_API_GOOGLE_JWKS_URL", "https://www.googleapis.com/oauth2/v3/certs"),
		SMTPHost:            env("SMTP_HOST", ""),
		SMTPPort:            envInt("SMTP_PORT", 25),
		SMTPUser:            env("SMTP_USER", ""),
		SMTPFrom:            env("SMTP_FROM", "noreply@example.com"),
		SMTPFromName:        env("SMTP_FROM_NAME", "Postgrego"),
	}

	var err error
	if c.AppPassword, err = secret(env("CORE_API_APP_PASSWORD_FILE", "/run/secrets/app_user_password")); err != nil {
		return nil, fmt.Errorf("app_user password: %w", err)
	}
	if c.SvcPassword, err = secret(env("CORE_API_SVC_PASSWORD_FILE", "/run/secrets/service_role_password")); err != nil {
		return nil, fmt.Errorf("service_role password: %w", err)
	}
	js, err := secret(env("CORE_API_JWT_SECRET_FILE", "/run/secrets/jwt_secret"))
	if err != nil {
		return nil, fmt.Errorf("jwt secret: %w", err)
	}
	if len(js) < 32 {
		return nil, errors.New("jwt secret precisa de ao menos 32 bytes")
	}
	c.JWTSecret = []byte(js)
	sk, err := secret(env("CORE_API_SERVICE_KEY_FILE", "/run/secrets/service_key"))
	if err != nil {
		return nil, fmt.Errorf("service key: %w", err)
	}
	if len(sk) < 32 {
		return nil, errors.New("service key precisa de ao menos 32 bytes")
	}
	c.ServiceToken = []byte(sk)

	// OAuth do Google é opcional: sem o segredo o login social fica desligado.
	if v, err := secret(env("GOOGLE_CLIENT_SECRET_FILE", "/run/secrets/google_client_secret")); err == nil {
		c.GoogleClientSecret = v
	}
	if v, err := secret(env("SMTP_PASS_FILE", "/run/secrets/smtp_password")); err == nil {
		c.SMTPPass = v
	}

	if origins := env("CORE_API_TRUSTED_ORIGINS", ""); origins != "" {
		for _, o := range strings.Split(origins, ",") {
			if o = strings.TrimSpace(o); o != "" {
				c.TrustedOrigin = append(c.TrustedOrigin, o)
			}
		}
	}
	return c, nil
}

func (c *Config) AppDSN() string { return c.dsn(c.AppUser, c.AppPassword) }
func (c *Config) SvcDSN() string { return c.dsn(c.SvcUser, c.SvcPassword) }

func (c *Config) dsn(user, pass string) string {
	return fmt.Sprintf("host=%s port=%s dbname=%s user=%s password=%s sslmode=disable pool_max_conns=6",
		c.DBHost, c.DBPort, c.DBName, user, pass)
}

func secret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimRight(string(b), "\r\n")
	if s == "" {
		return "", errors.New("segredo vazio")
	}
	return s, nil
}

func splitCSV(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := env(k, ""); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envInt64(k string, def int64) int64 {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envDuration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}
