// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package diff

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/alibaba/open-code-review/internal/gitcmd"
)

// withStderr annotates an *exec.ExitError from an svn invocation with the
// command's stderr. Without it every failure surfaces as a bare
// "exit status 1" and operators cannot tell network errors from auth or
// working-copy lock problems.
func withStderr(err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
	}
	return err
}

type svnStatus struct {
	Entries []struct {
		Path string `xml:"path,attr"`
		WC   struct {
			Item string `xml:"item,attr"`
		} `xml:"wc-status"`
	} `xml:"target>entry"`
}

// IsSVNWorkingCopy reports a Subversion checkout rather than a Git worktree.
func IsSVNWorkingCopy(dir string) bool { return isSVNWorkingCopy(dir) }

func isSVNWorkingCopy(dir string) bool {
	gitCmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	gitCmd.Dir = dir
	if gitCmd.Run() == nil {
		return false
	}
	cmd := exec.Command("svn", "info", "--show-item", "wc-root", dir)
	return cmd.Run() == nil
}

func (p *Provider) runSVN(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "svn", args...)
	cmd.Dir = p.repoDir
	return cmd.Output()
}

func (p *Provider) getSVNWorkspaceDiffSet(ctx context.Context) (DiffSet, error) {
	statusOut, err := p.runSVN(ctx, "status", "--xml")
	if err != nil {
		return DiffSet{}, fmt.Errorf("svn status: %w", err)
	}
	var status svnStatus
	if err := xml.Unmarshal(statusOut, &status); err != nil {
		return DiffSet{}, fmt.Errorf("parse svn status: %w", err)
	}
	items := make(map[string]string, len(status.Entries))
	for _, entry := range status.Entries {
		path := filepath.ToSlash(entry.Path)
		if filepath.IsAbs(entry.Path) {
			if rel, relErr := filepath.Rel(p.repoDir, entry.Path); relErr == nil {
				path = filepath.ToSlash(rel)
			}
		}
		items[path] = entry.WC.Item
	}

	diffOut, err := p.runSVN(ctx, "diff", "--notice-ancestry", "--depth", "infinity")
	if err != nil {
		return DiffSet{}, fmt.Errorf("svn diff: %w", err)
	}
	combined := convertSVNDiff(string(diffOut), items)
	diffs, err := ParseDiffText(ctx, combined, p.repoDir, "", p.runner)
	if err != nil {
		return DiffSet{}, err
	}
	return partitionDiffs(diffs, nil), nil
}

func convertSVNDiff(input string, statuses map[string]string) string {
	var out strings.Builder
	var currentPath string
	for _, line := range strings.Split(input, "\n") {
		if path, ok := strings.CutPrefix(line, "Index: "); ok {
			path = filepath.ToSlash(path)
			currentPath = path
			fmt.Fprintf(&out, "diff --git a/%s b/%s\n", path, path)
			continue
		}
		if strings.HasPrefix(line, "===") {
			continue
		}
		if strings.HasPrefix(line, "Cannot display: file marked as a binary type") {
			fmt.Fprintf(&out, "Binary files a/%s and b/%s differ\n", currentPath, currentPath)
			continue
		}
		if strings.HasPrefix(line, "--- ") && (statuses[svnHeaderPath(line[4:])] == "added" || strings.Contains(line, "(nonexistent)") || strings.Contains(line, "(revision 0)")) {
			out.WriteString("new file mode 100644\n--- /dev/null\n")
			continue
		}
		if strings.HasPrefix(line, "+++ ") && (statuses[svnHeaderPath(line[4:])] == "deleted" || strings.Contains(line, "(nonexistent)")) {
			out.WriteString("deleted file mode 100644\n+++ /dev/null\n")
			continue
		}
		out.WriteString(line)
		out.WriteByte('\n')
	}
	return out.String()
}

func svnHeaderPath(header string) string {
	if i := strings.IndexByte(header, '\t'); i >= 0 {
		header = header[:i]
	}
	return filepath.ToSlash(header)
}

func (p *Provider) svnRemoteIdentity(ctx context.Context) string {
	out, err := p.runSVN(ctx, "info", "--show-item", "repos-root-url")
	if err != nil {
		return ""
	}
	return canonicalRemote(strings.TrimSpace(string(out)))
}

// NewSVNCommitProvider selects the changes introduced by a single SVN revision.
func NewSVNCommitProvider(repoDir, revision string, runner *gitcmd.Runner) *Provider {
	return &Provider{repoDir: repoDir, mode: ModeCommit, commit: revision, runner: runner, svn: true}
}

// NewSVNRangeProvider compares two SVN repository snapshots directly.
// SVN ranges do not use Git's merge-base behavior.
func NewSVNRangeProvider(repoDir, from, to string, runner *gitcmd.Runner) *Provider {
	return &Provider{repoDir: repoDir, mode: ModeRange, from: from, to: to, runner: runner, svn: true}
}

// getSVNRevisionDiffSet retrieves history from the repository, not the
// possibly dirty working copy. Both boundaries are immutable SVN revisions.
func (p *Provider) getSVNRevisionDiffSet(ctx context.Context) (DiffSet, error) {
	var args []string
	var target string
	switch p.mode {
	case ModeCommit:
		n, err := strconv.ParseUint(p.commit, 10, 64)
		if err != nil || n == 0 {
			return DiffSet{}, fmt.Errorf("SVN revision must be a positive integer: %q", p.commit)
		}
		args = []string{"diff", "--depth", "infinity", "-c", p.commit}
		target = p.commit
	case ModeRange:
		start, e1 := strconv.ParseUint(p.from, 10, 64)
		end, e2 := strconv.ParseUint(p.to, 10, 64)
		if e1 != nil || e2 != nil || start == 0 || start >= end {
			return DiffSet{}, fmt.Errorf("invalid SVN revision range %q:%q", p.from, p.to)
		}
		args = []string{"diff", "--depth", "infinity", "-r", p.from + ":" + p.to}
		target = p.to
	default:
		return DiffSet{}, fmt.Errorf("SVN revision provider requires a commit or range")
	}
	out, err := p.runSVN(ctx, args...)
	if err != nil {
		return DiffSet{}, fmt.Errorf("svn %s: %w", strings.Join(args, " "), err)
	}
	converted := convertSVNDiff(string(out), nil)
	diffs, err := ParseDiffText(ctx, converted, p.repoDir, "svn:"+target, p.runner)
	if err != nil {
		return DiffSet{}, err
	}
	return partitionDiffs(diffs, GitignorePatterns(p.loadGitignorePatterns())), nil
}

// ReadSVNRevisionFile reads content as it was in the specified repository
// revision, including files removed or modified in the current working copy.
// The explicit peg revision ensures old paths remain addressable after deletion.
func ReadSVNRevisionFile(ctx context.Context, root, relativePath, revision string) (string, error) {
	n, err := strconv.ParseUint(revision, 10, 64)
	if err != nil || n == 0 {
		return "", fmt.Errorf("invalid SVN revision %q", revision)
	}
	if filepath.IsAbs(relativePath) {
		return "", fmt.Errorf("absolute SVN paths are not allowed")
	}
	clean := filepath.ToSlash(filepath.Clean(relativePath))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("SVN file path %q is outside working copy", relativePath)
	}
	// Fast path: when the working copy is exactly at the requested revision
	// and the file is unmodified locally, the on-disk bytes ARE the revision
	// content and a plain file read replaces a network `svn cat` round trip.
	// Large-tree reviews issue hundreds of such reads; over a slow intranet
	// server that reliably times out and fails the whole review.
	if content, ok, err := readSVNLocalIfCurrent(ctx, root, clean, revision); err == nil && ok {
		return content, nil
	}
	info := exec.CommandContext(ctx, "svn", "info", "--show-item", "url")
	info.Dir = root
	rootURL, err := info.Output()
	if err != nil {
		return "", fmt.Errorf("svn info url: %w", withStderr(err))
	}
	u, err := url.Parse(strings.TrimSpace(string(rootURL)))
	if err != nil || u.Scheme == "" {
		return "", fmt.Errorf("invalid SVN working copy URL")
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + clean
	u.RawPath = ""
	targetURL := u.String() + "@" + revision
	cmd := exec.CommandContext(ctx, "svn", "cat", "-r", revision, "--", targetURL)
	cmd.Dir = root
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	output, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("svn cat -r %s %q: %w: %s", revision, clean, err, strings.TrimSpace(errBuf.String()))
	}
	return string(output), nil
}

// SVNLocalRevision reports the working copy's revision when the tree is a
// single clean revision, and whether the check itself succeeded. Only such a
// copy may serve local reads: any local edit (modified/added/deleted),
// mixed-revision path, or switched subtree means the on-disk bytes no longer
// equal the requested snapshot and the caller must fall back to the server.
//
// `svnversion` is the right primitive here, not `svn info` + `svn status`:
// status reports a mixed-revision-but-unmodified tree as clean, and
// `svn info --show-item revision .` returns the directory's own revision,
// which can equal the target while a subtree sits at an older one. svnversion
// emits a bare revision (e.g. "42") only for a uniform clean copy, and adds
// "M"/"S"/"P"/":" markers for local edits, switches, and mixed revisions.
func SVNLocalRevision(ctx context.Context, root string) (string, bool) {
	cmd := exec.CommandContext(ctx, "svnversion", "--no-newline", ".")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		return "", false
	}
	rev := strings.TrimSpace(string(out))
	// A bare one-or-more-digit string is the only accepted form. Anything
	// else is rejected: "" (empty), "42M"/"42S"/"42P" (local changes, switched
	// subtree, property mismatch), "1:2"/"1:2M" (mixed revisions), and
	// "Unversioned directory" all contain a non-digit.
	if rev == "" {
		return "", false
	}
	for _, c := range rev {
		if c < '0' || c > '9' {
			return "", false
		}
	}
	return rev, true
}

// readSVNLocalIfCurrent serves the revision content from disk when the
// working copy is clean and exactly at `revision`. A missing local file
// reports ok=false so the caller can try the server path (a mixed-rev
// subtree could still hold an older revision of the path).
func readSVNLocalIfCurrent(ctx context.Context, root, cleanPath, revision string) (string, bool, error) {
	wcRev, ok := SVNLocalRevision(ctx, root)
	if !ok || wcRev != revision {
		return "", false, nil
	}
	full := filepath.Join(root, filepath.FromSlash(cleanPath))
	info, err := os.Stat(full)
	if err != nil || !info.Mode().IsRegular() {
		return "", false, nil
	}
	content, err := os.ReadFile(full)
	if err != nil {
		return "", false, nil // fall back to the server rather than failing
	}
	return string(content), true, nil
}
