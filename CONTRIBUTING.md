# Contributing

Start with `AGENTS.md`: it maps the code and lists the checks each kind of
change needs. You need Go 1.26 or later, Make and Python 3; some checks also
need Docker. Lint runs with Go 1.26.11 whatever Go you have installed
(`LINT_TOOLCHAIN` in the Makefile); the go command downloads it once.

Run the narrowest check that covers your change before opening it. The
[testing requirements](test/acceptance/README.md) describe the behaviour tests
must keep, and [test commands](test/acceptance/running.md) say what each
command proves and what it needs.

Regenerate CRDs, RBAC and deepcopy files with the commands in `AGENTS.md`;
never edit generated output by hand. A security-sensitive change needs both an
allow and a denial test, including the expected reason and proof that nothing
reached the upstream service.

## Workflow

Use the [issue forms](https://github.com/andrewmccall/sproozi/issues/new/choose)
for bugs, feature requests, documentation problems and questions. Bug reports
ask for the Sproozi version, placement, harness and a reproduction; add redacted
configuration and diagnostics where useful. Report vulnerabilities through the
[security policy](SECURITY.md).

1. **Open an issue first for anything larger than a fix.** Say what you want to
   change and why; a change to a trust boundary, an API field or a harness
   needs an ADR (see [`docs/adr/README.md`](docs/adr/README.md)).
2. **Fork, then branch from `main`.** One change per pull request.
3. **Run the gates for your change** from the table in `AGENTS.md`. To run one
   package's tests, run `go test` on its path, for example
   `go test ./internal/controller/`. Envtest packages need
   `make setup-envtest` once.
4. **Write commit messages as sentences** saying what changed, for example
   "Bound the audit fields a sandbox controls".
5. **Give the pull request a conventional title**, `type(scope): summary`, for
   example `fix(gateway): refuse an unsigned request`, with a `!` before the
   colon for a breaking change. The title becomes the merge commit's subject,
   from which release-please picks the version and writes the release notes.
   When the change touches `api/`, `config/` or `examples/`, put either
   `BREAKING CHANGE: <what operators must do>` or `Breaking-Change: none` on a
   line of its own in the description. CI checks both (see
   [releases](docs/contributing/releases.md#title-every-pull-request)).
6. **Open the pull request** with the template: what changed, which gates ran,
   which docs and ADRs changed. CI runs the tests, lint, `verify-deps` and the
   Kind e2e.

Contributions are accepted under the Apache License 2.0, the project's
licence, as its section 5 describes. There is no separate CLA or sign-off.
One maintainer reviews pull requests; expect a first response within a week.

[Review findings left open](docs/contributing/review-decisions.md) lists known
issues that are deferred or declined, with the reason for each.

## Common changes

- **Add an MCP server.** Copy `examples/mcp` to `examples/mcp-SERVER`, but not
  its `agentruntime.yaml`: your template keeps `runtimeRef: mcp-research`, the
  shared runtime. Rename the copied resources, and name the capability
  `mcp.KEY` after the server's key in `servers.json`. Read the server's tools and argument schemas
  with `python3 hack/mcp-tools.py URL --json`, approve only tools that neither
  write nor fetch arbitrary URLs, then check your policy against the server
  with `python3 hack/mcp-tools.py URL --policy DIR/agentpolicy.yaml` and run
  `make verify-mcp`. The example is for review only: an installation registers
  a server in its `sproozi-mcp-servers` ConfigMap, and a local session in
  `config.json`'s `gateway.mcpRegistryFile` and `gateway.mcpPolicy`.
  [Configured MCP](docs/reference/configured-mcp.md) explains each file. A
  review-only example needs no other doc change.
- **Add a harness.** Follow [Add a harness](docs/contributing/add-a-harness.md):
  one registry entry, guard tests that name each missing piece, and the MCP
  requirement.

Don't commit credentials, provider responses, patches or local agent
configuration.

## Maintainer skill

`.agents/skills/verify-sproozi` drives the
[investigation-to-PR demo on Kind](docs/guides/pr-demo.md) through
`hack/verify/quickstart.py` and keeps local proof. You don't need it for code
changes.
