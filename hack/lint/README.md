# Repository analyzers

A golangci-lint module plugin (`sproozilint`, wired in `.custom-gcl.yml`) for
mistakes this repository has repeated. Each rule's message names the fix, and
each was shown to catch the past commit it is named after.

| Analyzer | Reports | Fix the message names | Past mistake |
| --- | --- | --- | --- |
| `semanticequal` | `reflect.DeepEqual` on values that can hold `resource.Quantity`, `metav1.Time`, `MicroTime`, `FieldsV1` or a label or field selector | `equality.Semantic.DeepEqual` | `df665bfa` introduced, `04508deb` fixed: the controller rejected its own sandbox Pod and runs timed out after their Pod completed |
| `privatetemp` | `t.TempDir()` outside `internal/privatefs` and `internal/testutil` | `testutil.PrivateDir(t)` | On Windows the runner's elevated account owns `t.TempDir()`, so privatefs refuses it and the test fails only on Windows CI; most recently `13962115` |

`make lint` runs these tests, then golangci-lint with the plugin. To run the
analyzers alone, for example against an older checkout:

```sh
(cd hack/lint && go build -o /tmp/sproozilint ./cmd/sproozilint)
/tmp/sproozilint ./...
```

`golang.org/x/tools` stays at the version `GOLANGCI_LINT_VERSION` requires; see
`go.mod`.
