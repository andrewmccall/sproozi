// Package savedsession makes and opens saved sessions for tests.
package savedsession

import (
	"bytes"
	"cmp"
	"context"
	"path/filepath"

	"github.com/andrewmccall/sproozi/internal/checkpoint"
	"github.com/andrewmccall/sproozi/internal/harness"
)

// Capture saves a stopped visit whose conversation thread ended, or which had none.
func Capture(ctx context.Context, kind harness.NativeKind, home, workspace, thread string, includeIgnored []string,
	maxBytes int64) ([]byte, checkpoint.Metadata, error) {
	var out bytes.Buffer
	if _, err := checkpoint.Capture(ctx, &out, checkpoint.Selection{Harness: kind, Home: home, Workspace: workspace,
		Thread: thread, Proven: thread != "", IncludeIgnored: includeIgnored}, maxBytes); err != nil {
		return nil, checkpoint.Metadata{}, err
	}
	meta, err := checkpoint.Inspect(out.Bytes(), maxBytes)
	return out.Bytes(), meta, err
}

// Restore publishes a saved session below target and returns its workspace.
func Restore(ctx context.Context, data []byte, target string, maxBytes int64) (string, error) {
	from, err := checkpoint.NewReader(bytes.NewReader(data), maxBytes)
	if err != nil {
		return "", err
	}
	defer from.Close()
	return filepath.Join(target, "workspace"),
		from.Restore(ctx, cmp.Or(from.Summary.Harness, harness.NativeCodex), target, "")
}
