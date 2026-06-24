package main

import (
	"embed"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/gin-gonic/gin"
)

// webappContent holds the built React frontend (web-app/dist) embedded into the
// binary, so the SPA can be served even when the dist assets are not present on
// disk. The local-development path in main() serves from disk instead.
//
//go:embed web-app/dist/*
var webappContent embed.FS

// serveEmbeddedFile serves a single file from the embedded web-app/dist tree.
// prefix and filepath are joined beneath "web-app/dist"; an empty filepath or one
// ending in "/" resolves to that directory's index.html (the SPA fallback). A
// missing file is answered with HTTP 404.
func serveEmbeddedFile(c *gin.Context, prefix string, filepath string) {
	// If the path is empty or ends with "/", serve index.html
	if filepath == "" || strings.HasSuffix(filepath, "/") {
		filepath = path.Join(filepath, "index.html")
	}

	// Try to open the file from our embedded filesystem
	fullPath := path.Join("web-app/dist", prefix, filepath)
	f, err := webappContent.Open(fullPath)
	if err != nil {
		// If file not found, serve 404
		log.Warnf("File not found: %s", fullPath)
		http.Error(c.Writer, http.StatusText(http.StatusNotFound), http.StatusNotFound)
		c.Status(http.StatusNotFound)
		return
	}
	defer f.Close()

	stat, err := f.Stat()
	if err != nil {
		c.Status(http.StatusInternalServerError)
		return
	}

	// Serve the file
	http.ServeContent(c.Writer, c.Request, stat.Name(), stat.ModTime(), f.(io.ReadSeeker))
}
