package v1alpha1

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	gopath "path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/endpoints/request"
	"k8s.io/apiserver/pkg/registry/rest"
	"k8s.io/apiserver/pkg/util/feature"
	clientgorest "k8s.io/client-go/rest"
	"k8s.io/component-base/featuregate"
	k8stesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/pointer"
	kmapi "kmodules.xyz/client-go/api/v1"
	contextutil "sigs.k8s.io/apiserver-runtime/pkg/util/context"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	authv1alpha1 "github.com/kluster-manager/cluster-auth/apis/authentication/v1alpha1"
	"github.com/kluster-manager/cluster-gateway/pkg/config"
	"github.com/kluster-manager/cluster-gateway/pkg/featuregates"
	"github.com/kluster-manager/cluster-gateway/pkg/util/singleton"
)

func TestProxyHandler(t *testing.T) {
	cases := []struct {
		name            string
		parent          *fakeParentStorage
		featureGate     featuregate.Feature
		objName         string
		inputOption     *ClusterGatewayProxyOptions
		reqInfo         request.RequestInfo
		query           string
		expectedQuery   string
		endpointPath    string
		expectedFailure bool
		errorAssertFunc func(t *testing.T, err error)
	}{
		{
			name: "normal proxy should work",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "myToken",
							},
						},
					},
				},
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
		{
			name: "not found",
			parent: &fakeParentStorage{
				err: apierrors.NewNotFound(schema.GroupResource{}, ""),
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
			expectedFailure: true,
			errorAssertFunc: func(t *testing.T, err error) {
				assert.True(t, strings.HasPrefix(err.Error(), "no such cluster"))
			},
		},
		{
			name: "normal proxy with sub-path in endpoint should work",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "myToken",
							},
						},
					},
				},
			},
			endpointPath: "/extra",
			objName:      "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
		{
			name: "normal proxy with query in endpoint should work",
			parent: &fakeParentStorage{
				obj: &ClusterGateway{
					ObjectMeta: metav1.ObjectMeta{
						Name: "myName",
					},
					Spec: ClusterGatewaySpec{
						Access: ClusterAccess{
							Credential: &ClusterAccessCredential{
								Type:                CredentialTypeServiceAccountToken,
								ServiceAccountToken: "myToken",
							},
						},
					},
				},
			},
			objName: "myName",
			inputOption: &ClusterGatewayProxyOptions{
				Path: "/abc",
			},
			query:         "__dryRun=All&fieldValidation=Strict",
			expectedQuery: "dryRun=All&fieldValidation=Strict",
			reqInfo: request.RequestInfo{
				Verb: "get",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// These cases exercise proxying and query escaping, not identity
			// exchange; disable impersonation (on by default) so the handler does
			// not try to resolve a user from the httptest request context.
			k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, featuregates.ClientIdentityPenetration, false)
			if len(c.featureGate) > 0 {
				k8stesting.SetFeatureGateDuringTest(t, feature.DefaultMutableFeatureGate, c.featureGate, true)
			}
			text := "ok"
			var receivingReq *http.Request
			endpointSvr := httptest.NewTLSServer(http.HandlerFunc(func(resp http.ResponseWriter, req *http.Request) {
				resp.WriteHeader(200)
				resp.Write([]byte(text))
				receivingReq = req
			}))
			defer endpointSvr.Close()
			if c.parent.obj != nil {
				c.parent.obj.Spec.Access.Endpoint = &ClusterEndpoint{
					Type: ClusterEndpointTypeConst,
					Const: &ClusterEndpointConst{
						Address:  endpointSvr.URL + c.endpointPath,
						Insecure: pointer.Bool(true),
					},
				}
			}

			ctx := context.TODO()
			ctx = contextutil.WithParentStorage(ctx, c.parent)
			ctx = request.WithRequestInfo(ctx, &c.reqInfo)

			gwProxy := &ClusterGatewayProxy{}
			handler, err := gwProxy.Connect(ctx, c.objName, c.inputOption, nil)
			if c.expectedFailure {
				if c.errorAssertFunc != nil {
					c.errorAssertFunc(t, err)
				}
				return
			}
			require.NoError(t, err)
			svr := httptest.NewServer(handler)
			defer svr.Close()
			path := "/foo"
			targetPath := apiPrefix + c.objName + apiSuffix + path
			resp, err := svr.Client().Get(svr.URL + targetPath + "?" + c.query)
			assert.NoError(t, err)
			data, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			assert.Equal(t, text, string(data))
			assert.Equal(t, 200, resp.StatusCode)
			assert.Equal(t, gopath.Join(c.endpointPath, path), receivingReq.URL.Path)
			assert.Equal(t, c.expectedQuery, receivingReq.URL.RawQuery)
		})
	}
}

var _ rest.Storage = &fakeParentStorage{}
var _ rest.Getter = &fakeParentStorage{}

type fakeParentStorage struct {
	obj *ClusterGateway
	err error
}

func (f *fakeParentStorage) New() runtime.Object {
	return f.obj
}

func (f *fakeParentStorage) Destroy() {}

func (f *fakeParentStorage) Get(ctx context.Context, name string, options *metav1.GetOptions) (runtime.Object, error) {
	return f.obj, f.err
}

var _ rest.Responder = &fakeResponder{}

type fakeResponder struct {
	receivingCode int
	receivingObj  runtime.Object
	receivingErr  error
}

func (f *fakeResponder) Object(statusCode int, obj runtime.Object) {
	f.receivingCode = statusCode
	f.receivingObj = obj
}

func (f *fakeResponder) Error(err error) {
	f.receivingErr = err
}

func TestGetImpersonationConfig(t *testing.T) {
	baseReq, err := http.NewRequest(http.MethodGet, "", nil)
	require.NoError(t, err)
	base := context.Background()

	// The fall-through path looks up an Account via the singleton client; back it
	// with a fake client that has no accounts so the lookup returns NotFound and
	// the user's own identity is impersonated.
	scheme := runtime.NewScheme()
	require.NoError(t, authv1alpha1.AddToScheme(scheme))
	singleton.SetClient(ctrlfake.NewClientBuilder().WithScheme(scheme).Build())

	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{
		Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "name-matcher",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{User: pointer.String("test")},
				Target: &IdentityExchangerTarget{User: "global"},
			}}},
		},
	}

	h := &proxyHandler{clusterGateway: &ClusterGateway{Spec: ClusterGatewaySpec{ProxyConfig: &ClusterGatewayProxyConfiguration{
		Spec: ClusterGatewayProxyConfigurationSpec{
			ClientIdentityExchanger: ClientIdentityExchanger{Rules: []ClientIdentityExchangeRule{{
				Name:   "group-matcher",
				Type:   StaticMappingIdentityExchanger,
				Source: &IdentityExchangerSource{Group: pointer.String("group")},
				Target: &IdentityExchangerTarget{User: "local"},
			}}},
		},
	}}}}

	imp := func(ctx context.Context) clientgorest.ImpersonationConfig {
		cfg, err := h.getImpersonationConfig(baseReq.WithContext(ctx))
		require.NoError(t, err)
		return cfg
	}

	ctx := request.WithUser(base, &user.DefaultInfo{Name: "test", Groups: []string{"group"}})
	require.Equal(t, clientgorest.ImpersonationConfig{UserName: "local"}, imp(ctx))

	ctx = request.WithUser(base, &user.DefaultInfo{Name: "test", Groups: []string{"group-test"}})
	require.Equal(t, clientgorest.ImpersonationConfig{UserName: "global"}, imp(ctx))

	// No rule and no Account: the user's name passes through, but not their hub groups.
	ctx = request.WithUser(base, &user.DefaultInfo{Name: "tester", Groups: []string{"group-test"}})
	require.Equal(t, clientgorest.ImpersonationConfig{UserName: "tester", Extra: map[string][]string{}}, imp(ctx))
}

const clusterAuthNS = "open-cluster-management-cluster-auth"

// accountsClient backs the Account lookups with a fake client that has the Account ace.user.2
// (groups for org 3) and the impersonator index the apiserver registers.
func accountsClient(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, authv1alpha1.AddToScheme(scheme))
	ac := &authv1alpha1.Account{
		ObjectMeta: metav1.ObjectMeta{Name: "ace.user.2"},
		Spec: authv1alpha1.AccountSpec{
			Username: "ace.user.2",
			UID:      "2",
			Groups:   map[string][]string{"3": {"org3-group"}},
		},
		Status: authv1alpha1.AccountStatus{ServiceAccountRef: &corev1.LocalObjectReference{Name: "ace.user.2"}},
	}
	singleton.SetClient(ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(ac).
		WithIndex(&authv1alpha1.Account{}, ImpersonatorKey, func(o client.Object) []string {
			if ref := o.(*authv1alpha1.Account).Status.ServiceAccountRef; ref != nil {
				return []string{ref.Name}
			}
			return nil
		}).Build())
	old := config.ClusterAuthNamespace
	config.ClusterAuthNamespace = clusterAuthNS
	t.Cleanup(func() { config.ClusterAuthNamespace = old })
}

func TestGetImpersonationConfigDropsHubGroups(t *testing.T) {
	accountsClient(t)
	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{}
	h := &proxyHandler{clusterGateway: &ClusterGateway{}}
	baseReq := httptest.NewRequest(http.MethodGet, "/", nil)

	for _, c := range []struct {
		name     string
		user     user.Info
		expected clientgorest.ImpersonationConfig
		err      string
	}{
		{
			name:     "hub admin loses system:masters",
			user:     &user.DefaultInfo{Name: "kubernetes-admin", Groups: []string{"system:masters", "system:authenticated"}},
			expected: clientgorest.ImpersonationConfig{UserName: "kubernetes-admin", Groups: []string{"system:authenticated"}, Extra: map[string][]string{}},
		},
		{
			name:     "identity provider groups are dropped",
			user:     &user.DefaultInfo{Name: "alice", UID: "u1", Groups: []string{"devs", "kubeadm:cluster-admins"}},
			expected: clientgorest.ImpersonationConfig{UserName: "alice", UID: "u1", Extra: map[string][]string{}},
		},
		{
			name: "service account keeps its own groups only",
			user: &user.DefaultInfo{Name: "system:serviceaccount:kube-system:foo", Groups: []string{
				"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated",
				"system:masters", "system:serviceaccounts:other",
			}},
			expected: clientgorest.ImpersonationConfig{
				UserName: "system:serviceaccount:kube-system:foo",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:kube-system", "system:authenticated"},
				Extra:    map[string][]string{},
			},
		},
		{
			name: "platform user with an Account gets the Account's groups, not the requested ones",
			user: &user.DefaultInfo{Name: "ace.user.2", Groups: []string{"system:masters"}, Extra: map[string][]string{kmapi.AceOrgIDKey: {"3"}}},
			expected: clientgorest.ImpersonationConfig{
				UserName: "ace.user.2", UID: "2",
				Groups: []string{"org3-group", "ace.org.3"},
				Extra:  map[string][]string{kmapi.AceOrgIDKey: {"3"}},
			},
		},
		{
			name: "platform user without an Account is refused",
			user: &user.DefaultInfo{Name: "ace.user.9", Groups: []string{"system:masters"}},
			err:  "no cluster-auth Account for ace.user.9",
		},
		{
			name: "platform user's service account without an Account is refused",
			user: &user.DefaultInfo{Name: "system:serviceaccount:" + clusterAuthNS + ":ace.user.9", Groups: []string{"system:serviceaccounts"}},
			err:  "no cluster-auth Account for service account ace.user.9",
		},
		{
			name: "other service accounts of the cluster-auth namespace pass through",
			user: &user.DefaultInfo{Name: "system:serviceaccount:" + clusterAuthNS + ":cluster-auth", Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + clusterAuthNS, "system:masters"}},
			expected: clientgorest.ImpersonationConfig{
				UserName: "system:serviceaccount:" + clusterAuthNS + ":cluster-auth",
				Groups:   []string{"system:serviceaccounts", "system:serviceaccounts:" + clusterAuthNS},
				Extra:    map[string][]string{},
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := h.getImpersonationConfig(baseReq.WithContext(request.WithUser(context.Background(), c.user)))
			if c.err != "" {
				require.EqualError(t, err, c.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, c.expected, cfg)
		})
	}
}

func TestProxyHandlerRefusesRevokedPlatformUser(t *testing.T) {
	accountsClient(t)
	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{}
	called := false
	endpointSvr := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { called = true }))
	defer endpointSvr.Close()
	responder := &fakeResponder{}
	finished := 0
	h := &proxyHandler{
		parentName:  "spoke1",
		path:        "/api",
		impersonate: true,
		responder:   responder,
		finishFunc:  func(code int) { finished = code },
		clusterGateway: &ClusterGateway{
			ObjectMeta: metav1.ObjectMeta{Name: "spoke1"},
			Spec: ClusterGatewaySpec{Access: ClusterAccess{
				Credential: &ClusterAccessCredential{Type: CredentialTypeServiceAccountToken, ServiceAccountToken: "token"},
				Endpoint:   &ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{Address: endpointSvr.URL, Insecure: pointer.Bool(true)}},
			}},
		},
	}
	req := httptest.NewRequest(http.MethodGet, apiPrefix+"spoke1"+apiSuffix+"/api", nil)
	req = req.WithContext(request.WithUser(req.Context(), &user.DefaultInfo{Name: "ace.user.9", Groups: []string{"system:masters"}}))
	h.ServeHTTP(httptest.NewRecorder(), req)
	require.True(t, apierrors.IsForbidden(responder.receivingErr), "%v", responder.receivingErr)
	require.False(t, called, "the request must not reach the cluster")
	require.Equal(t, http.StatusForbidden, finished, "the proxy metrics see the refusal")
}

// The managed cluster receives only the allowed groups in the impersonation headers.
func TestProxyHandlerSendsOnlyPassthroughGroups(t *testing.T) {
	accountsClient(t)
	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{}
	var got http.Header
	endpointSvr := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer endpointSvr.Close()
	h := &proxyHandler{
		parentName:  "spoke1",
		path:        "/api",
		impersonate: true,
		responder:   &fakeResponder{},
		finishFunc:  func(int) {},
		clusterGateway: &ClusterGateway{
			ObjectMeta: metav1.ObjectMeta{Name: "spoke1"},
			Spec: ClusterGatewaySpec{Access: ClusterAccess{
				Credential: &ClusterAccessCredential{Type: CredentialTypeServiceAccountToken, ServiceAccountToken: "token"},
				Endpoint:   &ClusterEndpoint{Type: ClusterEndpointTypeConst, Const: &ClusterEndpointConst{Address: endpointSvr.URL, Insecure: pointer.Bool(true)}},
			}},
		},
	}
	req := httptest.NewRequest(http.MethodGet, apiPrefix+"spoke1"+apiSuffix+"/api", nil)
	req = req.WithContext(request.WithUser(req.Context(), &user.DefaultInfo{Name: "kubernetes-admin", Groups: []string{"system:masters", "system:authenticated"}}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "kubernetes-admin", got.Get("Impersonate-User"))
	require.Equal(t, []string{"system:authenticated"}, got.Values("Impersonate-Group"))
}

// A failed Account lookup refuses a platform identity, as a missing Account does.
func TestGetImpersonationConfigLookupError(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, authv1alpha1.AddToScheme(scheme))
	// No impersonator index: listing by it fails.
	singleton.SetClient(ctrlfake.NewClientBuilder().WithScheme(scheme).Build())
	old := config.ClusterAuthNamespace
	config.ClusterAuthNamespace = clusterAuthNS
	t.Cleanup(func() { config.ClusterAuthNamespace = old })
	GlobalClusterGatewayProxyConfiguration = &ClusterGatewayProxyConfiguration{}
	h := &proxyHandler{clusterGateway: &ClusterGateway{}}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req = req.WithContext(request.WithUser(req.Context(), &user.DefaultInfo{Name: "system:serviceaccount:" + clusterAuthNS + ":ace.user.2"}))
	_, err := h.getImpersonationConfig(req)
	require.EqualError(t, err, "no cluster-auth Account for service account ace.user.2")
}
