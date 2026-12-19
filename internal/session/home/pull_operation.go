package home

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	"github.com/google/uuid"

	"github.com/andrewmccall/sproozi/internal/work"
)

// serviceIDFile keeps the random ID of this installation's service, made
// once by the first pull that needs it. Moving it aside is safe: an
// unfinished pull keeps the operation its entry records, and a new ID's pull
// replaces one never claimed.
const serviceIDFile = "service-id.json"

type serviceID struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
}

// sharedPullOperation is the operation the CLI of releases up to v0.3.1
// sends for a pull without --operation. It depends on the session alone, so
// every machine sent the same one and it cannot tell them apart.
func sharedPullOperation(session string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("sproozi/pull/"+session)).String()
}

// pullOperation is this installation's operation for pulling a session. The
// same installation always derives the same one, so a repeat after a lost
// reply or a restart is the same pull to the executor, and another
// installation's is another pull, which the executor refuses once the
// session is claimed.
func (s *Service) pullOperation(session string) (string, error) {
	id, err := s.serviceID()
	if err != nil {
		return "", err
	}
	return uuid.NewSHA1(id, []byte("sproozi/pull/"+session)).String(), nil
}

// serviceID reads the installation's ID, or makes it durable before its
// first use.
func (s *Service) serviceID() (uuid.UUID, error) {
	s.storageMu.Lock()
	defer s.storageMu.Unlock()
	path := filepath.Join(s.config.Directory, serviceIDFile)
	data, err := readPrivate(path, 4<<10)
	if errors.Is(err, fs.ErrNotExist) {
		id := uuid.New()
		data = fmt.Appendf(nil, "{\"version\":1,\"id\":%q}\n", id)
		return id, atomicWrite(s.config.Directory, serviceIDFile, data)
	}
	if err != nil {
		return uuid.Nil, err
	}
	var record serviceID
	if err = decode(data, &record); err != nil || record.Version != 1 || !work.CanonicalID(record.ID) {
		return uuid.Nil, rejectedError(fmt.Sprintf("home: %s is not a valid service ID; move it aside, then pull again",
			path))
	}
	return uuid.Parse(record.ID)
}
