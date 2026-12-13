package mail

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

// Servidor SMTP mínimo em memória: valida a conversa sem depender de rede.
func TestSendToFakeSMTP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		r := bufio.NewReader(conn)
		w := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		w("220 localhost ESMTP")
		var body strings.Builder
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				break
			}
			line = strings.TrimRight(line, "\r\n")
			if inData {
				if line == "." {
					inData = false
					w("250 OK")
					got <- body.String()
					continue
				}
				body.WriteString(line + "\n")
				continue
			}
			switch {
			case strings.HasPrefix(line, "EHLO"), strings.HasPrefix(line, "HELO"):
				w("250-localhost")
				w("250 OK")
			case strings.HasPrefix(line, "MAIL FROM"):
				w("250 OK")
			case strings.HasPrefix(line, "RCPT TO"):
				w("250 OK")
			case line == "DATA":
				w("354 End data with <CR><LF>.<CR><LF>")
				inData = true
			case line == "QUIT":
				w("221 Bye")
				return
			default:
				w("250 OK")
			}
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	m := New(Config{Host: host, Port: atoi(portStr), From: "noreply@example.com", FromName: "Postgrego"})
	if err := m.Send(context.Background(), "dest@example.com", "Assunto teste", "texto puro", "<p>html</p>"); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case msg := <-got:
		for _, want := range []string{"To: dest@example.com", "Subject:", "texto puro", "<p>html</p>"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("mensagem sem %q:\n%s", want, msg)
			}
		}
	case <-time.After(3 * time.Second):
		t.Fatal("servidor não recebeu a mensagem")
	}
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

func TestIsPublicIP(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"93.184.216.34", true},
		{"2001:4860:4860::8888", true},
		{"127.0.0.1", false},
		{"10.1.2.3", false},
		{"172.16.5.4", false},
		{"192.168.0.10", false},
		{"169.254.1.1", false},
		{"0.0.0.0", false},
		{"100.64.0.1", false},
		{"224.0.0.1", false},
		{"::1", false},
		{"fe80::1", false},
		{"fc00::1", false},
		{"::", false},
	} {
		if got := isPublicIP(net.ParseIP(tc.ip)); got != tc.want {
			t.Errorf("isPublicIP(%s) = %v, quer %v", tc.ip, got, tc.want)
		}
	}
	if isPublicIP(nil) {
		t.Error("IP nulo não é público")
	}
}

func TestCheckPublicHost(t *testing.T) {
	orig := lookupIPAddr
	t.Cleanup(func() { lookupIPAddr = orig })
	lookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "mx.public.example":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		default:
			return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
		}
	}

	if err := checkPublicHost(context.Background(), "127.0.0.1"); err == nil {
		t.Fatal("IP literal deveria ser recusado")
	}
	if err := checkPublicHost(context.Background(), ""); err == nil {
		t.Fatal("host vazio deveria ser recusado")
	}
	if err := checkPublicHost(context.Background(), "localhost"); err == nil {
		t.Fatal("host resolvendo para loopback deveria ser recusado")
	}
	if err := checkPublicHost(context.Background(), "mx.public.example"); err != nil {
		t.Fatalf("host público deveria passar: %v", err)
	}
}

// Entrega direta só para MX público: um MX que resolve para loopback/RFC1918
// não é contatado (SSRF).
func TestDirectDeliveryRejectsNonPublicMX(t *testing.T) {
	origIP, origMX := lookupIPAddr, lookupMX
	t.Cleanup(func() { lookupIPAddr, lookupMX = origIP, origMX })
	lookupIPAddr = func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host == "example.com" {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}, nil
	}
	lookupMX = func(string) ([]*net.MX, error) {
		return []*net.MX{{Host: "mx.interno.", Pref: 10}}, nil
	}

	m := New(Config{From: "noreply@example.com", Timeout: 500 * time.Millisecond})
	err := m.Send(context.Background(), "dest@example.com", "Assunto", "texto", "<p>html</p>")
	if err == nil {
		t.Fatal("entrega direta para MX privado deveria falhar")
	}
	if !strings.Contains(err.Error(), "não público") || !strings.Contains(err.Error(), "SMTP_HOST") {
		t.Fatalf("erro inesperado: %v", err)
	}
}

func TestSendRejectsHeaderInjection(t *testing.T) {
	m := New(Config{Host: "127.0.0.1", Port: 1, From: "noreply@example.com"})
	for _, to := range []string{
		"dest@example.com\r\nBcc: outro@example.com",
		"dest@example.com\nBcc: outro@example.com",
		"sem-arroba",
		"",
	} {
		if err := m.Send(context.Background(), to, "s", "t", "h"); err == nil {
			t.Fatalf("destinatário %q deveria ser recusado antes do build", to)
		}
	}
}
