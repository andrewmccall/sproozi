package testsleep_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"

	"github.com/andrewmccall/sproozi/hack/lint/testsleep"
)

func TestReportsSleepOutsideSynctest(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), testsleep.Analyzer, "a")
}
