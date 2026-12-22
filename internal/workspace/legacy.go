package workspace

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/andrewmccall/sproozi/internal/strictjson"
)

// The workspace archive of the releases before 0.4.0.
const version = 1

// FromLegacy is the snapshot of a workspace that a release before 0.4.0 saved. It
// goes at 1.0.
func FromLegacy(data []byte) (*Snapshot, error) {
	old, bundle, files, err := decode(data, int64(len(data)))
	if err != nil {
		return nil, err
	}
	s := &Snapshot{contents: files, manifest: stored{Version: storedVersion, Head: old.Head, Branch: old.Branch,
		Index: old.Index, Format: old.Format, Exclude: old.Exclude}}
	if old.Omitted != nil {
		s.omitted = *old.Omitted
	}
	for _, f := range old.Files {
		s.manifest.Files = append(s.manifest.Files, workingFile{Path: f.Path, Size: f.Size, Mode: f.Mode})
	}
	if s.manifest.Refs, s.pack, err = splitBundle(bundle); err != nil {
		return nil, err
	}
	s.manifest.Pack = int64(len(s.pack))
	s.listing, err = marshalManifest(s.manifest)
	return s, err
}

// splitBundle reads a Git bundle's references and its pack.
func splitBundle(bundle []byte) ([]storedRef, []byte, error) {
	header, pack, ok := bytes.Cut(bundle, []byte("\n\n"))
	lines := strings.Split(string(header), "\n")
	if !ok || lines[0] != "# v2 git bundle" && lines[0] != "# v3 git bundle" {
		return nil, nil, errors.New("workspace: invalid Git bundle")
	}
	var refs []storedRef
	for _, line := range lines[1:] {
		id, name, ok := strings.Cut(line, " ")
		switch {
		case strings.HasPrefix(line, "@object-format="), name == headRef, name == indexRef:
		case !ok || strings.HasPrefix(line, "-") || strings.HasPrefix(line, "@"):
			return nil, nil, errors.New("workspace: invalid Git bundle")
		default:
			refs = append(refs, storedRef{Name: name, ID: id})
		}
	}
	return refs, pack, nil
}

type entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	Mode   int64  `json:"mode"`
	Digest string `json:"digest"`
}
type manifest struct {
	Version int        `json:"version"`
	Head    string     `json:"head"`
	Branch  string     `json:"branch"`
	Index   string     `json:"index"`
	Format  string     `json:"format"`
	Exclude string     `json:"exclude"`
	Bundle  entry      `json:"bundle"`
	Files   []entry    `json:"files"`
	Omitted *Omissions `json:"omitted,omitempty"`
}

func decode(data []byte, max int64) (manifest, []byte, [][]byte, error) {
	var m manifest
	if max < 1 || int64(len(data)) > max {
		return m, nil, nil, errors.New("workspace: archive exceeds byte limit")
	}
	reader := bytes.NewReader(data)
	tr := tar.NewReader(reader)
	ar := archiveReader{tar: tr, max: max}
	read := ar.read
	meta, err := read("manifest.json")
	if err != nil {
		return m, nil, nil, err
	}
	m, err = decodeManifest(meta, max)
	if err != nil {
		return m, nil, nil, err
	}
	bundle, err := read("repository.bundle")
	if err != nil {
		return m, nil, nil, err
	}
	if err = verifyEntry(m.Bundle, bundle, max); err != nil {
		return m, nil, nil, err
	}
	files := make([][]byte, 0, len(m.Files))
	seen := map[string]bool{}
	aliases := map[string]string{}
	total := int64(0)
	for i, e := range m.Files {
		if !validPath(e.Path) || seen[e.Path] || (e.Mode < 0 || e.Mode > 0777) {
			return m, nil, nil, errors.New("workspace: invalid file descriptor")
		}
		if err = recordPortablePath(aliases, e.Path); err != nil {
			return m, nil, nil, err
		}
		seen[e.Path] = true
		b, err := read(fmt.Sprintf("files/%08d", i))
		if err != nil {
			return m, nil, nil, err
		}
		if err = verifyEntry(e, b, max-total); err != nil {
			return m, nil, nil, err
		}
		total += e.Size
		files = append(files, b)
	}
	for p := range seen {
		for parent := filepath.ToSlash(filepath.Dir(p)); parent != "."; parent = filepath.ToSlash(filepath.Dir(parent)) {
			if seen[parent] {
				return m, nil, nil, errors.New("workspace: file/directory collision")
			}
		}
	}
	if _, err = tr.Next(); err != io.EOF {
		return m, nil, nil, errors.New("workspace: unexpected archive contents")
	}
	// tar.Reader accepts bytes after its end markers; reject nonzero trailing data.
	tail, err := io.ReadAll(reader)
	if err != nil {
		return m, nil, nil, err
	}
	for _, b := range tail {
		if b != 0 {
			return m, nil, nil, errors.New("workspace: trailing archive data")
		}
	}
	return m, bundle, files, nil
}
func verifyEntry(e entry, b []byte, max int64) error {
	sum := sha256.Sum256(b)
	if e.Size < 0 || e.Size > max || int64(len(b)) != e.Size || len(e.Digest) != 64 || hex.EncodeToString(sum[:]) != e.Digest {
		return errors.New("workspace: entry size or digest mismatch")
	}
	return nil
}

type archiveReader struct {
	tar *tar.Reader
	max int64
}

func (a archiveReader) read(name string) ([]byte, error) {

	h, err := a.tar.Next()
	if err != nil {
		return nil, err
	}
	if h.Name != name || h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > a.max || h.Mode != 0600 || h.Linkname != "" || len(h.PAXRecords) > 0 {
		return nil, errors.New("workspace: invalid archive entry")
	}
	b, err := io.ReadAll(io.LimitReader(a.tar, a.max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) != h.Size {
		return nil, errors.New("workspace: incomplete archive entry")
	}
	return b, nil

}

func decodeManifest(meta []byte, max int64) (manifest, error) {
	var m manifest
	if err := strictjson.Decode(meta, 8, &m); err != nil {
		return m, fmt.Errorf("workspace: manifest: %w", err)
	}
	if m.Version != version || (m.Format != sha1Format && m.Format != sha256Format) || !oid(m.Head, m.Format) || !oid(m.Index, m.Format) || len(m.Files) > maxEntries || int64(len(m.Exclude)) > max {
		return m, errors.New("workspace: invalid manifest")
	}
	if m.Bundle.Path != "repository.bundle" || m.Bundle.Mode != 0600 {
		return m, errors.New("workspace: invalid bundle descriptor")
	}
	if o := m.Omitted; o != nil {
		// Names were stored as they were.
		for i, e := range o.Listed {
			o.Listed[i] = omission(e.Path, strings.Map(graphic, e.Reason))
		}
		if !o.Valid() {
			return m, errors.New("workspace: invalid manifest")
		}
	}
	return m, nil
}
