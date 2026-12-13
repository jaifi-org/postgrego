package httpx

import (
	"net/http/httptest"
	"testing"
)

func TestClientIPWithTrusted(t *testing.T) {
	trusted, err := ParseCIDRs([]string{"10.0.0.0/8"})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "10.1.2.3:1234"
	r.Header.Set("X-Forwarded-For", "203.0.113.5, 10.1.2.3")
	if got := ClientIPWithTrusted(r, trusted); got != "203.0.113.5" {
		t.Fatalf("IP atrás de proxy = %q, quer 203.0.113.5", got)
	}

	r2 := httptest.NewRequest("GET", "/", nil)
	r2.RemoteAddr = "198.51.100.9:1234"
	r2.Header.Set("X-Forwarded-For", "203.0.113.5")
	if got := ClientIPWithTrusted(r2, trusted); got != "198.51.100.9" {
		t.Fatalf("IP não confiável deveria ignorar XFF, veio %q", got)
	}
}
