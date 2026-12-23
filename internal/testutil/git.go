package testutil

import "os/exec"

// Git is a git command for a fixture repository. It starts no background
// maintenance: a commit otherwise leaves one running, whose lock file comes and
// goes in .git while the test copies the repository.
func Git(args ...string) *exec.Cmd {
	return exec.Command("git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
}
