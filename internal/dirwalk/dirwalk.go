// Package dirwalk walks directory trees and reuses the listing of each
// directory that did not change since an earlier walk.
//
// A walk calls its function in the order of [filepath.WalkDir]. It omits files
// that the match function of the cache rejects. The caller reads the current
// file state through [fs.DirEntry.Info], and the cache never stores that state.
//
// The cache relies on the file system to change the modification time of a
// directory for each entry that a program creates, deletes, or renames there.
package dirwalk

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"goodkind.io/clyde/internal/clock"
)

// settledAge is the minimum age of a directory modification time at the start
// of its listing. A file system with coarse timestamps can give a later change
// an equal time. FAT has the coarsest unit, which is two seconds.
const settledAge = 3 * time.Second

// Cache stores the listings of the directories that the last completed [Pass]
// visited. Several goroutines can use one cache.
type Cache struct {
	matchFile     func(name string) bool
	now           func() time.Time
	readDirectory func(path string) ([]fs.DirEntry, error)
	// readState reads a current file state without following a symbolic link.
	readState func(path string) (fs.FileInfo, error)

	mu sync.Mutex
	// listings maps a directory path to its listing. No code changes a stored
	// map. Commit replaces it.
	listings map[string]listing
}

// listing is the reduced content of one directory at one directory state.
type listing struct {
	directory fs.FileInfo
	settled   bool
	entries   []listedEntry
}

type listedEntry struct {
	name string
	kind fs.FileMode
}

// New returns an empty cache for files that matchFile accepts.
//
// The function receives a base name and must return an equal result for an
// equal name. A walk still visits every directory.
//
// Example names for a function that accepts the suffix ".jsonl":
//
//	"session.jsonl" accepted
//	"notes.txt"     omitted
func New(matchFile func(name string) bool) *Cache {
	return &Cache{
		matchFile:     matchFile,
		now:           clock.Now,
		readDirectory: os.ReadDir,
		readState:     os.Lstat,
		mu:            sync.Mutex{},
		listings:      nil,
	}
}

// Pass is one walk over one or more roots. One goroutine can use a pass.
type Pass struct {
	cache   *Cache
	prior   map[string]listing
	visited map[string]listing
}

// Begin starts a pass that can reuse the listings of the last committed pass.
//
// One pass can walk several roots. A pass without [Pass.Commit] leaves the
// stored listings unchanged.
//
// Example roots of one Codex pass:
//
//	[]string{"/home/user/.codex/sessions", "/home/user/.codex/archived_sessions"}
func (cache *Cache) Begin() *Pass {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	return &Pass{
		cache:   cache,
		prior:   cache.listings,
		visited: make(map[string]listing, len(cache.listings)),
	}
}

// Commit stores the listings of this pass in the cache.
//
// It drops every directory that the pass did not visit. The stored listings
// stay limited to directories that exist now.
//
// Example stored paths after a program deleted "/projects/b":
//
//	[]string{"/projects", "/projects/a"}
func (pass *Pass) Commit() {
	pass.cache.mu.Lock()
	defer pass.cache.mu.Unlock()

	pass.cache.listings = pass.visited
}

// WalkDir walks the tree at root like [filepath.WalkDir].
//
// It handles errors, [fs.SkipDir], and [fs.SkipAll] like the standard
// function. It omits the files that the match function of the cache rejects.
//
// Example visits, in order:
//
//	"/projects"
//	"/projects/a"
//	"/projects/a/session.jsonl"
//	"/projects/b.jsonl"
func (pass *Pass) WalkDir(root string, visit fs.WalkDirFunc) error {
	info, err := pass.cache.readState(root)
	if err != nil {
		err = visit(root, nil, err)
	} else {
		err = pass.walk(root, fs.FileInfoToDirEntry(info), visit)
	}

	if errors.Is(err, fs.SkipDir) || errors.Is(err, fs.SkipAll) {
		return nil
	}

	return err
}

func (pass *Pass) walk(path string, entry fs.DirEntry, visit fs.WalkDirFunc) error {
	if err := visit(path, entry, nil); err != nil || !entry.IsDir() {
		if errors.Is(err, fs.SkipDir) && entry.IsDir() {
			return nil
		}

		return err
	}

	entries, err := pass.readListing(path)
	if err != nil {
		if err := visit(path, entry, err); err != nil {
			if errors.Is(err, fs.SkipDir) {
				return nil
			}

			return err
		}
	}

	for _, child := range entries {
		childPath := filepath.Join(path, child.name)
		if err := pass.walk(childPath, pass.entryAt(childPath, child), visit); err != nil {
			if errors.Is(err, fs.SkipDir) {
				break
			}

			return err
		}
	}

	return nil
}

// readListing returns the child directories and matching files of one
// directory in name order. It reads the directory when the stored listing is
// unusable.
func (pass *Pass) readListing(path string) ([]listedEntry, error) {
	// Read the clock and the directory state before the entries. A change
	// during or after the read then gives a time that the next pass detects.
	startedAt := pass.cache.now()

	directory, stateErr := pass.cache.readState(path)
	if stateErr == nil {
		prior, found := pass.prior[path]
		if found && prior.settled && sameDirectoryState(prior.directory, directory) {
			pass.visited[path] = prior

			return prior.entries, nil
		}
	}

	read, readErr := pass.cache.readDirectory(path)
	entries := pass.cache.reduce(read)

	if readErr != nil {
		return entries, readErr
	}

	if stateErr == nil {
		pass.visited[path] = listing{
			directory: directory,
			settled:   startedAt.Sub(directory.ModTime()) >= settledAge,
			entries:   entries,
		}
	}

	return entries, nil
}

func (cache *Cache) reduce(read []fs.DirEntry) []listedEntry {
	entries := make([]listedEntry, 0)

	for _, entry := range read {
		if entry.IsDir() || cache.matchFile(entry.Name()) {
			entries = append(entries, listedEntry{name: entry.Name(), kind: entry.Type()})
		}
	}

	return entries
}

// sameDirectoryState also compares the identity and the permissions. A rename
// can put another directory at the path, and a permission change can make the
// directory unreadable. Neither changes the modification time.
func sameDirectoryState(prior fs.FileInfo, current fs.FileInfo) bool {
	return os.SameFile(prior, current) &&
		prior.ModTime().Equal(current.ModTime()) &&
		prior.Mode() == current.Mode() &&
		prior.Size() == current.Size()
}

func (pass *Pass) entryAt(path string, listed listedEntry) fs.DirEntry {
	return walkEntry{listed: listed, path: path, readState: pass.cache.readState}
}

// walkEntry is the [fs.DirEntry] of one listed name at its full path.
type walkEntry struct {
	listed    listedEntry
	path      string
	readState func(path string) (fs.FileInfo, error)
}

// Name returns the base name of the entry.
//
// The walk function receives the full path in its own argument.
//
// Example result for the path "/projects/a/session.jsonl":
//
//	"session.jsonl"
func (entry walkEntry) Name() string { return entry.listed.name }

// IsDir reports whether the entry is a directory.
//
// A symbolic link to a directory is not a directory here.
//
// Example result for a listed file type of [fs.ModeSymlink]:
//
//	false
func (entry walkEntry) IsDir() bool { return entry.listed.kind.IsDir() }

// Type returns the type bits of the entry.
//
// A regular file has no type bits. The result omits the permission bits.
//
// Example results for a directory and a regular file:
//
//	"d---------", "----------"
func (entry walkEntry) Type() fs.FileMode { return entry.listed.kind }

// Info reads the current file state of the entry.
//
// Each call reads the state again. The state of a symbolic link describes the
// link and not its target.
//
// Example error for a file that a program deleted after the listing:
//
//	"lstat /projects/a/session.jsonl: no such file or directory"
func (entry walkEntry) Info() (fs.FileInfo, error) {
	return entry.readState(entry.path)
}
