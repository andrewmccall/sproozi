package semanticequal_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/andrewmccall/sproozi/hack/lint/semanticequal"
)

func TestReportsDeepEqualOnAPITypes(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), semanticequal.Analyzer, "a")
}
