package kubernetes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	metainternalversion "k8s.io/apimachinery/pkg/apis/meta/internalversion"
	metainternalversionscheme "k8s.io/apimachinery/pkg/apis/meta/internalversion/scheme"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The gateway reads each query it forwards as the API server does. The
// expected reading is the API server's own: it decides whether a GET is a
// list or a watch by decoding the query with this codec.
func TestForwardedQueriesAreReadAsTheAPIServerReadsThem(t *testing.T) {
	for _, tc := range []struct {
		query   string
		refused bool
	}{
		{query: ""},
		{query: "watch"},
		{query: "watch="},
		{query: "watch=&timeoutSeconds=300"},
		{query: "watch=true"},
		{query: "watch=1"},
		{query: "watch=false"},
		{query: "watch=0"},
		{query: "%77atch="},
		{query: "limit=5"},
		{query: "limit=5&watch=0"},
		{query: "watch=False", refused: true},
		{query: "watch=TRUE", refused: true},
		{query: "watch=yes", refused: true},
		{query: "watch=+", refused: true},
		{query: "watch=false&watch=true", refused: true},
		{query: "watch=&watch=false", refused: true},
		{query: "limit=5&limit=0", refused: true},
		{query: "limit=0", refused: true},
		{query: "timeoutSeconds=1&timeoutSeconds=900", refused: true},
		{query: "follow", refused: true},
		{query: "follow=false", refused: true},
		{query: "dryRun", refused: true},
		{query: "dryRun=All", refused: true},
		{query: "Watch=true", refused: true},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/demo/pods?"+tc.query, nil)
		operation, err := ParseOperation(request)
		if refused := err != nil; refused != tc.refused {
			t.Errorf("?%s: refused=%v (%v), want %v", tc.query, refused, err, tc.refused)
			continue
		}
		if err != nil {
			continue
		}
		var options metainternalversion.ListOptions
		if err := metainternalversionscheme.ParameterCodec.DecodeParameters(request.URL.Query(), metav1.SchemeGroupVersion, &options); err != nil {
			t.Errorf("?%s: the API server cannot read it: %v", tc.query, err)
			continue
		}
		want := "list"
		if options.Watch {
			want = "watch"
		}
		if operation.Verb != want {
			t.Errorf("?%s: the gateway reads a %s, the API server a %s", tc.query, operation.Verb, want)
		}
	}
	if _, err := ParseOperation(httptest.NewRequest(http.MethodGet, "/api/v1/namespaces/demo/pods/p1?watch=", nil)); err == nil {
		t.Error("a named watch was accepted")
	}
}
