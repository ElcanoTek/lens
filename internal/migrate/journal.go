// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// JournalName is the journal's file name inside the journal directory
// (<parent of the Lens home>/.lens-migrate, root:root 0700).
const JournalName = "state.json"

// maxJournal caps the journal migrate-layout reads back.
const maxJournal = 1 << 20

// journalVersion is the journal format this code writes and reads.
const journalVersion = 1

// FileID names an object by inode, which a rename keeps: how resume tells
// whether a rename happened when the process died between the rename and its
// journal entry.
type FileID struct {
	Dev uint64 `json:"dev"`
	Ino uint64 `json:"ino"`
}

// Rename is one journaled rename. Intent is written (and fsynced) before the
// rename, Done after it.
type Rename struct {
	// Label names the rename uniquely within a migration (swap,
	// carry:managed-files, ...).
	Label string `json:"label"`
	From  string `json:"from"`
	To    string `json:"to"`
	// Moved is the object at From before the rename.
	Moved FileID `json:"moved"`
	// Exchange marks a RENAME_EXCHANGE: Other is the object at To before,
	// which ends at From.
	Exchange bool    `json:"exchange,omitempty"`
	Other    *FileID `json:"other,omitempty"`
	Done     bool    `json:"done"`
}

// UnitState is a unit as the stop and clear found it, so step 10 can put
// back what it changed and nothing else.
type UnitState struct {
	Name string `json:"name"`
	// LoadState, ActiveState and UnitFileState as systemctl show gave them.
	Load   string `json:"load"`
	Active string `json:"active"`
	File   string `json:"file"`
	// Saved is the name, in the journal directory, of a copy of the unit
	// file the stop and clear removed from /etc/systemd/system (the legacy
	// lens.service, an old firecrawl.service); LinkTarget is what a symlink
	// there pointed at.
	Saved      string `json:"saved,omitempty"`
	LinkTarget string `json:"link_target,omitempty"`
}

// Journal is migrate-layout's record of a migration in progress. It lives in
// root's own 0700 directory beside the Lens home, written by rename and
// fsynced, so a crash or a reboot never leaves half a journal.
type Journal struct {
	Version int    `json:"version"`
	Started string `json:"started"`
	// Stamp is the UTC time the migration started, in the names it makes
	// (lens.legacy-<stamp>, .lens-retired/<stamp>).
	Stamp string `json:"stamp"`

	// The paths, fixed at the start so resume acts on the same ones.
	App      string `json:"app"`
	Src      string `json:"src"`
	StateDir string `json:"state_dir"`
	User     string `json:"user"`

	// The target release.
	Release string `json:"release"`
	Commit  string `json:"commit"`

	// Names in the Lens home's parent: the home built in preflight, and the
	// legacy home after the swap. NewSrc is the fresh clone an earlier
	// release's preflight made; none is made now, but its journal resumes.
	NewHome string `json:"new_home"`
	NewSrc  string `json:"new_src,omitempty"`
	Legacy  string `json:"legacy"`
	// LegacyID is the legacy home as preflight found it.
	LegacyID FileID `json:"legacy_id"`

	// What the stop and clear found and changed.
	Cleared    bool        `json:"cleared"`
	Units      []UnitState `json:"units,omitempty"`
	Linger     bool        `json:"linger"`
	UserActive bool        `json:"user_active"`

	// Step is the last step finished (1 preflight ... 10 start).
	Step    int      `json:"step"`
	Renames []Rename `json:"renames,omitempty"`
	// Notes are what the operator is told at the end (a carried name
	// replaced by an empty one, a foreign state directory retired, ...).
	Notes []string `json:"notes,omitempty"`
}

// rename returns the journaled rename with label, or nil.
func (j *Journal) rename(label string) *Rename {
	for i := range j.Renames {
		if j.Renames[i].Label == label {
			return &j.Renames[i]
		}
	}
	return nil
}

// note records something to tell the operator, once.
func (j *Journal) note(msg string) {
	for _, n := range j.Notes {
		if n == msg {
			return
		}
	}
	j.Notes = append(j.Notes, msg)
}

// journalStore reads and writes the journal in dir.
type journalStore struct {
	dir string
	// uid is the owner the directory and file must have (root; the test
	// user in tests).
	uid int
}

// ensureDir makes the journal directory root-only, or checks the one there.
func (s journalStore) ensureDir() error {
	if err := os.Mkdir(s.dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return s.checkDir()
}

func (s journalStore) checkDir() error {
	var st unix.Stat_t
	if err := unix.Lstat(s.dir, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || int(st.Uid) != s.uid || st.Mode&0o077 != 0 {
		return fmt.Errorf("%s is not a directory only this user can use", s.dir)
	}
	return nil
}

// exists reports whether a journal is there.
func (s journalStore) exists() (bool, error) {
	_, err := os.Lstat(filepath.Join(s.dir, JournalName))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// load reads the journal without following a link or blocking on a FIFO.
func (s journalStore) load() (*Journal, error) {
	if err := s.checkDir(); err != nil {
		return nil, err
	}
	path := filepath.Join(s.dir, JournalName)
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0) //nolint:gosec // in root's 0700 directory, checked above
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != s.uid {
		return nil, fmt.Errorf("%s is not a regular file of this user's", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxJournal+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxJournal {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxJournal)
	}
	var j Journal
	if err := json.Unmarshal(raw, &j); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if j.Version != journalVersion {
		return nil, fmt.Errorf("%s is journal version %d; this binary reads version %d", path, j.Version, journalVersion)
	}
	return &j, nil
}

// save writes the journal: a fresh 0600 file, fsynced, renamed over the old
// one, then the directory fsynced.
func (s journalStore) save(j *Journal) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := filepath.Join(s.dir, "."+JournalName+"."+hex.EncodeToString(suffix[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|unix.O_NOFOLLOW, 0o600) //nolint:gosec // fresh name in root's 0700 directory
	if err != nil {
		return err
	}
	if _, err = f.Write(append(data, '\n')); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(s.dir, JournalName))
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(s.dir)
}

// syncDir fsyncs one of root's directories (a parent in T, the journal's,
// the unit directory), so a rename or a new name in it is on disk; a
// directory of the service's is flushed through its pinned descriptor
// instead.
func syncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	return unix.Fsync(fd)
}

// lstatID is the inode at path, not following a link there.
func lstatID(path string) (FileID, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return FileID{}, err
	}
	return FileID{Dev: st.Dev, Ino: st.Ino}, nil
}

// reconcile settles every rename whose intent was journaled but not its
// result, by asking where its object is now: at To, the rename happened; at
// From, it did not, and the intent is dropped so the step makes it again.
// Anywhere else (both gone, or another object at both) needs a person.
func (j *Journal) reconcile() error {
	kept := j.Renames[:0]
	for _, r := range j.Renames {
		if r.Done {
			kept = append(kept, r)
			continue
		}
		at, errTo := lstatID(r.To)
		if errTo == nil && at == r.Moved {
			r.Done = true
			kept = append(kept, r)
			continue
		}
		from, errFrom := lstatID(r.From)
		if errFrom == nil && from == r.Moved {
			continue
		}
		return fmt.Errorf("cannot tell whether %s happened: %s is neither at %s nor at %s; look at both by hand",
			r.Label, describeID(r.Moved), r.From, r.To)
	}
	j.Renames = kept
	return nil
}

func describeID(id FileID) string { return fmt.Sprintf("inode %d on device %d", id.Ino, id.Dev) }
