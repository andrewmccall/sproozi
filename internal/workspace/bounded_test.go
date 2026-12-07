package workspace

import (
	"errors"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// exec.Cmd copies Git's output through io.Copy (see internal/boundedio).
func TestGitOutputOverTheLimitFailsWithErrByteLimit(t *testing.T) {
	g := gitRunner{home: testutil.PrivateDir(t), limit: 16}
	out, err := g.run(t.Context(), testutil.PrivateDir(t), "help", "-a")
	if !errors.Is(err, ErrByteLimit) || len(out) > 16 {
		t.Errorf("git help -a with a 16-byte limit: err=%v returned %d bytes", err, len(out))
	}
}

func TestGitErrorKeepsOnlyTheStartOfLongStderr(t *testing.T) {
	g := gitRunner{home: testutil.PrivateDir(t), limit: 1 << 20}
	// Git echoes an unknown option to stderr; the error also names it once.
	option := "--" + strings.Repeat("x", 20000)
	_, err := g.run(t.Context(), testutil.PrivateDir(t), option)
	if err == nil {
		t.Fatal("git accepted an unknown option")
	}
	if kept := len(err.Error()) - len(option); kept > 4096+256 {
		t.Errorf("git error kept %d bytes besides the option, want about 4096", kept)
	}
}
