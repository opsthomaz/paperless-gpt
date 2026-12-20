package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// webAPIPath matches the API paths the web app requests, written as string
// or template literals such as `./api/documents/${id}/thumb`.
var webAPIPath = regexp.MustCompile("[`'\"](?:\\./|/)?(api/[A-Za-z0-9_/.${}-]+)")

// TestEveryAPIPathTheWebAppCallsIsRegistered guards against a route being
// lost from the router (as happened once in a merge): every path the web app
// requests must match a registered route.
func TestEveryAPIPathTheWebAppCallsIsRegistered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := newRouter(&App{}, nil, httpSecurityConfig{})

	var patterns [][]string
	for _, r := range router.Routes() {
		patterns = append(patterns, strings.Split(strings.TrimPrefix(r.Path, "/"), "/"))
	}
	matches := func(path string) bool {
		segments := strings.Split(path, "/")
		for _, pattern := range patterns {
			if len(pattern) != len(segments) {
				continue
			}
			ok := true
			for i, p := range pattern {
				dynamic := strings.Contains(segments[i], "${")
				if strings.HasPrefix(p, ":") || strings.HasPrefix(p, "*") {
					continue
				}
				if dynamic || p != segments[i] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
		return false
	}

	seen := map[string]string{}
	err := filepath.WalkDir("web-app/src", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !(strings.HasSuffix(path, ".ts") || strings.HasSuffix(path, ".tsx")) || strings.Contains(path, ".test.") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, m := range webAPIPath.FindAllStringSubmatch(string(data), -1) {
			seen[strings.TrimSuffix(m[1], "/")] = path
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, seen, "expected the web app to call API paths")

	for path, file := range seen {
		assert.True(t, matches(path), "%s (called in %s) matches no registered route", path, file)
	}
}
