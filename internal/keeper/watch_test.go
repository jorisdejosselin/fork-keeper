package keeper

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

// fakeGitHub answers just enough of the API for the watcher, and records writes.
type fakeGitHub struct {
	t      *testing.T
	key    *rsa.PrivateKey
	mu     sync.Mutex
	writes []string
	gets   []string
	routes map[string]string // "GET /path" -> JSON or raw body
}

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	if strings.HasPrefix(r.URL.Path, "/app/") || strings.HasPrefix(r.URL.Path, "/orgs/joict-forks/installation") {
		f.checkJWT(auth)
	} else if auth != "token inst-token" && auth != "token scoped-token" {
		f.t.Errorf("%s %s with %q", r.Method, r.URL.Path, auth)
	}
	key := r.Method + " " + r.URL.Path
	if r.Method != "GET" {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.writes = append(f.writes, key+" "+string(b))
		f.mu.Unlock()
	} else {
		f.mu.Lock()
		f.gets = append(f.gets, r.URL.RequestURI())
		f.mu.Unlock()
	}
	if body, ok := f.routes[key]; ok {
		fmt.Fprint(w, body)
		return
	}
	if r.Method == "GET" {
		http.NotFound(w, r)
		return
	}
	fmt.Fprint(w, "{}")
}

func (f *fakeGitHub) checkJWT(auth string) {
	parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
	if len(parts) != 3 {
		f.t.Fatalf("not a JWT: %q", auth)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&f.key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		f.t.Fatalf("JWT signature: %v", err)
	}
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c struct {
		Iss string `json:"iss"`
	}
	_ = json.Unmarshal(claims, &c)
	if c.Iss != "12345" {
		f.t.Fatalf("iss = %q", c.Iss)
	}
}

func (f *fakeGitHub) wrote(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, w := range f.writes {
		if strings.HasPrefix(w, prefix) {
			out = append(out, w)
		}
	}
	return out
}

func (f *fakeGitHub) asked(substr string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, g := range f.gets {
		if strings.Contains(g, substr) {
			out = append(out, g)
		}
	}
	return out
}

type sentAlerts struct {
	mu   sync.Mutex
	msgs []string
}

func setup(t *testing.T, routes map[string]string) (*Service, *fakeGitHub, *sentAlerts, *fake.Clientset) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	base := map[string]string{
		"GET /orgs/joict-forks/installation":                          `{"id": 7}`,
		"POST /app/installations/7/access_tokens":                     `{"token": "inst-token", "expires_at": "2099-01-01T00:00:00Z"}`,
		"GET /orgs/joict-forks/repos":                                 `[{"name":"plextraktsync","full_name":"joict-forks/plextraktsync","topics":["joict-fork"]},{"name":"other","topics":[]},{"name":"renpho-escs20m","topics":["joict-fork"]}]`,
		"GET /repos/joict-forks/plextraktsync/contents/.fork.yaml":    "upstream: Taxel/PlexTraktSync\nwhy: x\npatches:\n  - file: 0001-a.patch\n    why: y\n    upstream: https://github.com/Taxel/PlexTraktSync/pull/2600\n",
		"GET /repos/joict-forks/renpho-escs20m/contents/.fork.yaml":   "upstream: ron/renpho-escs20m\nwhy: x\nfollow: none\nupstream_pr: https://github.com/ron/renpho-escs20m/pull/16\n",
		"GET /repos/Taxel/PlexTraktSync/issues/2600":                  `{"state":"closed","pull_request":{"merged_at":"2026-12-01T00:00:00Z"}}`,
		"GET /repos/ron/renpho-escs20m/issues/16":                     `{"state":"open","pull_request":{"merged_at":null}}`,
		"GET /repos/joict-forks/plextraktsync/issues":                 `[{"number":3,"title":"Patches do not apply to upstream 0.36.0","html_url":"https://github.com/joict-forks/plextraktsync/issues/3","labels":[{"name":"fork-keeper"},{"name":"conflict"}]}]`,
		"GET /repos/joict-forks/plextraktsync/pulls":                  `[{"number":4,"html_url":"https://github.com/joict-forks/plextraktsync/pull/4","head":{"ref":"fix/issue-3","sha":"abc"},"labels":[]}]`,
		"GET /repos/joict-forks/plextraktsync/commits/abc/check-runs": `{"total_count":1,"check_runs":[{"status":"completed","conclusion":"failure"}]}`,
	}
	for k, v := range routes {
		base[k] = v
	}
	f := &fakeGitHub{t: t, key: key, routes: base}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)

	alerts := &sentAlerts{}
	nt := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ Topic, Title, Message, Click string }
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil || m.Topic != "forks" || r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("ntfy request: %+v %v", m, err)
		}
		alerts.mu.Lock()
		alerts.msgs = append(alerts.msgs, m.Title+"\n"+m.Message+"\n"+m.Click)
		alerts.mu.Unlock()
	}))
	t.Cleanup(nt.Close)

	kube := fake.NewClientset()
	s := &Service{
		GH:   &GitHub{AppID: "12345", Key: key, Org: "joict-forks", API: srv.URL, HTTP: srv.Client()},
		Ntfy: &Ntfy{URL: nt.URL, Topic: "forks", Token: "t", HTTP: nt.Client()},
		Pods: kube,
		Bot:  &Bot{Kube: kube, Namespace: "fork-keeper-bots", Image: "bot:1", AgentConfig: "cfg", LLMSecret: "llm", LLMBase: "http://llm"},
		Log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	return s, f, alerts, kube
}

func TestTickAlertsStartsBotAndReportsChecks(t *testing.T) {
	// The bot's token is scoped: the second token request answers differently.
	s, f, alerts, kube := setup(t, nil)
	s.Tick(context.Background())

	if len(alerts.msgs) != 2 {
		t.Fatalf("alerts: %q", alerts.msgs)
	}
	if !strings.Contains(alerts.msgs[0], "no longer applies") || !strings.Contains(alerts.msgs[0], "issues/3") {
		t.Errorf("conflict alert: %q", alerts.msgs[0])
	}
	if !strings.Contains(alerts.msgs[1], "does not build") || !strings.Contains(alerts.msgs[1], "pull/4") {
		t.Errorf("check alert: %q", alerts.msgs[1])
	}
	labels := f.wrote("POST /repos/joict-forks/plextraktsync/issues/3/labels")
	if len(labels) != 2 || !strings.Contains(labels[0], "alerted") || !strings.Contains(labels[1], `"bot"`) {
		t.Errorf("issue labels: %q", labels)
	}
	if l := f.wrote("POST /repos/joict-forks/plextraktsync/issues/4/labels"); len(l) != 1 || !strings.Contains(l[0], "checked") {
		t.Errorf("PR labels: %q", l)
	}

	job, err := kube.BatchV1().Jobs("fork-keeper-bots").Get(context.Background(), JobName("plextraktsync", 3), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	if pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken {
		t.Error("bot pod must not get a ServiceAccount token")
	}
	env := map[string]string{}
	for _, e := range pod.Containers[0].Env {
		env[e.Name] = e.Value
	}
	if env["REPO"] != "joict-forks/plextraktsync" || env["KIND"] != "conflict" || env["ISSUE"] != "3" || env["UPSTREAM"] != "Taxel/PlexTraktSync" {
		t.Errorf("env %v", env)
	}
	sec, err := kube.CoreV1().Secrets("fork-keeper-bots").Get(context.Background(), job.Name, metav1.GetOptions{})
	if err != nil || len(sec.OwnerReferences) != 1 || sec.OwnerReferences[0].Name != job.Name {
		t.Errorf("token secret: %v %+v", err, sec)
	}
	tokens := f.wrote("POST /app/installations/7/access_tokens")
	if len(tokens) != 2 || !strings.Contains(tokens[1], `"repositories":["plextraktsync"]`) || strings.Contains(tokens[1], "administration") {
		t.Errorf("token requests: %q", tokens)
	}

	// The merged upstream PR becomes an issue, which the next tick alerts.
	if is := f.wrote("POST /repos/joict-forks/plextraktsync/issues "); len(is) != 1 || !strings.Contains(is[0], "upstream-merged") {
		t.Errorf("upstream-merged issue: %q", is)
	}
	// The PR-only fork's PR is still open: nothing is archived.
	if a := f.wrote("PATCH /repos/joict-forks/renpho-escs20m"); len(a) != 0 {
		t.Errorf("archived too early: %q", a)
	}
}

func TestTickDoesNotRepeat(t *testing.T) {
	s, f, alerts, _ := setup(t, map[string]string{
		"GET /repos/joict-forks/plextraktsync/issues": `[{"number":3,"title":"t","labels":[{"name":"fork-keeper"},{"name":"conflict"},{"name":"alerted"},{"name":"bot"}]},{"number":9,"title":"Upstream merged the pull request for 0001-a.patch","labels":[{"name":"upstream-merged"}]}]`,
		"GET /repos/joict-forks/plextraktsync/pulls":  `[{"number":4,"head":{"ref":"fix/issue-3","sha":"abc"},"labels":[{"name":"checked"}]}]`,
	})
	s.Tick(context.Background())
	if len(alerts.msgs) != 1 || !strings.Contains(alerts.msgs[0], "upstream merged") {
		t.Fatalf("expected only the upstream-merged alert: %q", alerts.msgs)
	}
	if w := f.wrote("POST /repos/joict-forks/plextraktsync/issues "); len(w) != 0 {
		t.Errorf("opened a duplicate issue: %q", w)
	}
	if w := f.wrote("POST /app/installations/7/access_tokens"); len(w) != 1 {
		t.Errorf("bot started again: %q", w)
	}
}

func TestPROnlyForkIsArchivedWhenMerged(t *testing.T) {
	s, f, alerts, _ := setup(t, map[string]string{
		"GET /repos/ron/renpho-escs20m/issues/16": `{"state":"closed","pull_request":{"merged_at":"2026-12-01T00:00:00Z"}}`,
		"GET /orgs/joict-forks/repos":             `[{"name":"renpho-escs20m","topics":["joict-fork"]}]`,
	})
	s.Tick(context.Background())
	if a := f.wrote("PATCH /repos/joict-forks/renpho-escs20m"); len(a) != 1 || !strings.Contains(a[0], `"archived":true`) {
		t.Fatalf("not archived: %q", a)
	}
	if len(alerts.msgs) != 1 || !strings.Contains(alerts.msgs[0], "merged") {
		t.Fatalf("alerts %q", alerts.msgs)
	}
}
