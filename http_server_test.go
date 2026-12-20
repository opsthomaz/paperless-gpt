package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTTPServerTimeouts(t *testing.T) {
	server := newHTTPServer(":0", http.NotFoundHandler())
	assert.Positive(t, server.ReadHeaderTimeout, "a client that never finishes its headers is dropped")
	assert.Positive(t, server.ReadTimeout, "a client that never finishes its body is dropped")
	assert.Positive(t, server.IdleTimeout)
	assert.Zero(t, server.WriteTimeout, "long-running answers (suggestions, OCR) must not be cut off")
}

func TestPaperlessLinkBaseURL(t *testing.T) {
	cases := []struct {
		name, public, base, want string
	}{
		{"public URL set", "https://paperless.example.com", "http://webserver:8000", "https://paperless.example.com"},
		{"public URL with trailing slash", "https://paperless.example.com/", "http://webserver:8000", "https://paperless.example.com"},
		{"public URL under a path", "https://example.com/paperless/", "http://webserver:8000", "https://example.com/paperless"},
		{"public URL with spaces around", "  https://paperless.example.com ", "http://webserver:8000", "https://paperless.example.com"},
		{"no public URL: the internal one", "", "http://webserver:8000/", "http://webserver:8000"},
		{"public URL of spaces only", "   ", "http://webserver:8000", "http://webserver:8000"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PAPERLESS_PUBLIC_URL", tc.public)
			t.Setenv("PAPERLESS_BASE_URL", tc.base)
			assert.Equal(t, tc.want, paperlessLinkBaseURL())

			// And what the web app is told.
			gin.SetMode(gin.TestMode)
			router := newRouter(&App{}, nil, httpSecurityConfig{})
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/paperless-url", nil))
			require.Equal(t, http.StatusOK, rec.Code)
			var answer struct {
				URL string `json:"url"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &answer))
			assert.Equal(t, tc.want, answer.URL)
		})
	}
}
