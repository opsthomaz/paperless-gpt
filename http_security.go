package main

import (
	"bufio"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

// paperless-gpt has no login of its own: whoever can reach the port can use
// it. That is a deliberate deployment choice (a reverse proxy with a login in
// front for the internet, an open port on the home network). What the server
// must still do is make sure that the browser of someone who CAN reach it is
// not used against it by another website:
//
//   - a page on another site must not be able to send requests that change
//     something (cross-site request forgery);
//   - a page on another site must not be able to read answers by pointing its
//     own host name at this server's address (DNS rebinding);
//   - the app must not be embedded in a frame on another site (clickjacking).
//
// The middleware in this file does that. It is not authentication.

// httpSecurityConfig is the part of the environment the HTTP protections use.
type httpSecurityConfig struct {
	// allowedHosts is ALLOWED_HOSTS. Empty means every Host is served.
	allowedHosts []allowedHost
	// trustedProxies is TRUSTED_PROXIES: the peers whose X-Forwarded-Host is
	// believed. Empty means the header is ignored.
	trustedProxies []netip.Prefix
}

// allowedHost is one ALLOWED_HOSTS entry. An entry without a port matches the
// host on any port; an entry with a port matches that port only.
type allowedHost struct {
	host string // lower case, no brackets, no trailing dot
	port string // "" matches every port
}

// loadHTTPSecurityConfig reads ALLOWED_HOSTS and TRUSTED_PROXIES. A value that
// cannot be parsed is an error: silently ignoring an entry of an allow-list
// would either lock users out or leave open what the operator closed.
func loadHTTPSecurityConfig() (httpSecurityConfig, error) {
	var cfg httpSecurityConfig

	for _, entry := range splitList(os.Getenv("ALLOWED_HOSTS")) {
		host, err := parseAllowedHost(entry)
		if err != nil {
			return cfg, fmt.Errorf("invalid ALLOWED_HOSTS entry %q: %w", entry, err)
		}
		cfg.allowedHosts = append(cfg.allowedHosts, host)
	}

	for _, entry := range splitList(os.Getenv("TRUSTED_PROXIES")) {
		prefix, err := parseProxyPrefix(entry)
		if err != nil {
			return cfg, fmt.Errorf("invalid TRUSTED_PROXIES entry %q: %w", entry, err)
		}
		cfg.trustedProxies = append(cfg.trustedProxies, prefix)
	}

	return cfg, nil
}

// logHTTPSecurityConfig tells the operator at startup what is in effect.
func logHTTPSecurityConfig(cfg httpSecurityConfig) {
	if len(cfg.allowedHosts) == 0 {
		log.Warn("ALLOWED_HOSTS is not set: requests are served whatever host name they were sent to. " +
			"Set it to the names and addresses this app is opened with (for example " +
			"ALLOWED_HOSTS=paperless-gpt.example.com,192.168.1.10:8080,localhost:8080) " +
			"so that a website cannot reach it through a host name of its own (DNS rebinding).")
	} else {
		names := make([]string, 0, len(cfg.allowedHosts))
		for _, h := range cfg.allowedHosts {
			names = append(names, h.String())
		}
		log.Infof("ALLOWED_HOSTS: only requests for %s are served", strings.Join(names, ", "))
	}
	if len(cfg.trustedProxies) > 0 {
		log.Infof("TRUSTED_PROXIES: X-Forwarded-Host is accepted from %v", cfg.trustedProxies)
	}
}

func splitList(raw string) []string {
	var out []string
	for _, entry := range strings.Split(raw, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	return out
}

func (h allowedHost) String() string {
	if h.port == "" {
		return h.host
	}
	return net.JoinHostPort(h.host, h.port)
}

func parseAllowedHost(entry string) (allowedHost, error) {
	if strings.Contains(entry, "://") || strings.ContainsAny(entry, "/ ?#@") {
		return allowedHost{}, fmt.Errorf("expected host or host:port, without scheme or path")
	}
	host, port := splitHostPort(entry)
	if host == "" {
		return allowedHost{}, fmt.Errorf("empty host")
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return allowedHost{}, fmt.Errorf("invalid port %q", port)
		}
	}
	return allowedHost{host: host, port: port}, nil
}

func parseProxyPrefix(entry string) (netip.Prefix, error) {
	if prefix, err := netip.ParsePrefix(entry); err == nil {
		return prefix.Masked(), nil
	}
	addr, err := netip.ParseAddr(entry)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("expected an IP address or a CIDR range")
	}
	addr = addr.Unmap()
	return netip.PrefixFrom(addr, addr.BitLen()), nil
}

// splitHostPort splits "host", "host:port", "[v6]" and "[v6]:port" into a
// normalised host (lower case, no brackets, no trailing dot) and the port
// ("" when there is none). Input that is not a valid host yields "".
func splitHostPort(hostport string) (host, port string) {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return "", ""
	}
	switch {
	case strings.HasPrefix(hostport, "["):
		end := strings.Index(hostport, "]")
		if end < 0 {
			return "", ""
		}
		host = hostport[1:end]
		rest := hostport[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", ""
			}
			port = rest[1:]
		}
	case strings.Count(hostport, ":") == 1:
		var err error
		host, port, err = net.SplitHostPort(hostport)
		if err != nil {
			return "", ""
		}
	case strings.Count(hostport, ":") > 1:
		// A bare IPv6 address without brackets has no port.
		host = hostport
	default:
		host = hostport
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host, port
}

// peerIsLoopback reports whether the TCP peer is this machine.
func peerIsLoopback(r *http.Request) bool {
	addr, ok := peerAddr(r)
	return ok && addr.IsLoopback()
}

func peerAddr(r *http.Request) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func (cfg httpSecurityConfig) peerIsTrustedProxy(r *http.Request) bool {
	if len(cfg.trustedProxies) == 0 {
		return false
	}
	addr, ok := peerAddr(r)
	if !ok {
		return false
	}
	for _, prefix := range cfg.trustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// effectiveHost is the host the browser addressed: the Host header, or
// X-Forwarded-Host when the request comes from a trusted proxy that replaced
// Host with its upstream name. X-Forwarded-Host from anyone else is ignored;
// otherwise any client could pick the host it is compared with.
func (cfg httpSecurityConfig) effectiveHost(r *http.Request) string {
	if cfg.peerIsTrustedProxy(r) {
		if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
			// A chain of proxies appends; the first value is the browser's.
			first, _, _ := strings.Cut(forwarded, ",")
			if first = strings.TrimSpace(first); first != "" {
				return first
			}
		}
	}
	return r.Host
}

func (cfg httpSecurityConfig) hostAllowed(hostport string) bool {
	host, port := splitHostPort(hostport)
	if host == "" {
		return false
	}
	for _, allowed := range cfg.allowedHosts {
		if allowed.host == host && (allowed.port == "" || allowed.port == port) {
			return true
		}
	}
	return false
}

// securityHeaders sets the response headers that every answer carries.
func securityHeaders() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		// Never guess a content type: a JSON answer or a document preview
		// must not be run as a script.
		h.Set("X-Content-Type-Options", "nosniff")
		// Document IDs and search terms in URLs stay inside the app.
		h.Set("Referrer-Policy", "same-origin")
		// The app is never shown inside another site's frame.
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'")
		c.Next()
	}
}

// enforceAllowedHosts answers 421 to requests for a host that is not in
// ALLOWED_HOSTS. A website that points its own host name at this server's
// address (DNS rebinding) is "same-origin" as far as the browser is
// concerned; the only thing that gives it away is the Host header.
//
// The health probe from the machine itself is exempt, so a container health
// check keeps working whatever the list says.
func enforceAllowedHosts(cfg httpSecurityConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		if len(cfg.allowedHosts) == 0 {
			c.Next()
			return
		}
		r := c.Request
		if r.Method == http.MethodGet && r.URL.Path == healthProbePath && peerIsLoopback(r) {
			c.Next()
			return
		}
		host := cfg.effectiveHost(r)
		if cfg.hostAllowed(host) {
			c.Next()
			return
		}
		log.Warnf("Rejected %s %s: host %q is not in ALLOWED_HOSTS", r.Method, r.URL.Path, host)
		c.AbortWithStatusJSON(http.StatusMisdirectedRequest, gin.H{
			"error": fmt.Sprintf("This server is not configured to answer requests for %q. Add it to ALLOWED_HOSTS if this is how the app is meant to be opened.", host),
		})
	}
}

// isStateChanging reports whether a request with this method may change
// something. Anything that is not a plain read counts.
func isStateChanging(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	default:
		return true
	}
}

// rejectCrossSiteRequests answers 403 to requests that a browser sent on
// behalf of another site. It covers every request that can change something,
// and the reads under /api as well (some of them cost something: rendering a
// page image, probing the CLI, refreshing a cache).
//
// Requests are told apart by what browsers attach to them and scripts on a
// page cannot change:
//
//  1. Sec-Fetch-Site, when present: "same-origin" and "none" (typed address,
//     bookmark) pass, everything else is refused. Browsers send it only to
//     HTTPS and localhost addresses.
//  2. Otherwise Origin, which browsers add to every request that is not GET
//     or HEAD: its host must be the host the request was sent to. "null"
//     never matches.
//  3. Otherwise Referer, compared the same way.
//  4. None of the three: not a browser (curl, a script, a health check), so
//     there is no other site that could have caused it.
func rejectCrossSiteRequests(cfg httpSecurityConfig) gin.HandlerFunc {
	return func(c *gin.Context) {
		r := c.Request
		if !isStateChanging(r.Method) && !isAPIPath(r.URL.Path) {
			// Pages and assets: following a link from another site to the
			// app must keep working.
			c.Next()
			return
		}
		if reason := cfg.crossSiteReason(r); reason != "" {
			log.Warnf("Rejected cross-site %s %s (%s)", r.Method, r.URL.Path, reason)
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "Cross-site request refused: this request was sent by a page on another site (" + reason + "). " +
					"If you opened paperless-gpt through a reverse proxy, the proxy must pass the original Host header on, " +
					"or be listed in TRUSTED_PROXIES and send X-Forwarded-Host.",
			})
			return
		}
		c.Next()
	}
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

// crossSiteReason returns why a request counts as cross-site, or "" when it
// is same-origin or not from a browser at all.
func (cfg httpSecurityConfig) crossSiteReason(r *http.Request) string {
	if values := r.Header.Values("Sec-Fetch-Site"); len(values) > 0 {
		if len(values) > 1 {
			return "more than one Sec-Fetch-Site header"
		}
		switch strings.ToLower(strings.TrimSpace(values[0])) {
		case "same-origin", "none":
			return ""
		case "":
			// An empty header says nothing; fall through to Origin.
		default:
			return "Sec-Fetch-Site: " + values[0]
		}
	}

	host := cfg.effectiveHost(r)
	if origins := r.Header.Values("Origin"); len(origins) > 0 {
		if len(origins) > 1 {
			return "more than one Origin header"
		}
		if !urlHostMatches(origins[0], host) {
			return fmt.Sprintf("Origin %q does not match host %q", origins[0], host)
		}
		return ""
	}

	if referer := r.Header.Get("Referer"); referer != "" {
		if !urlHostMatches(referer, host) {
			return fmt.Sprintf("Referer does not match host %q", host)
		}
		return ""
	}

	return ""
}

// urlHostMatches reports whether rawURL (an Origin or Referer value) names
// the same host and port as hostport (a Host header value). The scheme is not
// compared: behind a TLS-terminating proxy the server sees plain HTTP. A
// default port (80 for http, 443 for https) equals no port.
func urlHostMatches(rawURL, hostport string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		// Includes the opaque origin "null".
		return false
	}
	defaultPort := "80"
	if u.Scheme == "https" {
		defaultPort = "443"
	}
	originHost, originPort := splitHostPort(u.Host)
	requestHost, requestPort := splitHostPort(hostport)
	if originHost == "" || requestHost == "" || originHost != requestHost {
		return false
	}
	if originPort == defaultPort {
		originPort = ""
	}
	if requestPort == defaultPort {
		requestPort = ""
	}
	return originPort == requestPort
}

// requireJSONBody answers 415 to a state-changing request whose body is not
// declared as JSON. Every endpoint that takes a body takes JSON; there are no
// file uploads. An HTML form on another site can only send form encodings or
// text/plain without asking first, so this closes that path even where the
// browser reveals nothing about where the request came from.
func requireJSONBody() gin.HandlerFunc {
	return func(c *gin.Context) {
		r := c.Request
		if !isStateChanging(r.Method) || !requestHasBody(r) {
			c.Next()
			return
		}
		mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/json" {
			c.AbortWithStatusJSON(http.StatusUnsupportedMediaType, gin.H{
				"error": "Content-Type must be application/json",
			})
			return
		}
		c.Next()
	}
}

// requestHasBody reports whether the request carries at least one byte of
// body. A request with an unknown length (chunked, as some proxies send even
// for empty bodies) is checked by looking at its first byte, which stays
// available to the handler.
func requestHasBody(r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
		return false
	}
	if r.ContentLength > 0 {
		return true
	}
	buffered := bufio.NewReader(r.Body)
	_, err := buffered.Peek(1)
	r.Body = &peekedBody{Reader: buffered, Closer: r.Body}
	return err == nil
}

type peekedBody struct {
	io.Reader
	io.Closer
}
