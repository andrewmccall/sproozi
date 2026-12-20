package workspace

import (
	"bytes"
	"errors"
	"strings"
)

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
