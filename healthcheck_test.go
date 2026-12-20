package main

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealthcheckURL(t *testing.T) {
	cases := map[string]string{
		"":                  "http://127.0.0.1:8080/api/version",
		":8080":             "http://127.0.0.1:8080/api/version",
		":9000":             "http://127.0.0.1:9000/api/version",
		"0.0.0.0:8081":      "http://127.0.0.1:8081/api/version",
		"[::]:8080":         "http://[::1]:8080/api/version",
		"127.0.0.1:8080":    "http://127.0.0.1:8080/api/version",
		"192.168.1.10:8080": "http://192.168.1.10:8080/api/version",
		"localhost:8080":    "http://localhost:8080/api/version",
	}
	for listen, want := range cases {
		assert.Equal(t, want, healthcheckURL(listen), "LISTEN_INTERFACE=%q", listen)
	}
}

// The probe is what the container HEALTHCHECK runs. It must pass against the
// real router with ALLOWED_HOSTS set to names the probe does not use, and
// fail when nothing answers or the answer is not 200.
func TestRunHealthcheck(t *testing.T) {
	t.Setenv("TRUSTED_PROXIES", "")
	t.Setenv("ALLOWED_HOSTS", "paperless-gpt.example.com")
	cfg, err := loadHTTPSecurityConfig()
	require.NoError(t, err)

	gin.SetMode(gin.TestMode)
	healthy := httptest.NewServer(newRouter(&App{}, nil, cfg))
	defer healthy.Close()
	_, port, err := net.SplitHostPort(healthy.Listener.Addr().String())
	require.NoError(t, err)

	var out bytes.Buffer
	assert.Equal(t, 0, runHealthcheck(&out, ":"+port), out.String())
	assert.Contains(t, out.String(), "healthy")

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer broken.Close()
	out.Reset()
	assert.Equal(t, 1, runHealthcheck(&out, broken.Listener.Addr().String()))
	assert.Contains(t, out.String(), "unhealthy")

	// Nothing listens on a port that was just released.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	free := listener.Addr().String()
	require.NoError(t, listener.Close())
	out.Reset()
	assert.Equal(t, 1, runHealthcheck(&out, free))
	assert.Contains(t, out.String(), "unhealthy")
}
