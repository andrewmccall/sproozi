# Repository analyzers

A golangci-lint module plugin (`sproozilint`, wired in `.custom-gcl.yml`) for
mistakes this repository has repeated. Each rule's message names the fix, and
each was shown to catch the past commit it is named after.

| Analyzer | Reports | Fix the message names | Past mistake |
| --- | --- | --- | --- |
| `semanticequal` | `reflect.DeepEqual` on values that can hold `resource.Quantity`, `metav1.Time`, `MicroTime`, `FieldsV1` or a label or field selector | `equality.Semantic.DeepEqual` | `df665bfa` introduced, `04508deb` fixed: the controller rejected its own sandbox Pod and runs timed out after their Pod completed |
| `privatetemp` | `t.TempDir()` outside `internal/privatefs` and `internal/testutil` | `testutil.PrivateDir(t)` | On Windows the runner's elevated account owns `t.TempDir()`, so privatefs refuses it and the test fails only on Windows CI; most recently `13962115` |
| `testsleep` | `time.Sleep`, or `<-time.After(d)` on its own, in a `_test.go` file outside a function literal passed to `synctest.Test` | Wait for the condition (a channel, `testutil.Eventually`) or run the test in `synctest.Test` | Fixed sleeps flaked tests under load (main-history class 11: nine fixes; 17 CI runs lost to timing). `c925c5d4` fixed the CI flake in `TestModelOutcomesAreRecorded` row 2 by replacing `time.Sleep(200ms)` with `synctest.Wait`; `00081a1f` the race-shard flake in the shared stop flight test |

`make lint` runs these tests, then golangci-lint with the plugin. To run the
analyzers alone, for example against an older checkout:

```sh
(cd hack/lint && go build -o /tmp/sproozilint ./cmd/sproozilint)
/tmp/sproozilint ./...
```

`make lint` builds no build tags, so files behind `live`, `e2e` or `dnsstall`
are not linted there; check them with, for example,
`/tmp/sproozilint -tags live,dnsstall ./test/acceptance/ ./cmd/gateway/`.

`golang.org/x/tools` stays at the version `GOLANGCI_LINT_VERSION` requires; see
`go.mod`.
