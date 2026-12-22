package workspace

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/andrewmccall/sproozi/internal/privatefs"
)

// PrepareRevision is a clean, detached snapshot of a stored workspace at the
// revision it records. It performs no network operation. scratch must be private
// storage; it holds the objects and the revision's files, which each may take
// maxBytes. The caller authorizes the new execution and passes a context with a
// deadline, as for Publish.
func PrepareRevision(ctx context.Context, source Source, revision, scratch string, maxBytes int64) (*Snapshot, error) {
	return prepareMade(ctx, scratch, maxBytes, func(g gitRunner, dir, repo string) error {
		meta, err := Publish(ctx, source, repo, maxBytes)
		if err != nil {
			return err
		}
		if revision == "" || revision != meta.Revision {
			return errors.New("workspace: request the exact full recorded Git revision")
		}
		// Nothing that an agent committed is written out here before our own rules took it.
		if err = checkTree(ctx, g, repo, revision, true); err != nil {
			return err
		}
		if err = checkTreeSize(ctx, g, repo, revision, maxBytes); err != nil {
			return err
		}
		if _, err = g.run(ctx, repo, "checkout", quietFlag, "--force", "--detach", revision); err != nil {
			return err
		}
		_, err = g.run(ctx, repo, "clean", quietFlag, "-fdx")
		return err
	})
}

// PrepareEmpty is a repository holding one empty commit: the seed for a task whose
// native worker fetches its own source.
func PrepareEmpty(ctx context.Context, scratch string) (*Snapshot, error) {
	return prepareMade(ctx, scratch, maxListing, func(g gitRunner, dir, repo string) error {
		if _, err := g.run(ctx, dir, "init", quietFlag, "--template=", repo); err != nil {
			return err
		}
		_, err := g.run(ctx, repo, "commit", quietFlag, "--allow-empty", "-m", "Initialize controlled workspace")
		return err
	})
}

// prepareMade is a snapshot of the repository that fill makes, which goes with it.
func prepareMade(ctx context.Context, scratch string, maxBytes int64, fill func(g gitRunner, dir, repo string) error) (*Snapshot, error) {
	dir, err := privatefs.TempDir(scratch, ".sproozi-workspace-")
	if err != nil {
		return nil, err
	}
	s, err := func() (*Snapshot, error) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return nil, err
		}
		repo := filepath.Join(dir, "workspace")
		if err := fill(gitRunner{home: dir, limit: maxListing}, dir, repo); err != nil {
			return nil, err
		}
		return Prepare(ctx, repo, Selection{}, maxBytes)
	}()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s.made = dir
	return s, nil
}

// checkTreeSize refuses a tree whose files together take more than maxBytes.
func checkTreeSize(ctx context.Context, g gitRunner, repo, tree string, maxBytes int64) error {
	out, err := g.run(ctx, repo, "ls-tree", "-rlz", tree)
	if err != nil {
		return err
	}
	total := int64(0)
	for _, item := range splitZero(out) {
		meta, _, _ := strings.Cut(item, "\t")
		fields := strings.Fields(meta)
		if len(fields) != 4 {
			return errors.New("workspace: invalid tree")
		}
		n, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || n < 0 || n > math.MaxInt64-total {
			return errors.New("workspace: invalid Git object size")
		}
		total += n
	}
	if total > maxBytes {
		return fmt.Errorf("%w: the revision's files take %s of %s", ErrByteLimit, mebibytes(total), mebibytes(maxBytes))
	}
	return nil
}
