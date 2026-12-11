package list

import (
	"fmt"
	"maps"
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
	actionRemote = "Remote"
	actionClone  = "Clone"
	actionWatch  = "Watch"
)

// item is one line in the list: a project, or a group (Repo.RepoName empty)
// covering every project under it, subgroups included.
type item struct {
	repo     git.GitRepo
	projects []git.GitRepo // for groups
}

func (it item) isGroup() bool { return it.repo.RepoName == "" }

func ViewProjects(g *git.Git, cfg config.Config) error {
	for {
		inventories, err := cfg.Inventory()
		if err != nil {
			return err
		}
		lines, items := listItems(inventories)

		selected, ok, err := picker.Pick("Select an option > ", "50%", lines, false)
		if err != nil {
			return err
		}
		if !ok {
			fmt.Println("received escape code. exiting")
			return nil
		}
		it := items[selected[0]]

		actions, ok, err := picker.Pick("Action > ", "40%", []string{actionRemote, actionClone, actionWatch}, false)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}

		switch actions[0] {
		case actionRemote:
			url := webURL(it.repo)
			if err := openURL(url); err != nil {
				return err
			}
			fmt.Printf("Opened: %s\n", url)
		case actionClone:
			if it.isGroup() {
				if err := cloneGroup(g, it); err != nil {
					return err
				}
				continue
			}
			if err := g.CloneRepo(it.repo); err != nil {
				return err
			}
			if err := cfg.AddToInventory(it.repo); err != nil {
				return err
			}
			printCD(it.repo)
		case actionWatch:
			target := config.WatchTarget{Host: it.repo.Host, Kind: config.WatchProject, Path: it.repo.Slug + "/" + it.repo.RepoName}
			if it.isGroup() {
				target = config.WatchTarget{Host: it.repo.Host, Kind: config.WatchGroup, Path: it.repo.Slug}
			}
			added, err := cfg.Watch(target)
			if err != nil {
				return err
			}
			if added {
				fmt.Printf("watching %s, run `gits sync` to clone it\n", target)
			} else {
				fmt.Printf("already watching %s\n", target)
			}
		}
	}
}

// cloneGroup clones every project under the group that is not cloned yet. A
// failed clone is reported and skipped, so one bad repo does not stop the rest.
func cloneGroup(g *git.Git, it item) error {
	var todo []git.GitRepo
	for _, repo := range it.projects {
		if !git.IsCloned(repo) {
			todo = append(todo, repo)
		}
	}
	name := it.repo.Host + "/" + it.repo.Slug
	if len(todo) == 0 {
		fmt.Printf("all %d projects in %s are already cloned\n", len(it.projects), name)
		printCD(it.repo)
		return nil
	}
	fmt.Printf("cloning %d of %d projects in %s\n", len(todo), len(it.projects), name)
	failed := 0
	for _, repo := range todo {
		fmt.Printf("cloning %s/%s\n", repo.Slug, repo.RepoName)
		if err := g.CloneRepo(repo); err != nil {
			failed++
			fmt.Printf("  failed: %s\n", firstLine(err.Error()))
		}
	}
	fmt.Printf("cloned %d, %d failed\n", len(todo)-failed, failed)
	fmt.Println("these are not watched, so `gits sync` will delete them unless you watch the group")
	printCD(it.repo)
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

// listItems returns the fzf lines, sorted so each group comes right before
// its projects, and the item behind each line.
func listItems(inventories map[string]config.InventoryGroups) ([]string, map[string]item) {
	type key struct{ host, path string }
	groups := map[key]*item{}
	var projects []item
	for host, slugs := range inventories {
		for slug, names := range slugs {
			parts := strings.Split(slug, "/")
			for _, name := range names {
				repo := git.GitRepo{Host: host, Slug: slug, RepoName: name}
				projects = append(projects, item{repo: repo})
				for i := range parts {
					k := key{host, strings.Join(parts[:i+1], "/")}
					if groups[k] == nil {
						groups[k] = &item{repo: git.GitRepo{Host: host, Slug: k.path}}
					}
					groups[k].projects = append(groups[k].projects, repo)
				}
			}
		}
	}

	items := map[string]item{}
	for _, it := range projects {
		items[fmt.Sprintf("%s %s/%s", it.repo.Host, it.repo.Slug, it.repo.RepoName)] = it
	}
	for _, it := range groups {
		n := len(it.projects)
		items[fmt.Sprintf("%s %s/  (group, %d %s)", it.repo.Host, it.repo.Slug, n, plural(n, "project"))] = *it
	}
	return slices.Sorted(maps.Keys(items)), items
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
