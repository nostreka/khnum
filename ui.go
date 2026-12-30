package main

import (
	"bytes"
	"embed"
	"io/fs"
	"net/http"
)

//go:embed web/index.html
var templateHTML []byte

//go:embed web/nile.svg
var landscape []byte

// Inherit the page color scheme, including in browsers that render external SVGs in light mode.
var indexHTML = bytes.Replace(templateHTML, []byte("<!-- landscape -->"), landscape, 1)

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
