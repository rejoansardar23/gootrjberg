// Package ui implements the production Gootrjberg feature module.
package ui

import (
	_ "embed"
	"net/http"
)

//go:embed studio.html
var studioHTML []byte

// ServeStudio serves the mounted interactive CRUD Control Studio at GET /studio/prod.
func ServeStudio(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(studioHTML)
}
