package api

import (
	"mime"
	"net/http"
	"path"
	"strings"
)

var activeExtensions = map[string]bool{
	".html": true, ".htm": true, ".xhtml": true,
	".svg": true, ".svgz": true, ".xml": true,
	".js": true, ".mjs": true,
}

var activeMIMEs = map[string]bool{
	"text/html":                true,
	"application/xhtml+xml":    true,
	"image/svg+xml":            true,
	"text/xml":                 true,
	"application/xml":          true,
	"application/javascript":   true,
	"text/javascript":          true,
	"application/x-javascript": true,
	"application/ecmascript":   true,
	"text/ecmascript":          true,
}

// sniffMIME decide o tipo efetivo pelo conteúdo (nunca pelo header do cliente).
// Tipos ativos são rebaixados para application/octet-stream e sinalizados para
// serem servidos como attachment + CSP sandbox.
func sniffMIME(name string, prefix []byte) (contentType string, active bool) {
	ext := strings.ToLower(path.Ext(name))
	if activeExtensions[ext] {
		return "application/octet-stream", true
	}

	detected := http.DetectContentType(prefix)
	if i := strings.IndexByte(detected, ';'); i >= 0 {
		detected = strings.TrimSpace(detected[:i])
	}
	if activeMIMEs[detected] {
		return "application/octet-stream", true
	}
	if detected == "application/octet-stream" {
		if byExt := mime.TypeByExtension(ext); byExt != "" {
			detected = byExt
			if i := strings.IndexByte(detected, ';'); i >= 0 {
				detected = strings.TrimSpace(detected[:i])
			}
		}
	}
	if detected == "" {
		detected = "application/octet-stream"
	}
	return detected, false
}
