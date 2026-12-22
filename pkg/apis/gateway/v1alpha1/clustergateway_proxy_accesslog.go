/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"bufio"
	"bytes"
	"net"
	"net/http"
	"net/url"
	gopath "path"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apiserver/pkg/audit"
	"k8s.io/apiserver/pkg/endpoints/request"
	restclient "k8s.io/client-go/rest"
	"k8s.io/klog/v2"
)

// healthProbeLogLevel keeps successful health probes out of the default log: the addon manager
// probes /healthz of every cluster through this proxy about once a second.
const healthProbeLogLevel = 4

// logAccess writes one line for a proxied request.
//
// The line must never carry a credential: it takes no header except the audit ID, and no body,
// query parameter or user extra. Exec commands and application tokens travel in those.
func (p *proxyHandler) logAccess(req *http.Request, impersonated restclient.ImpersonationConfig, status int, latency time.Duration) {
	var userName string
	var groups []string
	if u, ok := request.UserFrom(req.Context()); ok {
		userName, groups = u.GetName(), u.GetGroups()
	}
	verb, path := accessLogTarget(req.Method, strings.TrimPrefix(req.URL.Path, apiPrefix+p.parentName+apiSuffix), req.URL.Query())

	var level klog.Level
	if req.Method == http.MethodGet && path == "/healthz" && status == http.StatusOK {
		level = healthProbeLogLevel
	}
	klog.V(level).InfoS("Proxied request",
		"user", userName,
		"groups", groups,
		"impersonatedUser", impersonated.UserName,
		"impersonatedGroups", impersonated.Groups,
		"cluster", p.parentName,
		"verb", verb,
		"path", path,
		"status", status,
		"auditID", audit.GetAuditIDTruncated(req.Context()),
		"latency", latency,
	)
}

// accessLogTarget returns the Kubernetes verb and the path of a request as the managed cluster
// sees them, in a form that is safe to log.
func accessLogTarget(method, path string, query url.Values) (string, string) {
	path = gopath.Join("/", path)
	// Parse with the watch parameter only: the parser logs a whole query that it cannot decode.
	watch := url.Values{}
	if v, ok := query["watch"]; ok {
		watch["watch"] = v
	}
	factory := request.RequestInfoFactory{
		APIPrefixes:          sets.NewString("api", "apis"),
		GrouplessAPIPrefixes: sets.NewString("api"),
	}
	// The error only says the path is incomplete; info is filled as far as it could be parsed.
	info, _ := factory.NewRequestInfo(&http.Request{Method: method, URL: &url.URL{Path: path, RawQuery: watch.Encode()}})
	// What follows a proxy subresource is an application's own URL, which can carry a token.
	if info.Subresource == "proxy" && len(info.Parts) > 3 {
		path = strings.TrimSuffix(path, strings.Join(info.Parts[3:], "/")) + "..."
	}
	// Escaped, so that a path cannot break the line.
	return info.Verb, (&url.URL{Path: path}).EscapedPath()
}

// errorStatusCode is the status code the apiserver responder writes for err.
func errorStatusCode(err error) int {
	if s, ok := err.(apierrors.APIStatus); ok && s.Status().Code != 0 {
		return int(s.Status().Code)
	}
	return http.StatusInternalServerError
}

// Hijack is used by upgrade requests (exec, attach, port-forward). Their response is written
// straight to the connection instead of through WriteHeader, so the status is read from there.
func (in *proxyResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := in.Hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	return &statusRecordingConn{Conn: conn, writer: in}, rw, nil
}

// statusRecordingConn records the status line of the first write to a hijacked connection.
//
// +k8s:deepcopy-gen=false
// +k8s:openapi-gen=false
type statusRecordingConn struct {
	net.Conn
	writer *proxyResponseWriter
	seen   bool
}

func (c *statusRecordingConn) Write(b []byte) (int, error) {
	if !c.seen {
		c.seen = true
		if f := bytes.Fields(b[:min(len(b), 32)]); len(f) > 1 && bytes.HasPrefix(f[0], []byte("HTTP/")) {
			if code, err := strconv.Atoi(string(f[1])); err == nil {
				c.writer.statusCode = code
			}
		}
	}
	return c.Conn.Write(b)
}
