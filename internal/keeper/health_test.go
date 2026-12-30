package keeper

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func ago(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }

const day = 24 * time.Hour

// quiet is a fork with nothing else to report.
func quiet(issues, releases, runs string) map[string]string {
	return map[string]string{
		"GET /orgs/joict-forks/repos":                                                 `[{"name":"PlexTraktSync","topics":["joict-fork"]}]`,
		"GET /repos/joict-forks/PlexTraktSync/contents/.fork.yaml":                    "upstream: Taxel/PlexTraktSync\nwhy: x\n",
		"GET /repos/joict-forks/PlexTraktSync/issues":                                 issues,
		"GET /repos/joict-forks/PlexTraktSync/pulls":                                  `[]`,
		"GET /repos/joict-forks/PlexTraktSync/releases":                               releases,
		"GET /repos/joict-forks/PlexTraktSync/actions/workflows/fork-keeper.yml/runs": runs,
	}
}

func runs(conclusion string, age time.Duration) string {
	return fmt.Sprintf(`{"workflow_runs":[{"conclusion":%q,"created_at":%q,"html_url":"https://run"}]}`, conclusion, ago(age))
}

func releases(older, newer time.Duration) string {
	return fmt.Sprintf(`[{"tag_name":"0.36.0-joict1","published_at":%q},{"tag_name":"0.35.23-joict1","published_at":%q}]`, ago(newer), ago(older))
}

func pod(t *testing.T, s *Service, name string, phase corev1.PodPhase, c corev1.Container) {
	t.Helper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns-" + name}, Spec: corev1.PodSpec{Containers: []corev1.Container{c}}, Status: corev1.PodStatus{Phase: phase}}
	if _, err := s.Pods.CoreV1().Pods(p.Namespace).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

const newIssue = "POST /repos/joict-forks/PlexTraktSync/issues "

func TestBehindOpensAnIssue(t *testing.T) {
	script := "set -e\n# renovate: datasource=github-releases depName=joict-forks/PlexTraktSync\nTAG=0.35.23-joict1\ncurl x"
	for name, c := range map[string]corev1.Container{
		"image":  {Image: "zot.joict.nl/forks/plextraktsync:0.35.23-joict1"},
		"script": {Image: "alpine:3", Command: []string{"sh", "-c", script}},
		"args":   {Image: "alpine:3", Args: []string{script}},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, alerts, _ := setup(t, quiet(`[]`, releases(20*day, 10*day), runs("success", day)))
			pod(t, s, "a", corev1.PodRunning, c)
			s.Tick(context.Background())
			is := f.wrote(newIssue)
			if len(is) != 1 || !strings.Contains(is[0], `"behind"`) || !strings.Contains(is[0], "ns-a") || !strings.Contains(is[0], "0.36.0-joict1") {
				t.Fatalf("issues %q", is)
			}
			if len(alerts.msgs) != 0 {
				t.Errorf("the issue alerts on the next tick, not now: %q", alerts.msgs)
			}
		})
	}
}

func TestNotBehind(t *testing.T) {
	old := corev1.Container{Image: "zot.joict.nl/forks/plextraktsync:0.35.23-joict1"}
	for name, x := range map[string]struct {
		newer time.Duration
		phase corev1.PodPhase
		c     corev1.Container
	}{
		"release is recent": {2 * day, corev1.PodRunning, old},
		"pod is finished":   {10 * day, corev1.PodSucceeded, old},
		"newest runs":       {10 * day, corev1.PodRunning, corev1.Container{Image: "zot.joict.nl/forks/plextraktsync:0.36.0-joict1"}},
		"another fork":      {10 * day, corev1.PodRunning, corev1.Container{Image: "zot.joict.nl/forks/other:0.35.23-joict1"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, _, _ := setup(t, quiet(`[]`, releases(20*day, x.newer), runs("success", day)))
			pod(t, s, "a", x.phase, x.c)
			s.Tick(context.Background())
			if is := f.wrote(newIssue); len(is) != 0 {
				t.Fatalf("issues %q", is)
			}
		})
	}
}

func TestBehindIssueAlertsWithoutBotAndCloses(t *testing.T) {
	open := `[{"number":8,"title":"What runs","html_url":"https://i/8","labels":[{"name":"fork-keeper"},{"name":"behind"}]}]`
	s, f, alerts, _ := setup(t, quiet(open, releases(20*day, 10*day), runs("success", day)))
	pod(t, s, "a", corev1.PodRunning, corev1.Container{Image: "zot.joict.nl/forks/plextraktsync:0.36.0-joict1"})
	s.Tick(context.Background())
	if len(alerts.msgs) != 1 || !strings.Contains(alerts.msgs[0], "old release") || strings.Contains(alerts.msgs[0], "fix bot") {
		t.Errorf("alerts %q", alerts.msgs)
	}
	if w := f.wrote("POST /app/installations/7/access_tokens"); len(w) != 1 {
		t.Errorf("the bot was started: %q", w)
	}
	if w := f.wrote("PATCH /repos/joict-forks/PlexTraktSync/issues/8"); len(w) != 1 || !strings.Contains(w[0], "closed") {
		t.Errorf("not closed: %q", w)
	}
}

func TestSyncFailed(t *testing.T) {
	reported := `[{"number":3,"title":"t","labels":[{"name":"fork-keeper"},{"name":"build-failed"},{"name":"alerted"},{"name":"bot"}]}]`
	for name, x := range map[string]struct {
		issues, runs string
		want         int
	}{
		"failed without an issue": {`[]`, runs("failure", day), 1},
		"already reported":        {reported, runs("failure", day), 0},
		"stopped running":         {`[]`, runs("success", 5*day), 1},
		"works":                   {`[]`, runs("success", day), 0},
		"never ran":               {`[]`, `{"workflow_runs":[]}`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, _, _ := setup(t, quiet(x.issues, `[]`, x.runs))
			s.Tick(context.Background())
			if is := f.wrote(newIssue); len(is) != x.want || (x.want == 1 && !strings.Contains(is[0], "sync-failed")) {
				t.Fatalf("issues %q, want %d", is, x.want)
			}
		})
	}
}

func TestSyncPicksNewestCompletedRun(t *testing.T) {
	all := fmt.Sprintf(`{"workflow_runs":[
		{"conclusion":"success","created_at":%q,"html_url":"https://old"},
		{"conclusion":"success","created_at":%q,"html_url":"https://new"},
		{"conclusion":"","created_at":%q,"html_url":"https://running"}
	]}`, ago(5*day), ago(day), ago(time.Minute))
	s, f, _, _ := setup(t, quiet(`[]`, `[]`, all))
	s.Tick(context.Background())
	if is := f.wrote(newIssue); len(is) != 0 {
		t.Fatalf("issues %q", is)
	}
	for _, q := range f.asked("/actions/workflows/fork-keeper.yml/runs") {
		if strings.Contains(q, "status=completed") {
			t.Errorf("asked for the filtered runs that can be stale: %q", q)
		}
	}
}

func TestOwnFixBranchIsNotTheBots(t *testing.T) {
	routes := quiet(`[]`, `[]`, runs("success", day))
	routes["GET /repos/joict-forks/PlexTraktSync/pulls"] = `[{"number":10,"head":{"ref":"fix/assist-screen-off","sha":"abc"},"labels":[]}]`
	routes["GET /repos/joict-forks/PlexTraktSync/commits/abc/check-runs"] = `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"success"}]}`
	s, _, alerts, _ := setup(t, routes)
	s.Tick(context.Background())
	if len(alerts.msgs) != 0 {
		t.Fatalf("alerts %q", alerts.msgs)
	}
}
