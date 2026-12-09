// Package lint is this repository's golangci-lint module plugin: analyzers
// whose messages name the fix for a mistake the repository has repeated.
package lint

import (
	"github.com/golangci/plugin-module-register/register"
	"golang.org/x/tools/go/analysis"

	"github.com/andrewmccall/sproozi/hack/lint/cachednotfound"
	"github.com/andrewmccall/sproozi/hack/lint/privatetemp"
	"github.com/andrewmccall/sproozi/hack/lint/semanticequal"
	"github.com/andrewmccall/sproozi/hack/lint/testsleep"
)

func init() {
	register.Plugin("sproozilint", func(any) (register.LinterPlugin, error) { return plugin{}, nil })
}

type plugin struct{}

func (plugin) BuildAnalyzers() ([]*analysis.Analyzer, error) {
	return []*analysis.Analyzer{cachednotfound.Analyzer, privatetemp.Analyzer, semanticequal.Analyzer, testsleep.Analyzer}, nil
}

func (plugin) GetLoadMode() string { return register.LoadModeTypesInfo }
