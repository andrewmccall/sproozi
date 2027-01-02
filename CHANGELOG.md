# Changelog

## [0.4.1](https://github.com/andrewmccall/sproozi/compare/v0.4.0...v0.4.1) (2027-01-02)


### Bug Fixes

* **deps:** update dependency @anthropic-ai/claude-code to v2.1.353 ([#204](https://github.com/andrewmccall/sproozi/issues/204)) ([a4b8d90](https://github.com/andrewmccall/sproozi/commit/a4b8d90d54b824e774b440898521676ef64efa97))
* **deps:** update dependency @anthropic-ai/claude-code to v2.1.354 ([#211](https://github.com/andrewmccall/sproozi/issues/211)) ([3f2ec3d](https://github.com/andrewmccall/sproozi/commit/3f2ec3dbac6ac5f0f43ddd423d00b69593d93119))
* **deps:** update dependency @anthropic-ai/claude-code to v2.1.358 ([#214](https://github.com/andrewmccall/sproozi/issues/214)) ([06956db](https://github.com/andrewmccall/sproozi/commit/06956db1dd6171a13d7beaebf6aadb31f5836dea))
* **deps:** update dependency @github/copilot to v1.0.128 ([#205](https://github.com/andrewmccall/sproozi/issues/205)) ([66f1a8e](https://github.com/andrewmccall/sproozi/commit/66f1a8e2258de2c706de7019c4be97724b5c57f1))
* **deps:** update dependency @github/copilot to v1.0.129 ([#208](https://github.com/andrewmccall/sproozi/issues/208)) ([1ebdfe0](https://github.com/andrewmccall/sproozi/commit/1ebdfe0cdbf5777949f2bed14db541b95f9f5762))
* **deps:** update dependency @openai/codex to v0.179.0 ([#207](https://github.com/andrewmccall/sproozi/issues/207)) ([d60fd2f](https://github.com/andrewmccall/sproozi/commit/d60fd2fb7ba99a5a897d96684dd1044080387060))
* **deps:** update dependency @openai/codex to v0.180.0 ([#219](https://github.com/andrewmccall/sproozi/issues/219)) ([7df286a](https://github.com/andrewmccall/sproozi/commit/7df286af89369a61932146a9c75e19740b3cef6c))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.39.1 ([#209](https://github.com/andrewmccall/sproozi/issues/209)) ([ebc2f33](https://github.com/andrewmccall/sproozi/commit/ebc2f3357a690084a40a89027261fbb2d799045a))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.40.0 ([#213](https://github.com/andrewmccall/sproozi/issues/213)) ([c1714d0](https://github.com/andrewmccall/sproozi/commit/c1714d0a5955b80c40d8ee663aadba1843145458))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.40.1 ([#215](https://github.com/andrewmccall/sproozi/issues/215)) ([61d5f0e](https://github.com/andrewmccall/sproozi/commit/61d5f0e3682f1fd4367aa11ad7fdd0c2fda128db))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.40.2 ([#220](https://github.com/andrewmccall/sproozi/issues/220)) ([6f513ea](https://github.com/andrewmccall/sproozi/commit/6f513ea2afce0f9177a1d06984c7e723ac712b71))
* **deps:** update module github.com/onsi/ginkgo/v2 to v2.40.3 ([#221](https://github.com/andrewmccall/sproozi/issues/221)) ([be0638c](https://github.com/andrewmccall/sproozi/commit/be0638c1fb2baa0b8a369f8dce92d1515f1a9fb0))
* **deps:** update module github.com/onsi/gomega to v1.47.1 ([#210](https://github.com/andrewmccall/sproozi/issues/210)) ([f07304a](https://github.com/andrewmccall/sproozi/commit/f07304afc3f5a3f8058435757984699afd126377))
* **deps:** update module github.com/onsi/gomega to v1.47.2 ([#212](https://github.com/andrewmccall/sproozi/issues/212)) ([6dbf2b0](https://github.com/andrewmccall/sproozi/commit/6dbf2b07c3abced03a6975350b7915c5572e225f))

## [0.4.0](https://github.com/andrewmccall/sproozi/compare/v0.3.2...v0.4.0) (2026-12-23)


### ⚠ BREAKING CHANGES

* If you deployed a cluster executor from your own manifest or a copy of the examples, set its Pod's `terminationGracePeriodSeconds` to 660. A stop can take 30 seconds longer, and with the earlier 620 a rollout can cut one off.
* **cli:** the CLI's `--remote` flag is removed. Use `--cluster` instead in scripts and commands, for example `sproozi run --cluster`; `--remote` now fails as an unknown flag. Installed manifests need no change.
* **cli:** the CLI's --remote flag is removed. Replace it with --cluster in scripts and commands, for example "sproozi run --cluster"; --remote now fails as an unknown flag.
* some stored policies and runs are now refused. Before you upgrade, rewrite any AgentPolicy `arguments` schema that uses a keyword its dialect ignores or one with no value, as listed in docs/reference/configured-mcp.md; until then runs that request that capability are denied. Give every AgentPolicy that allows `github.pull_request` a repository, and every one that allows `network.egress` a profile. Apply the release's manifests again, because the controller now needs `get` on persistentvolumeclaims in sproozi-agents. Update the executor, checkpoint helper and agent image together.

### Features

* **cli:** rename --remote to --cluster ([32df491](https://github.com/andrewmccall/sproozi/commit/32df4917f359ab9385e28d42e56fa037db66b7cc))
* **cli:** rename --remote to --cluster ([#183](https://github.com/andrewmccall/sproozi/issues/183)) ([41ebfa0](https://github.com/andrewmccall/sproozi/commit/41ebfa0701295918d93433c41195bb90793fb5df))
* make every usage limit optional ([#197](https://github.com/andrewmccall/sproozi/issues/197)) ([62a5514](https://github.com/andrewmccall/sproozi/commit/62a5514cf4e950fcd04d6ed4e0b7d2dbfc14a8f3))


### Bug Fixes

* advise rm only for a session whose content is proven lost ([3a92674](https://github.com/andrewmccall/sproozi/commit/3a92674c1ed249fa6cc6ea3ed0eb419e6130d7bb))
* ask whether a stop can save the work before ending the agent ([51db04a](https://github.com/andrewmccall/sproozi/commit/51db04ae1b13dfc312fe3b980ddffdeabfd6f8df))
* **cli:** say that cancel discards the session wherever it is offered ([11f55fd](https://github.com/andrewmccall/sproozi/commit/11f55fd7f51925c49c60f4aba816e226612e88ff))
* **config:** use Claude Sonnet 5.5 in the Claude examples and price list ([286b80f](https://github.com/andrewmccall/sproozi/commit/286b80f62101a53f85598f79cab4b40cf2e35c0c))
* correct session stops and removal, image changes, policies and gateway limits ([#180](https://github.com/andrewmccall/sproozi/issues/180)) ([5c2153d](https://github.com/andrewmccall/sproozi/commit/5c2153d9da4a6f92eefc8daf5941bc2719f0fa94))
* delete a visit's files once nothing can need them ([72986a6](https://github.com/andrewmccall/sproozi/commit/72986a69395f8534b93d8eb0699b9fc92a1fd6ac))
* delete no kept work while a file that names it can't be used ([3ae7b47](https://github.com/andrewmccall/sproozi/commit/3ae7b47fd7fc98c48b854666699632189dcdfba8))
* don't stop a session while a command still runs out of sight ([3c98bde](https://github.com/andrewmccall/sproozi/commit/3c98bde71affa21d7d660534394af7e1145ae006))
* don't take Copilot's own prompts for the person's ([4b95a98](https://github.com/andrewmccall/sproozi/commit/4b95a985e491fb4e9e17b48b41c3a5b8d2258316))
* finish Claude tasks on newer models, and use Sonnet 5.5 in the examples ([#185](https://github.com/andrewmccall/sproozi/issues/185)) ([99cd9dd](https://github.com/andrewmccall/sproozi/commit/99cd9dd903d3be6ee0f57d9119c30e2f4d0e3f03))
* free the disk space that stopped sessions leave, and get past a damaged one ([#191](https://github.com/andrewmccall/sproozi/issues/191)) ([672d2fc](https://github.com/andrewmccall/sproozi/commit/672d2fcf36149ba91ce4ad3ac50d1a7c75da593e))
* judge a damaged session again before rm deletes it ([c2f780e](https://github.com/andrewmccall/sproozi/commit/c2f780eeb7fc6672c3f7d0a757158033ffde2f8f))
* keep a Codex conversation as it is after the person goes back in it ([f1005e4](https://github.com/andrewmccall/sproozi/commit/f1005e4ae8cee6d9e978e5649f4ea8443394e1c2))
* keep a Codex conversation however often the person went back ([76ec2d5](https://github.com/andrewmccall/sproozi/commit/76ec2d5626c3f0da0ce5ceba4bc8a1f18cd6dfbc))
* keep a session that a newer release wrote, and say what rm can't tell ([0a7f939](https://github.com/andrewmccall/sproozi/commit/0a7f9391afd16f58025a7600d492097d8910ae58))
* keep the conversation the person prompted last, not the one written last ([38caa60](https://github.com/andrewmccall/sproozi/commit/38caa60b6b02f9d2fc776e7d55fd81b3698a13ee))
* keep the work when a cluster refuses a move ([#199](https://github.com/andrewmccall/sproozi/issues/199)) ([549e353](https://github.com/andrewmccall/sproozi/commit/549e353b5814c3c84eb2b0628e9d8621386ccd22))
* let a cluster session start however long its image takes ([#201](https://github.com/andrewmccall/sproozi/issues/201)) ([cb8215c](https://github.com/andrewmccall/sproozi/commit/cb8215ca485b31f90e1e7b9ee98dc3153e9cb370))
* let no checkpoint limit keep a session in a cluster from stopping ([6fcd483](https://github.com/andrewmccall/sproozi/commit/6fcd483156619afd750d4853c3aca82876ef790d))
* let no damaged session hold up another, and let rm remove it ([eb12d5c](https://github.com/andrewmccall/sproozi/commit/eb12d5c617c6ea7831c11015d7bf7036b649cfdc))
* **mcp:** tell the upstream server when a call is cancelled as it is answered ([e349ca6](https://github.com/andrewmccall/sproozi/commit/e349ca6b09584d6d1ad7e4b487d3353aa9bae2a8))
* **mcp:** tell the upstream server when a call is cancelled as it is answered ([#195](https://github.com/andrewmccall/sproozi/issues/195)) ([79717d4](https://github.com/andrewmccall/sproozi/commit/79717d405a6bbc21cdbe82013ee1205df33536d7))
* never count a stopped wait as reaching its deadline ([1685e4f](https://github.com/andrewmccall/sproozi/commit/1685e4fcb87bb55f7c8b2dd99bc1801a7815057c))
* record no stop that ended while asking about a dialog, and name cancel ([c8446cc](https://github.com/andrewmccall/sproozi/commit/c8446cc0b0c5203df3626e71f61f6ee81e833b5c))
* recover a cut move whose sandbox died before it started ([#202](https://github.com/andrewmccall/sproozi/issues/202)) ([0ae6d36](https://github.com/andrewmccall/sproozi/commit/0ae6d36a4853aa1e2e4d3b5152405f45e1e652c2))
* refuse a move before the first turn instead of stranding the session ([#203](https://github.com/andrewmccall/sproozi/issues/203)) ([7e0397e](https://github.com/andrewmccall/sproozi/commit/7e0397ebd69163197d1b374b359f87ba2bed9a96))
* refuse a pull before it begins, and no stop for lack of room ([4e618b1](https://github.com/andrewmccall/sproozi/commit/4e618b154571dc0fc89d10ecc85d85e8f7c401dd))
* refuse a stop that only the person could end ([#188](https://github.com/andrewmccall/sproozi/issues/188)) ([f21cc03](https://github.com/andrewmccall/sproozi/commit/f21cc036a08297c200e38bc698c1cb347be95f4d))
* refuse a stop that only the person could end, and quit Codex from any screen ([ff5ea98](https://github.com/andrewmccall/sproozi/commit/ff5ea98e6a4a87e939635ba1be3552271b1f6a68))
* save a cluster session's work at its deadline ([a3b2bec](https://github.com/andrewmccall/sproozi/commit/a3b2becd9d2e021e663d30e2550b20161a81bfb7))
* save a session whose volume is full, and stop a service that can't list ([b2c7959](https://github.com/andrewmccall/sproozi/commit/b2c7959f4d35b69bf3c48e74265b2b70a7faf6c9))
* save a session's work however its agent ends ([#190](https://github.com/andrewmccall/sproozi/issues/190)) ([f5bbc0e](https://github.com/andrewmccall/sproozi/commit/f5bbc0ecff66cf1f19dfc5a19bea2903d883917b))
* say that a session rm already stopped can't be continued ([9fe39df](https://github.com/andrewmccall/sproozi/commit/9fe39df89efbf96eaddbf779ebd0809b301f7598))
* **sessions:** finish a Claude Code task on newer models ([4c0794a](https://github.com/andrewmccall/sproozi/commit/4c0794a8c744ed3d4bd16fa9f4444e553e3320f4))
* **sessions:** stop Claude Code after a turn that did not complete ([36a8f24](https://github.com/andrewmccall/sproozi/commit/36a8f247b76aab0d3fceba93e85c545f5a14c474))
* **sessions:** stop Claude Code and Copilot after a failed or interrupted turn ([#182](https://github.com/andrewmccall/sproozi/issues/182)) ([dd3a112](https://github.com/andrewmccall/sproozi/commit/dd3a112a16686ecdf34198b493412844fb2960a5))
* **sessions:** stop Copilot after a turn that did not complete ([3ac521c](https://github.com/andrewmccall/sproozi/commit/3ac521cc0b67b659b7626e865961cae8ced49b8e))
* stop a session whatever command was typed in its agent ([180cb4c](https://github.com/andrewmccall/sproozi/commit/180cb4c70417fd197874292b1364c0ff7ecd9869))
* stop a session whatever command was typed in its agent ([#186](https://github.com/andrewmccall/sproozi/issues/186)) ([bc42cde](https://github.com/andrewmccall/sproozi/commit/bc42cdec6f1b5f04b0003d222df0b4e78c81aba7))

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
