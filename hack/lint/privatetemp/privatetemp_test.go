package privatetemp_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/andrewmccall/sproozi/hack/lint/privatetemp"
)

func TestReportsTempDir(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), privatetemp.Analyzer, "a", "github.com/andrewmccall/sproozi/internal/privatefs")
}
