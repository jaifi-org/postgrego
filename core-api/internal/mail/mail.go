// Package mail envia e-mail transacional sem SDK e sem MTA externo.
//
// Modos:
//   - SMTP_HOST definido: usa um relay/provedor (STARTTLS + AUTH opcional).
//   - SMTP_HOST vazio: entrega direta no MX do destinatário (porta 25), usando
//     apenas a stdlib (net.LookupMX + net/smtp). A entrega direta só aceita
//     destinos públicos: loopback, RFC1918, link-local e IP literal exigem
//     SMTP_HOST (evita SSRF pelo domínio do destinatário).
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"sort"
	"strings"
	"time"
)

type Config struct {
	Host     string // vazio = entrega direta no MX
	Port     int
	User     string
	Pass     string
	From     string
	FromName string
	Timeout  time.Duration
}

type Mailer struct {
	cfg Config
}

func New(cfg Config) *Mailer {
	if cfg.Port == 0 {
		cfg.Port = 25
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 20 * time.Second
	}
	return &Mailer{cfg: cfg}
}

func (m *Mailer) Configured() bool {
	return m != nil && m.cfg.From != ""
}

// Variáveis para os testes simularem DNS sem rede.
var (
	lookupMX     = net.LookupMX
	lookupIPAddr = net.DefaultResolver.LookupIPAddr
)

func (m *Mailer) Send(ctx context.Context, to, subject, text, html string) error {
	if !m.Configured() {
		return errors.New("SMTP não configurado")
	}
	to = strings.TrimSpace(to)
	// CR/LF no destinatário quebraria os cabeçalhos (injeção). Valida com
	// net/mail além do ContainsAny, por defesa em profundidade.
	if to == "" || strings.ContainsAny(to, "\r\n") {
		return errors.New("destinatário inválido")
	}
	addr, err := mail.ParseAddress(to)
	if err != nil || addr.Address == "" {
		return errors.New("destinatário inválido")
	}
	to = addr.Address
	msg := m.build(to, subject, text, html)

	if m.cfg.Host != "" {
		return m.deliver(m.cfg.Host, m.cfg.Port, msg, to)
	}

	// Entrega direta: MX do domínio do destinatário, em ordem de preferência.
	domain := domainOf(to)
	if err := checkPublicHost(ctx, domain); err != nil {
		return fmt.Errorf("%s: entrega direta só para MX público; configure SMTP_HOST: %w", domain, err)
	}
	mxs, err := lookupMX(domain)
	if err != nil || len(mxs) == 0 {
		return m.deliver(domain, 25, msg, to)
	}
	sort.Slice(mxs, func(i, j int) bool { return mxs[i].Pref < mxs[j].Pref })
	var lastErr error
	if len(mxs) > 3 {
		mxs = mxs[:3]
	}
	for _, mx := range mxs {
		host := strings.TrimSuffix(mx.Host, ".")
		if err := checkPublicHost(ctx, host); err != nil {
			lastErr = err
			continue
		}
		if err := m.deliver(host, 25, msg, to); err == nil {
			return nil
		} else {
			lastErr = err
		}
	}
	if lastErr != nil {
		return fmt.Errorf("entrega direta falhou; configure SMTP_HOST para relay: %w", lastErr)
	}
	return lastErr
}

// checkPublicHost recusa alvos que não sejam endereços públicos. É aplicado só
// no caminho de entrega direta: o relay configurado em SMTP_HOST pode ser
// interno de propósito.
func checkPublicHost(ctx context.Context, host string) error {
	if host == "" {
		return errors.New("host vazio")
	}
	if net.ParseIP(host) != nil {
		return fmt.Errorf("destino %q é um IP literal", host)
	}
	addrs, err := lookupIPAddr(ctx, host)
	if err != nil {
		return err
	}
	if len(addrs) == 0 {
		return fmt.Errorf("host %q sem endereço", host)
	}
	for _, a := range addrs {
		if !isPublicIP(a.IP) {
			return fmt.Errorf("host %q resolve para endereço não público (%s)", host, a.IP)
		}
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsInterfaceLocalMulticast() {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		// 0.0.0.0/8 e 100.64.0.0/10 (CGNAT) não são destinos públicos.
		if ip4[0] == 0 || (ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127) {
			return false
		}
	}
	return ip.IsGlobalUnicast()
}

func (m *Mailer) build(to, subject, text, html string) string {
	fromHeader := m.cfg.From
	if m.cfg.FromName != "" {
		fromHeader = mime.QEncoding.Encode("utf-8", m.cfg.FromName) + " <" + m.cfg.From + ">"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "From: %s\r\n", fromHeader)
	fmt.Fprintf(&b, "To: %s\r\n", to)
	fmt.Fprintf(&b, "Subject: %s\r\n", mime.QEncoding.Encode("utf-8", subject))
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format(time.RFC1123Z))
	fmt.Fprintf(&b, "Message-ID: <%d.%s@%s>\r\n", time.Now().UnixNano(), randomID(), domainOf(m.cfg.From))
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: multipart/alternative; boundary=\"postgrego-alt\"\r\n")
	b.WriteString("\r\n")
	b.WriteString("--postgrego-alt\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n")
	b.WriteString(text)
	b.WriteString("\r\n--postgrego-alt\r\nContent-Type: text/html; charset=UTF-8\r\n\r\n")
	b.WriteString(html)
	b.WriteString("\r\n--postgrego-alt--\r\n")
	return b.String()
}

func (m *Mailer) deliver(host string, port int, msg, to string) error {
	addr := net.JoinHostPort(host, fmt.Sprint(port))
	conn, err := net.DialTimeout("tcp", addr, m.cfg.Timeout)
	if err != nil {
		return fmt.Errorf("%s: conectar: %w", host, err)
	}
	_ = conn.SetDeadline(time.Now().Add(m.cfg.Timeout))

	c, err := smtp.NewClient(conn, host)
	if err != nil {
		conn.Close()
		return fmt.Errorf("%s: hello: %w", host, err)
	}
	defer c.Close()

	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return fmt.Errorf("%s: STARTTLS: %w", host, err)
		}
	}
	if m.cfg.User != "" {
		if err := c.Auth(smtp.PlainAuth("", m.cfg.User, m.cfg.Pass, host)); err != nil {
			return fmt.Errorf("%s: auth: %w", host, err)
		}
	}
	if err := c.Mail(m.cfg.From); err != nil {
		return fmt.Errorf("%s: MAIL FROM: %w", host, err)
	}
	if err := c.Rcpt(to); err != nil {
		return fmt.Errorf("%s: RCPT TO: %w", host, err)
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("%s: DATA: %w", host, err)
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return fmt.Errorf("%s: corpo: %w", host, err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("%s: fechar DATA: %w", host, err)
	}
	return c.Quit()
}

func domainOf(email string) string {
	if i := strings.LastIndex(email, "@"); i >= 0 {
		return email[i+1:]
	}
	return "localhost"
}

func randomID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}
