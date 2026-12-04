package keeper

import (
	"context"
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
	for _, r := range rs {
		if err := s.watchFork(ctx, r); err != nil {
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
				s.alert(ctx, fmt.Sprintf("🤖 The fork fix bot could not solve %s. Its notes are on the issue; pick it up with fork-keeper's explain_fork.", j.Issue))
			}
		}
	}
}

func (s *Service) watchFork(ctx context.Context, r repo) error {
	sp, _, err := s.spec(ctx, r.Name)
	if err != nil {
		return err
	}
	if sp.Follow == "none" {
		return s.watchUpstreamPROnly(ctx, r, sp)
	}
	if err := s.watchIssues(ctx, r, sp); err != nil {
		return err
	}
	if err := s.watchFixPRs(ctx, r); err != nil {
		return err
	}
	return s.watchPatchLinks(ctx, r, sp)
}

func (s *Service) label(ctx context.Context, name string, number int, label string) error {
	return s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues/%d/labels", s.org(), name, number), map[string][]string{"labels": {label}}, nil)
}

func (s *Service) comment(ctx context.Context, name string, number int, body string) error {
	return s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues/%d/comments", s.org(), name, number), map[string]string{"body": body}, nil)
}

var alertText = map[string]string{
	"conflict":        "⚠️ Fork %s: a patch no longer applies to upstream.\n%s\n%s",
	"build-failed":    "⚠️ Fork %s: patched upstream does not build or pass its tests.\n%s\n%s",
	"upstreamed":      "🎉 Fork %s: upstream already contains one of our patches.\n%s\n%s",
	"upstream-merged": "🎉 Fork %s: upstream merged a pull request for one of our patches.\n%s\n%s",
}

func (s *Service) watchIssues(ctx context.Context, r repo, sp *Spec) error {
	is, err := s.openIssues(ctx, r.Name)
	if err != nil {
		return err
	}
	for _, i := range is {
		if i.PullRequest != nil {
			continue
		}
		kind := i.kind()
		if !i.has("alerted") {
			text, ok := alertText[kind]
			if !ok {
				text = "Fork %s: %s\n%s"
			}
			next := ""
			if s.Bot != nil && kind != "upstream-merged" {
				next = "The fix bot is on it; you get its pull request to review."
			}
			s.alert(ctx, fmt.Sprintf(text, r.Name, i.Title+" "+i.HTMLURL, next))
			if err := s.label(ctx, r.Name, i.Number, "alerted"); err != nil {
				return err
			}
		}
		if s.Bot == nil || i.has("bot") || kind == "" || kind == "upstream-merged" {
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
		_ = s.comment(ctx, r.Name, i.Number, "fork-keeper started the fix bot for this. It opens a pull request from a `fix/` branch, or explains here what it tried.")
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
		if !strings.HasPrefix(p.Head.Ref, "fix/") || hasLabel(p.Labels, "checked") {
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
			s.alert(ctx, fmt.Sprintf("✅ Fork %s: the fix bot's pull request builds and passes. Review and merge:\n%s", r.Name, p.HTMLURL))
		} else {
			s.alert(ctx, fmt.Sprintf("❌ Fork %s: the fix bot's pull request does not build or pass its tests. Over to you:\n%s", r.Name, p.HTMLURL))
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
	s.alert(ctx, fmt.Sprintf("🗄 Fork %s archived: its upstream pull request is %s.\n%s", r.Name, state, sp.UpstreamPR))
	return nil
}
