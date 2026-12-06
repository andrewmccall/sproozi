package cachednotfound_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/andrewmccall/sproozi/hack/lint/cachednotfound"
)

func TestReportsCachedNotFound(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), cachednotfound.Analyzer, "a",
		"github.com/andrewmccall/sproozi/internal/controller",
		"github.com/andrewmccall/sproozi/internal/runtime/kubernetes/placement")
}
