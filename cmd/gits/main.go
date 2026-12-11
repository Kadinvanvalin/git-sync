package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/spf13/cobra"

	"github.com/kadinvanvalin/git-sync/internal/config"
	"github.com/kadinvanvalin/git-sync/internal/executor"
	"github.com/kadinvanvalin/git-sync/internal/git"
	"github.com/kadinvanvalin/git-sync/internal/github"
	"github.com/kadinvanvalin/git-sync/internal/gitlab"
	"github.com/kadinvanvalin/git-sync/internal/list"
	"github.com/kadinvanvalin/git-sync/internal/picker"
)

const longDescription = `gits keeps a local mirror of the GitLab/GitHub repos you care about.

  index    fetch the list of every project on your hosts, for fast search
  watch    pick the projects and groups you care about from that list
  sync     fetch watched clones, clone missing ones (with wikis), and delete
           unwatched clones that have no local-only work
  changes  show recent commits across watched repos, offline
  list     search everything indexed, then clone, watch or open it in the browser
  remote   open the current repo in the browser

Clones live at ~/<host>/<group>/<repo>. sync only fetches, so your
checked-out branches are never touched, and it never deletes a clone with
uncommitted changes, unpushed commits or stashes.
Use -d to print the commands instead of running them.`

type app struct {
	dryrun  bool
	yes     bool
	noFetch bool
	noClone bool
	noPrune bool
	output  bool
	started bool
	since   string
	patch   bool
	git     *git.Git
	config  config.Config
}

// command wraps a subcommand so that errors returned once it is running are
// not reported as usage errors.
func (a *app) command(use, short string, args cobra.PositionalArgs, run func(args []string) error) *cobra.Command {
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  args,
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			a.started = true
			if a.dryrun {
				fmt.Println("running in dryrun mode")
				a.git = git.New(executor.Debug{})
			} else {
				a.git = git.New(executor.Real{})
			}
			return run(args)
		},
	}
}

func (a *app) remote([]string) error {
	if a.output {
		_, err := a.git.RemoteURL()
		return err
	}
	return a.git.Remote()
}

// sync brings the clones on disk in line with the watch list: fetch the
// watched clones, clone the missing ones (and their wikis), and delete the
// clones that are no longer watched. The --no-* flags skip steps.
func (a *app) sync([]string) error {
	if a.noFetch && a.noClone && a.noPrune {
		return errors.New("--no-fetch, --no-clone and --no-prune together leave nothing to do")
	}
	if !a.noFetch || !a.noClone {
		if err := a.syncWatched(); err != nil {
			return err
		}
	}
	if !a.noPrune {
		return a.prune()
	}
	return nil
}

func (a *app) syncWatched() error {
	repos, err := a.config.WatchedRepos()
	if err != nil {
		return err
	}
	fetched, failed, cloned := 0, 0, 0
	for _, repo := range repos {
		// maybe check if dir exists and delete if not a repo? idk
		if !git.IsCloned(repo) {
			if a.noClone {
				continue
			}
			fmt.Printf("cloning %+v\n", repo)
			if err := a.git.CloneRepo(repo); err != nil {
				return err
			}
			cloned++
			continue
		}
		if !a.noFetch {
			dir, err := git.ClonePath(repo)
			if err != nil {
				return err
			}
			// a failed fetch only leaves this clone stale, so keep going
			if err := a.git.Fetch(dir); err != nil {
				failed++
				fmt.Printf("could not fetch %s/%s/%s: %s\n", repo.Host, repo.Slug, repo.RepoName, firstLine(err.Error()))
			} else {
				fetched++
			}
		}
		if !a.noClone {
			// backfill wikis for repos cloned before gits cloned them
			if err := a.git.CloneWiki(repo); err != nil {
				return err
			}
		}
	}
	if !a.noFetch {
		fmt.Printf("fetched %d %s", fetched, plural(fetched, "repo"))
		if failed > 0 {
			fmt.Printf(", %d failed", failed)
		}
		fmt.Println(", run `gits changes` to see what is new")
	}
	if !a.noClone && cloned > 0 {
		fmt.Printf("cloned %d %s\n", cloned, plural(cloned, "repo"))
	}
	return nil
}

func (a *app) index([]string) error {
	_ = godotenv.Load() // Load environment variables from .env file
	remotes, err := a.config.Remotes()
	if err != nil {
		return err
	}

	var repos []git.GitRepo
	for host, settings := range remotes.Remotes {
		lastPull, err := time.Parse(time.RFC3339, settings.LastPull)
		if err != nil {
			return fmt.Errorf("failed to parse last_pull for %s: %w", host, err)
		}
		token := os.Getenv(settings.Token)

		switch settings.HostKind {
		case git.GitLab:
			projects, err := gitlab.GetAllProjects(settings.APIURL, token, lastPull)
			if err != nil {
				return err
			}
			found, err := git.ProjectsToRepos(projects)
			if err != nil {
				return err
			}
			repos = append(repos, found...)
		case git.GitHub:
			for _, username := range settings.WatchGroups {
				found, err := github.GetWatchedProjects(settings.APIURL, token, username)
				if err != nil {
					return err
				}
				repos = append(repos, found...)
			}
		}
	}

	for _, repo := range repos {
		if err := a.config.AddToInventory(repo); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) list([]string) error {
	return list.ViewProjects(a.git, a.config)
}

func (a *app) watchAdd(args []string) error {
	var targets []config.WatchTarget
	for _, arg := range args {
		target, matches, err := a.config.ResolveWatchTarget(arg)
		if err != nil {
			return err
		}
		if matches == 0 {
			fmt.Printf("note: nothing in the %s inventory matches %s yet, run `gits index` to fetch it\n", target.Host, target.Path)
		}
		targets = append(targets, target)
	}

	for _, target := range targets {
		if a.dryrun {
			fmt.Printf("would watch %s\n", target)
			continue
		}
		added, err := a.config.Watch(target)
		if err != nil {
			return err
		}
		if added {
			fmt.Printf("watching %s\n", target)
		} else {
			fmt.Printf("already watching %s\n", target)
		}
	}
	if len(targets) > 0 && !a.dryrun {
		fmt.Println("run `gits sync` to clone them")
	}
	return nil
}

func (a *app) watchRemove(args []string) error {
	watched, err := a.config.WatchTargets()
	if err != nil {
		return err
	}
	var targets []config.WatchTarget
	for _, arg := range args {
		arg = strings.Trim(strings.Replace(arg, " ", "/", 1), "/")
		i := slices.IndexFunc(watched, func(t config.WatchTarget) bool { return t.Host+"/"+t.Path == arg })
		if i < 0 {
			return fmt.Errorf("%s is not being watched, see `gits watch list`", arg)
		}
		targets = append(targets, watched[i])
	}

	for _, target := range targets {
		if a.dryrun {
			fmt.Printf("would stop watching %s\n", target)
			continue
		}
		if _, err := a.config.Unwatch(target); err != nil {
			return err
		}
		fmt.Printf("stopped watching %s\n", target)
	}
	if len(targets) > 0 && !a.dryrun {
		fmt.Println("clones are left on disk, run `gits sync` to delete them")
	}
	return nil
}

func (a *app) watchList([]string) error {
	watched, err := a.config.WatchTargets()
	if err != nil {
		return err
	}
	if len(watched) == 0 {
		fmt.Println("nothing is being watched, run `gits watch` to pick some")
	}
	for _, target := range watched {
		fmt.Println(target)
	}
	return nil
}

// watchSelect lists everything indexed and toggles the watch on what is picked.
func (a *app) watchSelect([]string) error {
	entries, err := a.config.WatchEntries()
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		fmt.Println("nothing indexed yet, run `gits index` first")
		return nil
	}

	byLine := make(map[string]config.WatchEntry, len(entries))
	lines := make([]string, 0, len(entries))
	for _, entry := range entries {
		line := watchLine(entry)
		byLine[line] = entry
		lines = append(lines, line)
	}
	header := "tab to select several, enter to toggle watching\n" +
		"downloaded = cloned but not watched, via group = watched through a parent group"
	selected, ok, err := picker.Pick("Watch > ", "70%", lines, true, "--header="+header)
	if err != nil || !ok {
		return err
	}

	changed := false
	for _, line := range selected {
		entry := byLine[line]
		switch entry.Status {
		case config.StatusWatchedByGroup:
			fmt.Printf("%s is watched through a parent group, unwatch that group instead\n", entry.WatchTarget)
			continue
		case config.StatusWatched:
			if a.dryrun {
				fmt.Printf("would stop watching %s\n", entry.WatchTarget)
				continue
			}
			if _, err := a.config.Unwatch(entry.WatchTarget); err != nil {
				return err
			}
			fmt.Printf("stopped watching %s\n", entry.WatchTarget)
		default:
			if a.dryrun {
				fmt.Printf("would watch %s\n", entry.WatchTarget)
				continue
			}
			if _, err := a.config.Watch(entry.WatchTarget); err != nil {
				return err
			}
			fmt.Printf("watching %s\n", entry.WatchTarget)
		}
		changed = true
	}
	if changed {
		fmt.Println("run `gits sync` to clone new ones and delete unwatched ones")
	}
	return nil
}

func watchLine(entry config.WatchEntry) string {
	var status string
	switch entry.Status {
	case config.StatusWatched:
		status = "watched"
	case config.StatusWatchedByGroup:
		status = "via group"
	case config.StatusDownloaded:
		status = "downloaded"
	}
	path := entry.Host + "/" + entry.Path
	if entry.Kind == config.WatchGroup {
		path += "/"
		if entry.Total > 0 {
			path += fmt.Sprintf("  (group, %d/%d cloned)", entry.Cloned, entry.Total)
		} else {
			path += "  (group)"
		}
	}
	return fmt.Sprintf("%-10s  %s", status, path)
}

func (a *app) changes([]string) error {
	lookback, err := parseLookback(a.since)
	if err != nil {
		return err
	}
	since := time.Now().Add(-lookback)
	repos, err := a.config.WatchedRepos()
	if err != nil {
		return err
	}

	changed, total, missing := 0, 0, 0
	for _, repo := range repos {
		name := repo.Host + "/" + repo.Slug + "/" + repo.RepoName
		if !git.IsCloned(repo) {
			missing++
			continue
		}
		dir, err := git.ClonePath(repo)
		if err != nil {
			return err
		}
		ref, err := a.git.DefaultBranch(dir)
		if err != nil {
			fmt.Printf("skipping %s: %s\n", name, firstLine(err.Error()))
			continue
		}
		commits, err := a.git.RecentCommits(dir, ref, since)
		if err != nil {
			fmt.Printf("skipping %s: %s\n", name, firstLine(err.Error()))
			continue
		}
		if len(commits) == 0 {
			continue
		}
		changed++
		total += len(commits)
		fmt.Printf("%s  (%d %s)\n", name, len(commits), plural(len(commits), "commit"))
		for _, c := range commits {
			fmt.Printf("  %s  %-20s  %-15s  %s\n", c.Hash, c.Author, c.When, c.Subject)
			if a.patch {
				out, err := a.git.Show(dir, c.Hash, isTerminal(os.Stdout))
				if err != nil {
					fmt.Printf("    could not show %s: %s\n", c.Hash, firstLine(err.Error()))
					continue
				}
				fmt.Println(indent(out, "    "))
			}
		}
		fmt.Println()
	}
	if missing > 0 {
		fmt.Printf("%d watched %s not cloned, run `gits sync`\n", missing, plural(missing, "repo"))
	}
	fmt.Printf("%d %s changed, %d %s since %s\n", changed, plural(changed, "repo"), total, plural(total, "commit"), since.Format("2006-01-02 15:04"))
	return nil
}

// parseLookback is time.ParseDuration plus a "d" suffix for days.
func parseLookback(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid lookback %q, expected e.g. 12h, 1d, 7d", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid lookback %q, expected e.g. 12h, 1d, 7d", s)
	}
	return d, nil
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func indent(s, prefix string) string {
	lines := strings.Split(strings.Trim(s, "\n"), "\n")
	for i, line := range lines {
		if line != "" {
			lines[i] = prefix + line
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

// prune deletes clones that are not watched, keeping any with local-only work.
func (a *app) prune() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	remotes, err := a.config.Remotes()
	if err != nil {
		return err
	}
	// the safety checks only read, so they run for real even in dryrun
	checker := git.New(executor.Real{})

	var doomed []string
	for _, host := range slices.Sorted(maps.Keys(remotes.Remotes)) {
		settings := remotes.Remotes[host]
		clones, err := findClones(filepath.Join(home, host))
		if err != nil {
			return err
		}
		for _, rel := range clones {
			repo := git.GitRepo{Host: host, Slug: filepath.Dir(rel), RepoName: filepath.Base(rel)}
			if config.IsWatched(repo, settings) {
				continue
			}
			dir := filepath.Join(home, host, rel)
			reason, err := checker.UnsavedWork(dir)
			if err != nil {
				fmt.Printf("keeping %s: could not check it: %v\n", dir, err)
				continue
			}
			if reason != "" {
				fmt.Printf("keeping %s: %s\n", dir, reason)
				continue
			}
			doomed = append(doomed, dir)
		}
	}

	if len(doomed) == 0 {
		fmt.Println("no unwatched clones to delete")
		return nil
	}
	fmt.Println("not watched and safe to delete:")
	for _, dir := range doomed {
		fmt.Printf("  %s\n", dir)
	}
	if a.dryrun {
		fmt.Printf("would delete %d repos\n", len(doomed))
		return nil
	}
	if !a.yes && !confirm(fmt.Sprintf("delete %d repos? [y/N] ", len(doomed))) {
		fmt.Println("nothing deleted")
		return nil
	}
	for _, dir := range doomed {
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
		removeEmptyParents(filepath.Dir(dir), home)
		fmt.Printf("deleted %s\n", dir)
	}
	return nil
}

// findClones returns the paths, relative to root, of every git repo under it.
func findClones(root string) ([]string, error) {
	var clones []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == root {
			return fs.SkipAll
		}
		if err != nil {
			return err
		}
		if !d.IsDir() || path == root {
			return nil
		}
		if info, err := os.Stat(filepath.Join(path, ".git")); err == nil && info.IsDir() {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			clones = append(clones, rel)
			return filepath.SkipDir
		}
		return nil
	})
	return clones, err
}

// removeEmptyParents removes dir and its parents while they are empty,
// stopping at the host directory under home.
func removeEmptyParents(dir, home string) {
	for filepath.Dir(dir) != home && dir != home {
		if os.Remove(dir) != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

func confirm(prompt string) bool {
	fmt.Print(prompt)
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

func (a *app) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:              "gits",
		Long:             longDescription,
		Version:          "0.1.0",
		TraverseChildren: true,
		RunE: func(*cobra.Command, []string) error {
			return errors.New("a subcommand is required")
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetVersionTemplate("gits {{.Version}}\n")
	root.Flags().BoolVarP(&a.dryrun, "dryrun", "d", false, "print commands instead of running them")
	root.Flags().BoolVarP(&a.output, "output", "o", false, "outputs to stdout instead of opening in browser")
	root.Flags().BoolP("version", "V", false, "print version")

	watch := a.command("watch", "pick projects and groups to watch from everything indexed, sync clones them", cobra.NoArgs, a.watchSelect)
	watch.AddCommand(
		a.command("add host/path...", "watch projects or groups by path", cobra.MinimumNArgs(1), a.watchAdd),
		a.command("remove host/path...", "stop watching projects or groups by path", cobra.MinimumNArgs(1), a.watchRemove),
		a.command("list", "show what is being watched", cobra.NoArgs, a.watchList),
	)

	sync := a.command("sync", "fetch watched clones, clone missing ones (with wikis), and delete unwatched clones that have no local-only work", cobra.NoArgs, a.sync)
	sync.Flags().BoolVar(&a.noFetch, "no-fetch", false, "do not fetch clones that already exist")
	sync.Flags().BoolVar(&a.noClone, "no-clone", false, "do not clone missing repos or wikis")
	sync.Flags().BoolVar(&a.noPrune, "no-prune", false, "do not delete unwatched clones")
	sync.Flags().BoolVarP(&a.yes, "yes", "y", false, "delete unwatched clones without asking")

	changes := a.command("changes", "show recent commits on the default branch of every watched repo, as of the last sync (offline)", cobra.NoArgs, a.changes)
	changes.Flags().StringVarP(&a.since, "since", "s", "1d", "lookback window, e.g. 12h, 1d, 7d")
	changes.Flags().BoolVarP(&a.patch, "patch", "p", false, "also show each commit's full message and diff")

	root.AddCommand(
		watch,
		changes,
		a.command("remote", "opens the repo in browser", cobra.NoArgs, a.remote),
		a.command("index", "gets all new projects from gitlab/github and puts them in a toml for faster search", cobra.NoArgs, a.index),
		a.command("list", "list of all projects gits knows about - so you can remote or clone them directly", cobra.NoArgs, a.list),
		sync,
	)
	return root
}

func main() {
	a := &app{}
	if err := a.rootCommand().Execute(); err != nil {
		if a.started {
			os.Exit(1)
		}
		os.Exit(2)
	}
}
