package keeper

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// behindAfter is how long a newer release may wait before it alerts: long
	// enough for Renovate to raise the bump and the user to merge it.
	behindAfter = 3 * 24 * time.Hour
	// silentAfter is how old the last sync may be. It runs daily, and GitHub
	// starts scheduled runs hours late.
	silentAfter = 3 * 24 * time.Hour
)

// The titles name no version, so one open issue covers a fork until it is settled.
const (
	behindTitle     = "What runs in the cluster is behind this fork's releases"
	syncFailedTitle = "The daily sync is not working"
)

// use is one fork release that a pod runs.
type use struct{ Namespace, Tag string }

// A fork reaches a pod as an image from zot's mirror, or as a release that a
// script in the pod downloads, pinned under a "# renovate:" comment.
var (
	usedImage  = regexp.MustCompile(`/forks/([a-z0-9_.-]+):([\w.-]+-joict\d+)`)
	usedScript = regexp.MustCompile(`depName=[\w.-]+/([\w.-]+)[ \t]*\n\s*\w+=["']?([\w.-]+-joict\d+)`)
)

// running lists the fork releases that pods in the cluster use, by lower-case
// fork name.
func (s *Service) running(ctx context.Context) (map[string][]use, error) {
	out := map[string][]use{}
	seen := map[string]bool{}
	opts := metav1.ListOptions{Limit: 200}
	for {
		pods, err := s.Pods.CoreV1().Pods("").List(ctx, opts)
		if err != nil {
			return nil, err
		}
		for _, p := range pods.Items {
			if p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
				continue
			}
			for _, c := range append(append([]corev1.Container{}, p.Spec.InitContainers...), p.Spec.Containers...) {
				found := usedImage.FindAllStringSubmatch(c.Image, -1)
				for _, script := range append(append([]string{}, c.Command...), c.Args...) {
					found = append(found, usedScript.FindAllStringSubmatch(script, -1)...)
				}
				for _, m := range found {
					fork, u := strings.ToLower(m[1]), use{p.Namespace, m[2]}
					if k := fork + " " + u.Namespace + " " + u.Tag; !seen[k] {
						seen[k] = true
						out[fork] = append(out[fork], u)
					}
				}
			}
		}
		if opts.Continue = pods.Continue; opts.Continue == "" {
			return out, nil
		}
	}
}

type release struct {
	TagName     string    `json:"tag_name"`
	PublishedAt time.Time `json:"published_at"`
	Draft       bool      `json:"draft"`
}

// behind describes each use for which a newer release has been out longer than
// behindAfter.
func behind(uses []use, rels []release, now time.Time) []string {
	sort.Slice(rels, func(i, j int) bool { return rels[i].PublishedAt.Before(rels[j].PublishedAt) })
	var out []string
	for _, u := range uses {
		for i, r := range rels {
			if r.TagName != u.Tag {
				continue
			}
			if i+1 < len(rels) && now.Sub(rels[i+1].PublishedAt) > behindAfter {
				out = append(out, fmt.Sprintf("namespace `%s` runs `%s`, newest is `%s`", u.Namespace, u.Tag, rels[len(rels)-1].TagName))
			}
		}
	}
	sort.Strings(out)
	return out
}

func (s *Service) watchBehind(ctx context.Context, r repo, uses []use, open []issue) error {
	if len(uses) == 0 {
		return nil
	}
	var all, rels []release
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/releases?per_page=100", s.org(), r.Name), nil, &all); err != nil {
		return err
	}
	for _, x := range all {
		if !x.Draft {
			rels = append(rels, x)
		}
	}
	problem := ""
	if late := behind(uses, rels, time.Now()); len(late) > 0 {
		problem = "A newer release has been out for more than three days:\n\n- " + strings.Join(late, "\n- ") +
			"\n\nRenovate should have raised the bump in the automation repository. Look for its open merge request, or for why its lookup fails. This issue closes by itself once the newer release runs."
	}
	return s.settle(ctx, r, open, "behind", behindTitle, problem)
}

// watchSync catches what the workflow cannot report itself: a run that failed
// without opening an issue, and runs that stopped coming.
func (s *Service) watchSync(ctx context.Context, r repo, open []issue) error {
	var runs struct {
		Runs []struct {
			Conclusion string    `json:"conclusion"`
			CreatedAt  time.Time `json:"created_at"`
			HTMLURL    string    `json:"html_url"`
		} `json:"workflow_runs"`
	}
	// Ask for unfiltered runs: with status=completed, GitHub sometimes answers
	// from a stale cache with a run days or weeks old, which raised a false
	// sync-failed alert. Pick the newest completed run ourselves.
	if err := s.GH.Do(ctx, "GET", fmt.Sprintf("/repos/%s/%s/actions/workflows/fork-keeper.yml/runs?branch=%s&per_page=10", s.org(), r.Name, Branch), nil, &runs); err != nil {
		return err
	}
	var last struct {
		Conclusion string
		CreatedAt  time.Time
		HTMLURL    string
	}
	for _, x := range runs.Runs {
		if x.Conclusion == "" {
			continue
		}
		if last.CreatedAt.IsZero() || x.CreatedAt.After(last.CreatedAt) {
			last.Conclusion, last.CreatedAt, last.HTMLURL = x.Conclusion, x.CreatedAt, x.HTMLURL
		}
	}
	if last.CreatedAt.IsZero() {
		return nil // a new fork: its first run has not finished
	}
	problem := ""
	switch {
	case time.Since(last.CreatedAt) > silentAfter:
		problem = fmt.Sprintf("The last sync ran on %s. It should run every day: check that the workflow is enabled.\n\nLast run: %s", last.CreatedAt.Format("2006-01-02"), last.HTMLURL)
	case last.Conclusion != "success" && last.Conclusion != "cancelled" && last.Conclusion != "skipped":
		for _, i := range open {
			if i.has("conflict") || i.has("build-failed") {
				return nil // the workflow reported it
			}
		}
		problem = fmt.Sprintf("The last sync ended as `%s` without saying why in an issue.\n\nRun: %s", last.Conclusion, last.HTMLURL)
	}
	return s.settle(ctx, r, open, "sync-failed", syncFailedTitle, problem)
}

// settle keeps one open issue of a kind while there is a problem, and closes
// it when there is none. The issue alerts like any other.
func (s *Service) settle(ctx context.Context, r repo, open []issue, kind, title, problem string) error {
	for _, i := range open {
		if !i.has(kind) {
			continue
		}
		if problem != "" {
			return nil
		}
		if err := s.comment(ctx, r.Name, i.Number, "Settled."); err != nil {
			return err
		}
		return s.GH.Do(ctx, "PATCH", fmt.Sprintf("/repos/%s/%s/issues/%d", s.org(), r.Name, i.Number), map[string]string{"state": "closed", "state_reason": "completed"}, nil)
	}
	if problem == "" {
		return nil
	}
	return s.GH.Do(ctx, "POST", fmt.Sprintf("/repos/%s/%s/issues", s.org(), r.Name), map[string]any{"title": title, "body": problem, "labels": []string{"fork-keeper", kind}}, nil)
}
