package v1alpha1

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/authentication/authenticator"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/authorization/authorizerfactory"
	"k8s.io/apiserver/pkg/endpoints/handlers/responsewriters"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/server"
	"k8s.io/apiserver/pkg/util/feature"
	"k8s.io/component-base/featuregate"
	k8stesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/klog/v2"
	"k8s.io/utils/pointer"

	"github.com/kluster-manager/cluster-gateway/pkg/featuregates"
)

// secret marks every value that must not reach the log.
const secret = "s3cr3t"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// captureLog redirects klog, at its default verbosity, into the returned buffer.
func captureLog(t *testing.T) *syncBuffer {
	state := klog.CaptureState()
	t.Cleanup(state.Restore)
	buf := &syncBuffer{}
	klog.LogToStderr(false)
	klog.SetOutput(buf)
	return buf
}

// accessLines returns the access log lines, from the message on.
func accessLines(log *syncBuffer) []string {
	klog.Flush()
	var lines []string
	for _, l := range strings.Split(log.String(), "\n") {
		if i := strings.Index(l, `"Proxied request"`); i >= 0 {
			lines = append(lines, l[i:])
		}
	}
	return lines
}

// writerResponder answers with an error the way the apiserver's connect responder does.
type writerResponder struct{ w http.ResponseWriter }

func (r writerResponder) Object(int, runtime.Object) {}

func (r writerResponder) Error(err error) {
	r.w.WriteHeader(int(responsewriters.ErrorToAPIStatus(err).Code))
}

type testGateway struct {
	*httptest.Server
	// done receives the status recorded for the metrics once a request has been handled.
	done chan int
}

// newTestGateway serves the proxy handler for cluster "c1" at spokeURL behind the handler chain
// the apiserver builds, so that the user, the audit ID and the response writer are the real ones.
func newTestGateway(t *testing.T, spokeURL string) *testGateway {
	k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, featuregate.Feature(featuregates.ClientIdentityPenetration), true)
	global := GlobalClusterGatewayProxyConfiguration
	t.Cleanup(func() { GlobalClusterGatewayProxyConfiguration = global })
	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{
		Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "test",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{User: pointer.String("hub-user")},
				Target: &IdentityExchangerTarget{User: "spoke-user", Groups: []string{"spoke-group"}},
			}}},
		},
	}
	cluster := &ClusterGateway{Spec: ClusterGatewaySpec{Access: ClusterAccess{
		Credential: &ClusterAccessCredential{Type: CredentialTypeServiceAccountToken, ServiceAccountToken: secret + "-spoke-token"},
		Endpoint: &ClusterEndpoint{
			Type:  ClusterEndpointTypeConst,
			Const: &ClusterEndpointConst{Address: spokeURL, Insecure: pointer.Bool(true)},
		},
	}}}

	gw := &testGateway{done: make(chan int, 1)}
	handler := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var code int
		// deferred: a client that aborts a stream ends the handler with a panic
		defer func() { gw.done <- code }()
		(&proxyHandler{
			parentName:     "c1",
			clusterGateway: cluster,
			responder:      writerResponder{w},
			finishFunc:     func(c int) { code = c },
		}).ServeHTTP(w, req)
	})

	cfg := server.NewConfig(serializer.NewCodecFactory(runtime.NewScheme()))
	cfg.FeatureGate = feature.DefaultFeatureGate
	cfg.Authentication.Authenticator = authenticator.RequestFunc(func(*http.Request) (*authenticator.Response, bool, error) {
		return &authenticator.Response{User: &user.DefaultInfo{Name: "hub-user", Groups: []string{"hub-group", "system:authenticated"}}}, true, nil
	})
	cfg.Authorization.Authorizer = authorizerfactory.NewAlwaysAllowAuthorizer()
	cfg.RequestInfoResolver = &request.RequestInfoFactory{APIPrefixes: sets.NewString("api", "apis"), GrouplessAPIPrefixes: sets.NewString("api")}
	cfg.LongRunningFunc = func(*http.Request, *request.RequestInfo) bool { return true }

	gw.Server = httptest.NewUnstartedServer(server.DefaultBuildHandlerChain(handler, cfg))
	gw.EnableHTTP2 = true // as the aggregator calls the gateway; upgrades use HTTP/1.1
	gw.StartTLS()
	t.Cleanup(gw.Close)
	return gw
}

func (gw *testGateway) url(path string) string {
	return gw.URL + apiPrefix + "c1" + apiSuffix + path
}

// wait blocks until a request has been handled and returns the status recorded for the metrics.
func (gw *testGateway) wait(t *testing.T) int {
	select {
	case code := <-gw.done:
		return code
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the proxy handler did not return")
		return 0
	}
}

// assertAccessLine checks that the log holds exactly one access line, with the given values.
func assertAccessLine(t *testing.T, log *syncBuffer, verb, path, status string) {
	lines := accessLines(log)
	require.Len(t, lines, 1, log.String())
	assert.Contains(t, lines[0], `"Proxied request" user="hub-user" groups=["hub-group","system:authenticated"] `+
		`impersonatedUser="spoke-user" impersonatedGroups=["spoke-group"] cluster="c1" `+
		`verb="`+verb+`" path="`+path+`" status=`+status+` auditID="audit-1" latency=`)
	assert.NotContains(t, lines[0], secret)
}

func TestProxyAccessLog(t *testing.T) {
	const pods = "/api/v1/namespaces/ns/pods"
	cases := []struct {
		name   string
		method string
		path   string // as sent, escaped
		query  string
		verb   string
		logged string
	}{
		{"exec", http.MethodPost, pods + "/p/exec", "command=" + secret + "&stdin=true", "create", pods + "/p/exec"},
		{"attach", http.MethodGet, pods + "/p/attach", "container=" + secret, "get", pods + "/p/attach"},
		{"portforward", http.MethodPost, pods + "/p/portforward", "ports=" + secret, "create", pods + "/p/portforward"},
		{"pod proxy", http.MethodGet, pods + "/p/proxy/reset/" + secret, "token=" + secret, "get", pods + "/p/proxy/..."},
		{"service proxy", http.MethodPost, "/api/v1/namespaces/ns/services/https:web:443/proxy/auth/" + secret, "", "create", "/api/v1/namespaces/ns/services/https:web:443/proxy/..."},
		{"node proxy", http.MethodGet, "/api/v1/nodes/n1/proxy/run/" + secret, "cmd=" + secret, "get", "/api/v1/nodes/n1/proxy/..."},
		{"proxy root", http.MethodGet, "/api/v1/namespaces/ns/services/web/proxy", "", "get", "/api/v1/namespaces/ns/services/web/proxy"},
		{"object named proxy", http.MethodGet, "/apis/apps/v1/namespaces/proxy/deployments/proxy", "", "get", "/apis/apps/v1/namespaces/proxy/deployments/proxy"},
		{"undecodable list options", http.MethodGet, "/api/v1/namespaces/ns/secrets", "limit=" + secret, "list", "/api/v1/namespaces/ns/secrets"},
		{"secret create", http.MethodPost, "/api/v1/namespaces/ns/secrets", "fieldManager=" + secret, "create", "/api/v1/namespaces/ns/secrets"},
		{"line break in path", http.MethodGet, "/api/v1/namespaces/ns/configmaps/a%0Ab", "", "get", "/api/v1/namespaces/ns/configmaps/a%0Ab"},
		{"health check of a user", http.MethodPost, "/healthz", "", "post", "/healthz"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var gotURI, gotBody string
			spoke := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				body, _ := io.ReadAll(req.Body)
				gotURI, gotBody = req.URL.RequestURI(), string(body)
				w.WriteHeader(http.StatusAccepted)
				_, _ = w.Write([]byte(secret + "-response"))
			}))
			defer spoke.Close()
			log := captureLog(t)
			gw := newTestGateway(t, spoke.URL)

			target := gw.url(c.path)
			if c.query != "" {
				target += "?" + c.query
			}
			req, err := http.NewRequest(c.method, target, strings.NewReader(secret+"-body"))
			require.NoError(t, err)
			req.Header.Set("Audit-ID", "audit-1")
			req.Header.Set("Authorization", "Bearer "+secret+"-hub-token")
			req.Header.Set("Cookie", "session="+secret)
			resp, err := gw.Client().Do(req)
			require.NoError(t, err)
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)

			// the request and the response pass unchanged
			assert.Equal(t, http.StatusAccepted, resp.StatusCode)
			assert.Equal(t, secret+"-response", string(data))
			assert.Equal(t, http.StatusAccepted, gw.wait(t))
			assert.Equal(t, secret+"-body", gotBody)
			got, err := url.ParseRequestURI(gotURI)
			require.NoError(t, err)
			assert.Equal(t, c.path, got.EscapedPath())
			want, err := url.ParseQuery(c.query)
			require.NoError(t, err)
			assert.Equal(t, want, got.Query())

			assertAccessLine(t, log, c.verb, c.logged, "202")
			assert.NotContains(t, log.String(), secret)
		})
	}
}

func TestProxyAccessLogUpgrade(t *testing.T) {
	const exec = "/api/v1/namespaces/ns/pods/p/exec"
	cases := []struct {
		name     string
		method   string
		protocol string
		verb     string
		status   int // answered by the cluster
	}{
		{"spdy", http.MethodPost, "SPDY/3.1", "create", http.StatusSwitchingProtocols},
		{"websocket", http.MethodGet, "websocket", "get", http.StatusSwitchingProtocols},
		{"refused", http.MethodPost, "SPDY/3.1", "create", http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spoke := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if c.status != http.StatusSwitchingProtocols {
					w.WriteHeader(c.status)
					return
				}
				conn, rw, err := w.(http.Hijacker).Hijack()
				if !assert.NoError(t, err) {
					return
				}
				defer func() { _ = conn.Close() }()
				_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + c.protocol + "\r\n\r\n")
				_ = rw.Flush()
				// echo two lines, to see that both directions stay open
				for i := 0; i < 2; i++ {
					line, err := rw.ReadString('\n')
					if err != nil {
						return
					}
					_, _ = rw.WriteString(line)
					_ = rw.Flush()
				}
			}))
			defer spoke.Close()
			log := captureLog(t)
			gw := newTestGateway(t, spoke.URL)

			req, err := http.NewRequest(c.method, gw.url(exec)+"?command="+secret, nil)
			require.NoError(t, err)
			req.Header.Set("Audit-ID", "audit-1")
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", c.protocol)
			conn, err := tls.Dial("tcp", gw.Listener.Addr().String(), &tls.Config{InsecureSkipVerify: true})
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
			require.NoError(t, req.Write(conn))
			reader := bufio.NewReader(conn)
			resp, err := http.ReadResponse(reader, req)
			require.NoError(t, err)
			require.Equal(t, c.status, resp.StatusCode)

			if c.status == http.StatusSwitchingProtocols {
				for _, line := range []string{secret + "-stdin\n", secret + "-more\n"} {
					_, err = conn.Write([]byte(line))
					require.NoError(t, err)
					echo, err := reader.ReadString('\n')
					require.NoError(t, err)
					assert.Equal(t, line, echo)
				}
			}

			assert.Equal(t, c.status, gw.wait(t))
			assertAccessLine(t, log, c.verb, exec, strconv.Itoa(c.status))
			assert.NotContains(t, log.String(), secret)
		})
	}
}

func TestProxyAccessLogStreaming(t *testing.T) {
	const pods = "/api/v1/namespaces/ns/pods"
	for name, clientAborts := range map[string]bool{"ended by the cluster": false, "aborted by the client": true} {
		t.Run(name, func(t *testing.T) {
			release := make(chan struct{})
			spoke := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				_, _ = w.Write([]byte("one\n"))
				w.(http.Flusher).Flush()
				select {
				case <-release:
					_, _ = w.Write([]byte("two\n"))
				case <-req.Context().Done():
				}
			}))
			defer spoke.Close()
			log := captureLog(t)
			gw := newTestGateway(t, spoke.URL)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, gw.url(pods)+"?watch=true&resourceVersion="+secret, nil)
			require.NoError(t, err)
			req.Header.Set("Audit-ID", "audit-1")
			resp, err := gw.Client().Do(req)
			require.NoError(t, err)
			require.Equal(t, "HTTP/2.0", resp.Proto)
			reader := bufio.NewReader(resp.Body)

			// the first event arrives while the cluster still holds the response open
			line, err := reader.ReadString('\n')
			require.NoError(t, err)
			assert.Equal(t, "one\n", line)
			assert.Empty(t, accessLines(log))

			if clientAborts {
				cancel()
			} else {
				close(release)
				rest, err := io.ReadAll(reader)
				require.NoError(t, err)
				assert.Equal(t, "two\n", string(rest))
			}

			gw.wait(t)
			// Only the access line is checked for the secret: for a stream the client aborts,
			// the apiserver's panic recovery logs the request URI, query included, on its own.
			assertAccessLine(t, log, "watch", pods, "200")
		})
	}
}

func TestProxyAccessLogUnreachableCluster(t *testing.T) {
	spoke := httptest.NewTLSServer(http.NotFoundHandler())
	spoke.Close()
	log := captureLog(t)
	gw := newTestGateway(t, spoke.URL)

	req, err := http.NewRequest(http.MethodGet, gw.url("/api/v1/nodes")+"?labelSelector="+secret, nil)
	require.NoError(t, err)
	req.Header.Set("Audit-ID", "audit-1")
	resp, err := gw.Client().Do(req)
	require.NoError(t, err)

	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Equal(t, http.StatusInternalServerError, gw.wait(t))
	assertAccessLine(t, log, "list", "/api/v1/nodes", "500")
	assert.NotContains(t, log.String(), secret)
}

func TestProxyAccessLogHealthProbe(t *testing.T) {
	for status, logged := range map[int]int{http.StatusOK: 0, http.StatusInternalServerError: 1} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			spoke := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(status)
			}))
			defer spoke.Close()
			log := captureLog(t)
			gw := newTestGateway(t, spoke.URL)

			resp, err := gw.Client().Get(gw.url("/healthz"))
			require.NoError(t, err)
			assert.Equal(t, status, resp.StatusCode)

			gw.wait(t)
			assert.Len(t, accessLines(log), logged)
		})
	}
}
