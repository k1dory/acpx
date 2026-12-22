package acpv2

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	v2 "github.com/caelis-labs/acp-go-sdk/experimental/v2"
)

// Outbox keeps submissions until the agent has them. Its methods may be called at the same time.
type Outbox interface {
	// Save stores a submission, in place of the one with its session and key. It returns once the
	// submission would survive a crash.
	Save(s Submission) error
	// Remove forgets one; one that is not there is no error.
	Remove(sessionID v2.SessionId, key v2.IdempotencyKey) error
	// List is a session's submissions, the oldest first.
	List(sessionID v2.SessionId) ([]Submission, error)
}

// DirOutbox is an Outbox in a directory, one file for each submission. The files hold the
// prompts' text: only their owner can read them.
type DirOutbox struct{ dir string }

// NewDirOutbox opens an outbox, making its directory when there is none.
func NewDirOutbox(dir string) (*DirOutbox, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &DirOutbox{dir: dir}, nil
}

// hashed is an id as a part of a file name: ids are the agent's and may hold anything.
func hashed(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:16])
}

func (o *DirOutbox) path(sessionID v2.SessionId, key v2.IdempotencyKey) string {
	return filepath.Join(o.dir, hashed(string(sessionID))+"-"+hashed(string(key))+".json")
}

// Save implements Outbox.
func (o *DirOutbox) Save(s Submission) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(o.dir, ".tmp-*") // 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), o.path(s.SessionID, s.Key)); err != nil {
		return err
	}
	return syncDir(o.dir)
}

// Remove implements Outbox.
func (o *DirOutbox) Remove(sessionID v2.SessionId, key v2.IdempotencyKey) error {
	if err := os.Remove(o.path(sessionID, key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// List implements Outbox. A file that cannot be read as a submission is an error, with those
// that can: a prompt is not lost in silence.
func (o *DirOutbox) List(sessionID v2.SessionId) ([]Submission, error) {
	entries, err := os.ReadDir(o.dir)
	if err != nil {
		return nil, err
	}
	var out []Submission
	var errs []error
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), hashed(string(sessionID))+"-") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(o.dir, e.Name()))
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since
		}
		var s Submission
		if err == nil {
			err = json.Unmarshal(b, &s)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("outbox: %s: %w", e.Name(), err))
			continue
		}
		out = append(out, s)
	}
	slices.SortStableFunc(out, func(a, b Submission) int {
		return cmp.Or(a.Created.Compare(b.Created), cmp.Compare(a.Key, b.Key))
	})
	return out, errors.Join(errs...)
}
