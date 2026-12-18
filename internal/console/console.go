// Package console embeds the built React console and serves it with an
// index.html fallback for client-side routes.
package console

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed dist
var assets embed.FS

// Handler returns an SPA handler over the embedded console build.
func Handler() http.Handler {
	sub, err := fs.Sub(assets, "dist")
	if err != nil {
		panic(err)
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if len(path) > 1 && path[0] == '/' {
			path = path[1:]
		}
		if path != "" {
			if _, err := fs.Stat(sub, path); err == nil {
				fileServer.ServeHTTP(w, r)
				return
			}
		}
		r2 := *r
		r2.URL.Path = "/"
		http.ServeFileFS(w, &r2, sub, "index.html")
	})
}
