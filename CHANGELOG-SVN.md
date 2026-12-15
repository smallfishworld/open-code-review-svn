# SVN Fork Changelog

## v1.14.5-svn.3 (candidate)

- Backport upstream #2073 and #2011: apply context limits to tool-less retries and count consecutive empty rounds.
- Backport #2303: preserve literal prompt placeholders in review and scan inputs.
- Backport #2165: accept a string or string array for code_search file_patterns; retain SVN dispatch, traversal checks, and normalized cache keys.
- Adapt the long-line excerpt approach to native SVN searches: preserve the first match and UTF-8 boundaries within the existing output cap, including historical revision searches.
- Recover unambiguous flat code_comment payloads with an audit warning; unresolved comment submission errors prevent successful task completion.
- Preserve the v1.14.5 upstream baseline and existing SVN revision reads, cache, and traversal validation. Full workspace snapshot migration and Git byte-offset reader changes are not included.
- Verified on Linux amd64 with Go 1.26.12 and SVN 1.14.3: full Go tests, vet, build, real SVN repository preview integration, and deterministic HTTP replay of malformed and flat tool calls. Live model inference on this patched build is not yet verified.

## v1.14.5-svn.2

### Reliability: historical reviews no longer depend on per-file network reads

- `ReadSVNRevisionFile` now serves revision reads from disk when the working copy is unmodified and committed exactly at the requested revision; otherwise it falls back to the existing `svn cat` path, so dirty copies and arbitrary older revisions keep their current semantics. Large-tree `--commit` reviews previously issued one intranet `svn cat` round trip per file, which regularly timed out and failed whole reviews.
- Eligibility is decided by `svnversion`: a bare revision number is the only accepted answer. `svn status` alone is not sufficient — it reports a mixed-revision-but-unmodified tree as clean, which would serve wrong content silently; svnversion flags local edits (`M`), switched subtrees (`S`), and mixed revisions (`1:2`) so those copies always take the server path.
- History-mode `code_search` and `file_find` inventory a clean, current working copy through a local `svn status` walk instead of a recursive network `svn list`.
- `svnGrep` no longer aborts an entire history search when a single file is unreadable; it skips that file, reports the skipped count, and only errors when every candidate file failed. This was the direct cause of `review incomplete` on otherwise healthy runs.
- SVN stderr is captured on the fallback read and inventory paths so failures distinguish network, authentication, and wc.db lock errors instead of surfacing a bare `exit status 1`.

### Security

- Bump the Go toolchain minimum to 1.26.12 and `golang.org/x/net` to v0.64.0, clearing GO-2026-7039/7049/7051/7052 reported by govulncheck.

### Verification

- New real-`svnadmin` fixtures assert: clean copy at the target revision reads locally, an older revision, a dirty copy, and a mixed-revision copy fall back to the server, and a clean history search returns identical results without spawning `svn cat`.
- Fixed the Windows `file://C:/...` checkout URL in the comparison-side SVN fixture (the drive letter was parsed as a host).
- `go build ./...`, `go vet ./internal/diff ./internal/tool`, and the `internal/diff` / `internal/tool` test packages pass. A locale-dependent UTF-8 filename case in `svn diff` output (GBK console encoding) fails on Windows both before and after this change and is unrelated.

## v1.14.5-svn.1

- Synchronize official v1.14.5 while retaining SVN workspace and revision reviews, comparison-side code tools, and LLM concurrency limits.
- Adapt SVN diff filtering to the upstream partitioning API. Retain upstream Git analysis and tool duration metrics.
- SVN `--analysis` and `--resume` remain unsupported; reject them explicitly rather than running Git-only code.
- Preserve the scoped npm package and six platform packages.

## v1.13.8-svn.1

### Upstream synchronization
- Merge stable upstream v1.13.8 (`4236c871fe8130aa840a2a1c0922f469e87e0416`) with the SVN fork's existing Git history, rather than copying newer unreleased main changes.
- Include the review runtime refactor (#1887), CLI changes (#1894), comparison-side code reading (#1903), and Go 1.26.11 CI upgrade (#1904).

### SVN migration and reliability
- Keep SVN workspace, revision, revision-range review, native SVN diff, preview, code search, file finding, historical file reading, and fork packaging.
- Adapt `file_read`, `code_search`, and `file_find` to use the correct old and new SVN revisions. Real `svnadmin` fixtures cover both sides with spaces and UTF-8 paths.
- Preserve successful SVN content caching while avoiding mutex copies in the new comparison-side access layer.
- Upgrade both the root and ACP Go module minimums to 1.26.11, and retain Linux, Windows and macOS build workflows.

### Compatibility and outstanding issues
- **Breaking upstream change:** the `--tools` CLI override was removed. Specify tool availability in the template configuration. `--max-tools` limits tool-call budgets rather than selecting specific tools.
- Upstream PRs #1812 (failed retry history) and #1803 (partially dropped comments) remain unmerged as of the sync baseline. Neither is claimed fixed by this release.
- Git-style historical `--resume` is not yet supported for SVN reviews. No true external LLM gateway has been validated as part of the local test suite.

### Verification
- Main Go build/test/vet, ACP tests and vet, real SVN repository integration, old/new side regression, GitHub Actions Node contract tests, and six Go cross-compilation targets were exercised locally.
- Release artifacts, registry publications, and the final GitHub CI status must be checked independently before claiming publication.

## v1.13.3-svn.1 (released 2026-10-26)

### Upstream sync
- Merge official Alibaba Open Code Review v1.13.3 (`375f64cd6f67a48a135da83cfcf59c52669a09cb`) without replacing SVN-specific Git history.
- Retain upstream Git review, scan, providers, MCP and updated release automation.

### SVN features preserved
- Review Subversion working-copy changes, specific revisions (`--commit`) and ranges (`--from`/`--to`).
- SVN-native diff, historical file reading, `code_search`, `file_find` and file filtering.
- Review preview/JSON output, internal model gateways and per-run LLM concurrency limits.

### Reliability and distribution
- Bound large Git/SVN code-search match lines to avoid oversized LLM tool output; preserve UTF-8.
- Restore six-platform release assets plus verified Linux x86_64 offline tarball.
- Preserve `@smallfishworld/open-code-review-svn` and `svn` npm dist-tag.
- Pin CI Actions and allow fork npm token authentication alongside upstream trusted publishing.

### Verification
- Official upstream three-way merge, Go build and full Go test suite succeeded in the initial integration run.
- All eleven migration checks and merged main CI passed; Go Race coverage 91.1%.
- Published six platform binaries, a verified Linux offline archive, and seven npm packages.
