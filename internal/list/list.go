package list

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"github.com/kadinvanvalin/git-sync/internal/config"
	"github.com/kadinvanvalin/git-sync/internal/git"
	"github.com/kadinvanvalin/git-sync/internal/picker"
)

const (
	actionRemote  = "Remote"
	actionClone   = "Clone"
	actionWatch   = "Watch"
	actionUnwatch = "Unwatch"
)

const header = "tab to select several, the action applies to all of them\n" +
	"downloaded = cloned but not watched, via group = watched through a parent group"

// item is one line in the list: a project, or a group (repo.RepoName empty)
// covering every project under it, subgroups included.
type item struct {
	config.WatchEntry
	repo git.GitRepo
}

func (it item) isGroup() bool { return it.Kind == config.WatchGroup }

// ViewProjects lists every indexed project and group with its watch status,
// and applies the picked action to everything selected.
func ViewProjects(g *git.Git, cfg config.Config, dryrun bool) error {
	for {
		entries, err := cfg.WatchEntries()
		if err != nil {
			return err
		}
		if len(entries) == 0 {
			fmt.Println("nothing indexed yet, run `gits index` first")
			return nil
		}
		lines, items := listItems(entries)

		selected, ok, err := picker.Pick("Select > ", "70%", lines, true, "--header="+header)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		picked := make([]item, 0, len(selected))
		for _, line := range selected {
			picked = append(picked, items[line])
		}

		prompt := "Action > "
		if len(picked) > 1 {
			prompt = fmt.Sprintf("Action for %d selected > ", len(picked))
		}
		actions, ok, err := picker.Pick(prompt, "40%", []string{actionClone, actionWatch, actionUnwatch, actionRemote}, false)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}

		switch actions[0] {
		case actionRemote:
			for _, it := range picked {
				url := webURL(it.repo)
				if err := openURL(url); err != nil {
					return err
				}
				fmt.Printf("opened %s\n", url)
			}
		case actionClone:
			if err := clone(g, cfg, picked); err != nil {
				return err
			}
		case actionWatch:
			if err := watch(cfg, picked, dryrun); err != nil {
				return err
			}
		case actionUnwatch:
			if err := unwatch(cfg, picked, dryrun); err != nil {
				return err
			}
		}
	}
}

// clone clones every selected project, and every project under each selected
// group, that is not cloned yet. A failed clone is reported and skipped, so
// one bad repo does not stop the rest.
func clone(g *git.Git, cfg config.Config, picked []item) error {
	inventories, err := cfg.Inventory()
	if err != nil {
		return err
	}
	var todo []git.GitRepo
	seen := map[git.GitRepo]bool{}
	unwatched := false
	for _, it := range picked {
		repos := []git.GitRepo{it.repo}
		if it.isGroup() {
			repos = groupProjects(inventories, it.repo)
		}
		for _, repo := range repos {
			if seen[repo] || git.IsCloned(repo) {
				continue
			}
			seen[repo] = true
			todo = append(todo, repo)
		}
		if it.Status == config.StatusNotWatched || it.Status == config.StatusDownloaded {
			unwatched = true
		}
	}
	if len(todo) == 0 {
		fmt.Println("everything selected is already cloned")
	} else {
		failed := 0
		for i, repo := range todo {
			fmt.Printf("[%d/%d] cloning %s/%s/%s\n", i+1, len(todo), repo.Host, repo.Slug, repo.RepoName)
			if err := g.CloneRepo(repo); err != nil {
				failed++
				fmt.Printf("  failed: %s\n", firstLine(err.Error()))
			}
		}
		fmt.Printf("cloned %d, %d failed\n", len(todo)-failed, failed)
		if unwatched {
			fmt.Println("clones that are not watched will be deleted by `gits fetch` unless you watch them")
		}
	}
	if len(picked) == 1 {
		printCD(picked[0].repo)
	}
	return nil
}

// groupProjects returns every indexed project under the group, subgroups
// included.
func groupProjects(inventories map[string]config.InventoryGroups, group git.GitRepo) []git.GitRepo {
	var repos []git.GitRepo
	for slug, names := range inventories[group.Host] {
		if slug != group.Slug && !strings.HasPrefix(slug, group.Slug+"/") {
			continue
		}
		for _, name := range names {
			repos = append(repos, git.GitRepo{Host: group.Host, Slug: slug, RepoName: name})
		}
	}
	return repos
}

func watch(cfg config.Config, picked []item, dryrun bool) error {
	changed := false
	for _, it := range picked {
		switch it.Status {
		case config.StatusWatched:
			fmt.Printf("already watching %s\n", it.WatchTarget)
		case config.StatusWatchedByGroup:
			fmt.Printf("%s is already watched through a parent group\n", it.WatchTarget)
		default:
			if dryrun {
				fmt.Printf("would watch %s\n", it.WatchTarget)
				continue
			}
			if _, err := cfg.Watch(it.WatchTarget); err != nil {
				return err
			}
			fmt.Printf("watching %s\n", it.WatchTarget)
			changed = true
		}
	}
	if changed {
		fmt.Println("run `gits fetch` to clone them")
	}
	return nil
}

func unwatch(cfg config.Config, picked []item, dryrun bool) error {
	changed := false
	for _, it := range picked {
		switch it.Status {
		case config.StatusWatched:
			if dryrun {
				fmt.Printf("would stop watching %s\n", it.WatchTarget)
				continue
			}
			if _, err := cfg.Unwatch(it.WatchTarget); err != nil {
				return err
			}
			fmt.Printf("stopped watching %s\n", it.WatchTarget)
			changed = true
		case config.StatusWatchedByGroup:
			fmt.Printf("%s is watched through a parent group, unwatch that group instead\n", it.WatchTarget)
		default:
			fmt.Printf("%s is not watched\n", it.WatchTarget)
		}
	}
	if changed {
		fmt.Println("clones are left on disk, run `gits fetch` to delete them")
	}
	return nil
}

// printCD prints the line wrapper.sh looks for to change directory. Print at
// most one per run, wrapper.sh cannot handle several.
func printCD(repo git.GitRepo) {
	path, err := git.ClonePath(repo)
	if err != nil {
		return
	}
	fmt.Printf("cd %s\n", path)
}

func webURL(repo git.GitRepo) string {
	if repo.RepoName == "" {
		return fmt.Sprintf("https://%s/%s", repo.Host, repo.Slug)
	}
	return git.WebURL(repo)
}

// listItems returns the fzf lines, sorted by path so each group comes right
// before its projects, and the item behind each line.
func listItems(entries []config.WatchEntry) ([]string, map[string]item) {
	slices.SortFunc(entries, func(a, b config.WatchEntry) int {
		return strings.Compare(sortKey(a), sortKey(b))
	})
	lines := make([]string, 0, len(entries))
	items := make(map[string]item, len(entries))
	for _, entry := range entries {
		it := item{WatchEntry: entry, repo: git.GitRepo{Host: entry.Host, Slug: entry.Path}}
		if entry.Kind == config.WatchProject {
			slug, name, _ := cutLast(entry.Path, "/")
			it.repo = git.GitRepo{Host: entry.Host, Slug: slug, RepoName: name}
		}
		line := entryLine(entry)
		lines = append(lines, line)
		items[line] = it
	}
	return lines, items
}

// sortKey puts a group's trailing slash before its projects' names.
func sortKey(e config.WatchEntry) string {
	if e.Kind == config.WatchGroup {
		return e.Host + "/" + e.Path + "/"
	}
	return e.Host + "/" + e.Path
}

func cutLast(s, sep string) (string, string, bool) {
	i := strings.LastIndex(s, sep)
	if i < 0 {
		return "", s, false
	}
	return s[:i], s[i+len(sep):], true
}

func entryLine(entry config.WatchEntry) string {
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

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func openURL(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("cmd", "/C", "start", "", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s failed: %w", cmd.Path, err)
	}
	// The opener's exit status does not matter, only that it ran
	_ = cmd.Wait()
	return nil
}
