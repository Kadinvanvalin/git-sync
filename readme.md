# gits

**gits** keeps a local mirror of the GitLab/GitHub repos you care about:

- 🔎 Index every project on your hosts and search it with fzf
- 🎯 Watch the projects and groups you care about
- 🔄 One `gits sync` fetches, clones and cleans up all of them
- 📰 `gits changes` shows what landed across all of them, offline
- 🛡️ Never touches your checked-out branches, never deletes local-only work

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

You normally edit `watch_groups` / `watch_projects` with `gits watch` and leave them alone here.

`gits index` writes the project list for each host to `~/.config/gits/<host>.toml`.

## Commands

| Command | What it does |
|---|---|
| `gits index` | Fetch the list of every project on your hosts |
| `gits watch` | Pick projects and groups to watch from the index (fzf, tab to select several) |
| `gits watch add/remove/list` | The same, by path: `gits watch add gitlab.com/my-org/platform` |
| `gits sync` | Fetch watched clones, clone missing ones, delete unwatched ones |
| `gits changes` | Recent commits across watched repos, offline |
| `gits list` | Search every indexed project and group, then clone it, watch it or open it in the browser. Cloning a group clones every project under it that is not cloned yet. |
| `gits remote` | Open the current repo in the browser (`-o` prints the URL instead) |

Add `-d` to any command to print the commands it would run without running them.

A typical day:

```bash
gits sync      # fetch everything you watch
gits changes   # see what landed in the last 24h
```

## Sync

`gits sync` brings the clones on disk in line with the watch list:

1. **fetch** every watched clone (updates `origin/*`, never your checked-out branches)
2. **clone** watched repos that are missing, and backfill wikis
3. **prune**: delete clones that are no longer watched. It lists them and asks
   first, and keeps any clone with uncommitted changes, unpushed commits or stashes.

```bash
gits sync                       # all three
gits sync --no-prune            # never delete anything
gits sync --no-fetch --no-clone # prune only
gits sync -y                    # delete without asking
gits -d sync                    # dry run: print what would happen
```

All git traffic to a host shares one SSH connection, so syncing dozens of
repos doesn't trip the host's connection rate limit.

## Changes

`gits changes` lists the commits from the last day on each watched clone's default
branch (`origin/HEAD`, else `origin/main` / `origin/master`), grouped by repo.
Repos with nothing new are left out. It only reads the local clones, so it is
instant and works offline. Run `gits sync` first for fresh results.

```bash
gits changes            # last 24h
gits changes --since 7d # also accepts Go durations like 12h or 90m
gits changes -p         # also show each commit's full message and diff
```

## Wikis

When gits clones a repo (`sync`, or Clone from `list`), it also clones
the repo's wiki (`git@host:group/repo.wiki.git`) into `<repo>/wiki` and adds
`/wiki/` to the repo's `.git/info/exclude`, so it never shows up in `git status`.
Repos without a wiki are skipped. `sync` also backfills wikis for repos
that were cloned before, and never deletes a clone whose wiki has unpushed work.
