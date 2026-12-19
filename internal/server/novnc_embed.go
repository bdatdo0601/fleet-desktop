package server

import (
	"embed"
	"io/fs"
	"net/http"
	"path"
	"strings"
)

//go:embed all:novnc
var novncFS embed.FS

func newNoVNCHandler() http.Handler {
	sub, err := fs.Sub(novncFS, "novnc")
	if err != nil {
		panic("embed novnc: " + err.Error())
	}
	fileSrv := http.FileServer(http.FS(sub))
	return http.StripPrefix("/novnc/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ext := strings.ToLower(path.Ext(r.URL.Path))
		if ext == ".js" || ext == ".mjs" {
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
		fileSrv.ServeHTTP(w, r)
	}))
}
