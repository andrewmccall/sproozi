package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/andrewmccall/sproozi/internal/boundedio"
)

// userExcludesFile resolves core.excludesFile as Git does for root: the
// repository value wins over the global value, which wins over the XDG
// default. It reads values with --no-includes and never runs Git inside the
// repository, so no repository or global hooks, filters or includes run. It
// returns "" when no excludes file exists.
func userExcludesFile(ctx context.Context, root string) (string, error) {
	if _, err := (tree{root: root}).entry(".git/config"); err != nil {
		return "", err
	}
	value, err := configPath(ctx, "--file", filepath.Join(root, ".git", "config"))
	if err != nil {
		return "", err
	}
	if value == "" {
		if value, err = configPath(ctx, "--global"); err != nil {
			return "", err
		}
	}
	if value == "" {
		config := os.Getenv("XDG_CONFIG_HOME")
		if config == "" {
			home := os.Getenv("HOME")
			if home == "" {
				var err error
				home, err = os.UserHomeDir()
				if err != nil {
					return "", nil
				}
			}
			config = filepath.Join(home, ".config")
		}
		value = filepath.Join(config, "git", "ignore")
	}
	if !filepath.IsAbs(value) {
		// Git opens a relative excludes file from the top of the work tree.
		value = filepath.Join(root, value)
	}
	value = filepath.Clean(value)
	info, err := os.Stat(value)
	if err != nil || !info.Mode().IsRegular() {
		return "", nil
	}
	return value, nil
}

// configPath reads core.excludesFile from one config scope with the caller's
// environment, so ~ and the global file resolve for the real user.
func configPath(ctx context.Context, scope ...string) (string, error) {
	args := append([]string{"config"}, scope...)
	args = append(args, "--no-includes", "--type=path", "--get", "core.excludesFile")
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = os.TempDir()
	out := &boundedio.Buffer{Max: 8192}
	stderr := &boundedio.Buffer{Max: 4096, Truncate: true}
	cmd.Stdout = out
	cmd.Stderr = stderr
	err := cmd.Run()
	if out.Exceeded() {
		return "", errors.New("workspace: core.excludesFile is longer than 8 KiB")
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil // the key is not set
		}
		return "", fmt.Errorf("workspace: read core.excludesFile: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	value := strings.TrimSpace(out.String())
	if strings.ContainsAny(value, "\x00\r\n") {
		return "", errors.New("workspace: invalid core.excludesFile")
	}
	return value, nil
}
