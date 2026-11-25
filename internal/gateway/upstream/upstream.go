// Package upstream builds the outgoing HTTP clients of both gateways, the
// shared Kubernetes gateway (cmd/gateway) and the local gateway
// (internal/session/home): the clients to model providers and their sign-in
// and account relays, the ChatGPT refresh endpoint, GitHub and its App
// tokens, packages, egress destinations, MCP servers and the Kubernetes API
// on a workload's behalf. Gateway code builds no http.Transport or
// http.Client anywhere else; TestOutgoingClientsAreBuiltOnlyHere enforces
// that, with the exceptions it lists.
//
// Every setting is an explicit option, so each composition states its
// values here and a recorded test per gateway
// (cmd/gateway/testdata/upstream_clients.txt,
// internal/session/home/testdata/upstream_clients.txt) shows any change.
package upstream

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"time"

	"k8s.io/client-go/rest"
)

// Shape is the base a transport's settings start from.
type Shape int

const (
	// Standard is http.DefaultTransport's shape: dial timeout 30s and TCP
	// keep-alive 30s, TLS handshake 10s, at most 100 idle connections, each
	// closed after 90s idle, a 1s wait for 100 Continue, and HTTP/2
	// attempted.
	Standard Shape = iota
	// Minimal is a zero http.Transport given only the options' TLS
	// configuration and timeouts: no dial timeout, and, with a TLS
	// configuration, HTTP/1.1 only.
	Minimal
)

// TransportOptions are one transport's settings. A zero value is the
// Standard shape with Go's TLS defaults and the system's roots.
type TransportOptions struct {
	Shape Shape
	// TLS is the TLS configuration the transport clones; nil keeps Go's
	// defaults, which verify against the system's roots.
	TLS *tls.Config
	// TLSHandshakeTimeout and IdleConnTimeout replace the shape's values
	// when non-zero.
	TLSHandshakeTimeout time.Duration
	IdleConnTimeout     time.Duration
	// ResponseHeaderTimeout bounds the wait for the response headers after
	// the request is written; zero is no bound.
	ResponseHeaderTimeout time.Duration
}

// NewTransport returns a transport with the options' settings.
//
// Its connections ignore the proxy environment variables (HTTPS_PROXY,
// HTTP_PROXY, NO_PROXY): every request goes to the upstream it names
// (ADR 0001, ADR 0069).
func NewTransport(o TransportOptions) *http.Transport {
	var transport *http.Transport
	switch o.Shape {
	case Minimal:
		transport = &http.Transport{}
	default:
		transport = http.DefaultTransport.(*http.Transport).Clone()
	}
	transport.Proxy = nil
	if o.TLS != nil {
		transport.TLSClientConfig = o.TLS.Clone()
	}
	if o.TLSHandshakeTimeout != 0 {
		transport.TLSHandshakeTimeout = o.TLSHandshakeTimeout
	}
	if o.IdleConnTimeout != 0 {
		transport.IdleConnTimeout = o.IdleConnTimeout
	}
	transport.ResponseHeaderTimeout = o.ResponseHeaderTimeout
	return transport
}

// ClientOptions are a client's settings over its transport.
type ClientOptions struct {
	// Timeout bounds the whole call, from the request to the last byte of
	// the response body; zero is no bound.
	Timeout time.Duration
	// FollowRedirects keeps Go's redirect following. Without it a redirect
	// is returned as the response, so a credential the gateway attached
	// never reaches the redirect's target. A client that follows is for
	// callers that refuse redirects on their own copy.
	FollowRedirects bool
}

// NewClient returns a client that sends through rt with the options'
// settings.
func NewClient(rt http.RoundTripper, o ClientOptions) *http.Client {
	client := &http.Client{Transport: rt, Timeout: o.Timeout}
	if !o.FollowRedirects {
		client.CheckRedirect = refuseRedirect
	}
	return client
}

// refuseRedirect returns a redirect to the caller as the response it is.
func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NewKubernetesClient returns the client that carries requests to the
// Kubernetes API with the credentials and CA in config, which it copies.
// client-go builds the transport; o.Timeout becomes the config's timeout.
// Like every other outgoing client it ignores the proxy environment
// variables: client-go would use http.ProxyFromEnvironment for a config
// without a Proxy function, so the copy's function chooses no proxy.
func NewKubernetesClient(config *rest.Config, o ClientOptions) (*http.Client, error) {
	copied := rest.CopyConfig(config)
	copied.Timeout = o.Timeout
	copied.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	client, err := rest.HTTPClientFor(copied)
	if err != nil {
		return nil, err
	}
	if !o.FollowRedirects {
		client.CheckRedirect = refuseRedirect
	}
	return client, nil
}
