---
name: release-notes
description: >-
  Update CHANGELOG.md and main.go version for a new matterircd release and
  generate matching GitHub Markdown release notes with the compare link footer.
  Use this skill when the user invokes /release-notes (for example,
  "/release-notes v0.37.0") or asks to update CHANGELOG.md or draft release
  notes in preparation for a release.
---

# Release Changelog & Notes

Update `CHANGELOG.md` for an upcoming `42wim/matterircd` release and produce
ready-to-paste GitHub Markdown release notes matching the repository's release
history. Follow all Git, naming (`mm-go-irckit`), and file-access rules in
`AGENTS.md`.

## Guardrails

- **No Git history mutations:** Never run `git commit`, `git push`, or
  `git tag`. Leave `CHANGELOG.md` and `main.go` unstaged in the working tree.
- **Minimal diff & single section per release:** Add or update only the target
  `# vX.Y.Z` section at the top of `CHANGELOG.md`; never create duplicate
  sections for the same release version and never reformat or alter earlier
  release sections.
- **Ground every entry in verified PRs/commits:** Never guess PR numbers or
  describe changes without verifying the commit messages or PR metadata first.

## Supported Inputs

- Target release version (e.g., `v0.37.0` or `0.37.0`, normalized to `vX.Y.Z`).
  If omitted, ask the user for the target version before editing `CHANGELOG.md`.
- Optional baseline tag (defaults to latest tag from
  `git describe --tags --abbrev=0`).

## Workflow

1. **Inspect current state and conventions:**
   - Resolve the previous release tag (`git describe --tags --abbrev=0`) and
     check branch state (`git status -sb`).
   - Read the top section of `CHANGELOG.md` and inspect the previous GitHub
     release (`gh release view <prev-tag> --repo 42wim/matterircd --json name,body`)
     to mirror exact headings, style, and formatting.

2. **Collect all commits and merged PRs since `<prev-tag>`:**
   - List first-parent commits from `<prev-tag>..HEAD`:
     ```bash
     git log --first-parent --oneline <prev-tag>..HEAD
     ```
   - Cross-check against merged PRs on GitHub since `<prev-tag>`'s merge date
     so recently merged PRs not yet pulled into local `master` (or sitting on
     the active branch) are accounted for:
     ```bash
     gh pr list --repo 42wim/matterircd --state merged --limit 200 \
       --json number,title,mergedAt
     ```
   - For merge commits or terse PR titles, inspect subcommits (`git log --oneline <merge>^1..<merge>^2`) or commit bodies (`git show -s`) to ensure accurate summaries.
   - Exclude non-user-facing maintenance PRs from the changelog (for example,
     post-release version bumps and agent-instruction-only `AGENTS.md`/`.agents/`
     edits). Verify that every user-facing PR in range is represented.

3. **Draft entries following `CHANGELOG.md` conventions:**
   - Version heading in `CHANGELOG.md`: `# vX.Y.Z`
   - Exact section headings (note singular `Enhancement` and `Bugfix`):
     - `## New features`
     - `## Enhancement`
     - `## Bugfix`
   - Entry format: `- <scope>: <Capitalized imperative summary> (#1234, #1235)`
     - Standard scopes: `general`, `irc`, and bridge names (`googlechat`,
       `mastodon`, `matrix`, `mattermost`, `msteams`, `rocketchat`, `signal`,
       `slack`, `whatsapp`). Use comma-separated scopes when a single item
       applies to multiple bridges (e.g., `googlechat, msteams:`).
     - Group closely related PRs into concise, scannable bullets. For major new
       features such as a new bridge, place the bridge first in `## New features`
       with 2-space indented sub-bullets summarizing its capabilities.
     - Ordering within `## Enhancement` and `## Bugfix`: `general:` first, then
       `irc:`, then bridge scopes alphabetically.
     - Wrap config keys, IRC/service commands, build tags, and code identifiers
       in backticks. Also wrap literal `@mention` examples (e.g., `` `@nick` ``)
       in backticks so GitHub release notes do not ping unrelated GitHub users.
     - Keep PR numbers bare inside parentheses `(#1234, #1235)` — never
       backticked and never written as ranges like `#1234-#1236`.
     - Refer to `mm-go-irckit` by its full name when mentioning the package
       (never `irckit`); use `irc:` as the changelog scope for user-facing IRC
       behavior.

4. **Update `CHANGELOG.md` and `main.go`:**
   - Check whether `CHANGELOG.md` already contains a `# vX.Y.Z` section at the
     top (for example, when re-running `/release-notes` on an in-progress
     release branch). If it does, replace/update that existing `# vX.Y.Z`
     section in place; otherwise prepend the new `# vX.Y.Z` section at the top
     of `CHANGELOG.md`, separated from `# <prev-tag>` by a single blank line.
   - Update `version` in `main.go` by dropping `-dev` to match the target
     release version without the leading `v` (e.g., `version = "0.37.0-dev"` →
     `version = "0.37.0"`) if not already updated.

5. **Verify and present release notes:**
   - Run `git status` and `git diff CHANGELOG.md main.go` to verify:
     - Only the target `# vX.Y.Z` section was added or updated in
       `CHANGELOG.md` (earlier entries untouched), only one `# vX.Y.Z` heading
       exists in `CHANGELOG.md`, and only `version` changed in `main.go`.
     - Every cited `#NNNN` matches a real merged PR in this release range.
     - No unescaped `@user` mentions appear outside backticks.
   - In the final reply, provide:
     1. A brief summary of the `CHANGELOG.md` update.
     2. Ready-to-paste GitHub Markdown release notes in a fenced `markdown`
        code block, with suggested title `matterircd vX.Y.Z` and body matching
        the new `CHANGELOG.md` section **without** the leading `# vX.Y.Z`
        heading, ending with:
        ```markdown
        **Full Changelog**: https://github.com/42wim/matterircd/compare/<prev-tag>...vX.Y.Z
        ```
     3. A suggested commit message (and PR title/description when appropriate
        per `AGENTS.md`).
