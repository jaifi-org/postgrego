package auth

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoginLimiterReserve(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	l := NewLoginLimiter(2, 3, time.Minute)
	l.now = func() time.Time { return now }

	// Duas reservas do mesmo par e-mail+IP passam; a terceira é recusada.
	for i := 0; i < 2; i++ {
		if retry, ok := l.Reserve("a@b.com", "1.1.1.1"); !ok || retry != 0 {
			t.Fatalf("reserva %d deveria passar (retry=%v ok=%v)", i+1, retry, ok)
		}
	}
	if retry, ok := l.Reserve("a@b.com", "1.1.1.1"); ok || retry <= 0 {
		t.Fatalf("terceira reserva deveria ser recusada (retry=%v ok=%v)", retry, ok)
	}
	if got := l.email[emailKey("a@b.com", "1.1.1.1")].count; got != 2 {
		t.Fatalf("reserva recusada não pode incrementar: count=%d", got)
	}

	// Sucesso limpa o e-mail e devolve a tentativa ao IP.
	l.Success("a@b.com", "1.1.1.1")
	if _, ok := l.email[emailKey("a@b.com", "1.1.1.1")]; ok {
		t.Fatal("sucesso deveria limpar o limite do e-mail")
	}
	if got := l.ip["1.1.1.1"].count; got != 1 {
		t.Fatalf("sucesso deveria decrementar o IP: count=%d", got)
	}
	if _, ok := l.Reserve("a@b.com", "1.1.1.1"); !ok {
		t.Fatal("após sucesso a reserva deveria passar de novo")
	}

	// Limite por IP: 3 reservas de e-mails diferentes no mesmo IP.
	for _, e := range []string{"x@b.com", "y@b.com"} {
		if _, ok := l.Reserve(e, "2.2.2.2"); !ok {
			t.Fatalf("reserva de %s deveria passar", e)
		}
	}
	if _, ok := l.Reserve("z@b.com", "2.2.2.2"); !ok {
		t.Fatal("terceira reserva deveria passar")
	}
	if retry, ok := l.Reserve("novo@b.com", "2.2.2.2"); ok || retry <= 0 {
		t.Fatalf("deveria bloquear o IP após 3 reservas (retry=%v ok=%v)", retry, ok)
	}
	// A reserva de e-mail recusada junto com o IP é desfeita.
	if _, ok := l.email[emailKey("novo@b.com", "2.2.2.2")]; ok {
		t.Fatal("IP bloqueado não pode consumir o contador de e-mail")
	}

	now = now.Add(2 * time.Minute)
	if _, ok := l.Reserve("novo@b.com", "2.2.2.2"); !ok {
		t.Fatal("janela expirada deveria liberar")
	}
}

func TestLoginLimiterCancel(t *testing.T) {
	l := NewLoginLimiter(1, 1, time.Minute)
	if _, ok := l.Reserve("a@b.com", "1.1.1.1"); !ok {
		t.Fatal("primeira reserva deveria passar")
	}
	// Erro não-credential devolve a reserva.
	l.Cancel("a@b.com", "1.1.1.1")
	if _, ok := l.Reserve("a@b.com", "1.1.1.1"); !ok {
		t.Fatal("após Cancel a reserva deveria passar")
	}
}

func TestLoginLimiterConcurrentReserve(t *testing.T) {
	const attempts = 200
	l := NewLoginLimiter(5, 0, time.Minute)

	var okCount atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, ok := l.Reserve("brute@example.com", "3.3.3.3"); ok {
				okCount.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := okCount.Load(); got != 5 {
		t.Fatalf("rajada paralela passou do limite: %d reservas aceitas (max=5)", got)
	}
}

func TestLoginLimiterBoundedMaps(t *testing.T) {
	l := NewLoginLimiter(10000, 10000, time.Minute)
	for i := 0; i < maxLimitEntries+1000; i++ {
		if _, ok := l.Reserve("user"+itoa(i)+"@example.com", "10.0."+itoa(i/256)+"."+itoa(i%256)); !ok {
			t.Fatalf("reserva %d recusada", i)
		}
	}
	if len(l.email) > maxLimitEntries || len(l.ip) > maxLimitEntries {
		t.Fatalf("mapas sem teto: email=%d ip=%d (max=%d)",
			len(l.email), len(l.ip), maxLimitEntries)
	}
}

// ResetLimiter = NewLoginLimiter(3, 10, 15m): 3 por e-mail+IP e 10 por IP.
func TestResetLimiterBound(t *testing.T) {
	l := NewLoginLimiter(3, 10, 15*time.Minute)
	for i := 0; i < 3; i++ {
		if _, ok := l.Reserve("viti@example.com", "4.4.4.4"); !ok {
			t.Fatalf("envio %d deveria passar", i+1)
		}
	}
	if _, ok := l.Reserve("viti@example.com", "4.4.4.4"); ok {
		t.Fatal("quarto envio do mesmo e-mail+IP deveria ser bloqueado")
	}

	// Outros e-mails no mesmo IP: bloqueia no 11º.
	for i := 0; i < 10; i++ {
		if _, ok := l.Reserve("outro"+itoa(i)+"@example.com", "5.5.5.5"); !ok {
			t.Fatalf("envio %d do mesmo IP deveria passar", i+1)
		}
	}
	if _, ok := l.Reserve("anonimo@example.com", "5.5.5.5"); ok {
		t.Fatal("11º envio do mesmo IP deveria ser bloqueado")
	}
}

func TestHashGuard(t *testing.T) {
	s := NewService(nil, nil, WithHashConcurrency(1), WithHashQueueTimeout(20*time.Millisecond))
	release, err := s.acquireHash(context.Background())
	if err != nil {
		t.Fatalf("primeira aquisição: %v", err)
	}
	if _, err := s.acquireHash(context.Background()); !errors.Is(err, ErrHashBusy) {
		t.Fatalf("segunda aquisição deveria dar ErrHashBusy, veio %v", err)
	}
	release()
	release2, err := s.acquireHash(context.Background())
	if err != nil {
		t.Fatalf("após release: %v", err)
	}
	release2()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
