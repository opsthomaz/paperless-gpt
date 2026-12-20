package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A request body that declares more than the limit is refused before the
// handler runs. One of unknown length cannot be read to the end, so a handler
// that decodes JSON answers with an error instead of buffering it all.
func TestLimitRequestBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	api := router.Group("/api")
	api.Use(limitRequestBody(64))
	api.POST("/echo", func(c *gin.Context) {
		var body map[string]string
		if err := c.ShouldBindJSON(&body); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request payload"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"length": len(body["value"])})
	})
	api.GET("/ping", func(c *gin.Context) { c.String(http.StatusOK, "pong") })

	post := func(value string) *httptest.ResponseRecorder {
		payload := []byte(`{"value":"` + value + `"}`)
		req := httptest.NewRequest(http.MethodPost, "/api/echo", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	small := post("ok")
	assert.Equal(t, http.StatusOK, small.Code)
	assert.JSONEq(t, `{"length":2}`, small.Body.String())

	large := post(strings.Repeat("x", 200))
	assert.Equal(t, http.StatusRequestEntityTooLarge, large.Code)

	// Chunked: no length is declared, the limit applies while reading.
	chunked := httptest.NewRequest(http.MethodPost, "/api/echo", io.NopCloser(strings.NewReader(`{"value":"`+strings.Repeat("x", 200)+`"}`)))
	chunked.ContentLength = -1
	chunked.Header.Set("Content-Type", "application/json")
	chunkedRec := httptest.NewRecorder()
	router.ServeHTTP(chunkedRec, chunked)
	assert.Equal(t, http.StatusBadRequest, chunkedRec.Code)

	// Requests without a body are unaffected.
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/ping", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "pong", rec.Body.String())
}

func TestMaxAPIBodyBytes(t *testing.T) {
	assert.EqualValues(t, 10*1024*1024, maxAPIBodyBytes)
}
