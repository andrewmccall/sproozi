// Package upstream builds the outgoing HTTP clients of both gateways, the
// shared Kubernetes gateway (cmd/gateway) and the local gateway
// (internal/session/home): the clients to model providers and their sign-in
// and account relays, the ChatGPT refresh endpoint, GitHub and its App
// tokens, packages, egress destinations, MCP servers and the Kubernetes API
// on a workload's behalf. Gateway code builds no http.Transport or
// http.Client anywhere else; TestOutgoingClientsAreBuiltOnlyHere enforces
// that, with the exceptions it lists.
//
// Every client uses the proxy environment variables (HTTPS_PROXY,
// HTTP_PROXY, NO_PROXY and their lower-case forms) by Go's rule, read when
// the client is built, except that a plain http:// request is never sent
// through a proxy (ADR 0075). The gateways call Check at start-up, which
// refuses a value Go would ignore.
//
// Every setting is an explicit option, so each composition states its
// values here and a recorded test per gateway
// (cmd/gateway/testdata/upstream_clients.txt,
// internal/session/home/testdata/upstream_clients.txt) shows any change.
package upstream

import (
	"crypto/tls"
	"net/http"
	"time"

	"k8s.io/client-go/rest"

	"github.com/andrewmccall/sproozi/internal/proxytransport"
)

// CallTimeout bounds one GitHub, App token, package or egress call, from
// the request to the last byte of the response, in both gateways. A call
// cannot outlast the inspected connection that carries it, so this is the
// longest request that connection allows (4m50s).
const CallTimeout = proxytransport.MaxRequestDuration

// ModelHeaderTimeout bounds the wait for a model provider's response
// headers in both gateways. A model call has no whole-call timeout: its
// response streams until its own deadline, and the model handler ends a
// response that goes idle. A call that does not stream receives its headers
// only once the model has finished, so this allows the longest request one
// inspected connection allows.
const ModelHeaderTimeout = proxytransport.MaxRequestDuration

// TransportOptions are one transport's settings over http.DefaultTransport's
// shape: dial timeout 30s and TCP keep-alive 30s, TLS handshake 10s, at most
// 100 idle connections, each closed after 90s idle, a 1s wait for 100
// Continue, and HTTP/2 attempted. A zero value is that shape with Go's TLS
// defaults and the system's roots.
type TransportOptions struct {
	// TLS is the TLS configuration the transport clones; nil keeps Go's
	// defaults, which verify against the system's roots.
	TLS *tls.Config
	// ResponseHeaderTimeout bounds the wait for the response headers after
	// the request is written; zero is no bound.
	ResponseHeaderTimeout time.Duration
}

// NewTransport returns a transport with the options' settings. Its
// connections use the proxy the environment names when it is built
// (ADR 0075). Through a proxy an https request still verifies the upstream
// against the transport's own roots, and an https proxy's certificate is
// verified against them too.
func NewTransport(o TransportOptions) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = readEnvironment().proxyFunc()
	if o.TLS != nil {
		transport.TLSClientConfig = o.TLS.Clone()
	}
	transport.ResponseHeaderTimeout = o.ResponseHeaderTimeout
	return transport
}

// ClientOptions are a client's settings over its transport.
type ClientOptions struct {
	// Timeout bounds the whole call, from the request to the last byte of
	// the response body; zero is no bound.
	Timeout time.Duration
}

// NewClient returns a client that sends through rt with the options'
// settings. It refuses redirects: a redirect is returned as the response, so
// a credential the gateway attached never reaches the redirect's target.
func NewClient(rt http.RoundTripper, o ClientOptions) *http.Client {
	return &http.Client{Transport: rt, Timeout: o.Timeout, CheckRedirect: refuseRedirect}
}

// refuseRedirect returns a redirect to the caller as the response it is.
func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NewKubernetesClient returns the client that carries requests to the
// Kubernetes API with the credentials and CA in config, which it copies.
// client-go builds the transport; o.Timeout becomes the config's timeout.
// Like every other outgoing client it uses the proxy the environment names,
// by this package's rule rather than client-go's default, unless config sets
// a Proxy itself (a kubeconfig's proxy-url does), which it keeps. It refuses
// redirects, which would carry the config's credentials.
func NewKubernetesClient(config *rest.Config, o ClientOptions) (*http.Client, error) {
	copied := rest.CopyConfig(config)
	copied.Timeout = o.Timeout
	useEnvironmentProxy(copied)
	client, err := rest.HTTPClientFor(copied)
	if err != nil {
		return nil, err
	}
	client.CheckRedirect = refuseRedirect
	return client, nil
}

// NewControlPlaneClient returns the one HTTP client the Kubernetes gateway's
// own clients share: the TokenReview clientset, the controller-runtime
// client for the ledger and its leases, and the authority watch cache and
// its read-through client. It copies config, keeps its credentials and CA,
// and uses the proxy environment variables by the same rule as every other
// outgoing client, unless config sets a Proxy itself, which it keeps. It has no whole-call timeout, whatever
// config says: the cache's watches last as long as they run, and callers
// bound other calls with their contexts. The copy gets client-go's default
// user agent when config has none, so every request names the client, as the
// TokenReview clientset's did. It follows redirects, as client-go's clients
// do.
//
// Sharing keeps one connection pool. client-go shared one transport among
// these clients already, through its transport cache; a config with a Proxy
// function is not cached, so without sharing each would build its own.
// Rate limits stay per client: client-go keeps them in each REST client,
// not in the HTTP client.
func NewControlPlaneClient(config *rest.Config) (*http.Client, error) {
	copied := rest.CopyConfig(config)
	copied.Timeout = 0
	useEnvironmentProxy(copied)
	if copied.UserAgent == "" {
		copied.UserAgent = rest.DefaultKubernetesUserAgent()
	}
	return rest.HTTPClientFor(copied)
}

// useEnvironmentProxy gives config the environment's proxy rule unless it
// already sets a Proxy. A kubeconfig's proxy-url is that explicit, more
// specific setting, and the administrator chose it.
func useEnvironmentProxy(config *rest.Config) {
	if config.Proxy == nil {
		config.Proxy = readEnvironment().proxyFunc()
	}
}
