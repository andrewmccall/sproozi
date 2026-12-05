package localsetup

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/andrewmccall/sproozi/internal/testutil"
)

// Docker writes progress to stderr. Stderr past its 16 KiB bound keeps its
// start for the error message; it must not close the pipe and so fail or
// kill a command that would otherwise succeed.
func TestDockerOutputTruncatesLongStderrInsteadOfFailing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the Docker CLI")
	}
	fake := func(t *testing.T, exit int) Docker {
		dir := testutil.PrivateDir(t)
		script := "#!/bin/sh\nprintf '%20000s' progress >&2\necho done\nexit " + strconv.Itoa(exit) + "\n"
		binary := filepath.Join(dir, "docker")
		if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		return Docker{Binary: binary, Socket: filepath.Join(dir, "docker.sock"), Config: dir}
	}
	out, err := fake(t, 0).Output(t.Context(), nil, "build")
	if err != nil || strings.TrimSpace(out) != "done" {
		t.Fatalf("succeeding command with 20000 bytes of stderr: out=%q err=%.200v", out, err)
	}
	_, err = fake(t, 3).Output(t.Context(), nil, "build")
	if err == nil || len(err.Error()) > 16<<10+64 || !strings.HasSuffix(err.Error(), "[output truncated]") {
		t.Fatalf("failing command with 20000 bytes of stderr: %d-byte error ending %q", len(err.Error()), err.Error()[max(len(err.Error())-40, 0):])
	}
}
