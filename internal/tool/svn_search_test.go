// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package tool

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

// svnFileURL builds a `file://` URL SVN accepts on every platform. A bare
// `file://` + Windows path yields `file://c:/...`, whose drive letter SVN
// parses as a host; the canonical form is `file:///C:/...`.
func svnFileURL(path string) string {
	p := filepath.ToSlash(path)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return "file://" + p
}

func svnSearchFixture(t *testing.T) string {
	t.Helper()
	for _, cmd := range []string{"svn", "svnadmin"} {
		if _, err := exec.LookPath(cmd); err != nil {
			t.Skipf("%s is unavailable", cmd)
		}
	}
	root := t.TempDir()
	repository := filepath.Join(root, "repo")
	wc := filepath.Join(root, "wc")
	run := func(dir, cmd string, args ...string) {
		t.Helper()
		c := exec.Command(cmd, args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v: %s", cmd, args, err, out)
		}
	}
	write := func(name, value string) {
		t.Helper()
		p := filepath.Join(wc, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(value), 0644); err != nil {
			t.Fatal(err)
		}
	}
	run("", "svnadmin", "create", repository)
	run("", "svn", "checkout", svnFileURL(repository), wc)
	write("src/hello.c", "const char* msg = \"OLD_DATA_ONLY\";\n")
	write("src/deleted.c", "const char* msg = \"DELETED_AT_R2\";\n")
	write("src/\u4e2d\u6587\u6587\u4ef6.c", "const char* name = \"UTF8_NAME_ONLY\";\n")
	write("space name.c", "const char* space = \"SPACE_NAME_ONLY\";\n")
	run(wc, "svn", "add", "src", "space name.c")
	run(wc, "svn", "commit", "-m", "r1")
	write("src/hello.c", "const char* msg = \"NEW_DATA_ONLY\";\n")
	run(wc, "svn", "delete", "src/deleted.c")
	run(wc, "svn", "commit", "-m", "r2")
	write("src/hello.c", "const char* msg = \"LOCAL_ONLY\";\n")
	write("src/added.c", "const char* msg = \"SCHEDULED_ADD_ONLY\";\n")
	run(wc, "svn", "add", "src/added.c")
	write("untracked.c", "const char* msg = \"UNTRACKED_ONLY\";\n")
	return wc
}

func TestSVNNativeSearchWorkspace(t *testing.T) {
	root := svnSearchFixture(t)
	fr := &FileReader{RepoDir: root, Mode: ModeWorkspace, SVN: true}
	code := NewCodeSearch(fr)
	find := NewFileFind(fr)
	ctx := context.Background()

	for _, tc := range []struct{ text, want string }{
		{"LOCAL_ONLY", "src/hello.c"},
		{"SCHEDULED_ADD_ONLY", "src/added.c"},
		{"UTF8_NAME_ONLY", "src/\u4e2d\u6587\u6587\u4ef6.c"},
		{"SPACE_NAME_ONLY", "space name.c"},
	} {
		got, err := code.Execute(ctx, map[string]any{"search_text": tc.text})
		if err != nil || !strings.Contains(got, tc.want) {
			t.Errorf("SVN workspace search %q: %q, %v", tc.text, got, err)
		}
	}
	if got, err := code.Execute(ctx, map[string]any{"search_text": "UNTRACKED_ONLY"}); err != nil || got != "No matches found" {
		t.Errorf("untracked files should not be searched: %q, %v", got, err)
	}
	if got, err := code.Execute(ctx, map[string]any{
		"search_text": "LOCAL_ONLY", "file_patterns": []any{"src/\u4e2d\u6587*.c"},
	}); err != nil || got != "No matches found" {
		t.Errorf("file_patterns should narrow SVN search: %q, %v", got, err)
	}
	if got, err := code.Execute(ctx, map[string]any{
		"search_text": "local_only", "file_patterns": []any{"src/"},
	}); err != nil || !strings.Contains(got, "src/hello.c") {
		t.Errorf("case insensitive path search: %q, %v", got, err)
	}
	if got, err := code.Execute(ctx, map[string]any{
		"search_text": "LOCAL_[A-Z]+", "use_perl_regexp": true,
	}); err != nil || !strings.Contains(got, "src/hello.c") {
		t.Errorf("regex search: %q, %v", got, err)
	}
	for _, tc := range []struct{ query, want string }{
		{"hello.c", "src/hello.c"},
		{"\u4e2d\u6587\u6587\u4ef6", "src/\u4e2d\u6587\u6587\u4ef6.c"},
		{"added.c", "src/added.c"},
	} {
		got, err := find.Execute(ctx, map[string]any{"query_name": tc.query})
		if err != nil || !strings.Contains(got, tc.want) {
			t.Errorf("SVN file_find %q: %q, %v", tc.query, got, err)
		}
	}
	if got, err := find.Execute(ctx, map[string]any{"query_name": "untracked.c"}); err != nil || !strings.Contains(got, "not found") {
		t.Errorf("untracked file_find: %q, %v", got, err)
	}
}

func TestSVNNativeSearchHistoricalSnapshot(t *testing.T) {
	root := svnSearchFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		revision string
		needle   string
		found    bool
	}{
		{"1", "OLD_DATA_ONLY", true},
		{"2", "OLD_DATA_ONLY", false},
		{"2", "NEW_DATA_ONLY", true},
		{"2", "LOCAL_ONLY", false},
		{"1", "DELETED_AT_R2", true},
	} {
		fr := &FileReader{RepoDir: root, SVN: true, Ref: tc.revision, Mode: ModeCommit}
		got, err := NewCodeSearch(fr).Execute(ctx, map[string]any{
			"search_text": tc.needle, "file_patterns": []any{"src/"},
		})
		if err != nil {
			t.Fatalf("revision %s: %v", tc.revision, err)
		}
		found := strings.Contains(got, "File:")
		if found != tc.found {
			t.Errorf("revision %s searching %s: %s", tc.revision, tc.needle, got)
		}
	}
	for _, tc := range []struct {
		revision string
		found    bool
	}{
		{"1", true},
		{"2", false},
	} {
		fr := &FileReader{RepoDir: root, SVN: true, Ref: tc.revision, Mode: ModeRange}
		got, err := NewFileFind(fr).Execute(ctx, map[string]any{"query_name": "deleted.c"})
		if err != nil {
			t.Fatal(err)
		}
		found := strings.Contains(got, "src/deleted.c")
		if found != tc.found {
			t.Errorf("file_find at r%s: %s", tc.revision, got)
		}
	}
}

// A clean working copy already updated to the reviewed revision serves
// history reads and the versioned inventory locally; results must remain
// identical to the server-backed path.
func TestSVNHistoricalSearchOnCleanWorkingCopy(t *testing.T) {
	root := svnSearchFixture(t)
	// svnSearchFixture leaves local edits + scheduled additions behind; revert
	// everything and update to r2 so the copy is clean at the reviewed revision.
	runIn := func(args ...string) {
		t.Helper()
		cmd := exec.Command("svn", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("svn %v: %v: %s", args, err, out)
		}
	}
	runIn("revert", "-R", ".")
	runIn("update", "-r", "2")
	// A scheduled add survives revert as an unversioned file; `svn status`
	// must still report a clean tree for the fast path to engage.
	if _, err := os.Stat(filepath.Join(root, "src", "added.c")); err == nil {
		_ = os.Remove(filepath.Join(root, "src", "added.c"))
		_ = os.Remove(filepath.Join(root, "untracked.c"))
	}

	ctx := context.Background()
	fr := &FileReader{RepoDir: root, SVN: true, Ref: "2", Mode: ModeCommit}
	if !fr.svnLocalFastPath(ctx) {
		t.Skip("working copy is not clean at r2 in this environment")
	}
	got, err := NewCodeSearch(fr).Execute(ctx, map[string]any{
		"search_text": "NEW_DATA_ONLY", "file_patterns": []any{"src/"},
	})
	if err != nil || !strings.Contains(got, "src/hello.c") {
		t.Fatalf("local fast-path search: %q, %v", got, err)
	}
	// Local-only and r1-only markers must not appear.
	for _, absent := range []string{"LOCAL_ONLY", "OLD_DATA_ONLY"} {
		out, err := NewCodeSearch(fr).Execute(ctx, map[string]any{
			"search_text": absent, "file_patterns": []any{"src/"},
		})
		if err != nil || strings.Contains(out, "File:") {
			t.Errorf("revision 2 local search returned %q for %s: %v", out, absent, err)
		}
	}
	// file_find uses the same locally-built inventory.
	found, err := NewFileFind(fr).Execute(ctx, map[string]any{"query_name": "hello.c"})
	if err != nil || !strings.Contains(found, "src/hello.c") {
		t.Fatalf("local fast-path file_find: %q, %v", found, err)
	}
}

func TestSVNPatternsAndTraversal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patterns []string
		ok       bool
	}{
		{"src/main.c", []string{"src/"}, true},
		{"src/main.c", []string{"*.c"}, true},
		{"src/main.c", []string{"src/**/*.c"}, true},
		{"test/main.c", []string{"src/"}, false},
		{"src/\u4e2d\u6587\u6587\u4ef6.c", []string{"src/\u4e2d\u6587*.c"}, true},
	} {
		if got := matchSVNFilePattern(tc.name, tc.patterns); got != tc.ok {
			t.Errorf("match(%q,%q)=%v want %v", tc.name, tc.patterns, got, tc.ok)
		}
	}
}

func TestSVNStringPatternsAndLongLineMatches(t *testing.T) {
	root := svnSearchFixture(t)
	file := filepath.Join(root, "src", "hello.c")
	line := strings.Repeat("\u212a\u4e2d", 700) + "NEEDLE123" + strings.Repeat("x", 2000)
	if err := os.WriteFile(file, []byte(line+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("svn", "commit", file, "-m", "long-line fixture")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("svn commit: %v: %s", err, out)
	}
	if err := os.WriteFile(file, []byte(line+"LOCAL_ONLY\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, reader := range []*FileReader{
		{RepoDir: root, Mode: ModeWorkspace, SVN: true},
		{RepoDir: root, Mode: ModeCommit, SVN: true, Ref: "3"},
	} {
		code := NewCodeSearch(reader)
		for _, args := range []map[string]any{
			{"search_text": "NEEDLE123", "case_sensitive": true, "file_patterns": "src/"},
			{"search_text": "needle123", "file_patterns": "src/"},
			{"search_text": "NEEDLE[0-9]+", "use_perl_regexp": true, "file_patterns": "src/"},
		} {
			got, err := code.Execute(context.Background(), args)
			if err != nil || !strings.Contains(got, "NEEDLE123") || !strings.Contains(got, "src/hello.c") || !utf8.ValidString(got) || len(got) > maxCodeSearchLineBytes+256 {
				t.Errorf("ref %q bounded match for %v: %q, %v", reader.Ref, args, got, err)
			}
		}
		for _, tc := range []struct {
			pattern any
			want    string
		}{
			{"other/", "No matches found"},
			{"../", "Error: file_patterns must not contain .."},
			{[]any{"src/", 123}, "Error: " + FilePatternsTypeError},
		} {
			got, err := code.Execute(context.Background(), map[string]any{"search_text": "NEEDLE123", "file_patterns": tc.pattern})
			if err != nil || got != tc.want {
				t.Errorf("ref %q pattern %v: %q, %v", reader.Ref, tc.pattern, got, err)
			}
		}
	}
}
