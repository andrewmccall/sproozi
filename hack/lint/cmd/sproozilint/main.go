// Command sproozilint runs the repository's analyzers outside golangci-lint,
// for example against an older checkout to show what a rule would have caught.
package main

import (
	"golang.org/x/tools/go/analysis/multichecker"

	"github.com/andrewmccall/sproozi/hack/lint/cachednotfound"
	"github.com/andrewmccall/sproozi/hack/lint/privatetemp"
	"github.com/andrewmccall/sproozi/hack/lint/semanticequal"
	"github.com/andrewmccall/sproozi/hack/lint/testsleep"
)

func main() {
	multichecker.Main(cachednotfound.Analyzer, privatetemp.Analyzer, semanticequal.Analyzer, testsleep.Analyzer)
}
