package api

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/security"
	"nudgebee/llm/workspace"
)

// testProxyCA signs a certificate for whatever name a client asks for, as the
// proxy's CA does for its own and the intercepted names.
func testProxyCA(t *testing.T) (func(*tls.ClientHelloInfo) (*tls.Certificate, error), *x509.CertPool) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	ca, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	var mu sync.Mutex
	leaves := map[string]*tls.Certificate{}
	return func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		name := hello.ServerName
		if c := leaves[name]; c != nil {
			return c, nil
		}
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		leaf := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
		if name == "" {
			leaf.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		} else {
			leaf.DNSNames = []string{name}
		}
		d, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
		if err != nil {
			return nil, err
		}
		c := &tls.Certificate{Certificate: [][]byte{d}, PrivateKey: key}
		leaves[name] = c
		return c, nil
	}, pool
}

type seenRequest struct {
	host, method, path, auth, privateToken string
}

// forwardProxyFixture runs the forward proxy against one local upstream that
// stands in for every intercepted host, and returns a client configured as
// the workspace wrappers configure gh.
type forwardProxyFixture struct {
	seen   []seenRequest
	mu     sync.Mutex
	up     *scmUpstream
	upErr  error
	proxy  *url.URL
	caPool *x509.CertPool
}

func newForwardProxyFixture(t *testing.T) *forwardProxyFixture {
	t.Helper()
	fx := &forwardProxyFixture{up: &scmUpstream{token: "real-token", publicHost: true}}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fx.mu.Lock()
		fx.seen = append(fx.seen, seenRequest{r.Host, r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), r.Header.Get("PRIVATE-TOKEN")})
		fx.mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(upstream.Close)
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // local test upstream
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
		},
	}
	scm := &scmProxy{transport: transport, resolve: func(*security.RequestContext, *workspace.WorkspaceTokenClaims, string, *workspace.ScmBinding) (*scmUpstream, error) {
		return fx.up, fx.upErr
	}}
	getCert, pool := testProxyCA(t)
	fp := newScmForwardProxy(scm, getCert)
	srv := httptest.NewUnstartedServer(fp)
	srv.TLS = &tls.Config{GetCertificate: getCert, NextProtos: []string{"http/1.1"}}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	fx.proxy, _ = url.Parse(srv.URL)
	// The proxy's own listener presents httptest's certificate (no SNI for
	// 127.0.0.1); intercepted hosts get the test CA's.
	pool.AddCert(srv.Certificate())
	fx.caPool = pool
	return fx
}

func (fx *forwardProxyFixture) client(token string) *http.Client {
	p := *fx.proxy
	if token != "" {
		p.User = url.UserPassword("nb", token)
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(&p),
		TLSClientConfig: &tls.Config{RootCAs: fx.caPool},
	}}
}

func (fx *forwardProxyFixture) do(t *testing.T, c *http.Client, method, rawURL, auth string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, strings.NewReader("{}"))
	require.NoError(t, err)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (fx *forwardProxyFixture) last() seenRequest {
	fx.mu.Lock()
	defer fx.mu.Unlock()
	if len(fx.seen) == 0 {
		return seenRequest{}
	}
	return fx.seen[len(fx.seen)-1]
}

func TestForwardProxyNeedsTheCommandToken(t *testing.T) {
	fx := newForwardProxyFixture(t)
	_ = scmToken(t, &workspace.ScmClaims{Github: ghAcme})
	for _, token := range []string{"", "not-a-jwt"} {
		code, body := fx.do(t, fx.client(token), http.MethodGet, "https://api.github.com/user", "")
		assert.NotEqual(t, http.StatusOK, code, token)
		assert.Contains(t, body, "Proxy Authentication Required", token)
	}
	assert.Empty(t, fx.seen)
}

func TestForwardProxyAddsTheIntegrationCredential(t *testing.T) {
	fx := newForwardProxyFixture(t)
	c := fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme, Gitlab: glAcme}))
	cases := []struct {
		url, wantAuth, wantPrivate string
	}{
		{"https://api.github.com/repos/o/r?per_page=5", "token real-token", ""},
		{"https://github.com/o/r.git/info/refs?service=git-upload-pack", "Basic " + basic("x-access-token", "real-token"), ""},
		{"https://raw.githubusercontent.com/o/r/main/README.md", "token real-token", ""},
		{"https://gitlab.com/api/v4/projects", "", "real-token"},
		{"https://gitlab.com/g/p.git/info/refs?service=git-upload-pack", "Basic " + basic("oauth2", "real-token"), ""},
	}
	for _, tc := range cases {
		code, body := fx.do(t, c, http.MethodGet, tc.url, "token the-command-jwt")
		require.Equal(t, http.StatusOK, code, tc.url+": "+body)
		got := fx.last()
		u, _ := url.Parse(tc.url)
		assert.Equal(t, u.RequestURI(), got.path, tc.url)
		assert.Equal(t, tc.wantAuth, got.auth, "the client's token is replaced: "+tc.url)
		assert.Equal(t, tc.wantPrivate, got.privateToken, tc.url)
	}
}

func basic(user, pass string) string {
	req, _ := http.NewRequest(http.MethodGet, "https://x", nil)
	req.SetBasicAuth(user, pass)
	return strings.TrimPrefix(req.Header.Get("Authorization"), "Basic ")
}

func TestForwardProxyReadOnlyGate(t *testing.T) {
	fx := newForwardProxyFixture(t)
	read := fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme}))
	write := fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme, Write: true}))
	cases := []struct {
		method, url string
		readAllowed bool
	}{
		{http.MethodGet, "https://api.github.com/repos/o/r", true},
		{http.MethodPost, "https://api.github.com/graphql", true},
		{http.MethodPost, "https://github.com/o/r.git/git-upload-pack", true},
		{http.MethodPost, "https://api.github.com/repos/o/r/issues/1/comments", false},
		{http.MethodDelete, "https://api.github.com/repos/o/r", false},
		{http.MethodGet, "https://github.com/o/r.git/info/refs?service=git-receive-pack", false},
		{http.MethodPost, "https://github.com/o/r.git/git-receive-pack", false},
		// An API write whose (decoded) path only ends like a git endpoint.
		{http.MethodPost, "https://gitlab.com/api/v4/projects/1/repository/files/dir%2Fgit-upload-pack", false},
		{http.MethodPost, "https://api.github.com/repos/o/r/contents/x/git-upload-pack", false},
	}
	for _, tc := range cases {
		before := len(fx.seen)
		code, body := fx.do(t, read, tc.method, tc.url, "")
		if tc.readAllowed {
			assert.Equal(t, http.StatusOK, code, tc.method+" "+tc.url)
		} else {
			assert.Equal(t, http.StatusForbidden, code, tc.method+" "+tc.url)
			assert.Contains(t, body, "not approved to change anything")
			assert.Len(t, fx.seen, before, "a refused call never reaches GitHub")
		}
		code, _ = fx.do(t, write, tc.method, tc.url, "")
		assert.Equal(t, http.StatusOK, code, "an approved write passes: "+tc.method+" "+tc.url)
	}
}

func TestForwardProxyAddsNoCredentialWithoutAPublicIntegration(t *testing.T) {
	fx := newForwardProxyFixture(t)

	// No GitLab binding: gitlab.com is reached anonymously.
	code, _ := fx.do(t, fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme})), http.MethodGet, "https://gitlab.com/api/v4/projects", "Bearer jwt")
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, seenRequest{host: "gitlab.com", method: http.MethodGet, path: "/api/v4/projects"}, fx.last())

	// A self-hosted integration's token is never sent to github.com.
	fx.up = &scmUpstream{token: "ghe-token", publicHost: false}
	code, _ = fx.do(t, fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme})), http.MethodGet, "https://api.github.com/user", "token jwt")
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, fx.last().auth)

	// An integration that cannot be resolved: anonymous, not an error.
	fx.up, fx.upErr = nil, fmt.Errorf("gone")
	code, _ = fx.do(t, fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme})), http.MethodGet, "https://api.github.com/user", "")
	require.Equal(t, http.StatusOK, code)
	assert.Empty(t, fx.last().auth)
}

func TestForwardProxyTunnelsOnlyToPublicAddresses(t *testing.T) {
	fx := newForwardProxyFixture(t)
	local := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "internal") }))
	t.Cleanup(local.Close)
	code, body := fx.do(t, fx.client(scmToken(t, &workspace.ScmClaims{Github: ghAcme})), http.MethodGet, local.URL, "")
	assert.NotEqual(t, http.StatusOK, code)
	assert.NotContains(t, body, "internal", "a command cannot reach a private address through llm-server")

	for target, allowed := range map[[2]string]bool{
		{"objects.githubusercontent.com", "443"}: true, {"productionresultssa1.blob.core.windows.net", "443"}: true,
		{"storage.googleapis.com", "443"}: true, {"gitlab.com", "443"}: true,
		{"objects.githubusercontent.com", "22"}: false, {"example.com", "443"}: false, {"githubusercontent.com.evil.example", "443"}: false,
		{"evilgithub.com", "443"}: false, {"evilstorage.googleapis.com", "443"}: false,
	} {
		assert.Equal(t, allowed, scmTunnelAllowed(target[0], target[1]), target)
	}

	for addr, allowed := range map[string]bool{
		"140.82.112.3:443": true, "8.8.8.8:443": true,
		"127.0.0.1:443": false, "10.1.2.3:443": false, "172.16.0.1:443": false, "192.168.1.1:443": false,
		"169.254.169.254:80": false, "[::1]:443": false, "[fd00::1]:443": false, "0.0.0.0:443": false,
		"100.100.100.200:80": false,
	} {
		err := scmTunnelDialControl("tcp", addr, nil)
		assert.Equal(t, allowed, err == nil, addr)
	}
}
