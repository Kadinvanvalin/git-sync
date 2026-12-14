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
)

const longDescription = `gits keeps a local mirror of the GitLab/GitHub repos you care about.

  index    fetch the list of every project on your hosts, for fast search
  list     search everything indexed, select several, then watch, unwatch,
           clone or open them in the browser
  fetch    fetch watched clones, clone missing ones (with wikis), and delete
           unwatched clones that have no local-only work
  pull     fetch watched clones and fast-forward the default branch where it
           is checked out and clean, skipping anything else
  log      show recent commits across watched repos, offline
  remote   open the current repo in the browser

Clones live at ~/<host>/<group>/<repo>. fetch never touches your
checked-out branches, pull only fast-forwards a clean default branch, and
nothing deletes a clone with uncommitted changes, unpushed commits or stashes.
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
	force   bool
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

// fetch brings the clones on disk in line with the watch list: fetch the
// watched clones, clone the missing ones (and their wikis), and delete the
// clones that are no longer watched. The --no-* flags skip steps.
func (a *app) fetch([]string) error {
	if a.noFetch && a.noClone && a.noPrune {
		return errors.New("--no-fetch, --no-clone and --no-prune together leave nothing to do")
	}
	if !a.noFetch || !a.noClone {
		if err := a.fetchWatched(); err != nil {
			return err
		}
	}
	if !a.noPrune {
		return a.prune()
	}
	return nil
}

func (a *app) fetchWatched() error {
	repos, err := a.config.WatchedRepos()
	if err != nil {
		return err
	}
	fetched, failed, cloned := 0, 0, 0
	status := newStatusLine(!a.dryrun)
	defer status.clear()
	for i, repo := range repos {
		name := repo.Host + "/" + repo.Slug + "/" + repo.RepoName
		// maybe check if dir exists and delete if not a repo? idk
		if !git.IsCloned(repo) {
			if a.noClone {
				continue
			}
			status.clear()
			fmt.Printf("cloning %s\n", name)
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
			status.set("[%d/%d] fetching %s", i+1, len(repos), name)
			// a failed fetch only leaves this clone stale, so keep going
			if err := a.git.Fetch(dir); err != nil {
				failed++
				status.clear()
				fmt.Printf("could not fetch %s: %s\n", name, firstLine(err.Error()))
			} else {
				fetched++
			}
		}
		if !a.noClone {
			// backfill wikis for repos cloned before gits cloned them
			if !git.HasWiki(repo) {
				status.clear()
			}
			if err := a.git.CloneWiki(repo); err != nil {
				return err
			}
		}
	}
	status.clear()
	if !a.noFetch {
		fmt.Printf("fetched %d %s", fetched, plural(fetched, "repo"))
		if failed > 0 {
			fmt.Printf(", %d failed", failed)
		}
		fmt.Println(", run `gits log` to see what is new")
	}
	if !a.noClone && cloned > 0 {
		fmt.Printf("cloned %d %s\n", cloned, plural(cloned, "repo"))
	}
	return nil
}

// pull fetches every watched clone and fast-forwards its default branch
// when that branch is checked out and clean. Anything else is skipped and
// reported, so local work is never touched. It does not clone or prune.
func (a *app) pull([]string) error {
	repos, err := a.config.WatchedRepos()
	if err != nil {
		return err
	}
	// force marks skips that --force can resolve by resetting the clone
	type skip struct {
		name, dir, ref, reason string
		force                  bool
	}
	var skips []skip
	pulled, current, missing, commits := 0, 0, 0, 0
	status := newStatusLine(!a.dryrun)
	defer status.clear()
	for i, repo := range repos {
		name := repo.Host + "/" + repo.Slug + "/" + repo.RepoName
		if !git.IsCloned(repo) {
			missing++
			continue
		}
		dir, err := git.ClonePath(repo)
		if err != nil {
			return err
		}
		status.set("[%d/%d] pulling %s", i+1, len(repos), name)
		if err := a.git.Fetch(dir); err != nil {
			skips = append(skips, skip{name: name, reason: "fetch failed: " + firstLine(err.Error())})
			continue
		}
		ref, err := a.git.DefaultBranch(dir)
		if err != nil {
			skips = append(skips, skip{name: name, reason: firstLine(err.Error())})
			continue
		}
		n, reason, err := a.git.FastForward(dir, ref)
		switch {
		case err != nil:
			skips = append(skips, skip{name, dir, ref, firstLine(err.Error()), true})
		case reason != "":
			skips = append(skips, skip{name, dir, ref, reason, true})
		case n == 0:
			current++
		default:
			pulled++
			commits += n
			status.clear()
			fmt.Printf("pulled %d %s into %s\n", n, plural(n, "commit"), name)
		}
	}
	status.clear()
	reset := 0
	for _, s := range skips {
		if !a.force || !s.force {
			fmt.Printf("skipped %s: %s\n", s.name, s.reason)
			continue
		}
		ok, err := a.forceReset(s.name, s.dir, s.ref, s.reason)
		if err != nil {
			fmt.Printf("could not reset %s: %s\n", s.name, firstLine(err.Error()))
		}
		if ok {
			reset++
		}
	}
	fmt.Printf("pulled %d %s (%d %s), %d up to date", pulled, plural(pulled, "repo"), commits, plural(commits, "commit"), current)
	if a.force {
		fmt.Printf(", %d reset", reset)
	}
	fmt.Printf(", %d skipped\n", len(skips)-reset)
	if missing > 0 {
		fmt.Printf("%d watched %s not cloned, run `gits fetch`\n", missing, plural(missing, "repo"))
	}
	return nil
}

// forceReset shows what resetting the clone at dir to ref would throw away,
// asks, and resets it on yes. It reports whether the clone was reset.
func (a *app) forceReset(name, dir, ref, reason string) (bool, error) {
	fmt.Printf("\n%s: %s\n", name, reason)
	out, err := a.git.ForceStatus(dir, ref)
	if err != nil {
		return false, err
	}
	fmt.Print(indent(out, "  "))
	local := strings.TrimPrefix(ref, "origin/")
	if !confirm(fmt.Sprintf("throw this away and reset %s to %s? [y/N] ", local, ref)) {
		fmt.Printf("skipped %s\n", name)
		return false, nil
	}
	previous, err := a.git.ForceReset(dir, ref)
	if err != nil {
		return false, err
	}
	fmt.Printf("reset %s to %s", name, ref)
	if previous != "" {
		fmt.Printf(" (%s was at %.12s)", local, previous)
	}
	fmt.Println()
	return true, nil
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
	return list.ViewProjects(a.git, a.config, a.dryrun)
}

func (a *app) log([]string) error {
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
		fmt.Printf("%d watched %s not cloned, run `gits fetch`\n", missing, plural(missing, "repo"))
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

// statusLine is a single line that is redrawn in place to show progress.
// It only draws when stdout is a terminal, so piped output stays clean.
// Call clear before printing anything else so the two do not mix.
type statusLine struct {
	enabled bool
	drawn   bool
}

func newStatusLine(enabled bool) *statusLine {
	return &statusLine{enabled: enabled && isTerminal(os.Stdout)}
}

func (s *statusLine) set(format string, args ...any) {
	if !s.enabled {
		return
	}
	fmt.Printf("\r\033[K"+format, args...)
	s.drawn = true
}

func (s *statusLine) clear() {
	if s.drawn {
		fmt.Print("\r\033[K")
		s.drawn = false
	}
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

	fetchCmd := a.command("fetch", "fetch watched clones, clone missing ones (with wikis), and delete unwatched clones that have no local-only work", cobra.NoArgs, a.fetch)
	fetchCmd.Flags().BoolVar(&a.noFetch, "no-fetch", false, "do not fetch clones that already exist")
	fetchCmd.Flags().BoolVar(&a.noClone, "no-clone", false, "do not clone missing repos or wikis")
	fetchCmd.Flags().BoolVar(&a.noPrune, "no-prune", false, "do not delete unwatched clones")
	fetchCmd.Flags().BoolVarP(&a.yes, "yes", "y", false, "delete unwatched clones without asking")

	logCmd := a.command("log", "show recent commits on the default branch of every watched repo, as of the last fetch (offline)", cobra.NoArgs, a.log)
	logCmd.Flags().StringVarP(&a.since, "since", "s", "1d", "lookback window, e.g. 12h, 1d, 7d")
	logCmd.Flags().BoolVarP(&a.patch, "patch", "p", false, "also show each commit's full message and diff")

	pullCmd := a.command("pull", "fetch watched clones and fast-forward each one's default branch when it is checked out and clean; anything else is skipped", cobra.NoArgs, a.pull)
	pullCmd.Flags().BoolVarP(&a.force, "force", "f", false, "for each skipped clone, show its status and offer to throw away its changes and reset it to the default branch")

	root.AddCommand(
		logCmd,
		pullCmd,
		a.command("remote", "opens the repo in browser", cobra.NoArgs, a.remote),
		a.command("index", "gets all new projects from gitlab/github and puts them in a toml for faster search", cobra.NoArgs, a.index),
		a.command("list", "search every indexed project and group, select several, then watch, unwatch, clone or open them", cobra.NoArgs, a.list),
		fetchCmd,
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
