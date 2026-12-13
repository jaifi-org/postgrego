package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"
)

// maxLimitEntries limita quantas chaves cada mapa guarda. Sem esse teto, um
// ataque com e-mails/IPs aleatórios faria a memória crescer sem limite.
const maxLimitEntries = 4096

// LoginLimiter protege login, recuperação de senha e o início do OAuth contra
// password spraying/brute force.
//
// O modelo é reservar antes de verificar: Reserve incrementa os contadores de
// e-mail+IP e de IP de forma atômica, de modo que uma rajada paralela não
// consiga passar pelo limite (o antigo Check-then-Failure era TOCTOU).
type LoginLimiter struct {
	mu     sync.Mutex
	max    int
	ipMax  int
	window time.Duration
	now    func() time.Time
	email  map[string]limitEntry
	ip     map[string]limitEntry
}

type limitEntry struct {
	count int
	reset time.Time
}

func NewLoginLimiter(max, ipMax int, window time.Duration) *LoginLimiter {
	if window <= 0 {
		window = 15 * time.Minute
	}
	return &LoginLimiter{
		max:    max,
		ipMax:  ipMax,
		window: window,
		now:    time.Now,
		email:  map[string]limitEntry{},
		ip:     map[string]limitEntry{},
	}
}

func emailKey(email, ip string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email)) + "\x00" + ip))
	return hex.EncodeToString(sum[:])
}

// Reserve consome uma tentativa de forma atômica antes da verificação. Devolve
// ok=false e o tempo restante quando o limite de e-mail+IP ou de IP já estourou.
// Um Reserve recusado não incrementa nenhum contador.
func (l *LoginLimiter) Reserve(email, ip string) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.cleanup(now)

	key := emailKey(email, ip)
	if l.max > 0 {
		if d, ok := l.reserve(l.email, key, l.max, now); !ok {
			return d, false
		}
	}
	if ip != "" && l.ipMax > 0 {
		if d, ok := l.reserve(l.ip, ip, l.ipMax, now); !ok {
			// Desfaz a reserva do e-mail: o par e-mail+IP não pode ser
			// penalizado por um IP já bloqueado.
			l.release(l.email, key, now)
			return d, false
		}
	}
	return 0, true
}

// Cancel devolve a reserva quando a falha não foi de credencial (ex.: banco
// fora, hash ocupado). Não conta para o limite.
func (l *LoginLimiter) Cancel(email, ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.cleanup(now)
	if l.max > 0 {
		l.release(l.email, emailKey(email, ip), now)
	}
	if ip != "" && l.ipMax > 0 {
		l.release(l.ip, ip, now)
	}
}

// Success limpa o par e-mail+IP e devolve a tentativa ao contador do IP: um
// login válido não deve consumir o orçamento compartilhado do IP.
func (l *LoginLimiter) Success(email, ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.cleanup(now)
	delete(l.email, emailKey(email, ip))
	if ip != "" && l.ipMax > 0 {
		l.release(l.ip, ip, now)
	}
}

func (l *LoginLimiter) reserve(m map[string]limitEntry, key string, max int, now time.Time) (time.Duration, bool) {
	e, ok := m[key]
	if !ok || !e.reset.After(now) {
		l.makeRoom(m, key, now)
		m[key] = limitEntry{count: 1, reset: now.Add(l.window)}
		return 0, true
	}
	if e.count >= max {
		return e.reset.Sub(now), false
	}
	e.count++
	m[key] = e
	return 0, true
}

func (l *LoginLimiter) release(m map[string]limitEntry, key string, now time.Time) {
	e, ok := m[key]
	if !ok {
		return
	}
	if !e.reset.After(now) || e.count <= 1 {
		delete(m, key)
		return
	}
	e.count--
	m[key] = e
}

// makeRoom garante espaço para uma chave nova. Primeiro descarta entradas
// expiradas; se o mapa continuar cheio, remove chaves arbitrárias (o limite é
// contra abuso, não um registro contábil).
func (l *LoginLimiter) makeRoom(m map[string]limitEntry, key string, now time.Time) {
	if _, ok := m[key]; ok {
		return
	}
	if len(m) < maxLimitEntries {
		return
	}
	for k, e := range m {
		if !e.reset.After(now) {
			delete(m, k)
		}
	}
	for k := range m {
		if len(m) < maxLimitEntries {
			return
		}
		if k != key {
			delete(m, k)
		}
	}
}

func (l *LoginLimiter) cleanup(now time.Time) {
	for k, e := range l.email {
		if !e.reset.After(now) {
			delete(l.email, k)
		}
	}
	for k, e := range l.ip {
		if !e.reset.After(now) {
			delete(l.ip, k)
		}
	}
}
