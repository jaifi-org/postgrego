package api

import "testing"

func TestSniffMIME(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	cases := []struct {
		name       string
		prefix     []byte
		wantType   string
		wantActive bool
	}{
		{"foto.png", png, "image/png", false},
		{"doc.pdf", []byte("%PDF-1.4\n%..."), "application/pdf", false},
		{"nota.txt", []byte("texto simples"), "text/plain", false},
		{"pagina.html", []byte("<html><script>alert(1)</script>"), "application/octet-stream", true},
		{"desenho.svg", []byte(`<svg onload="alert(1)">`), "application/octet-stream", true},
		{"nota.txt", []byte("<html><script>alert(1)</script>"), "application/octet-stream", true},
		{"script.js", []byte("alert(1)"), "application/octet-stream", true},
	}
	for _, tc := range cases {
		gotType, gotActive := sniffMIME(tc.name, tc.prefix)
		if gotType != tc.wantType || gotActive != tc.wantActive {
			t.Errorf("%s: sniffMIME = (%q, %v), quer (%q, %v)",
				tc.name, gotType, gotActive, tc.wantType, tc.wantActive)
		}
	}
}
