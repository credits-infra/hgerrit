package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed assets/*
var embeddedAssets embed.FS

func newAssetsHandler() (indexHTML []byte, assetFS http.Handler) {
	data, _ := embeddedAssets.ReadFile("assets/index.html")
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		return data, nil
	}
	return data, http.StripPrefix("/assets/", http.FileServer(http.FS(sub)))
}
