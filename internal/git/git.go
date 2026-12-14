package git

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/kadinvanvalin/git-sync/internal/executor"
)

var (
	validSSHURL = regexp.MustCompile(`(git)@([^/:]+):([^/:]+)/(.+)(.git)`)
	sshURLParts = regexp.MustCompile(`(git)@([^/:]+):(.+)/([^/:]+)(.git)`)
)

type Project struct {
	SSHURLToRepo string `json:"ssh_url_to_repo"`
	CreatedAt    string `json:"created_at"`
}

type HostKind string

const (
	GitHub HostKind = "github"
	GitLab HostKind = "gitlab"
)

func (k *HostKind) UnmarshalText(text []byte) error {
	switch kind := HostKind(text); kind {
	case GitHub, GitLab:
		*k = kind
		return nil
	default:
		return fmt.Errorf("unknown host_kind %q, expected %q or %q", text, GitHub, GitLab)
	}
}

type RemoteSettings struct {
	Token            string   `toml:"token"`
	ProjectDirectory string   `toml:"project_directory"`
	APIURL           string   `toml:"api_url"`
	WatchGroups      []string `toml:"watch_groups"`
	WatchProjects    []string `toml:"watch_projects"`
	LastPull         string   `toml:"last_pull"`
	HostKind         HostKind `toml:"host_kind"`
}

type GitRepo struct {
	Host     string
	Slug     string
	RepoName string
}

type Git struct {
	executor executor.CommandExecutor
}

func New(executor executor.CommandExecutor) *Git {
	return &Git{executor: executor}
}

// ClonePath is where CloneRepo puts the repo: ~/host/slug/name.
func ClonePath(repo GitRepo) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, repo.Host, repo.Slug, repo.RepoName), nil
}

func IsCloned(repo GitRepo) bool {
	path, err := ClonePath(repo)
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil && info.IsDir()
}

func (g *Git) CloneRepo(repo GitRepo) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if _, err := g.executor.Run("mkdir", "-p", filepath.Join(home, repo.Host, repo.Slug)); err != nil {
		return err
	}
	target := filepath.Join(home, repo.Host, repo.Slug, repo.RepoName)
	source := fmt.Sprintf("git@%s:%s/%s.git", repo.Host, repo.Slug, repo.RepoName)
	if _, err := g.executor.Run("git", "-c", sharedSSH, "clone", source, target); err != nil {
		return err
	}
	return g.CloneWiki(repo)
}

// WikiPath is where CloneWiki puts the repo's wiki: inside the clone, at wiki/.
func WikiPath(repo GitRepo) (string, error) {
	path, err := ClonePath(repo)
	if err != nil {
		return "", err
	}
	return filepath.Join(path, "wiki"), nil
}

func WikiSource(repo GitRepo) string {
	return fmt.Sprintf("git@%s:%s/%s.wiki.git", repo.Host, repo.Slug, repo.RepoName)
}

func HasWiki(repo GitRepo) bool {
	path, err := WikiPath(repo)
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(path, ".git"))
	return err == nil && info.IsDir()
}

// CloneWiki clones the repo's wiki into wiki/ and hides it from the parent
// repo via .git/info/exclude. A missing wiki (disabled, or no pages yet) is
// not an error.
func (g *Git) CloneWiki(repo GitRepo) error {
	if HasWiki(repo) {
		return nil
	}
	target, err := WikiPath(repo)
	if err != nil {
		return err
	}
	name := repo.Host + "/" + repo.Slug + "/" + repo.RepoName
	if _, err := g.executor.Run("git", "-c", sharedSSH, "clone", WikiSource(repo), target); err != nil {
		fmt.Printf("no wiki for %s, skipping\n", name)
		return nil
	}
	fmt.Printf("cloned wiki for %s\n", name)
	return g.excludeWiki(filepath.Dir(target))
}

// excludeWiki adds wiki/ to the clone's .git/info/exclude if it is not there.
func (g *Git) excludeWiki(clone string) error {
	path := filepath.Join(clone, ".git", "info", "exclude")
	if _, dryrun := g.executor.(executor.Debug); dryrun {
		fmt.Printf("would add wiki/ to %s\n", path)
		return nil
	}
	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if line = strings.TrimSpace(line); line == "wiki/" || line == "/wiki/" || line == "wiki" || line == "/wiki" {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if len(raw) > 0 && !strings.HasSuffix(string(raw), "\n") {
		raw = append(raw, '\n')
	}
	return os.WriteFile(path, append(raw, "/wiki/\n"...), 0o644)
}

func (g *Git) Remote() error {
	url, err := g.RemoteURL()
	if err != nil {
		return err
	}
	_, err = g.executor.Run("open", url)
	return err
}

func (g *Git) RemoteURL() (string, error) {
	url, err := g.executor.Run("git", "remote", "get-url", "origin")
	if err != nil {
		return "", err
	}
	url = strings.TrimSpace(url)
	if !validSSHURL.MatchString(url) {
		return url, nil
	}
	repo, err := ParseURL(url)
	if err != nil {
		return "", err
	}
	return WebURL(repo), nil
}

func WebURL(repo GitRepo) string {
	return fmt.Sprintf("https://%s/%s/%s", repo.Host, repo.Slug, repo.RepoName)
}

func ParseURL(url string) (GitRepo, error) {
	caps := sshURLParts.FindStringSubmatch(url)
	if caps == nil {
		return GitRepo{}, fmt.Errorf("failed to parse ssh url %q", url)
	}
	return GitRepo{Host: caps[2], Slug: caps[3], RepoName: caps[4]}, nil
}

func ProjectsToRepos(projects []Project) ([]GitRepo, error) {
	repos := make([]GitRepo, 0, len(projects))
	for _, project := range projects {
		repo, err := ParseURL(project.SSHURLToRepo)
		if err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

// UnsavedWork describes work in the clone at dir that only exists locally,
// or returns "" when there is none.
func (g *Git) UnsavedWork(dir string) (string, error) {
	checks := []struct {
		reason string
		args   []string
	}{
		{"uncommitted changes", []string{"status", "--porcelain"}},
		{"commits not pushed to any remote", []string{"log", "--branches", "--not", "--remotes", "--oneline"}},
		{"stashed changes", []string{"stash", "list"}},
	}
	wiki := filepath.Join(dir, "wiki")
	dirs := []struct{ prefix, path string }{{"", dir}}
	if info, err := os.Stat(filepath.Join(wiki, ".git")); err == nil && info.IsDir() {
		dirs = append(dirs, struct{ prefix, path string }{"wiki: ", wiki})
	}
	for _, d := range dirs {
		for _, check := range checks {
			out, err := g.executor.Run("git", append([]string{"-C", d.path}, check.args...)...)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(out) != "" {
				return d.prefix + check.reason, nil
			}
		}
	}
	return "", nil
}

// sharedSSH makes every git call reuse one SSH connection per host, so
// fetching many repos costs one handshake instead of one per repo — hosts
// rate limit bursts of new connections. The connection lingers briefly
// after the last use. The socket lives in /tmp because macOS's $TMPDIR is
// too long for a unix socket path.
const sharedSSH = "core.sshCommand=ssh -o ControlMaster=auto -o ControlPath=/tmp/gits-ssh-%C -o ControlPersist=60"

// Fetch updates the remote-tracking branches of the clone at dir.
func (g *Git) Fetch(dir string) error {
	_, err := g.executor.Run("git", "-C", dir, "-c", sharedSSH, "fetch", "--quiet", "origin")
	return err
}

// FastForward brings the checked-out default branch of the clone at dir up
// to its remote-tracking ref (e.g. origin/main). It only acts when that branch
// is checked out, the working tree is clean and the update is a fast-forward;
// otherwise it leaves the clone alone and says why in skipped. pulled is the
// number of commits the branch moved.
func (g *Git) FastForward(dir, ref string) (pulled int, skipped string, err error) {
	local := strings.TrimPrefix(ref, "origin/")
	out, err := g.executor.Run("git", "-C", dir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return 0, "detached HEAD", nil
	}
	if branch := strings.TrimSpace(out); branch != local {
		return 0, "on branch " + branch + ", not " + local, nil
	}
	if out, err := g.executor.Run("git", "-C", dir, "status", "--porcelain", "--untracked-files=no"); err != nil {
		return 0, "", err
	} else if strings.TrimSpace(out) != "" {
		return 0, "uncommitted changes", nil
	}
	out, err = g.executor.Run("git", "-C", dir, "rev-list", "--left-right", "--count", "HEAD..."+ref)
	if err != nil {
		return 0, "", err
	}
	var ahead, behind int
	if _, err := fmt.Sscan(out, &ahead, &behind); err != nil {
		return 0, "", fmt.Errorf("could not read rev-list output %q: %w", strings.TrimSpace(out), err)
	}
	if ahead > 0 {
		return 0, fmt.Sprintf("%s has %d local %s not on %s", local, ahead, pluralCommits(ahead), ref), nil
	}
	if behind == 0 {
		return 0, "", nil
	}
	if _, err := g.executor.Run("git", "-C", dir, "merge", "--ff-only", "--quiet", ref); err != nil {
		return 0, "", err
	}
	return behind, "", nil
}

// ForceStatus describes what ForceReset would throw away in the clone at
// dir: the branch and working tree status, plus any commits on the local
// default branch that are not on ref.
func (g *Git) ForceStatus(dir, ref string) (string, error) {
	out, err := g.executor.Run("git", "-C", dir, "status", "--short", "--branch", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	local := strings.TrimPrefix(ref, "origin/")
	if g.executor.Success("git", "-C", dir, "show-ref", "--verify", "--quiet", "refs/heads/"+local) {
		commits, err := g.executor.Run("git", "-C", dir, "log", "--oneline", ref+".."+local)
		if err != nil {
			return "", err
		}
		if commits = strings.TrimSpace(commits); commits != "" {
			out = strings.TrimRight(out, "\n") + "\nlocal commits on " + local + " that will be dropped:\n" + commits + "\n"
		}
	}
	return out, nil
}

// ForceReset checks out the default branch of the clone at dir and resets
// it to ref (e.g. origin/main), throwing away uncommitted changes, untracked
// files and any local commits on that branch. Other branches and ignored
// files are kept. It returns the
// commit the local default branch pointed at before, so it can be restored,
// or "" if the branch did not exist.
func (g *Git) ForceReset(dir, ref string) (string, error) {
	local := strings.TrimPrefix(ref, "origin/")
	previous := ""
	if out, err := g.executor.Run("git", "-C", dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+local); err == nil {
		previous = strings.TrimSpace(out)
	}
	if _, err := g.executor.Run("git", "-C", dir, "checkout", "--quiet", "--force", "-B", local, ref); err != nil {
		return "", err
	}
	// no -x: ignored files (wiki/, build output, .env) are kept
	if _, err := g.executor.Run("git", "-C", dir, "clean", "--quiet", "--force", "-d"); err != nil {
		return previous, err
	}
	return previous, nil
}

func pluralCommits(n int) string {
	if n == 1 {
		return "commit"
	}
	return "commits"
}

// DefaultBranch returns the remote-tracking ref of the clone's default
// branch, e.g. origin/main.
func (g *Git) DefaultBranch(dir string) (string, error) {
	if out, err := g.executor.Run("git", "-C", dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if ref := strings.TrimSpace(out); ref != "" {
			return ref, nil
		}
	}
	for _, branch := range []string{"main", "master"} {
		if g.executor.Success("git", "-C", dir, "show-ref", "--verify", "--quiet", "refs/remotes/origin/"+branch) {
			return "origin/" + branch, nil
		}
	}
	return "", errors.New("could not find the default branch (no origin/HEAD, origin/main or origin/master)")
}

type Commit struct {
	Hash    string
	Author  string
	When    string
	Subject string
}

// RecentCommits lists the non-merge commits on ref newer than since.
func (g *Git) RecentCommits(dir, ref string, since time.Time) ([]Commit, error) {
	out, err := g.executor.Run("git", "-C", dir, "log", ref,
		"--since="+since.Format(time.RFC3339), "--no-merges",
		"--format=%h%x1f%an%x1f%cr%x1f%s")
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for _, line := range strings.Split(out, "\n") {
		fields := strings.SplitN(line, "\x1f", 4)
		if len(fields) != 4 {
			continue
		}
		commits = append(commits, Commit{Hash: fields[0], Author: fields[1], When: fields[2], Subject: fields[3]})
	}
	return commits, nil
}

// Show returns the commit body (the subject is printed already), a diffstat and the patch.
func (g *Git) Show(dir, hash string, color bool) (string, error) {
	colorFlag := "--color=never"
	if color {
		colorFlag = "--color=always"
	}
	return g.executor.Run("git", "-C", dir, "show", colorFlag, "--format=%b", "--stat", "--patch", hash)
}
