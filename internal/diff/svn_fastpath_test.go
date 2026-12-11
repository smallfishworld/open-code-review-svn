// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 alibaba/open-code-review Contributors

package diff

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A clean working copy committed exactly at the requested revision may serve
// revision reads from disk; any local edit must force the server path.
func TestReadSVNRevisionFileLocalFastPath(t *testing.T) {
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip("svnadmin is not installed")
	}
	if _, err := exec.LookPath("svn"); err != nil {
		t.Skip("svn is not installed")
	}

	repo := filepath.Join(t.TempDir(), "repository")
	wc := filepath.Join(t.TempDir(), "working-copy")
	runTestCommand(t, "", "svnadmin", "create", repo)
	runTestCommand(t, "", "svn", "checkout", repoFileURL(t, repo), wc)
	main := filepath.Join(wc, "main.c")
	write := func(path, val string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(val), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(main, "int r1;\n")
	runTestCommand(t, wc, "svn", "add", "main.c")
	runTestCommand(t, wc, "svn", "commit", "-m", "revision 1")
	write(main, "int r2;\n")
	runTestCommand(t, wc, "svn", "commit", "-m", "revision 2")

	ctx := context.Background()

	// Clean copy at HEAD: local read must return the on-disk bytes.
	content, err := ReadSVNRevisionFile(ctx, wc, "main.c", "2")
	if err != nil || content != "int r2;\n" {
		t.Fatalf("clean fast-path read = %q, %v", content, err)
	}

	// Clean copy at an OLDER revision: contents differ, must go to the server.
	content, err = ReadSVNRevisionFile(ctx, wc, "main.c", "1")
	if err != nil || content != "int r1;\n" {
		t.Fatalf("older revision read = %q, %v", content, err)
	}

	// Mixed revision: the root is at r2 but main.c is at r1. `svn status`
	// reports this as clean, so only svnversion can catch it — reading disk
	// here would silently return r1 content for an r2 request.
	runTestCommand(t, wc, "svn", "update", "-r", "1", "main.c")
	if rev, ok := SVNLocalRevision(ctx, wc); ok {
		t.Fatalf("SVNLocalRevision must reject a mixed-revision copy, got %q", rev)
	}
	content, err = ReadSVNRevisionFile(ctx, wc, "main.c", "2")
	if err != nil || content != "int r2;\n" {
		t.Fatalf("mixed-revision read must come from the server: %q, %v", content, err)
	}
	runTestCommand(t, wc, "svn", "update", "-r", "2")

	// Any local modification disables the fast path for the whole copy.
	write(main, "LOCAL EDIT\n")
	content, err = ReadSVNRevisionFile(ctx, wc, "main.c", "2")
	if err != nil || content != "int r2;\n" {
		t.Fatalf("dirty-copy historical read = %q, %v", content, err)
	}
	runTestCommand(t, wc, "svn", "revert", "main.c")

	// A missing local file in an otherwise clean copy falls back to the server.
	runTestCommand(t, wc, "svn", "update", "-r", "1", "main.c")
	content, err = ReadSVNRevisionFile(ctx, wc, "main.c", "2")
	if err != nil || content != "int r2;\n" {
		t.Fatalf("mixed-rev fallback read = %q, %v", content, err)
	}
	runTestCommand(t, wc, "svn", "update", "-r", "2")

	// SVNLocalRevision itself: clean HEAD, then disabled by an unversioned edit.
	if rev, ok := SVNLocalRevision(ctx, wc); !ok || rev != "2" {
		t.Fatalf("SVNLocalRevision = %q, %v", rev, ok)
	}
	write(main, "LOCAL EDIT\n")
	if _, ok := SVNLocalRevision(ctx, wc); ok {
		t.Fatal("SVNLocalRevision must reject a modified copy")
	}
	runTestCommand(t, wc, "svn", "revert", "main.c")
	// A path that is not a working copy is simply not eligible.
	if _, ok := SVNLocalRevision(ctx, t.TempDir()); ok {
		t.Fatal("SVNLocalRevision must reject a non-working-copy directory")
	}
}
