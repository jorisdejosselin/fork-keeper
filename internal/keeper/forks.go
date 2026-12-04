package keeper

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Topic marks a repository in the organization as a managed fork.
const Topic = "joict-fork"

// Branch is where every fork keeps its recipe.
const Branch = "joict"

// Service is what the MCP tools and the watcher work with.
type Service struct {
	GH       *GitHub
	Telegram *Telegram // nil: no alerts
	Bot      *Bot      // nil: no fix bot
	Log      *slog.Logger
	// WorkflowRef is the fork-keeper version new forks call, e.g. v1.0.0.
	WorkflowRef string
	// WorkflowTemplate is templates/fork-keeper.yml.
	WorkflowTemplate string
}

type repo struct {
	Name          string   `json:"name"`
	FullName      string   `json:"full_name"`
	HTMLURL       string   `json:"html_url"`
	Topics        []string `json:"topics"`
	Archived      bool     `json:"archived"`
	DefaultBranch string   `json:"default_branch"`
	Parent        *struct {
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	} `json:"parent"`
}

type issue struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Labels  []struct {
		Name string `json:"name"`
	} `json:"labels"`
	PullRequest *struct {
		MergedAt *time.Time `json:"merged_at"`
	} `json:"pull_request"`
}

func (i issue) has(label string) bool {
	for _, l := range i.Labels {
		if l.Name == label {
			return true
		}
	}
	return false
}

func (i issue) kind() string {
	for _, k := range []string{"conflict", "build-failed", "upstreamed", "upstream-merged"} {
		if i.has(k) {
			return k
		}
	}
	return ""
}

// Fork is the summary list_forks returns.
type Fork struct {
	Name        string   `json:"name"`
	URL         string   `json:"url"`
	Upstream    string   `json:"upstream"`
	Follow      string   `json:"follow"`
	Why         string   `json:"why"`
	Release     string   `json:"release,omitempty"`
	BuiltOn     string   `json:"built_on,omitempty"`
	LastRun     string   `json:"last_run,omitempty"`
	OpenIssues  []string `json:"open_issues,omitempty"`
	Patches     int      `json:"patches"`
	Consumers   []string `json:"consumers,omitempty"`
	SpecProblem string   `json:"spec_problem,omitempty"`
}

func (s *Service) org() string { return s.GH.Org }

func (s *Service) repos(ctx context.Context) ([]repo, error) {
	var all []repo
	for page := 1; ; page++ {
		var rs []repo
		if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/orgs/%s/repos?type=all&per_page=100&page=%d", s.org(), page), nil, &rs); err != nil {
			return nil, err
		}
		for _, r := range rs {
			for _, t := range r.Topics {
				if t == Topic && !r.Archived {
					all = append(all, r)
				}
			}
		}
		if len(rs) < 100 {
			break
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Name < all[j].Name })
	return all, nil
}

func (s *Service) file(ctx context.Context, repo, path string) ([]byte, error) {
	return s.GH.Raw(ctx, "GET", fmt.Sprintf("/repos/%s/%s/contents/%s?ref=%s", s.org(), repo, path, Branch), nil, "application/vnd.github.raw+json")
}

func (s *Service) spec(ctx context.Context, repo string) (*Spec, []byte, error) {
	b, err := s.file(ctx, repo, ".fork.yaml")
	if err != nil {
		return nil, nil, err
	}
	sp, err := ParseSpec(b)
	return sp, b, err
}

func (s *Service) openIssues(ctx context.Context, repo string) ([]issue, error) {
	var is []issue
	err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/issues?state=open&labels=fork-keeper&per_page=50", s.org(), repo), nil, &is)
	return is, err
}

func (s *Service) summary(ctx context.Context, r repo) Fork {
	f := Fork{Name: r.Name, URL: r.HTMLURL}
	sp, _, err := s.spec(ctx, r.Name)
	if sp != nil {
		f.Upstream, f.Follow, f.Why, f.Patches = sp.Upstream, sp.Follow, sp.Why, len(sp.Patches)
		for _, c := range sp.Consumers {
			f.Consumers = append(f.Consumers, c.Where)
		}
	}
	if err != nil {
		f.SpecProblem = err.Error()
	}
	if b, err := s.file(ctx, r.Name, ".joict/base"); err == nil {
		f.BuiltOn = strings.TrimSpace(string(b))
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/releases/latest", s.org(), r.Name), nil, &rel); err == nil {
		f.Release = rel.TagName
	}
	var runs struct {
		Runs []struct {
			Conclusion string    `json:"conclusion"`
			Status     string    `json:"status"`
			Event      string    `json:"event"`
			CreatedAt  time.Time `json:"created_at"`
			HTMLURL    string    `json:"html_url"`
		} `json:"workflow_runs"`
	}
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/actions/workflows/fork-keeper.yml/runs?branch=%s&per_page=1", s.org(), r.Name, Branch), nil, &runs); err == nil && len(runs.Runs) > 0 {
		x := runs.Runs[0]
		state := x.Conclusion
		if state == "" {
			state = x.Status
		}
		f.LastRun = fmt.Sprintf("%s (%s, %s) %s", state, x.Event, x.CreatedAt.Format("2006-01-02 15:04"), x.HTMLURL)
	}
	if is, err := s.openIssues(ctx, r.Name); err == nil {
		for _, i := range is {
			f.OpenIssues = append(f.OpenIssues, fmt.Sprintf("[%s] %s %s", i.kind(), i.Title, i.HTMLURL))
		}
	}
	return f
}

// List returns every managed fork with its state.
func (s *Service) List(ctx context.Context) ([]Fork, error) {
	rs, err := s.repos(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Fork, len(rs))
	for i, r := range rs {
		out[i] = s.summary(ctx, r)
	}
	return out, nil
}

// PatchView is one patch with the state of its upstream pull request.
type PatchView struct {
	Patch
	UpstreamState string `json:"upstream_state,omitempty"`
}

// Detail is what explain_fork returns.
type Detail struct {
	Fork
	Spec           *Spec       `json:"spec,omitempty"`
	Patches        []PatchView `json:"patch_list,omitempty"`
	UpstreamNewest string      `json:"upstream_newest,omitempty"`
	UpstreamPR     string      `json:"upstream_pr_state,omitempty"`
}

// Explain describes one fork: why it exists, each patch and where its upstream
// pull request stands, what uses it, and how far it is behind.
func (s *Service) Explain(ctx context.Context, name string) (*Detail, error) {
	var r repo
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s", s.org(), name), nil, &r); err != nil {
		return nil, err
	}
	d := &Detail{Fork: s.summary(ctx, r)}
	sp, _, err := s.spec(ctx, name)
	if err != nil {
		return d, nil
	}
	d.Spec = sp
	for _, p := range sp.Patches {
		pv := PatchView{Patch: p}
		if p.Upstream != "" {
			pv.UpstreamState = s.linkState(ctx, p.Upstream)
		}
		d.Patches = append(d.Patches, pv)
	}
	if sp.UpstreamPR != "" {
		d.UpstreamPR = s.linkState(ctx, sp.UpstreamPR)
	}
	if sp.Follow == "release" {
		if tags, err := s.upstreamTags(ctx, sp.Upstream); err == nil {
			d.UpstreamNewest, _ = NewestTag(tags, sp.Tags)
		}
	}
	return d, nil
}

func (s *Service) upstreamTags(ctx context.Context, upstream string) ([]string, error) {
	var tags []string
	for page := 1; page <= 5; page++ {
		var ts []struct {
			Name string `json:"name"`
		}
		if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/tags?per_page=100&page=%d", upstream, page), nil, &ts); err != nil {
			return nil, err
		}
		for _, t := range ts {
			tags = append(tags, t.Name)
		}
		if len(ts) < 100 {
			break
		}
	}
	return tags, nil
}

var ghLink = regexp.MustCompile(`^https://github\.com/([\w.-]+/[\w.-]+)/(pull|issues)/(\d+)`)

// linkState is open, merged, closed or the error for an upstream PR or issue link.
func (s *Service) linkState(ctx context.Context, link string) string {
	m := ghLink.FindStringSubmatch(link)
	if m == nil {
		return "not a GitHub pull request or issue link"
	}
	var i issue
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/issues/%s", m[1], m[3]), nil, &i); err != nil {
		return "unknown: " + err.Error()
	}
	if i.PullRequest != nil && i.PullRequest.MergedAt != nil {
		return "merged"
	}
	return i.State
}

// Sync starts the fork's sync workflow now.
func (s *Service) Sync(ctx context.Context, name string) (string, error) {
	err := s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/actions/workflows/fork-keeper.yml/dispatches", s.org(), name), map[string]string{"ref": Branch}, nil)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started. Runs: https://github.com/%s/%s/actions/workflows/fork-keeper.yml", s.org(), name), nil
}

// CreateIn is what create_fork takes.
type CreateIn struct {
	Upstream   string     `json:"upstream" jsonschema:"owner/repo of the project to fork"`
	Why        string     `json:"why" jsonschema:"Why the fork is needed: what upstream cannot do"`
	Follow     string     `json:"follow,omitempty" jsonschema:"release (default): build on upstream's newest release tag. branch: on the newest commit, for projects without releases. none: only carry an upstream pull request"`
	Tags       string     `json:"tags,omitempty" jsonschema:"Regular expression for upstream's release tags, when they are not plain versions like v1.2.3 or 1.2.3"`
	Image      bool       `json:"image,omitempty" jsonschema:"Build upstream's Dockerfile into ghcr.io/<org>/<repo> on every release"`
	Consumers  []Consumer `json:"consumers,omitempty" jsonschema:"What will use the fork, e.g. home2673923/automation:argocd/app.yaml"`
	UpstreamPR string     `json:"upstream_pr,omitempty" jsonschema:"For follow none: the upstream pull request the fork exists for"`
}

// Create forks upstream into the organization and sets it up as a managed
// fork: a joict branch with the recipe and the sync workflow as its default
// branch, the topic, Actions turned on, and rules that keep joict behind
// pull requests.
func (s *Service) Create(ctx context.Context, in CreateIn) (string, error) {
	sp := &Spec{Upstream: in.Upstream, Why: strings.TrimSpace(in.Why), Follow: in.Follow, Tags: in.Tags, Consumers: in.Consumers, UpstreamPR: in.UpstreamPR}
	if sp.Follow == "" {
		sp.Follow = "release"
	}
	if in.Image {
		sp.Image = &Image{}
	}
	if err := sp.Check(); err != nil {
		return "", err
	}
	if sp.Follow == "none" && sp.UpstreamPR == "" {
		return "", errors.New("follow none needs upstream_pr")
	}
	var r repo
	if err := s.GH.Do(ctx, "POST", "/repos/"+in.Upstream+"/forks", map[string]any{"organization": s.org(), "default_branch_only": true}, &r); err != nil {
		return "", fmt.Errorf("fork %s: %w", in.Upstream, err)
	}
	// Forking is asynchronous; the repository answers once it exists.
	for i := 0; ; i++ {
		if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", s.org(), r.Name, r.DefaultBranch), nil, nil); err == nil {
			break
		} else if i == 30 {
			return "", fmt.Errorf("fork %s did not become ready: %w", r.FullName, err)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	files, err := s.recipe(r.Name, sp)
	if err != nil {
		return "", err
	}
	sha, err := s.commit(ctx, r.Name, "", "chore: fork-keeper recipe", files)
	if err != nil {
		return "", err
	}
	if err := s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/git/refs", s.org(), r.Name), map[string]string{"ref": "refs/heads/" + Branch, "sha": sha}, nil); err != nil {
		return "", err
	}
	if err := s.Adopt(ctx, r.Name, sp.Follow != "none"); err != nil {
		return "", err
	}
	return fmt.Sprintf("Created %s. Branch %s holds the recipe; add patches with add_patch. %s", r.HTMLURL, Branch, s.next(sp)), nil
}

func (s *Service) next(sp *Spec) string {
	if sp.Follow == "none" {
		return "It will be archived once the upstream pull request is merged or closed."
	}
	return "The first sync runs now and publishes a release without patches; record what uses it under consumers."
}

// Adopt applies the settings every managed fork has. It is safe to repeat:
// create_fork uses it, and adopt_fork brings an existing repository in line.
func (s *Service) Adopt(ctx context.Context, name string, builds bool) error {
	base := fmt.Sprintf("/repos/%s/%s", s.org(), name)
	steps := []struct {
		what         string
		method, path string
		body         any
	}{
		{"set the default branch", "PATCH", base, map[string]any{"default_branch": Branch, "has_issues": true, "has_wiki": false, "has_projects": false}},
		{"set the topic", "PUT", base + "/topics", map[string]any{"names": []string{Topic}}},
		{"turn on Actions", "PUT", base + "/actions/permissions", map[string]any{"enabled": builds, "allowed_actions": "all"}},
	}
	for _, st := range steps {
		if err := s.GH.Do(ctx, st.method, st.path, st.body, nil); err != nil {
			return fmt.Errorf("%s: %w", st.what, err)
		}
	}
	if builds {
		// Scheduled workflows start disabled in a fork.
		if err := s.GH.Do(ctx, "PUT", base+"/actions/workflows/fork-keeper.yml/enable", nil, nil); err != nil && !IsNotFound(err) {
			return fmt.Errorf("enable the schedule: %w", err)
		}
	}
	return s.protect(ctx, name)
}

// GitHub Actions' own app: the sync workflow's token acts as it when it moves
// .joict/base and publishes a release.
const actionsAppID = 15368

// protect keeps joict and release tags out of reach of anything but the sync
// workflow and repository admins. The fix bot and this server's own App token
// can only propose changes through pull requests.
func (s *Service) protect(ctx context.Context, name string) error {
	bypass := []map[string]any{
		{"actor_id": actionsAppID, "actor_type": "Integration", "bypass_mode": "always"},
		{"actor_id": 5, "actor_type": "RepositoryRole", "bypass_mode": "always"}, // admin
	}
	want := []map[string]any{
		{
			"name": "fork-keeper: joict through pull requests", "target": "branch", "enforcement": "active", "bypass_actors": bypass,
			"conditions": map[string]any{"ref_name": map[string]any{"include": []string{"refs/heads/" + Branch}, "exclude": []string{}}},
			"rules": []map[string]any{
				{"type": "deletion"}, {"type": "non_fast_forward"},
				{"type": "pull_request", "parameters": map[string]any{"required_approving_review_count": 1, "dismiss_stale_reviews_on_push": false, "require_code_owner_review": false, "require_last_push_approval": false, "required_review_thread_resolution": false}},
			},
		},
		{
			"name": "fork-keeper: releases come from the sync", "target": "tag", "enforcement": "active", "bypass_actors": bypass,
			"conditions": map[string]any{"ref_name": map[string]any{"include": []string{"~ALL"}, "exclude": []string{}}},
			"rules":      []map[string]any{{"type": "creation"}, {"type": "update"}, {"type": "deletion"}},
		},
	}
	var have []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	}
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/rulesets?includes_parents=false", s.org(), name), nil, &have); err != nil {
		return fmt.Errorf("read rulesets: %w", err)
	}
	for _, w := range want {
		method, path := "POST", fmt.Sprintf("/repos/%s/%s/rulesets", s.org(), name)
		for _, h := range have {
			if h.Name == w["name"] {
				method, path = "PUT", fmt.Sprintf("%s/%d", path, h.ID)
			}
		}
		if err := s.GH.Do(ctx, method, path, w, nil); err != nil {
			return fmt.Errorf("ruleset %q: %w", w["name"], err)
		}
	}
	return nil
}

// cron spreads the daily syncs over the early morning, the same minute per fork.
func cron(name string) string {
	h := fnv.New32a()
	h.Write([]byte(name))
	n := h.Sum32()
	return fmt.Sprintf("%d %d * * *", n%60, 3+n/60%3)
}

func (s *Service) recipe(name string, sp *Spec) (map[string]string, error) {
	y, err := sp.Marshal()
	if err != nil {
		return nil, err
	}
	files := map[string]string{".fork.yaml": string(y)}
	if sp.Follow != "none" {
		wf := strings.ReplaceAll(s.WorkflowTemplate, "CRON", cron(name))
		files[".github/workflows/fork-keeper.yml"] = strings.ReplaceAll(wf, "@VERSION", "@"+s.WorkflowRef)
		files[".joict/patch-level"] = "1\n"
		files[".joict/patches/.gitkeep"] = ""
	}
	return files, nil
}

// commit writes files as one commit. parent "" starts a branch without history.
func (s *Service) commit(ctx context.Context, name, parent, msg string, files map[string]string) (string, error) {
	base := fmt.Sprintf("/repos/%s/%s/git", s.org(), name)
	var tree []map[string]any
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	for _, p := range paths {
		var blob struct {
			SHA string `json:"sha"`
		}
		if err := s.GH.Do(ctx, "POST", base+"/blobs", map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(files[p])), "encoding": "base64"}, &blob); err != nil {
			return "", err
		}
		tree = append(tree, map[string]any{"path": p, "mode": modeOf(p), "type": "blob", "sha": blob.SHA})
	}
	body := map[string]any{"tree": tree}
	parents := []string{}
	if parent != "" {
		var c struct {
			Tree struct {
				SHA string `json:"sha"`
			} `json:"tree"`
		}
		if err := s.GH.Do(ctx, "GET", base+"/commits/"+parent, nil, &c); err != nil {
			return "", err
		}
		body["base_tree"] = c.Tree.SHA
		parents = []string{parent}
	}
	var t, c struct {
		SHA string `json:"sha"`
	}
	if err := s.GH.Do(ctx, "POST", base+"/trees", body, &t); err != nil {
		return "", err
	}
	if err := s.GH.Do(ctx, "POST", base+"/commits", map[string]any{"message": msg, "tree": t.SHA, "parents": parents}, &c); err != nil {
		return "", err
	}
	return c.SHA, nil
}

func modeOf(path string) string {
	if strings.HasSuffix(path, ".sh") {
		return "100755"
	}
	return "100644"
}

// propose commits files on a new branch off joict and opens a pull request.
func (s *Service) propose(ctx context.Context, name, branch, title, body string, files map[string]string) (string, error) {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", s.org(), name, Branch), nil, &ref); err != nil {
		return "", err
	}
	sha, err := s.commit(ctx, name, ref.Object.SHA, title, files)
	if err != nil {
		return "", err
	}
	if err := s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/git/refs", s.org(), name), map[string]string{"ref": "refs/heads/" + branch, "sha": sha}, nil); err != nil {
		return "", fmt.Errorf("create branch %s: %w", branch, err)
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	if err := s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/pulls", s.org(), name), map[string]string{"title": title, "head": branch, "base": Branch, "body": body}, &pr); err != nil {
		return "", err
	}
	return pr.HTMLURL, nil
}

// AddPatchIn is what add_patch takes.
type AddPatchIn struct {
	Fork     string `json:"fork" jsonschema:"Fork repository name in the organization"`
	Branch   string `json:"branch" jsonschema:"Branch in the fork whose commits on top of the upstream version the fork is built on make up the patch"`
	Title    string `json:"title" jsonschema:"One line: what the patch does"`
	Why      string `json:"why" jsonschema:"Why it is needed"`
	Upstream string `json:"upstream,omitempty" jsonschema:"Upstream pull request or issue for it, if there is one"`
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string {
	s = strings.Trim(slugRe.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	return s
}

// AddPatch turns a branch of the fork into a patch file and opens a pull
// request to joict that adds it, records it in .fork.yaml and bumps the patch
// level, so merging it publishes a new release.
func (s *Service) AddPatch(ctx context.Context, in AddPatchIn) (string, error) {
	sp, doc, err := s.spec(ctx, in.Fork)
	if err != nil {
		return "", err
	}
	if sp.Follow == "none" {
		return "", errors.New("this fork does not build: it only carries an upstream pull request")
	}
	baseB, err := s.file(ctx, in.Fork, ".joict/base")
	if err != nil {
		return "", errors.New("the fork has no .joict/base yet: wait for its first sync")
	}
	base := strings.TrimSpace(string(baseB))
	owner := strings.Split(sp.Upstream, "/")[0]
	diff, err := s.GH.Raw(ctx, "GET", fmt.Sprintf("/repos/%s/%s/compare/%s:%s...%s", s.org(), in.Fork, owner, url.PathEscape(base), url.PathEscape(in.Branch)), nil, "application/vnd.github.diff")
	if err != nil {
		return "", fmt.Errorf("compare %s with upstream %s: %w", in.Branch, base, err)
	}
	if len(strings.TrimSpace(string(diff))) == 0 {
		return "", fmt.Errorf("%s has no changes on top of upstream %s", in.Branch, base)
	}
	file := fmt.Sprintf("%04d-%s.patch", len(sp.Patches)+1, slug(in.Title))
	patch := fmt.Sprintf("From: fork-keeper\nSubject: [PATCH] %s\n\n%s\n---\n%s", in.Title, strings.TrimSpace(in.Why), diff)
	newDoc, err := AddPatchEntry(doc, Patch{File: file, Why: strings.TrimSpace(in.Why), Upstream: in.Upstream})
	if err != nil {
		return "", err
	}
	level := 1
	if b, err := s.file(ctx, in.Fork, ".joict/patch-level"); err == nil {
		fmt.Sscanf(strings.TrimSpace(string(b)), "%d", &level)
	}
	files := map[string]string{
		".joict/patches/" + file: patch,
		".fork.yaml":             string(newDoc),
		".joict/patch-level":     fmt.Sprintf("%d\n", level+1),
	}
	pr, err := s.propose(ctx, in.Fork, "patch/"+slug(in.Title), "feat: "+in.Title, fmt.Sprintf("Adds `%s`, made from branch `%s` on top of upstream `%s`.\n\n%s\n\nThe pull request check builds it; merging publishes the next release.", file, in.Branch, base, in.Why), files)
	if err != nil {
		return "", err
	}
	return "Opened " + pr + ". Merge it after its check passes.", nil
}

// UpstreamPRLink gives the page that opens a pull request from a fork branch
// to upstream. The App cannot open it itself: it is not installed upstream.
func (s *Service) UpstreamPRLink(ctx context.Context, fork, branch string) (string, error) {
	sp, _, err := s.spec(ctx, fork)
	if err != nil {
		return "", err
	}
	var up repo
	if err := s.GH.Do(ctx, "GET", "/repos/"+sp.Upstream, nil, &up); err != nil {
		return "", err
	}
	return fmt.Sprintf("Open it as the user, then record the link with record_upstream:\n  gh pr create -R %s --base %s --head %s:%s --web\nor https://github.com/%s/compare/%s...%s:%s:%s?expand=1",
		sp.Upstream, up.DefaultBranch, s.org(), branch, sp.Upstream, up.DefaultBranch, s.org(), fork, branch), nil
}

// RecordUpstream opens a pull request that links a patch to its upstream PR or issue.
func (s *Service) RecordUpstream(ctx context.Context, fork, file, link string) (string, error) {
	if !ghLink.MatchString(link) {
		return "", errors.New("link must be a GitHub pull request or issue URL")
	}
	_, doc, err := s.spec(ctx, fork)
	if err != nil {
		return "", err
	}
	newDoc, err := SetPatchUpstream(doc, file, link)
	if err != nil {
		return "", err
	}
	return s.propose(ctx, fork, "upstream/"+slug(file), "docs: record upstream link for "+file, "Links `"+file+"` to "+link+". fork-keeper alerts when it is merged.", map[string]string{".fork.yaml": string(newDoc)})
}

// Retire says what has to change before a fork can go, and archives it when
// archive is set. It never edits what uses the fork.
func (s *Service) Retire(ctx context.Context, name string, archive bool) (string, error) {
	d, err := s.Explain(ctx, name)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Retiring %s (upstream %s).\n", name, d.Upstream)
	open := 0
	for _, p := range d.Patches {
		fmt.Fprintf(&b, "- patch %s: %s (upstream: %s %s)\n", p.File, p.Why, p.Upstream, p.UpstreamState)
		if p.UpstreamState != "merged" {
			open++
		}
	}
	if open > 0 {
		fmt.Fprintf(&b, "%d patch(es) are not merged upstream: switching back loses them.\n", open)
	}
	b.WriteString("Before archiving, point these back at upstream (a commit or pull request in each):\n")
	for _, c := range d.Spec.Consumers {
		fmt.Fprintf(&b, "- %s (%s)\n", c.Where, c.What)
	}
	if !archive {
		b.WriteString("Then call retire_fork again with archive=true.")
		return b.String(), nil
	}
	if err := s.GH.Do(ctx, "PATCH", fmt.Sprintf("/repos/%s/%s", s.org(), name), map[string]any{"archived": true}, nil); err != nil {
		return "", err
	}
	b.WriteString("Archived. Its releases and images stay available.")
	s.alert(ctx, fmt.Sprintf("🗄 Fork %s/%s retired and archived.", s.org(), name))
	return b.String(), nil
}

func (s *Service) alert(ctx context.Context, text string) {
	if s.Telegram == nil {
		return
	}
	if err := s.Telegram.Send(ctx, text); err != nil {
		s.Log.Error("telegram", "err", err)
	}
}
