package proxytransport

import (
	"context"
	"net"
	"net/http"
	"strings"
)

type upgradeKey struct{}

// Upgrading reports that the inspected request asks for a WebSocket on the one
// path whose route may serve one (Config.Upgrade). The handler sees none of
// the request's own upgrade headers, so it decides nothing from them.
func Upgrading(ctx context.Context) bool { return ctx.Value(upgradeKey{}) != nil }

// WithUpgrade marks a context for tests of a handler without the transport.
func WithUpgrade(ctx context.Context) context.Context {
	return context.WithValue(ctx, upgradeKey{}, true)
}

// mayUpgrade reports a request for a WebSocket that a route may serve: a GET
// without a body, whose target is the route's exact path and nothing more. It
// is refused for every other protocol, host and path.
func (g *Gateway) mayUpgrade(request *http.Request, host, port string) bool {
	upgrade := request.Header.Values("Upgrade")
	return g.config.Upgrade != nil && len(upgrade) == 1 && strings.EqualFold(upgrade[0], "websocket") &&
		request.Method == http.MethodGet && request.ProtoAtLeast(1, 1) &&
		request.ContentLength == 0 && len(request.TransferEncoding) == 0 &&
		request.RequestURI == request.URL.Path &&
		g.config.Upgrade(net.JoinHostPort(host, port), request.URL.Path)
}
