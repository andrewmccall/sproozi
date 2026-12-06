package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The SDK reads a JSON response whole and decodes it. A response past the
// bound must fail that read even when the bytes up to the bound are already a
// complete JSON-RPC message, so it is never parsed as complete.
func TestResponseBoundRefusesALongerBodyWhosePrefixIsComplete(t *testing.T) {
	message := `{"jsonrpc":"2.0","id":1,"result":{}}`
	endpoint, _ := url.Parse("https://docs.example/mcp")
	for _, tc := range []struct {
		size    int
		refused bool
	}{{size: maxResponseBytes}, {size: maxResponseBytes + 1, refused: true}, {size: maxResponseBytes + 4096, refused: true}} {
		body := message + strings.Repeat(" ", tc.size-len(message))
		transport := credentialTransport{registration: registration{endpoint: endpoint},
			base: roundTripper(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint.String(), nil)
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(response.Body)
		if (err != nil) != tc.refused || !tc.refused && !json.Valid(data) {
			t.Errorf("%d-byte response with a %d-byte bound: read %d bytes, err=%v", tc.size, maxResponseBytes, len(data), err)
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
