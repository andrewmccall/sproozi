module github.com/andrewmccall/sproozi/hack/lint

go 1.26.0

toolchain go1.26.11

// golang.org/x/tools stays at the version golangci-lint (GOLANGCI_LINT_VERSION)
// requires: the plugin build resolves one module graph, so a newer version here
// would upgrade golangci-lint's own analyzers.

require (
	github.com/golangci/plugin-module-register v0.1.2
	golang.org/x/tools v0.44.0
)

require (
	golang.org/x/mod v0.36.0 // indirect
	golang.org/x/sync v0.23.0 // indirect
)
