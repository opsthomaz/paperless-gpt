package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := listener.Addr().String()
	require.NoError(t, listener.Close())
	return addr
}

func waitUntilServing(t *testing.T, addr string) {
	t.Helper()
	require.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	}, 3*time.Second, 10*time.Millisecond, "server did not start")
}

func TestShutdownTimeout(t *testing.T) {
	cases := map[string]time.Duration{
		"":      defaultShutdownTimeout,
		"25s":   25 * time.Second,
		"1m":    time.Minute,
		"0":     defaultShutdownTimeout,
		"-5s":   defaultShutdownTimeout,
		"later": defaultShutdownTimeout,
	}
	for raw, want := range cases {
		t.Setenv("SHUTDOWN_TIMEOUT", raw)
		assert.Equal(t, want, shutdownTimeout(), "SHUTDOWN_TIMEOUT=%q", raw)
	}
	assert.Less(t, defaultShutdownTimeout, 10*time.Second, "must end before a container runtime's default kill")
}

// On a shutdown signal: a request in flight that finishes in time gets its
// answer, one that does not is cancelled, nothing new is accepted, and the
// whole stop stays inside SHUTDOWN_TIMEOUT.
func TestGracefulShutdown(t *testing.T) {
	t.Setenv("SHUTDOWN_TIMEOUT", "800ms")
	addr := freeLocalAddr(t)

	quickStarted := make(chan struct{})
	stuckStarted := make(chan struct{})
	stuckCancelled := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/quick", func(w http.ResponseWriter, r *http.Request) {
		close(quickStarted)
		time.Sleep(200 * time.Millisecond) // still running when the signal arrives
		_, _ = io.WriteString(w, "finished")
	})
	mux.HandleFunc("/stuck", func(w http.ResponseWriter, r *http.Request) {
		close(stuckStarted)
		<-r.Context().Done() // a page that would take minutes
		close(stuckCancelled)
	})

	ctx, signal := context.WithCancel(context.Background())
	backgroundDone := make(chan struct{})
	go func() {
		// The background pipeline stops when its context is cancelled.
		<-ctx.Done()
		close(backgroundDone)
	}()

	returned := make(chan error, 1)
	go func() { returned <- runHTTPServer(ctx, func() {}, mux, addr, backgroundDone) }()
	waitUntilServing(t, addr)

	quickAnswer := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/quick")
		if err != nil {
			quickAnswer <- "error: " + err.Error()
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		quickAnswer <- string(body)
	}()
	go func() {
		resp, err := http.Get("http://" + addr + "/stuck")
		if err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-quickStarted
	<-stuckStarted

	signalled := time.Now()
	signal()

	select {
	case err := <-returned:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not stop")
	}
	elapsed := time.Since(signalled)
	assert.Less(t, elapsed, 1500*time.Millisecond, "the stop must stay within SHUTDOWN_TIMEOUT")
	assert.GreaterOrEqual(t, elapsed, 500*time.Millisecond, "the stuck request was given its share of the time")

	assert.Equal(t, "finished", <-quickAnswer, "a request that ends in time is answered")
	select {
	case <-stuckCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("the request that did not end was not cancelled")
	}

	_, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	assert.Error(t, err, "nothing is accepted after the stop")
}

// A background pipeline that does not stop must not hold the process past
// the timeout either.
func TestShutdownDoesNotWaitForeverForBackgroundTasks(t *testing.T) {
	t.Setenv("SHUTDOWN_TIMEOUT", "300ms")
	addr := freeLocalAddr(t)
	ctx, signal := context.WithCancel(context.Background())
	neverDone := make(chan struct{})

	returned := make(chan error, 1)
	go func() { returned <- runHTTPServer(ctx, func() {}, http.NotFoundHandler(), addr, neverDone) }()
	waitUntilServing(t, addr)

	signal()
	select {
	case err := <-returned:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown waited for background tasks that never stop")
	}
}

func TestCloseDatabase(t *testing.T) {
	closeDatabase(nil) // an app without a database

	path := filepath.Join(t.TempDir(), "history.db")
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&ModificationHistory{}))
	require.NoError(t, InsertModification(db, &ModificationHistory{DocumentID: 1, ModField: "title", PreviousValue: "a", NewValue: "b"}))

	closeDatabase(db)

	sqlDB, err := db.DB()
	require.NoError(t, err)
	assert.Error(t, sqlDB.Ping(), "the connection is closed")

	// What was written is there when the file is opened again.
	reopened, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	var rows int64
	require.NoError(t, reopened.Model(&ModificationHistory{}).Count(&rows).Error)
	assert.EqualValues(t, 1, rows)
	closeDatabase(reopened)
}
