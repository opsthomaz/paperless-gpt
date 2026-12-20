package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// healthcheckCommand is the first argument that turns the binary into a
// health probe of the running server ("paperless-gpt healthcheck").
const healthcheckCommand = "healthcheck"

// healthcheckTimeout bounds one probe. It must stay below the timeout of the
// container HEALTHCHECK that runs it.
const healthcheckTimeout = 4 * time.Second

// healthcheckURL returns the address a process on the same machine uses to
// reach a server listening on listen (the LISTEN_INTERFACE value): a server
// on all interfaces is asked on the loopback address, one bound to a single
// address on that address.
func healthcheckURL(listen string) string {
	if listen == "" {
		listen = ":8080"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		// Not host:port; the server would not have started with it either.
		host, port = "", "8080"
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return "http://" + net.JoinHostPort(host, port) + healthProbePath
}

// runHealthcheck requests the health endpoint and returns the process exit
// code: 0 when the server answered 200, 1 otherwise.
func runHealthcheck(out io.Writer, listen string) int {
	ctx, cancel := context.WithTimeout(context.Background(), healthcheckTimeout)
	defer cancel()

	target := healthcheckURL(listen)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		fmt.Fprintf(out, "unhealthy: %v\n", err)
		return 1
	}
	// No proxy from the environment: the probe must reach this machine.
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(out, "unhealthy: %v\n", err)
		return 1
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(out, "unhealthy: %s answered %s\n", target, resp.Status)
		return 1
	}
	fmt.Fprintln(out, "healthy")
	return 0
}
