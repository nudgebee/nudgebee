package api

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"nudgebee/llm/security"
	"nudgebee/llm/workspace"
)

// The forward proxy (#41852): the workspace image's gh, glab and git wrappers
// send their HTTPS traffic here with HTTPS_PROXY, logging in with the
// command's execution token. For a GitHub or GitLab host the proxy opens the
// TLS connection itself, with a certificate from its own CA that only those
// tools trust, and forwards each request to the real host with the
// integration's credential in place of the client's. The tools run exactly as
// they would against github.com, so nothing here knows about gh commands.
// The storage hosts those tools are redirected to (logs, artifacts, release
// assets) are tunnelled unread, on port 443 and only to a public address;
// anything else is refused, so a workspace whose own egress is locked down
// cannot reach the internet through llm-server.

type scmForwardProxy struct {
	scm     *scmProxy
	getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// dialTunnel opens a tunnel to a non-intercepted host; replaceable in tests.
	dialTunnel func(ctx context.Context, address string) (net.Conn, error)
}

func newScmForwardProxy(scm *scmProxy, getCert func(*tls.ClientHelloInfo) (*tls.Certificate, error)) *scmForwardProxy {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: scmTunnelDialControl}
	return &scmForwardProxy{scm: scm, getCert: getCert, dialTunnel: func(ctx context.Context, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, "tcp", address)
	}}
}

// scmTunnelHostSuffixes are the hosts gh, glab and git are redirected to for
// downloads: GitHub's content and Actions storage (logs and artifacts live in
// Azure blob storage) and GitLab's CDN and object storage.
var scmTunnelHostSuffixes = []string{
	".githubusercontent.com",
	".github.com",
	".githubassets.com",
	".blob.core.windows.net",
	".gitlab.com",
	".gitlab-static.net",
	".storage.googleapis.com",
}

// scmTunnelAllowed reports whether a CONNECT target outside the intercepted
// hosts may be tunnelled.
func scmTunnelAllowed(host, port string) bool {
	if port != "443" {
		return false
	}
	for _, suffix := range scmTunnelHostSuffixes {
		if host == strings.TrimPrefix(suffix, ".") || strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

// carrierGradeNAT (100.64.0.0/10) is not private by Go's definition, but
// cloud metadata services live there on some providers.
var carrierGradeNAT = &net.IPNet{IP: net.IPv4(100, 64, 0, 0).To4(), Mask: net.CIDRMask(10, 32)}

// scmTunnelDialControl allows a tunnel only to a public address. Checked on
// the resolved address, so a name that points at a private one is refused too.
func scmTunnelDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("scm proxy: dial %s: %w", address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || carrierGradeNAT.Contains(ip) {
		return fmt.Errorf("scm proxy: refusing to tunnel to %s", host)
	}
	return nil
}

func (f *scmForwardProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		scmProxyError(w, http.StatusMethodNotAllowed, "this port is an HTTPS proxy (CONNECT) for gh, glab and git")
		return
	}
	ctx, claims, err := authorizeScmToken(r, proxyAuthToken(r))
	if err != nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="nudgebee"`)
		scmProxyError(w, http.StatusProxyAuthRequired, err.Error())
		return
	}
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil {
		scmProxyError(w, http.StatusBadRequest, "CONNECT needs host:port")
		return
	}
	host = strings.ToLower(host)
	provider, intercepted := workspace.ScmInterceptedHosts[host]
	logger := slog.Default().With("host", host, "account_id", claims.AccountId, "write", claims.Scm.Write)

	var upstream net.Conn
	if !intercepted || port != "443" {
		if !scmTunnelAllowed(host, port) {
			logger.Info("scm proxy: tunnel refused, host not allowed", "port", port)
			scmProxyError(w, http.StatusForbidden, "gh, glab and git may only reach GitHub and GitLab through this proxy, not "+r.Host)
			return
		}
		if upstream, err = f.dialTunnel(r.Context(), r.Host); err != nil {
			logger.Info("scm proxy: tunnel refused", "error", err)
			scmProxyError(w, http.StatusBadGateway, "cannot connect to "+r.Host)
			return
		}
		defer func() { _ = upstream.Close() }()
		logger.Info("scm proxy: tunnel")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		scmProxyError(w, http.StatusInternalServerError, "connection cannot be taken over")
		return
	}
	conn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		return
	}
	client := net.Conn(&bufferedConn{Conn: conn, r: buf.Reader})
	if upstream != nil {
		tunnel(client, upstream)
		return
	}
	f.intercept(client, ctx, claims, host, provider, logger)
}

// proxyAuthToken is the password of a Basic Proxy-Authorization header: the
// command's execution token (the wrappers put it in the proxy URL).
func proxyAuthToken(r *http.Request) string {
	auth := r.Header.Get("Proxy-Authorization")
	if !strings.HasPrefix(auth, "Basic ") {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(auth[len("Basic "):]))
	if err != nil {
		return ""
	}
	_, password, _ := strings.Cut(string(raw), ":")
	return password
}

// intercept serves the client's TLS connection for an intercepted host:
// every request on it goes to that host with the integration's credential.
func (f *scmForwardProxy) intercept(conn net.Conn, ctx *security.RequestContext, claims *workspace.WorkspaceTokenClaims, host, provider string, logger *slog.Logger) {
	tlsConn := tls.Server(conn, &tls.Config{GetCertificate: f.getCert, MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}})
	hsCtx, cancel := context.WithTimeout(ctx.GetContext(), 10*time.Second)
	err := tlsConn.HandshakeContext(hsCtx)
	cancel()
	if err != nil {
		logger.Info("scm proxy: client TLS handshake failed", "error", err)
		return
	}
	cred := f.credential(ctx, claims, host, provider, logger)
	srv := &http.Server{
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.forward(w, r, claims, host, provider, cred, logger)
		}),
	}
	_ = srv.Serve(newOneConnListener(tlsConn))
}

// scmCredential is the integration's token for an intercepted host's
// provider, or nil when the command has none (it then reaches the host as an
// anonymous client, as it would with no token).
type scmCredential struct {
	token string
}

func (f *scmForwardProxy) credential(ctx *security.RequestContext, claims *workspace.WorkspaceTokenClaims, host, provider string, logger *slog.Logger) *scmCredential {
	binding := claims.Scm.Binding(provider)
	if binding == nil {
		return nil
	}
	up, err := f.scm.resolve(ctx, claims.AccountId, provider, binding)
	if err != nil {
		logger.Warn("scm proxy: integration unavailable", "error", err)
		return nil
	}
	// A self-hosted integration's token belongs to its own server, never to
	// github.com or gitlab.com.
	if !up.publicHost {
		logger.Info("scm proxy: integration is self-hosted; no credential for " + host)
		return nil
	}
	return &scmCredential{token: up.token}
}

func (f *scmForwardProxy) forward(w http.ResponseWriter, r *http.Request, claims *workspace.WorkspaceTokenClaims, host, provider string, cred *scmCredential, logger *slog.Logger) {
	logger = logger.With("method", r.Method, "path", r.URL.Path)
	if !claims.Scm.Write {
		if readOnly, reason := scmInterceptReadOnly(r, host); !readOnly {
			logger.Info("scm proxy: refused a change in a read-only call", "reason", reason)
			scmProxyError(w, http.StatusForbidden, "This command was not approved to change anything ("+reason+"). Ask for approval to make the change, or use a read-only command.")
			return
		}
	}
	git := isGitHTTPPath(host, r.URL.Path)
	rp := &httputil.ReverseProxy{
		Transport: f.scm.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL = &url.URL{Scheme: "https", Host: host, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
			pr.Out.Host = host
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("PRIVATE-TOKEN")
			pr.Out.Header.Del("JOB-TOKEN")
			pr.Out.Header.Del("Cookie")
			if cred == nil {
				return
			}
			switch {
			case git && provider == workspace.ScmProviderGithub:
				pr.Out.SetBasicAuth("x-access-token", cred.token)
			case git:
				pr.Out.SetBasicAuth("oauth2", cred.token)
			case provider == workspace.ScmProviderGithub:
				pr.Out.Header.Set("Authorization", "token "+cred.token)
			default:
				pr.Out.Header.Set("PRIVATE-TOKEN", cred.token)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			logger.Info("scm proxy: call", "status", resp.StatusCode, "credential", cred != nil)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			logger.Warn("scm proxy: upstream call failed", "error", err)
			scmProxyError(w, http.StatusBadGateway, "could not reach "+host)
		},
	}
	rp.ServeHTTP(w, r)
}

// isGitHTTPPath reports a git smart-HTTP request (clone, fetch, push), which
// takes the token as a Basic password rather than an API header. Git is
// served by github.com and gitlab.com outside their /api/ paths, so an API
// path that merely ends like a git one (an encoded file name) is not one.
func isGitHTTPPath(host, path string) bool {
	if (host != "github.com" && host != "gitlab.com") || strings.HasPrefix(path, "/api/") {
		return false
	}
	return strings.HasSuffix(path, "/info/refs") || strings.HasSuffix(path, "/git-upload-pack") || strings.HasSuffix(path, "/git-receive-pack")
}

// scmInterceptReadOnly reports whether a call only reads: GET/HEAD/OPTIONS
// except a push's ref advertisement, a git fetch (git-upload-pack), or a POST
// to the GraphQL endpoint, which is passed through uninspected for now.
func scmInterceptReadOnly(r *http.Request, host string) (bool, string) {
	path := r.URL.Path
	git := isGitHTTPPath(host, path)
	if git && (strings.HasSuffix(path, "/git-receive-pack") ||
		(strings.HasSuffix(path, "/info/refs") && r.URL.Query().Get("service") == "git-receive-pack")) {
		return false, "git push"
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true, ""
	}
	if r.Method == http.MethodPost {
		if git && strings.HasSuffix(path, "/git-upload-pack") {
			return true, ""
		}
		if (host == "api.github.com" && path == "/graphql") || (host == "gitlab.com" && path == "/api/graphql") {
			return true, ""
		}
	}
	return false, r.Method + " request"
}

// tunnel copies bytes both ways and closes both connections when either side
// finishes, so a stalled server cannot hold a connection open after the
// client is gone (TLS never relies on half-closed connections).
func tunnel(client, upstream net.Conn) {
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go cp(upstream, client)
	go cp(client, upstream)
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

// bufferedConn reads first what the HTTP server already buffered after the
// CONNECT request.
type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// oneConnListener hands one connection to an http.Server, then reports
// closed once that connection is closed.
type oneConnListener struct {
	conn net.Conn
	done chan struct{}
	once sync.Once
	used bool
}

func newOneConnListener(conn net.Conn) *oneConnListener {
	l := &oneConnListener{done: make(chan struct{})}
	l.conn = &closeNotifyConn{Conn: conn, closed: func() { l.once.Do(func() { close(l.done) }) }}
	return l
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	if !l.used {
		l.used = true
		return l.conn, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }

type closeNotifyConn struct {
	net.Conn
	closed func()
}

func (c *closeNotifyConn) Close() error {
	err := c.Conn.Close()
	c.closed()
	return err
}
