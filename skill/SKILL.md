---
name: fork-keeper
description: Create, change, follow and retire the user's forks of other people's projects through the fork-keeper MCP server.
when_to_use: Use when upstream cannot do something and a fork or patch is needed, when the user asks which forks exist or why, when a fork is behind, has a conflict or failed build, or when a fork could go back to upstream.
---

# fork-keeper

Every fork lives in the GitHub organization `joict-forks` and is listed by `list_forks`. Never fork a project anywhere else: a fork outside the organization is the kind that gets forgotten.

## How a fork works

- Its default branch `joict` holds only a recipe, never upstream's code:
  - `.fork.yaml`: upstream, why the fork exists, each patch with its reason and upstream link, and what uses the fork (`consumers`).
  - `.joict/base`: the upstream release (or commit) the current release is built on.
  - `.joict/patch-level`: `n` in the release name.
  - `.joict/patches/*.patch`: our changes, applied with `git apply`.
  - Optional `.joict/toolchain.sh`, `.joict/build.sh`, `.joict/test.sh`.
  - A build that needs a signing key or other secret reads it from the JSON file named by `BUILD_SECRETS_FILE`, filled from the fork's `BUILD_SECRETS` Actions secret (`gh secret set BUILD_SECRETS -R joict-forks/<repo>`). Pull request checks get no secrets, so `build.sh` must still build without them (unsigned or with a throwaway key).
- Every day, and on `sync_fork`, the `fork-keeper` workflow checks out upstream's newest release, applies the patches, builds and tests, and publishes release `<upstream version>-joict<n>`. With an `image` block it also pushes `ghcr.io/joict-forks/<repo>:<release>`, which the cluster pulls through `zot.joict.nl`.
- What uses the fork follows its releases through Renovate. For an image, Renovate must look at `ghcr.io/joict-forks/<repo>`: zot only lists tags it has already pulled. fork-keeper never deploys anything.
- Changes to `joict` go through pull requests, which the user merges after their check has built and tested the change. Only the sync workflow commits to `joict` directly (moving `.joict/base`); `joict` cannot be force-pushed or deleted.

## Make a fork

1. `create_fork` with upstream, why, and `image: true` when upstream ships a Dockerfile we deploy. Use `follow: none` with `upstream_pr` for a fork that only exists to send a pull request upstream; it is archived once that is merged or closed.
2. Make the change on a branch of the fork, based on the upstream release in `.joict/base` (clone the fork, `git fetch https://github.com/<upstream> tag <base>`, branch from it, commit, push).
3. `add_patch` with that branch, a one-line title and why. Merge the pull request after its check passes; that publishes the release.
4. Point the consumer at the release or image, and record it under `consumers` in `.fork.yaml`.
5. Offer the change upstream: `upstream_pr_link` gives the command, the user's `gh` opens it, then `record_upstream`.

## When something breaks

The sync opens an issue labelled `conflict`, `build-failed` or `upstreamed`. fork-keeper alerts the user through ntfy (topic `forks`) and starts the fix bot, a cheap model with a token for that one fork. It opens a pull request from a `fix/issue-` branch, or explains on the issue what it tried. The user gets one more alert when its pull request passes or fails its checks. It does not retry.

fork-keeper opens two kinds itself, without the bot, and closes them once they are settled:

- `behind`: a pod in the cluster has run an older release for more than three days since the next one came out. Find out why the bump did not land: an unmerged Renovate merge request, or a failing lookup in Renovate's log.
- `sync-failed`: the last daily sync failed without an issue of its own, or none ran for three days.

To take over: `explain_fork`, read the issue and the run, apply the patches to the new upstream release by hand, resolve, regenerate each patch with `git format-patch`, and open a pull request to `joict` replacing them. Keep the patch level as it is: a new upstream release already starts at 1.

## Retire a fork

When upstream contains every patch, `retire_fork` lists what uses the fork. Change each consumer back to upstream (commits or pull requests there), then `retire_fork` with `archive: true` when the user agrees.
