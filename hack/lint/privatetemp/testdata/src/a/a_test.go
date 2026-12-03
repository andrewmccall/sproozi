package a

import "testing"

func TestFixture(t *testing.T) {
	_ = t.TempDir() // want `t.TempDir\(\) is owned by the runner's elevated account on Windows, where privatefs refuses it; use testutil.PrivateDir\(t\)`
}

func helper(tb testing.TB) string {
	return tb.TempDir() // want `use testutil.PrivateDir`
}

func BenchmarkFixture(b *testing.B) {
	_ = b.TempDir() // want `use testutil.PrivateDir`
}
