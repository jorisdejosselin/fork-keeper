package keeper

import (
	"fmt"
	"strings"
	"testing"
)

const sample = `# Why we carry PlexTraktSync
upstream: Taxel/PlexTraktSync
why: Watch username filter without plex.tv lookups.
image: {}
patches:
  - file: 0001-username.patch
    why: plex.tv lookup fails for managed users
# who uses it
consumers:
  - where: home2673923/automation:argocd/plextraktsync.yaml
    what: image
`

func TestParseSpecDefaultsAndChecks(t *testing.T) {
	s, err := ParseSpec([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if s.Follow != "release" || s.Image == nil || len(s.Patches) != 1 || s.Consumers[0].What != "image" {
		t.Fatalf("unexpected spec %+v", s)
	}
	for _, bad := range []string{
		"upstream: nope\nwhy: x\n",
		"upstream: a/b\nwhy: ''\n",
		"upstream: a/b\nwhy: x\nfollow: sometimes\n",
		"upstream: a/b\nwhy: x\nunknown: 1\n",
		"upstream: a/b\nwhy: x\npatches:\n  - file: ../x.patch\n    why: y\n",
		"upstream: a/b\nwhy: x\ntags: '('\n",
	} {
		if _, err := ParseSpec([]byte(bad)); err == nil {
			t.Errorf("expected an error for %q", bad)
		}
	}
}

func TestAddPatchEntryKeepsComments(t *testing.T) {
	out, err := AddPatchEntry([]byte(sample), Patch{File: "0002-progress.patch", Why: "newer wins", Upstream: "https://github.com/Taxel/PlexTraktSync/pull/1"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	for _, want := range []string{"# Why we carry PlexTraktSync", "# who uses it", "0001-username.patch", "file: 0002-progress.patch", "upstream: https://github.com/Taxel/PlexTraktSync/pull/1"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in\n%s", want, s)
		}
	}
	sp, err := ParseSpec(out)
	if err != nil || len(sp.Patches) != 2 {
		t.Fatalf("%v %+v", err, sp)
	}
	// A spec without patches gets the list.
	out, err = AddPatchEntry([]byte("upstream: a/b\nwhy: x\n"), Patch{File: "0001-a.patch", Why: "y"})
	if err != nil || !strings.Contains(string(out), "patches:") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func TestSetPatchUpstream(t *testing.T) {
	out, err := SetPatchUpstream([]byte(sample), "0001-username.patch", "https://github.com/Taxel/PlexTraktSync/pull/2600")
	if err != nil {
		t.Fatal(err)
	}
	sp, _ := ParseSpec(out)
	if sp.Patches[0].Upstream != "https://github.com/Taxel/PlexTraktSync/pull/2600" {
		t.Fatalf("%+v", sp.Patches)
	}
	if _, err := SetPatchUpstream([]byte(sample), "missing.patch", "x"); err == nil {
		t.Fatal("expected an error for an unknown patch")
	}
}

func TestMarshalRoundTrips(t *testing.T) {
	in := &Spec{Upstream: "a/b", Why: "x", Follow: "none", UpstreamPR: "https://github.com/a/b/pull/16"}
	b, err := in.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	out, err := ParseSpec(b)
	if err != nil || out.UpstreamPR != in.UpstreamPR || out.Follow != "none" {
		t.Fatalf("%v %+v\n%s", err, out, b)
	}
}

func TestNewestTag(t *testing.T) {
	tags := []string{"v1.9.0", "v1.10.0", "v1.10.0-rc1", "latest", "v2", "nightly-2026"}
	got, err := NewestTag(tags, "")
	if err != nil || got != "v2" {
		t.Fatalf("got %q %v", got, err)
	}
	got, _ = NewestTag(tags, `^v1\.`)
	if got != "v1.10.0-rc1" && got != "v1.10.0" {
		t.Fatalf("got %q", got)
	}
	got, _ = NewestTag([]string{"0.35.18", "0.35.23", "0.35.9"}, "")
	if got != "0.35.23" {
		t.Fatalf("got %q", got)
	}
}

func TestCronIsStableAndEarly(t *testing.T) {
	a, b := cron("plextraktsync"), cron("plextraktsync")
	if a != b {
		t.Fatal("cron is not stable")
	}
	var m, h int
	if _, err := fmt.Sscanf(a, "%d %d * * *", &m, &h); err != nil || m > 59 || h < 3 || h > 5 {
		t.Fatalf("bad cron %q", a)
	}
}

func TestSlugAndJobName(t *testing.T) {
	if got := slug("Fix: Precise playback progress!"); got != "fix-precise-playback-progress" {
		t.Fatal(got)
	}
	n := JobName("renpho_fitness_scale_ble-with-a-very-long-name-indeed", 123)
	if len(n) > 52 || strings.HasSuffix(n, "-") {
		t.Fatal(n)
	}
}
