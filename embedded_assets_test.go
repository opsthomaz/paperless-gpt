package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A path that resolves to a directory of the embedded web app answered 500
// with a stack trace in the log (a failed type assertion).
func TestEmbeddedDirectoryIsNotServed(t *testing.T) {
	if _, err := webappContent.Open("web-app/dist/assets"); err != nil {
		t.Skip("the web app is not built")
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(gin.CustomRecovery(func(c *gin.Context, recovered any) {
		t.Errorf("handler panicked: %v", recovered)
		c.AbortWithStatus(http.StatusInternalServerError)
	}))
	router.GET("/assets/*filepath", func(c *gin.Context) {
		serveEmbeddedFile(c, "assets", c.Param("filepath"))
	})
	router.GET("/", func(c *gin.Context) { serveEmbeddedFile(c, "", "index.html") })

	for _, path := range []string{"/assets/x/..", "/assets/.", "/assets/x/../.."} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.URL.Path = path
		router.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, path)
	}

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), "<div id=\"root\">")
}
