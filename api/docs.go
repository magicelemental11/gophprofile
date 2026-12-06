// Package api serves the embedded REST API documentation.
package api

import (
	_ "embed"
	"io"
	"net/http"
)

//go:embed openapi.yaml
var spec string

//go:embed swagger.html
var swagger string

// OpenAPI writes the embedded OpenAPI document.
func OpenAPI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = io.WriteString(w, spec)
}

// SwaggerUI serves the interactive, same-origin API reference.
func SwaggerUI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src https://cdn.jsdelivr.net 'sha256-Ldx9VJ4ua0Ord2nZd0KRUjOcz8euk+/RYj0gu9FlFZs='; "+
		"style-src 'unsafe-inline' https://cdn.jsdelivr.net; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
	_, _ = io.WriteString(w, swagger)
}
