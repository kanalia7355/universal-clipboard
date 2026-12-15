# Commit messages and pull requests

Use `area: imperative summary` for commit subjects, PR titles, and the final squash commit on `main`. Pick a lowercase area from recent history and start the summary with a lowercase verb. Keep the subject concise and omit the trailing period.

- `linux: refresh display settings when the desktop service starts`
- `cli: keep paused services stopped during upgrades`
- `docs: explain how to install UClip on Fedora`
- `release: bump UClip to v0.3.3`

Before opening a PR, check `git log -10 --format=%s origin/main` and the subjects on your branch. Before merging, verify the PR title and the squash commit subject. Let GitHub append the PR number once.

After merging, fetch `origin/main` and verify the actual commit subject before tagging a release. Editing a merged PR title leaves the commit message unchanged.
