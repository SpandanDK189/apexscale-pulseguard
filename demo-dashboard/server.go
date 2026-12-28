// PulseGuard Demo Dashboard SPA Server (Go net/http).
//
// Serves the built Vite React bundle with SPA fallback routing to index.html
// and a lightweight /healthz endpoint for Cloud Run readiness probes.
package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// NewSPAHandler returns an http.Handler serving static files from distDir with SPA fallback.
func NewSPAHandler(distDir string) http.Handler {
	absDist, err := filepath.Abs(distDir)
	if err != nil {
		absDist = distDir
	}
	fileServer := http.FileServer(http.Dir(absDist))

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"OK","service":"demo-dashboard"}`))
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cleanPath := filepath.Clean(strings.TrimPrefix(r.URL.Path, "/"))
		if cleanPath == "." {
			cleanPath = "index.html"
		}
		target := filepath.Join(absDist, cleanPath)

		info, statErr := os.Stat(target)
		if statErr == nil && !info.IsDir() {
			fileServer.ServeHTTP(w, r)
			return
		}

		// Missing static assets under /assets/ must return 404, not index.html.
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			http.NotFound(w, r)
			return
		}

		http.ServeFile(w, r, filepath.Join(absDist, "index.html"))
	})

	return mux
}

func main() {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	distDir := strings.TrimSpace(os.Getenv("DIST_DIR"))
	if distDir == "" {
		distDir = "dist"
	}

	srv := &http.Server{
		Addr:              "0.0.0.0:" + port,
		Handler:           NewSPAHandler(distDir),
		ReadHeaderTimeout: 5 * time.Second,
	}

	log.Printf("[PulseGuard] Demo Dashboard SPA Server listening on 0.0.0.0:%s (dist=%s)", port, distDir)
	log.Fatal(srv.ListenAndServe())
}
