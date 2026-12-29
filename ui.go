package main

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed web/index.html
var indexHTML []byte

//go:embed web
var webFS embed.FS

var staticHandler = func() http.Handler {
	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		panic(err)
	}
	return http.StripPrefix("/static/", http.FileServer(http.FS(sub)))
}()

func serveStaticAsset(w http.ResponseWriter, r *http.Request) {
	staticHandler.ServeHTTP(w, r)
}
