---
name: open-pr
description: Create commits and open or update pull requests on dsx-ai-factory/nvke following the repository's commit message, signature, DCO, fork, and CI rules.
disable-model-invocation: true
---

# Open a pull request

Follow [CONTRIBUTING.md](../../../CONTRIBUTING.md) — this skill is the
executable checklist, not a replacement for it.

## Before committing

- Use a Conventional Commit subject such as `fix(cli): reject an empty site name`.
- Use `git commit -S -s`. `-S` adds a cryptographic signature and `-s` adds the
  author's DCO `Signed-off-by:` trailer. Every contributor needs both, including
  NVIDIA organization members. Use a signing key and author email registered
  with GitHub.
- Apply review suggestions locally when possible and commit them the same way.
  A GitHub-created suggestion commit can show **Verified** and still lack a
  DCO trailer.

## Before pushing

1. Branch name is `<type>/<short-description>` (`feat/`, `fix/`, `docs/`,
   `refactor/`, `test/`, `chore/`). Push it to your fork, never to
   `dsx-ai-factory/nvke`, even with write access, and open the PR from there:
   `gh pr create --repo dsx-ai-factory/nvke --head <your-user>:<branch>`.
2. Run `make preflight` from the repository root. It lints and tests the
   modules you changed and adds workspace and license checks when relevant.
3. Review the author, subject, signature and sign-off of every commit in the
   PR range, including commits already on the fork. Compare against upstream,
   not your fork's `main`, which is usually stale. With your fork as `origin`
   and this repository as `upstream`, as CONTRIBUTING.md sets up, run:

   ```sh
   git fetch upstream
   git log --format='%h %G? %an <%ae> %s%n%(trailers:key=Signed-off-by)' upstream/main..HEAD
   ```

   To add missing sign-offs to your own commits, rewrite the branch:

   ```sh
   git rebase -S --keep-base --signoff upstream/main
   git push --force-with-lease
   ```

   If others already build on the branch, use the remediation wording printed
   by the DCO check instead. See [DCO remediation](../../../CONTRIBUTING.md#sign-your-commits-dco)
   and [verified signatures](../../../CONTRIBUTING.md#verified-signatures)
   for the available fixes.

## Opening the PR

4. **The PR title is the commit.** This repository squash-merges, so the title
   becomes the one commit subject on `main` and is what the `pr-title` check
   and the branch rule validate. It must be a Conventional Commit
   (`type(scope): description`, with lower-case type and scope).
5. Reference the issue with `Closes #<N>` for non-trivial changes (the repo is
   issue-first — open one before a significant PR).
6. Apply exactly one change-category label: `feature`, `bug`, or
   `documentation`. There is no `breaking` label; mark a breaking change
   with `!` in the title or a `BREAKING CHANGE:` footer.
7. If a substantial portion of the change was AI-generated, disclose that in
   the PR description (required by CONTRIBUTING.md). Do not add agent
   attribution: no `Co-Authored-By` trailer naming an agent in any commit, and
   no "Generated with …" footer in the PR description.

## After opening — verify checks are PRESENT, not just green

After each push, confirm GitHub verifies the commit signatures and that DCO
passes on the new PR head. Local signature status depends on your keyring and
can differ from GitHub's verification.

Most checks build through a `pull-request/<number>` branch created by
copy-pr-bot, which gates on **author vetting**. For unvetted authors those
checks are never created, and **their absence looks identical to success**: a
column of green ticks with checks simply missing.

```bash
gh pr checks <number> --repo dsx-ai-factory/nvke --json name,workflow
```

Which checks block a merge is a repository setting. Read it with
`gh api repos/dsx-ai-factory/nvke/rules/branches/main --jq '[.[].type]'`. `gate` and DCO always report; golangci-lint,
CodeQL, govulncheck, gitleaks, grype, actionlint, shellcheck, the image build,
and the notices gate depend on the mirror and are legitimately absent for
unvetted authors — flag that state rather than treating it as passing.
