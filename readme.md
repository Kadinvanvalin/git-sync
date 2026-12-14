# gits

**gits** keeps a local mirror of the GitLab/GitHub repos you care about:

- 🔎 Index every project on your hosts and search it with fzf
- 🎯 Watch the projects and groups you care about
- 🔄 One `gits fetch` fetches, clones and cleans up all of them
- 📰 `gits log` shows what landed across all of them, offline
- ⏩ `gits pull` fast-forwards every clean default branch
- 🛡️ Never rewrites or merges your work, never deletes local-only work

Clones live at `~/<host>/<group>/<repo>`, e.g. `~/gitlab.com/my-org/platform/service-a`.

---

## Installation

```bash
git clone https://github.com/kadinvanvalin/git-sync.git
cd git-sync
go install ./cmd/gits
```

## Configuration

gits reads `~/.config/gits/config.toml`, with one `[remotes."<host>"]` section
per host:

```toml
[remotes."gitlab.com"]
token = "GITLAB_PAT_TOKEN"          # NAME of the env var holding the token, not the token
api_url = "https://gitlab.com/api/v4"
host_kind = "gitlab"                # "gitlab" or "github"
project_directory = "gitlab.com"
watch_groups = ["my-org/platform"]
watch_projects = ["my-org/infra/terraform-modules"]
last_pull = "2025-01-01T00:00:00Z"
```

| Field | Meaning |
|---|---|
| `token` | Name of an env var with an API token. `gits index` also loads a `.env` file from the current directory. |
| `api_url` | API base URL. The host to clone from comes from the section name. |
| `host_kind` | `gitlab` or `github` |
| `watch_groups` | GitLab: groups to watch, including every project under them. GitHub: users whose repos to index. |
| `watch_projects` | Single projects to watch, as `group/project` |
| `last_pull` | RFC3339 cutoff. On GitLab, `index` stops at projects created before it. Set it far back (e.g. `1970-01-01T00:00:00Z`) to index everything. |
| `project_directory` | Required, but not used at the moment |

You normally edit `watch_groups` / `watch_projects` with `gits list` and leave them alone here.

`gits index` writes the project list for each host to `~/.config/gits/<host>.toml`.

## Commands

| Command | What it does |
|---|---|
| `gits index` | Fetch the list of every project on your hosts |
| `gits fetch` | Fetch watched clones, clone missing ones, delete unwatched ones |
| `gits pull` | Fetch watched clones and fast-forward each clean default branch |
| `gits log` | Recent commits across watched repos, offline |
| `gits list` | Search every indexed project and group (fzf, tab to select several), then watch, unwatch, clone or open all of them in the browser. Shows what is watched or already cloned. Cloning a group clones every project under it that is not cloned yet. |
| `gits remote` | Open the current repo in the browser (`-o` prints the URL instead) |

Add `-d` to any command to print the commands it would run without running them.

A typical day:

```bash
gits fetch     # fetch everything you watch
gits log       # see what landed in the last 24h
```

## Fetch

`gits fetch` brings the clones on disk in line with the watch list:

1. **fetch** every watched clone (updates `origin/*`, never your checked-out branches)
2. **clone** watched repos that are missing, and backfill wikis
3. **prune**: delete clones that are no longer watched. It lists them and asks
   first, and keeps any clone with uncommitted changes, unpushed commits or stashes.

```bash
gits fetch                       # all three
gits fetch --no-prune            # never delete anything
gits fetch --no-fetch --no-clone # prune only
gits fetch -y                    # delete without asking
gits -d fetch                    # dry run: print what would happen
```

All git traffic to a host shares one SSH connection, so fetching dozens of
repos doesn't trip the host's connection rate limit.

## Pull

`gits pull` fetches every watched clone, then fast-forwards its default branch
(`main` / `master`) to `origin`. It only does that when the default branch is
checked out, there are no uncommitted changes to tracked files, and the update
is a fast-forward. Every other clone is left alone and listed at the end with
the reason (on another branch, uncommitted changes, local commits, ...). It
does not clone missing repos or delete unwatched ones; that is `gits fetch`.

`--force` (`-f`) goes through the skipped clones one at a time: it shows the
`git status` and any local commits on the default branch, and asks before
throwing them away. On yes it checks out the default branch and resets it to
`origin`, discarding uncommitted changes, all untracked files and those local
commits. Other branches and ignored files (including `wiki/`) are kept, and it
prints where the default branch was so you can restore it with
`git reset --hard <sha>`.

```bash
gits pull      # fast-forward what is safe, list the rest
gits pull -f   # also offer to reset each skipped clone
```

## Log

`gits log` lists the commits from the last day on each watched clone's default
branch (`origin/HEAD`, else `origin/main` / `origin/master`), grouped by repo.
Repos with nothing new are left out. It only reads the local clones, so it is
instant and works offline. Run `gits fetch` first for fresh results.

```bash
gits log                # last 24h
gits log --since 7d     # also accepts Go durations like 12h or 90m
gits log -p             # also show each commit's full message and diff
```

## Wikis

When gits clones a repo (`fetch`, or Clone from `list`), it also clones
the repo's wiki (`git@host:group/repo.wiki.git`) into `<repo>/wiki` and adds
`/wiki/` to the repo's `.git/info/exclude`, so it never shows up in `git status`.
Repos without a wiki are skipped. `fetch` also backfills wikis for repos
that were cloned before, and never deletes a clone whose wiki has unpushed work.
