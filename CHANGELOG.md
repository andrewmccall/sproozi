# Changelog

## [0.4.0](https://github.com/andrewmccall/sproozi/compare/v0.3.2...v0.4.0) (2026-12-19)


### ⚠ BREAKING CHANGES

* **cli:** the CLI's `--remote` flag is removed. Use `--cluster` instead in scripts and commands, for example `sproozi run --cluster`; `--remote` now fails as an unknown flag. Installed manifests need no change.
* **cli:** the CLI's --remote flag is removed. Replace it with --cluster in scripts and commands, for example "sproozi run --cluster"; --remote now fails as an unknown flag.
* some stored policies and runs are now refused. Before you upgrade, rewrite any AgentPolicy `arguments` schema that uses a keyword its dialect ignores or one with no value, as listed in docs/reference/configured-mcp.md; until then runs that request that capability are denied. Give every AgentPolicy that allows `github.pull_request` a repository, and every one that allows `network.egress` a profile. Apply the release's manifests again, because the controller now needs `get` on persistentvolumeclaims in sproozi-agents. Update the executor, checkpoint helper and agent image together.

### Features

* **cli:** rename --remote to --cluster ([32df491](https://github.com/andrewmccall/sproozi/commit/32df4917f359ab9385e28d42e56fa037db66b7cc))
* **cli:** rename --remote to --cluster ([#183](https://github.com/andrewmccall/sproozi/issues/183)) ([41ebfa0](https://github.com/andrewmccall/sproozi/commit/41ebfa0701295918d93433c41195bb90793fb5df))


### Bug Fixes

* **cli:** say that cancel discards the session wherever it is offered ([11f55fd](https://github.com/andrewmccall/sproozi/commit/11f55fd7f51925c49c60f4aba816e226612e88ff))
* correct session stops and removal, image changes, policies and gateway limits ([#180](https://github.com/andrewmccall/sproozi/issues/180)) ([5c2153d](https://github.com/andrewmccall/sproozi/commit/5c2153d9da4a6f92eefc8daf5941bc2719f0fa94))
* **sessions:** stop Claude Code after a turn that did not complete ([36a8f24](https://github.com/andrewmccall/sproozi/commit/36a8f247b76aab0d3fceba93e85c545f5a14c474))
* **sessions:** stop Claude Code and Copilot after a failed or interrupted turn ([#182](https://github.com/andrewmccall/sproozi/issues/182)) ([dd3a112](https://github.com/andrewmccall/sproozi/commit/dd3a112a16686ecdf34198b493412844fb2960a5))
* **sessions:** stop Copilot after a turn that did not complete ([3ac521c](https://github.com/andrewmccall/sproozi/commit/3ac521cc0b67b659b7626e865961cae8ced49b8e))

## [0.3.2](https://github.com/andrewmccall/sproozi/compare/v0.3.1...v0.3.2) (2026-12-19)


### Bug Fixes

* **budget:** wake waiting calls when a reservation fails ([f822ac2](https://github.com/andrewmccall/sproozi/commit/f822ac28d09a494db7d4d119d36a376eea39feff))
* **cli:** escape DEL and C1 controls in JSON output ([6e9c644](https://github.com/andrewmccall/sproozi/commit/6e9c644368bfd3c22033005c5e32109ec375fd9b))
* **cli:** keep sandbox text from acting on the user's terminal ([86b5c40](https://github.com/andrewmccall/sproozi/commit/86b5c40e43eb382be2bdc8725bd84a349d230cec))
* **controller:** say why a run has no sandbox Pod, and fail one that can never get it ([c89b5c1](https://github.com/andrewmccall/sproozi/commit/c89b5c1beac110805c8ac8d06cede767acfccf86))
* correct accounting, packages, terminal output, run status and session handoff ([#176](https://github.com/andrewmccall/sproozi/issues/176)) ([00fe1df](https://github.com/andrewmccall/sproozi/commit/00fe1dfb5660d73f1551ba46884bae10f382d8d1))
* **deps:** update dependency @anthropic-ai/claude-code to v2.1.347 ([#155](https://github.com/andrewmccall/sproozi/issues/155)) ([ad9549c](https://github.com/andrewmccall/sproozi/commit/ad9549c95a3561ba1e92efb1467f6dcecd570fa7))
* **deps:** update dependency @anthropic-ai/claude-code to v2.1.348 ([#161](https://github.com/andrewmccall/sproozi/issues/161)) ([c9c7b1e](https://github.com/andrewmccall/sproozi/commit/c9c7b1edfebca84fa03a6ffedf38e2c49ab847c1))
* **deps:** update dependency @github/copilot to v1.0.126 ([#156](https://github.com/andrewmccall/sproozi/issues/156)) ([1a3adb5](https://github.com/andrewmccall/sproozi/commit/1a3adb5511cd5ca684a006eba4db79e365cb3d54))
* **deps:** update dependency @github/copilot to v1.0.127 ([#162](https://github.com/andrewmccall/sproozi/issues/162)) ([f830617](https://github.com/andrewmccall/sproozi/commit/f830617120b2382bf9a0c5184d7f697040976b23))
* **deps:** update dependency @openai/codex to v0.178.0 ([#159](https://github.com/andrewmccall/sproozi/issues/159)) ([a8f8cc7](https://github.com/andrewmccall/sproozi/commit/a8f8cc78233ab015f7de779c950590b84678a062))
* **deps:** update module github.com/coreos/go-oidc/v3 to v3.22.0 ([#142](https://github.com/andrewmccall/sproozi/issues/142)) ([4a289ff](https://github.com/andrewmccall/sproozi/commit/4a289ff573000c2da23eb9ccc70c6d411bf34763))
* **deps:** update module github.com/klauspost/compress to v1.21.0 ([#151](https://github.com/andrewmccall/sproozi/issues/151)) ([870d459](https://github.com/andrewmccall/sproozi/commit/870d4594cbff295c404b4d5e6b90f55b5e8815f8))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.38.0 ([#148](https://github.com/andrewmccall/sproozi/issues/148)) ([20ecac9](https://github.com/andrewmccall/sproozi/commit/20ecac9eeeeeb53173f42da874246720f6e528b8))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.39.0 ([#166](https://github.com/andrewmccall/sproozi/issues/166)) ([116e1fb](https://github.com/andrewmccall/sproozi/commit/116e1fb432cddaa2a23feb752f8379969a887647))
* **deps:** update module github.com/onsi/gomega to v1.46.0 ([#149](https://github.com/andrewmccall/sproozi/issues/149)) ([b984730](https://github.com/andrewmccall/sproozi/commit/b984730754f639ead751bedf4389f210ae753bac))
* **deps:** update module github.com/onsi/gomega to v1.47.0 ([#167](https://github.com/andrewmccall/sproozi/issues/167)) ([aaced30](https://github.com/andrewmccall/sproozi/commit/aaced303b192cf7b5a0e120396b8ef70564c8b5e))
* **deps:** update module golang.org/x/oauth2 to v0.38.0 ([#165](https://github.com/andrewmccall/sproozi/issues/165)) ([63dc1fa](https://github.com/andrewmccall/sproozi/commit/63dc1fad660103ce19473c9ca482b40eb8e0a5a2))
* **deps:** update module k8s.io/streaming to v0.38.0 ([6b2b208](https://github.com/andrewmccall/sproozi/commit/6b2b2089842b46d5455e5cfbc1910f80c12e10b6))
* **deps:** update module k8s.io/streaming to v0.38.0 ([#169](https://github.com/andrewmccall/sproozi/issues/169)) ([d830248](https://github.com/andrewmccall/sproozi/commit/d830248ae1a89a6ec8717e1bf433dbb20780004c))
* **deps:** update node.js to v22.24.0 ([702bdf1](https://github.com/andrewmccall/sproozi/commit/702bdf156ee96b2f0f1bf8937378ecb73c7572d2))
* **deps:** update node.js to v22.24.0 ([#170](https://github.com/andrewmccall/sproozi/issues/170)) ([9ac4cef](https://github.com/andrewmccall/sproozi/commit/9ac4cef28289375cee1fcf6035f69150a328851e))
* **deps:** update the MCP SDK to 1.9.1 and keep cancelling revoked tool calls ([c41e646](https://github.com/andrewmccall/sproozi/commit/c41e6464200ee53fe8b579a991f0da5408ca1e17))
* **gateway:** charge every Anthropic model pass and run continued threads alone ([18974cf](https://github.com/andrewmccall/sproozi/commit/18974cf87126a84b0983eae76c089665003e6a8e))
* **packages:** serve a locked project's index page with only its locked wheels ([c61b86e](https://github.com/andrewmccall/sproozi/commit/c61b86e50d3ae55a29547716a68a7cff002b7049))
* **sessions:** refuse a second machine a session another machine pulled ([2046d45](https://github.com/andrewmccall/sproozi/commit/2046d451540c28cddbed34b7cbe0cb18759dbe0e))

## [0.3.1](https://github.com/andrewmccall/sproozi/compare/v0.3.0...v0.3.1) (2026-12-15)


### Bug Fixes

* **deps:** bump Go to 1.26.12 and golang.org/x/net to 0.64.0 ([#145](https://github.com/andrewmccall/sproozi/issues/145)) ([34de9e7](https://github.com/andrewmccall/sproozi/commit/34de9e7e1ae6203c65287f801d81a52cd154f991))
* **deps:** support Claude Code 2.1.337 ([#130](https://github.com/andrewmccall/sproozi/issues/130)) ([4a96b48](https://github.com/andrewmccall/sproozi/commit/4a96b480ac5a92f22652d14c4014807becdcd0cd))
* **deps:** support Codex 0.177.1 ([#147](https://github.com/andrewmccall/sproozi/issues/147)) ([f0dd58c](https://github.com/andrewmccall/sproozi/commit/f0dd58c6a598f74fee1d4a2f467d5342d0ac4e0d))
* **deps:** support GitHub Copilot CLI 1.0.121 ([#132](https://github.com/andrewmccall/sproozi/issues/132)) ([b2897d5](https://github.com/andrewmccall/sproozi/commit/b2897d5882fc56fda52c11b1a6d92cd3c0a2e422))
* **deps:** update dependency @anthropic-ai/claude-code to v2.1.346 ([#139](https://github.com/andrewmccall/sproozi/issues/139)) ([4e7fcdd](https://github.com/andrewmccall/sproozi/commit/4e7fcdde9cf12cdea93f8cd7e7a6ce7d9ee65cc0))
* **deps:** update dependency @github/copilot to v1.0.125 ([#126](https://github.com/andrewmccall/sproozi/issues/126)) ([f6dcd6d](https://github.com/andrewmccall/sproozi/commit/f6dcd6ddec1bdfdac0f459559a56c887c7d6466e))
* **deps:** update dependency opencode-ai to v1.19.6 ([bc29bd2](https://github.com/andrewmccall/sproozi/commit/bc29bd2a6bc3e15e50ebf8ac13ac7b2ab2486be3))
* **deps:** update dependency opencode-ai to v1.19.6 ([#127](https://github.com/andrewmccall/sproozi/issues/127)) ([c9b464f](https://github.com/andrewmccall/sproozi/commit/c9b464f9c05b50a2b216bfbadaf3c36aa5a6e228))
* **deps:** update k8s.io/utils digest to 0fdc4ec ([21fc6db](https://github.com/andrewmccall/sproozi/commit/21fc6db51e6193b70cd789a7db34fd389692c6ac))
* **deps:** update k8s.io/utils digest to 0fdc4ec ([#119](https://github.com/andrewmccall/sproozi/issues/119)) ([483931b](https://github.com/andrewmccall/sproozi/commit/483931b4798d6000d3b91530786a56a30734fa85))
* **deps:** update Kubernetes modules to v0.37.4 with controller-runtime v0.25.3 ([#146](https://github.com/andrewmccall/sproozi/issues/146)) ([8287d7b](https://github.com/andrewmccall/sproozi/commit/8287d7b87eae39cbe8ed213514ea14b2cf3a0ffc))
* **deps:** update module github.com/go-jose/go-jose/v4 to v4.1.9 ([94f312c](https://github.com/andrewmccall/sproozi/commit/94f312ce8e3a357a760ad45462b377203b44f4be))
* **deps:** update module github.com/go-jose/go-jose/v4 to v4.1.9 ([#128](https://github.com/andrewmccall/sproozi/issues/128)) ([3c001ca](https://github.com/andrewmccall/sproozi/commit/3c001ca3b22cd45256b0cb72145bfd1d9abb9a35))
* **deps:** update module github.com/google/jsonschema-go to v0.4.4 ([c9fa0a7](https://github.com/andrewmccall/sproozi/commit/c9fa0a77aaf9941d20ebea03608dce5e4415a187))
* **deps:** update module github.com/google/jsonschema-go to v0.4.4 ([#129](https://github.com/andrewmccall/sproozi/issues/129)) ([fe0534b](https://github.com/andrewmccall/sproozi/commit/fe0534b2908f596e9dc876165770526c568df92d))
* **deps:** update module github.com/klauspost/compress to v1.20.5 ([#133](https://github.com/andrewmccall/sproozi/issues/133)) ([5e80a51](https://github.com/andrewmccall/sproozi/commit/5e80a5152fed85aca82ad0df14980646e212263f))
* **deps:** update x/tools to v0.54.0 and apply modernize findings ([#144](https://github.com/andrewmccall/sproozi/issues/144)) ([ffa1ffc](https://github.com/andrewmccall/sproozi/commit/ffa1ffc54cb386efe0ab9cddddcc5982feb0f7e0))

## [0.3.0](https://github.com/andrewmccall/sproozi/compare/v0.2.6...v0.3.0) (2026-12-09)


### Bug Fixes

* **release:** carry footers from before the pull request record into the notes ([#118](https://github.com/andrewmccall/sproozi/issues/118)) ([61a1038](https://github.com/andrewmccall/sproozi/commit/61a1038c4fa52a8fe1b3f07a51774e257e17c671))
* **verify:** find the service process through service status in the onboarding gate ([545ffcd](https://github.com/andrewmccall/sproozi/commit/545ffcddb4b6589a9ef5aa519513403d5ebcfc8f))
* **verify:** find the service process through service status in the onboarding gate ([1f3fc9c](https://github.com/andrewmccall/sproozi/commit/1f3fc9ccff345379c406ea49c473a215a05cf40a))
