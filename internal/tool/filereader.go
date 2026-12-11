// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package tool

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alibaba/open-code-review/internal/diff"
	"github.com/alibaba/open-code-review/internal/gitcmd"
	"github.com/alibaba/open-code-review/internal/pathutil"
)

// ReviewMode represents the active review mode.
type ReviewMode int

const (
	// ModeWorkspace reads files from the current working tree.
	ModeWorkspace ReviewMode = iota
	// ModeRange reads files as they exist at a specific git ref (--to value).
	ModeRange
	// ModeCommit reads files as they exist at a specific commit hash.
	ModeCommit
	ModeEmpty
)

// ParseReviewMode returns the correct ReviewMode based on provided flag values.
func ParseReviewMode(from, to, commit string) ReviewMode {
	if commit != "" {
		return ModeCommit
	}
	if from != "" && to != "" {
		return ModeRange
	}
	return ModeWorkspace
}

// RefValue returns the git ref that should be used for reading file contents
// in range or commit mode. Returns ("", false) for workspace mode.
func (m ReviewMode) RefValue(toRef, commit string) (string, bool) {
	switch m {
	case ModeRange:
		return toRef, true
	case ModeCommit:
		return commit, true
	default:
		return "", false
	}
}

// FileReader resolves file contents according to the active review mode.
type FileReader struct {
	RepoDir string
	Mode    ReviewMode
	// Ref is the git ref to use for ModeRange (--to) or ModeCommit (--commit).
	// Empty for ModeWorkspace.
	Ref    string
	Runner *gitcmd.Runner
	SVN    bool // SVN history uses svn cat rather than git show
	// The caches are scoped to this reader (one review run), never shared globally.
	cache *svnReaderCache
}

// SVN reader state is an indirection so FileReader can be copied by the
// comparison-side access layer without copying synchronization primitives.
type svnReaderCache struct {
	cacheMu       sync.Mutex
	fileCache     map[string]string
	cacheBytes    int
	svnFilesMu    sync.Mutex
	svnFileNames  []string
	svnFilesReady bool
	// localFastPath guards one-time detection of whether the working copy is
	// clean and sitting exactly at fr.Ref. When true, revision reads are
	// served from disk instead of one `svn cat` network round trip per file.
	localMu       sync.Mutex
	localResolved bool
	localEligible bool
}

var svnReaderInitMu sync.Mutex

func (fr *FileReader) svnCache() *svnReaderCache {
	svnReaderInitMu.Lock()
	defer svnReaderInitMu.Unlock()
	if fr.cache == nil {
		fr.cache = &svnReaderCache{}
	}
	return fr.cache
}

// svnLocalFastPath reports whether revision reads for this review may be
// served directly from the working copy: it must be clean and committed at
// exactly fr.Ref. Detected once per FileReader (per review run) because the
// working copy is leased to this review for its whole duration.
func (fr *FileReader) svnLocalFastPath(ctx context.Context) bool {
	if fr.Mode == ModeWorkspace || fr.Ref == "" {
		return false
	}
	state := fr.svnCache()
	state.localMu.Lock()
	defer state.localMu.Unlock()
	if state.localResolved {
		return state.localEligible
	}
	rev, ok := diff.SVNLocalRevision(ctx, fr.RepoDir)
	state.localEligible = ok && rev == fr.Ref
	state.localResolved = true
	return state.localEligible
}

// Read returns the full content of a file path (relative to RepoDir),
// resolved according to the active review mode.
// - Workspace: reads directly from the filesystem.
// - Range / Commit: uses `git show <Ref>:<path>` to read at the given ref.
// Read caches successful SVN reads for the duration of one review, with a
// bounded memory budget. Workspace reviews analyze one admitted diff snapshot;
// callers must create a fresh FileReader for a new review after editing files.
func (fr *FileReader) Read(ctx context.Context, path string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if fr.SVN {
		state := fr.svnCache()
		state.cacheMu.Lock()
		content, ok := state.fileCache[path]
		state.cacheMu.Unlock()
		if ok {
			return content, nil
		}
	}
	content, err := fr.readUncached(ctx, path)
	if err != nil || !fr.SVN || len(content) > 8<<20 {
		return content, err
	}
	state := fr.svnCache()
	state.cacheMu.Lock()
	if state.fileCache == nil {
		state.fileCache = make(map[string]string)
	}
	if _, exists := state.fileCache[path]; !exists && state.cacheBytes+len(content) <= 64<<20 {
		state.fileCache[path] = content
		state.cacheBytes += len(content)
	}
	state.cacheMu.Unlock()
	return content, nil
}

func (fr *FileReader) readUncached(ctx context.Context, path string) (string, error) {
	if fr.SVN && fr.Mode != ModeWorkspace {
		if fr.svnLocalFastPath(ctx) {
			// Clean working copy committed exactly at fr.Ref: the on-disk
			// bytes are the revision contents. Saves one `svn cat` server
			// round trip per file, which on large intranet repositories was
			// the dominant cause of failed reviews.
			content, err := fr.readFromDisk(path)
			if err == nil {
				return content, nil
			}
			// Missing or unreadable on disk (sparse checkout, mixed-rev
			// subtree): fall through to the server so history stays exact.
		}
		return diff.ReadSVNRevisionFile(ctx, fr.RepoDir, path, fr.Ref)
	}
	switch fr.Mode {
	case ModeEmpty:
		return "", fmt.Errorf("file %q does not exist in the empty tree", path)
	case ModeWorkspace:
		return fr.readFromDisk(path)
	case ModeRange, ModeCommit:
		return fr.readFromGitShow(ctx, path)
	default:
		return fr.readFromDisk(path)
	}
}

func (fr *FileReader) readFromDisk(path string) (string, error) {
	fullPath, err := fr.resolveWorkspacePath(path)
	if err != nil {
		return "", err
	}
	content, err := os.ReadFile(fullPath)
	if err != nil {
		return "", fmt.Errorf("read file %q: %w", path, err)
	}
	return string(content), nil
}

func (fr *FileReader) resolveWorkspacePath(path string) (string, error) {
	repoRoot, err := pathutil.CanonicalPath(fr.RepoDir)
	if err != nil {
		return "", fmt.Errorf("resolve repository path %q: %w", fr.RepoDir, err)
	}

	fullPath := filepath.Join(repoRoot, path)
	if !pathutil.WithinBase(repoRoot, fullPath) {
		return "", fmt.Errorf("file path %q is outside repository", path)
	}

	resolvedPath, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return fullPath, nil
		}
		return "", fmt.Errorf("resolve file %q: %w", path, err)
	}
	if !pathutil.WithinBase(repoRoot, resolvedPath) {
		return "", fmt.Errorf("file path %q is outside repository", path)
	}
	info, err := os.Stat(resolvedPath)
	if err != nil {
		return "", fmt.Errorf("stat file %q: %w", path, err)
	}
	if err := validateWorkspaceFileMode(path, info.Mode()); err != nil {
		return "", err
	}
	return resolvedPath, nil
}

func validateWorkspaceFileMode(path string, mode os.FileMode) error {
	// Opening a FIFO can block before a reader is available to observe cancellation.
	if mode&os.ModeNamedPipe != 0 {
		return fmt.Errorf("file %q is a named pipe", path)
	}
	return nil
}

func (fr *FileReader) readFromGitShow(parentCtx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(parentCtx, 30*time.Second)
	defer cancel()

	args := []string{"-c", "core.quotepath=false", "show", "--end-of-options", fr.Ref + ":" + path}
	if fr.Runner != nil {
		output, err := fr.Runner.Output(ctx, fr.RepoDir, args...)
		if err != nil {
			return "", fmt.Errorf("git show %s:%s: %w", fr.Ref, path, err)
		}
		return string(output), nil
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = fr.RepoDir
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git show %s:%s: %w", fr.Ref, path, err)
	}
	return string(output), nil
}

// ReadLines returns a window of lines from the file plus the total line count.
// startLine is 1-based; maxLines is the maximum number of lines to collect.
func (fr *FileReader) ReadLines(ctx context.Context, path string, startLine, maxLines int) ([]string, int, error) {
	if fr.SVN {
		content, err := fr.Read(ctx, path)
		if err != nil {
			return nil, 0, err
		}
		return scanLines(bytes.NewBufferString(content), startLine, maxLines)
	}
	switch fr.Mode {
	case ModeEmpty:
		return nil, 0, fmt.Errorf("file %q does not exist in the empty tree", path)
	case ModeWorkspace:
		return fr.readLinesFromDisk(path, startLine, maxLines)
	case ModeRange, ModeCommit:
		innerCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		return fr.readLinesFromGitShow(innerCtx, path, startLine, maxLines)
	default:
		return fr.readLinesFromDisk(path, startLine, maxLines)
	}
}

// scanLines reads from r line by line, collecting at most maxLines lines
// starting from startLine (1-based), while counting the total number of lines.
// The behavior matches strings.Split(content, "\n") for trailing-newline files.
func scanLines(r io.Reader, startLine, maxLines int) ([]string, int, error) {
	br := bufio.NewReader(r)
	var collected []string
	lineNum := 0
	lastHadNewline := false

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			lineNum++
			lastHadNewline = line[len(line)-1] == '\n'
			trimmed := strings.TrimSuffix(line, "\n")
			trimmed = strings.TrimSuffix(trimmed, "\r")
			if lineNum >= startLine && len(collected) < maxLines {
				collected = append(collected, trimmed)
			}
		}
		if err != nil {
			if err != io.EOF {
				return nil, 0, err
			}
			break
		}
	}

	if lastHadNewline {
		lineNum++
		if lineNum >= startLine && len(collected) < maxLines {
			collected = append(collected, "")
		}
	}

	return collected, lineNum, nil
}

func (fr *FileReader) readLinesFromDisk(path string, startLine, maxLines int) ([]string, int, error) {
	fullPath, err := fr.resolveWorkspacePath(path)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return nil, 0, fmt.Errorf("read file %q: %w", path, err)
	}
	defer f.Close()

	return scanLines(f, startLine, maxLines)
}

func (fr *FileReader) readLinesFromGitShow(ctx context.Context, path string, startLine, maxLines int) ([]string, int, error) {
	args := []string{"-c", "core.quotepath=false", "show", "--end-of-options", fr.Ref + ":" + path}

	var collected []string
	var totalLines int

	if fr.Runner != nil {
		err := fr.Runner.Stream(ctx, fr.RepoDir, func(stdout io.Reader) error {
			var scanErr error
			collected, totalLines, scanErr = scanLines(stdout, startLine, maxLines)
			return scanErr
		}, args...)
		if err != nil {
			return nil, 0, fmt.Errorf("git show %s:%s: %w", fr.Ref, path, err)
		}
		return collected, totalLines, nil
	}

	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = fr.RepoDir
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, 0, fmt.Errorf("git show %s:%s: %w", fr.Ref, path, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("git show %s:%s: %w", fr.Ref, path, err)
	}

	collected, totalLines, scanErr := scanLines(stdoutPipe, startLine, maxLines)
	if scanErr != nil {
		cmd.Process.Kill()
	}
	waitErr := cmd.Wait()

	if scanErr != nil {
		return nil, 0, fmt.Errorf("git show %s:%s: %w", fr.Ref, path, scanErr)
	}
	if waitErr != nil {
		return nil, 0, fmt.Errorf("git show %s:%s: %w", fr.Ref, path, waitErr)
	}
	return collected, totalLines, nil
}
