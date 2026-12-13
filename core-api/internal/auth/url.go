package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Signed URL: token opaco com HMAC do caminho + expiração. Não carrega sessão;
// serve para abrir um arquivo privado em <a>/<img> sem header Authorization.

func (m *Manager) SignPath(payload string, ttl time.Duration) string {
	exp := time.Now().Add(ttl).Unix()
	msg := payload + "\n" + strconv.FormatInt(exp, 10)
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(msg))
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(exp, 10))) +
		"." + hex.EncodeToString(mac.Sum(nil))
}

func (m *Manager) VerifyPath(payload, token string) error {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return fmt.Errorf("token malformado")
	}
	rawExp, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return fmt.Errorf("token malformado")
	}
	exp, err := strconv.ParseInt(string(rawExp), 10, 64)
	if err != nil {
		return fmt.Errorf("token malformado")
	}
	if time.Now().Unix() > exp {
		return fmt.Errorf("link expirado")
	}
	mac := hmac.New(sha256.New, m.secret)
	mac.Write([]byte(payload + "\n" + strconv.FormatInt(exp, 10)))
	want := hex.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(parts[1])) {
		return fmt.Errorf("assinatura inválida")
	}
	return nil
}
