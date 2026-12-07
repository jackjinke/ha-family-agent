package web

import (
	_ "embed"
	"net/http"
)

//go:embed ui/index.html
var indexHTML []byte

// NewHandler serves the dashboard at the root of the Ingress mount.
func NewHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(indexHTML)
	})
	return mux
}
