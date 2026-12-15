// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package tool

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	gitGrepMaxCount = 100
	gitGrepTimeout  = 10 * time.Second

	// Keep even a single huge source line from dominating the LLM context.
	maxCodeSearchLineBytes = 1024
)

// boundedSearchLine preserves UTF-8 while capping huge single-line matches.
// Git search uses this before returning text to the agent.
func boundedSearchLine(line string) string {
	if len(line) <= maxCodeSearchLineBytes {
		return line
	}
	end := maxCodeSearchLineBytes
	for end > 0 && !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end] + "... [line truncated]"
}

// svnMatchExcerpt preserves the beginning of a match when a long line is clipped.
func svnMatchExcerpt(line string, matchStart int) string {
	if len(line) <= maxCodeSearchLineBytes {
		return line
	}
	start := max(0, min(matchStart-maxCodeSearchLineBytes/4, len(line)-maxCodeSearchLineBytes))
	for start > 0 && !utf8.RuneStart(line[start]) {
		start--
	}
	end := min(len(line), start+maxCodeSearchLineBytes)
	for end < len(line) && !utf8.RuneStart(line[end]) {
		end--
	}
	result := line[start:end]
	if start > 0 {
		result = "[line truncated] ..." + result
	}
	if end < len(line) {
		result += "... [line truncated]"
	}
	return result
}

// Lowercasing can change byte widths, so map the lowercase offset back to the source.
func originalLowercaseOffset(line string, lowerOffset int) int {
	for offset, r := range line {
		if lowerOffset <= 0 {
			return offset
		}
		lowerOffset -= utf8.RuneLen(unicode.ToLower(r))
	}
	return len(line)
}

// CodeSearchProvider uses git grep for Git and native SVN file enumeration for Subversion.
type CodeSearchProvider struct {
	FileReader *FileReader
	cacheState *codeSearchCache
	Access     *CodeAccess
}

type codeSearchCache struct {
	mu     sync.Mutex
	values map[string]string
}

func NewCodeSearch(fr *FileReader) *CodeSearchProvider {
	return &CodeSearchProvider{FileReader: fr, cacheState: &codeSearchCache{}}
}

func (p *CodeSearchProvider) Tool() Tool { return CodeSearch }

func (p *CodeSearchProvider) Execute(ctx context.Context, args map[string]any) (string, error) {
	return p.Access.execute(ctx, args, p.FileReader, func(reader *FileReader) (string, error) {
		selected := &CodeSearchProvider{FileReader: reader, cacheState: p.cacheState}
		return selected.execute(ctx, args)
	})
}

func (p *CodeSearchProvider) execute(ctx context.Context, args map[string]any) (string, error) {
	searchText, _ := args["search_text"].(string)
	caseSensitive, _ := args["case_sensitive"].(bool)
	usePerlRegexp, _ := args["use_perl_regexp"].(bool)

	patterns, err := NormalizeFilePatterns(args["file_patterns"])
	if err != nil {
		return "Error: " + err.Error(), nil
	}
	var pathspec []string
	for _, s := range patterns {
		if s == "" {
			continue
		}
		if hasTraversalPathComponent(s) {
			return "Error: file_patterns must not contain ..", nil
		}
		// Treat backslashes as separators so Windows pathspecs match.
		pathspec = append(pathspec, strings.ReplaceAll(s, "\\", "/"))
	}

	if strings.TrimSpace(searchText) == "" {
		return "Error: search_text is blank", nil
	}
	// Per-review memoization: only successful results are saved. The cache is
	// bounded and keyed by every search parameter affecting the result.
	key := fmt.Sprintf("%d|%t|%q|%q|%q|%t|%t|%q", p.FileReader.Mode, p.FileReader.SVN, p.FileReader.RepoDir, p.FileReader.Ref, searchText, caseSensitive, usePerlRegexp, pathspec)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cache := p.cacheState
	if cache == nil {
		cache = &codeSearchCache{}
		p.cacheState = cache
	}
	cache.mu.Lock()
	cached, ok := cache.values[key]
	cache.mu.Unlock()
	if ok {
		return cached, nil
	}

	var result string
	if p.FileReader.SVN {
		result, err = p.svnGrep(ctx, searchText, caseSensitive, usePerlRegexp, pathspec)
	} else {
		result, err = p.gitGrep(ctx, searchText, caseSensitive, usePerlRegexp, pathspec)
	}
	if err != nil {
		return "", err
	}
	if len(result) <= 128<<10 {
		cache.mu.Lock()
		if cache.values == nil {
			cache.values = make(map[string]string)
		}
		if len(cache.values) < 128 {
			cache.values[key] = result
		}
		cache.mu.Unlock()
	}
	return result, nil
}

func (p *CodeSearchProvider) buildGrepArgs(searchText string, caseSensitive bool, usePerlRegexp bool, noIndex bool, pathspec []string) []string {
	// core.quotepath=false reports non-ASCII paths literally instead of as
	// quoted octal escapes, which file_read cannot open.
	//
	// -I keeps binary files out of the match set. Without it git answers a
	// binary hit with "Binary file <path> matches", a line with no line number
	// that the parser below drops, so a search whose hits are all binary would
	// return an empty result instead of the documented no-match string.
	cmdArgs := []string{"--no-pager", "-c", "core.quotepath=false", "grep", "-I"}

	if noIndex {
		// Non-git directory: search the working tree directly while still
		// honoring .gitignore and skipping .git (via --exclude-standard).
		cmdArgs = append(cmdArgs, "--no-index", "--exclude-standard")
	} else if p.FileReader.Ref == "" {
		cmdArgs = append(cmdArgs, "--untracked")
	}

	if !caseSensitive {
		cmdArgs = append(cmdArgs, "-i")
	}
	if usePerlRegexp {
		cmdArgs = append(cmdArgs, "-P")
	} else {
		cmdArgs = append(cmdArgs, "-F")
	}

	cmdArgs = append(cmdArgs, "-n", "--no-color")
	// git grep limits matches per file. Fetch one extra to distinguish an exact
	// limit from truncated results, then enforce the global limit below.
	cmdArgs = append(cmdArgs, "--max-count", fmt.Sprintf("%d", gitGrepMaxCount+1))

	cmdArgs = append(cmdArgs, "-e", searchText)

	if ref := p.FileReader.Ref; ref != "" {
		if strings.HasPrefix(ref, "-") {
			// Defense-in-depth: reject option-like refs here even though
			// validateReviewRefs already verifies the ref upstream.
			// NOTE: git grep < 2.45 does not support --end-of-options before
			// the revision, so this is the one git invocation where we can't
			// rely on that separator.
			return nil
		}
		cmdArgs = append(cmdArgs, ref)
	}

	cmdArgs = append(cmdArgs, "--")
	cmdArgs = append(cmdArgs, pathspec...)

	return cmdArgs
}

func hasTraversalPathComponent(pathspec string) bool {
	norm := strings.ReplaceAll(pathspec, "\\", "/")
	return slices.Contains(strings.Split(norm, "/"), "..")
}

func (p *CodeSearchProvider) runGitGrep(parentCtx context.Context, cmdArgs []string) (string, string, error) {
	ctx, cancel := context.WithTimeout(parentCtx, gitGrepTimeout)
	defer cancel()

	if p.FileReader.Runner != nil {
		stdout, stderr, err := p.FileReader.Runner.RunSplit(ctx, p.FileReader.RepoDir, cmdArgs...)
		if ctx.Err() != nil && err != nil {
			return "", "", ctx.Err()
		}
		return stdout, stderr, err
	}

	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Dir = p.FileReader.RepoDir

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if ctx.Err() != nil && err != nil && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == -1 {
		return "", "", ctx.Err()
	}
	return stdout.String(), stderr.String(), err
}

func (p *CodeSearchProvider) gitGrep(ctx context.Context, searchText string, caseSensitive bool, usePerlRegexp bool, pathspec []string) (string, error) {
	if p.FileReader.Mode == ModeEmpty {
		return "No matches found", nil
	}
	cmdArgs := p.buildGrepArgs(searchText, caseSensitive, usePerlRegexp, false, pathspec)
	if cmdArgs == nil {
		return "Error: ref must not start with '-'", nil
	}

	outStr, errStr, err := p.runGitGrep(ctx, cmdArgs)

	// Non-git directory: `git grep` exits 128 with "not a git repository".
	// `ocr scan` supports plain directories, so retry in --no-index mode, which
	// searches the working tree directly while still honoring .gitignore.
	// Ref-based search needs a real repo, so it is not retried.
	if err != nil && p.FileReader.Ref == "" && isNotGitRepoError(err, errStr) {
		cmdArgs = p.buildGrepArgs(searchText, caseSensitive, usePerlRegexp, true, pathspec)
		outStr, errStr, err = p.runGitGrep(ctx, cmdArgs)
	}

	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "", fmt.Errorf("git grep timed out; try narrowing file_patterns to a more specific path: %w", err)
		}
		if errors.Is(err, context.Canceled) {
			return "", err
		}
		if outStr == "" {
			var exitErr *exec.ExitError
			exitCode := -1
			if errors.As(err, &exitErr) {
				exitCode = exitErr.ExitCode()
			}
			if errStr == "" && exitCode == 1 {
				return "No matches found", nil
			}
			trimmedErr := trimGitUsage(errStr, exitCode)
			if trimmedErr == "" {
				return "", fmt.Errorf("git grep failed: %w", err)
			}
			if usePerlRegexp && exitCode == 128 && isPerlRegexpCompileError(trimmedErr) {
				trimmedErr += `; fix the regular expression (e.g. use \( for a literal opening parenthesis), or set use_perl_regexp=false to search for the entire text literally`
			}
			return "", fmt.Errorf("git grep failed: %w: %s", err, trimmedErr)
		}
	}

	lines := strings.Split(strings.TrimRight(outStr, "\n"), "\n")

	type match struct {
		lineNum int
		content string
	}
	fileMatches := make(map[string][]match)
	var fileOrder []string
	seen := make(map[string]bool)

	hasRef := p.FileReader.Ref != ""
	splitN := 3
	offset := 0
	if hasRef {
		splitN = 4
		offset = 1
	}

	matchCount := 0
	truncated := false
	matchedFiles := make(map[string]bool)
	for _, line := range lines {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ":", splitN)
		if len(parts) < splitN {
			continue
		}
		fname := parts[offset]
		ln, parseErr := strconv.Atoi(parts[offset+1])
		if parseErr != nil {
			// Skip lines whose line-number field is not numeric.
			continue
		}
		// Count every file with a text match, including those beyond the render
		// budget, so the truncation note can report the true matched-file count.
		matchedFiles[fname] = true
		if matchCount >= gitGrepMaxCount {
			// Keep scanning to finish counting matched files, but render no more.
			truncated = true
			continue
		}
		m := match{lineNum: ln, content: boundedSearchLine(parts[offset+2])}
		if !seen[fname] {
			seen[fname] = true
			fileOrder = append(fileOrder, fname)
		}
		fileMatches[fname] = append(fileMatches[fname], m)
		matchCount++
	}

	var sb strings.Builder
	if truncated {
		sb.WriteString(fmt.Sprintf("Note: Showing the first %d matches across %d matching files. Some files are partially shown or omitted entirely. Narrow file_patterns to see the rest.\n", gitGrepMaxCount, len(matchedFiles)))
	}

	for _, path := range fileOrder {
		matches := fileMatches[path]
		sb.WriteString(fmt.Sprintf("File: %s\nMatch lines: %d\n", path, len(matches)))
		for _, m := range matches {
			sb.WriteString(fmt.Sprintf("%d|%s\n", m.lineNum, m.content))
		}
		sb.WriteString("\n")
	}

	if err != nil && errStr != "" {
		sb.WriteString(fmt.Sprintf("Warning: %s\n", strings.TrimSpace(errStr)))
	}

	return sb.String(), nil
}

func trimGitUsage(stderr string, exitCode int) string {
	stderr = strings.TrimSpace(stderr)
	if exitCode == 129 {
		if idx := strings.IndexByte(stderr, '\n'); idx >= 0 {
			stderr = stderr[:idx]
		}
	}
	return strings.TrimSpace(stderr)
}

func isNotGitRepoError(err error, stderr string) bool {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 &&
		(strings.Contains(stderr, "not a git repository") || strings.Contains(stderr, ".git")) {
		return true
	}
	return false
}

// svnGrep searches SVN-versioned working-copy files or historical revision
// contents without launching Git. Results use the same readable format and
// global match limit as gitGrep.
func (p *CodeSearchProvider) svnGrep(parent context.Context, term string, caseSensitive, usePerlRegexp bool, patterns []string) (string, error) {
	ctx, cancel := context.WithTimeout(parent, svnSearchTimeout)
	defer cancel()

	files, err := svnFiles(ctx, p.FileReader)
	if err != nil {
		return "", err
	}

	var expression *regexp.Regexp
	if usePerlRegexp {
		pattern := term
		if !caseSensitive {
			pattern = "(?i)" + pattern
		}
		expression, err = regexp.Compile(pattern)
		if err != nil {
			return "", fmt.Errorf("SVN code_search regex is invalid or uses unsupported PCRE syntax: %w", err)
		}
	}
	needle := term
	if !caseSensitive {
		needle = strings.ToLower(term)
	}

	var output strings.Builder
	totalMatches, displayed := 0, 0
	skipped, candidates := 0, 0
	for _, name := range files {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("SVN code_search timed out; try narrowing file_patterns: %w", err)
		}
		if !matchSVNFilePattern(name, patterns) {
			continue
		}
		candidates++

		content, err := p.FileReader.Read(ctx, name)
		if err != nil {
			// Local deleted, inaccessible, and switched paths can be enumerated
			// by svn status. They do not have searchable workspace contents.
			// History reads hit the repository server; an intranet server can
			// fail transiently on a handful of files while the rest of the
			// search succeeds. Aborting the whole call for one file starved
			// reviews of most search results (observed: reviews failed with
			// "read SVN revision file" errors on otherwise healthy runs), so
			// skip unreadable files and report them instead.
			skipped++
			continue
		}
		if len(content) > 8*1024*1024 || strings.IndexByte(content, 0) >= 0 {
			continue
		}
		lines := strings.Split(content, "\n")
		var fileResult strings.Builder
		inFile := 0
		for i, line := range lines {
			if err := ctx.Err(); err != nil {
				return "", fmt.Errorf("SVN code_search timed out: %w", err)
			}
			matchStart := -1
			if expression != nil {
				if loc := expression.FindStringIndex(line); loc != nil {
					matchStart = loc[0]
				}
			} else if caseSensitive {
				matchStart = strings.Index(line, term)
			} else {
				matchStart = strings.Index(strings.ToLower(line), needle)
				if matchStart > 0 && len(line) > maxCodeSearchLineBytes {
					matchStart = originalLowercaseOffset(line, matchStart)
				}
			}
			if matchStart < 0 {
				continue
			}
			totalMatches++
			if displayed < gitGrepMaxCount {
				fmt.Fprintf(&fileResult, "%d|%s\n", i+1, svnMatchExcerpt(line, matchStart))
				inFile++
				displayed++
			}
		}
		if inFile > 0 {
			fmt.Fprintf(&output, "File: %s\nMatch lines: %d\n%s\n", name, inFile, fileResult.String())
		}
	}
	if skipped > 0 {
		// Surface unreadable files so the agent can retry them individually
		// with file_read instead of being left to guess why results are thin.
		if displayed == 0 && candidates == skipped {
			return "", fmt.Errorf("SVN code_search: all %d candidate file(s) unreadable", skipped)
		}
		if displayed == 0 {
			return fmt.Sprintf("No matches found (%d unreadable file(s) skipped)", skipped), nil
		}
		output.WriteString(fmt.Sprintf("Note: %d unreadable file(s) skipped.\n", skipped))
	}
	if displayed == 0 {
		return "No matches found", nil
	}
	if totalMatches > gitGrepMaxCount {
		return fmt.Sprintf("Note: Showing the first %d of %d matches. Some files are partially shown or omitted entirely. Narrow file_patterns to see the rest.\n", gitGrepMaxCount, totalMatches) + output.String(), nil
	}
	return output.String(), nil
}

func isPerlRegexpCompileError(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.Replace(line, "\uFF1A", ":", 1)
		_, diagnostic, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		diagnostic = strings.TrimSpace(diagnostic)
		if strings.HasPrefix(diagnostic, "-e option, '") ||
			strings.HasPrefix(diagnostic, "pcre2_compile failed") {
			return true
		}
	}
	return false
}
