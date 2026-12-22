package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Tick is one pass of the watcher. It keeps no state of its own: what has been
// done is recorded on GitHub as labels (alerted, bot, checked) and as issues,
// and on the bot's Jobs as an annotation, so a restart repeats nothing.
func (s *Service) Tick(ctx context.Context) {
	rs, err := s.repos(ctx)
	if err != nil {
		s.Log.Error("list forks", "err", err)
		return
	}
	var uses map[string][]use
	if s.Pods != nil {
		if uses, err = s.running(ctx); err != nil {
			s.Log.Error("list pods", "err", err)
		}
	}
	for _, r := range rs {
		if err := s.watchFork(ctx, r, uses[strings.ToLower(r.Name)]); err != nil {
			s.Log.Error("watch", "fork", r.Name, "err", err)
		}
	}
	if s.Bot != nil {
		done, err := s.Bot.Finished(ctx)
		if err != nil {
			s.Log.Error("bot jobs", "err", err)
		}
		for _, j := range done {
			if j.Failed {
				s.alert(ctx, Alert{Title: "The fork fix bot could not solve it", Text: "Its notes are on the issue; pick it up with fork-keeper's explain_fork.", Click: j.Issue, Tags: []string{"robot"}})
			}
		}
	}
}

func (s *Service) watchFork(ctx context.Context, r repo, uses []use) error {
	sp, _, err := s.spec(ctx, r.Name)
	if err != nil {
		return err
	}
	if sp.Follow == "none" {
		return s.watchUpstreamPROnly(ctx, r, sp)
	}
	open, err := s.openIssues(ctx, r.Name)
	if err != nil {
		return err
	}
	// One check failing must not hide what the others find.
	return errors.Join(
		s.watchIssues(ctx, r, sp, open),
		s.watchFixPRs(ctx, r),
		s.watchPatchLinks(ctx, r, sp),
		s.watchSync(ctx, r, open),
		s.watchBehind(ctx, r, uses, open),
	)
}

func (s *Service) label(ctx context.Context, name string, number int, label string) error {
	return s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues/%d/labels", s.org(), name, number), map[string][]string{"labels": {label}}, nil)
}

func (s *Service) comment(ctx context.Context, name string, number int, body string) error {
	return s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues/%d/comments", s.org(), name, number), map[string]string{"body": body}, nil)
}

var alertText = map[string]string{
	"conflict":        "a patch no longer applies",
	"build-failed":    "patched upstream does not build or pass its tests",
	"upstreamed":      "upstream already contains one of our patches",
	"upstream-merged": "upstream merged one of our patches",
	"behind":          "the cluster runs an old release",
	"sync-failed":     "the daily sync is not working",
}

// botFixes are the issues the fix bot can solve: those that need the recipe changed.
var botFixes = map[string]bool{"conflict": true, "build-failed": true, "upstreamed": true}

// botBranch starts the bot's branch names (see entrypoint.sh in the automation
// repository). Other fix/ branches are people's own.
const botBranch = "fix/issue-"

func (s *Service) watchIssues(ctx context.Context, r repo, sp *Spec, open []issue) error {
	for _, i := range open {
		if i.PullRequest != nil {
			continue
		}
		kind := i.kind()
		if !i.has("alerted") {
			a := Alert{Title: "Fork " + r.Name, Text: i.Title, Click: i.HTMLURL, Tags: []string{"warning"}}
			if t, ok := alertText[kind]; ok {
				a.Title += ": " + t
			}
			if strings.HasPrefix(kind, "upstream") {
				a.Tags = []string{"tada"}
			}
			if s.Bot != nil && botFixes[kind] {
				a.Text += "\nThe fix bot is on it; you get its pull request to review."
			}
			s.alert(ctx, a)
			if err := s.label(ctx, r.Name, i.Number, "alerted"); err != nil {
				return err
			}
		}
		if s.Bot == nil || i.has("bot") || !botFixes[kind] {
			continue
		}
		if !s.Bot.Exists(ctx, r.Name, i.Number) {
			tok, err := s.GH.RepoToken(ctx, r.Name)
			if err != nil {
				return fmt.Errorf("bot token: %w", err)
			}
			if err := s.Bot.Start(ctx, s.org(), r.Name, sp.Upstream, kind, i.Number, tok); err != nil {
				return fmt.Errorf("start bot: %w", err)
			}
			s.Log.Info("bot started", "fork", r.Name, "issue", i.Number, "kind", kind)
		}
		if err := s.label(ctx, r.Name, i.Number, "bot"); err != nil {
			return err
		}
		_ = s.comment(ctx, r.Name, i.Number, "fork-keeper started the fix bot for this. It opens a pull request from a `fix/issue-` branch, or explains here what it tried.")
	}
	return nil
}

type pull struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	} `json:"head"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// watchFixPRs tells the user once a bot pull request's checks are done: ready
// for review, or failed (then the bot's attempt did not work out).
func (s *Service) watchFixPRs(ctx context.Context, r repo) error {
	var prs []pull
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/pulls?state=open&base=%s&per_page=50", s.org(), r.Name, Branch), nil, &prs); err != nil {
		return err
	}
	for _, p := range prs {
		if !strings.HasPrefix(p.Head.Ref, botBranch) || hasLabel(p.Labels, "checked") {
			continue
		}
		var cr struct {
			Total int `json:"total_count"`
			Runs  []struct {
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
			} `json:"check_runs"`
		}
		if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=100", s.org(), r.Name, p.Head.SHA), nil, &cr); err != nil {
			return err
		}
		if cr.Total == 0 {
			continue
		}
		ok, pending := true, false
		for _, c := range cr.Runs {
			pending = pending || c.Status != "completed"
			if c.Conclusion != "success" && c.Conclusion != "skipped" && c.Conclusion != "neutral" {
				ok = false
			}
		}
		if pending {
			continue
		}
		if ok {
			s.alert(ctx, Alert{Title: "Fork " + r.Name + ": the fix bot's pull request passes", Text: "It builds and passes its tests. Review and merge it.", Click: p.HTMLURL, Tags: []string{"white_check_mark"}})
		} else {
			s.alert(ctx, Alert{Title: "Fork " + r.Name + ": the fix bot's pull request fails", Text: "It does not build or pass its tests. Over to you.", Click: p.HTMLURL, Tags: []string{"x"}})
			_ = s.comment(ctx, r.Name, p.Number, "The checks failed, so this attempt did not work out. fork-keeper does not retry with another model; pick it up by hand.")
		}
		if err := s.label(ctx, r.Name, p.Number, "checked"); err != nil {
			return err
		}
	}
	return nil
}

func hasLabel(ls []struct {
	Name string `json:"name"`
}, name string) bool {
	for _, l := range ls {
		if l.Name == name {
			return true
		}
	}
	return false
}

// watchPatchLinks opens an issue once an upstream pull request for one of our
// patches is merged. The issue then alerts like any other.
func (s *Service) watchPatchLinks(ctx context.Context, r repo, sp *Spec) error {
	var known []issue
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/issues?state=all&labels=upstream-merged&per_page=100", s.org(), r.Name), nil, &known); err != nil {
		return err
	}
	for _, p := range sp.Patches {
		if p.Upstream == "" || !strings.Contains(p.Upstream, "/pull/") || s.linkState(ctx, p.Upstream) != "merged" {
			continue
		}
		title := "Upstream merged the pull request for " + p.File
		seen := false
		for _, k := range known {
			seen = seen || k.Title == title
		}
		if seen {
			continue
		}
		body := fmt.Sprintf("%s is merged upstream. Once upstream releases it, the sync finds the patch already applied and opens an `upstreamed` issue; then remove `%s` from `.joict/patches` and `.fork.yaml`. When no patches are left, retire the fork with retire_fork.", p.Upstream, p.File)
		if err := s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues", s.org(), r.Name), map[string]any{"title": title, "body": body, "labels": []string{"fork-keeper", "upstream-merged"}}, nil); err != nil {
			return err
		}
	}
	return nil
}

// watchUpstreamPROnly archives a fork that only carried an upstream pull
// request, once that pull request is merged or closed.
func (s *Service) watchUpstreamPROnly(ctx context.Context, r repo, sp *Spec) error {
	if sp.UpstreamPR == "" {
		return nil
	}
	state := s.linkState(ctx, sp.UpstreamPR)
	if state != "merged" && state != "closed" {
		return nil
	}
	if err := s.GH.Do(ctx, "PATCH", fmt.Sprintf("/repos/%s/%s", s.org(), r.Name), map[string]any{"archived": true}, nil); err != nil {
		return err
	}
	s.alert(ctx, Alert{Title: "Fork " + r.Name + " archived", Text: "Its upstream pull request is " + state + ".", Click: sp.UpstreamPR, Tags: []string{"file_cabinet"}})
	return nil
}
