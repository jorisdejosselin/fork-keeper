package keeper

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Spec is a fork's .fork.yaml. schema/fork.schema.json describes it.
type Spec struct {
	Upstream   string     `yaml:"upstream" json:"upstream"`
	Why        string     `yaml:"why" json:"why"`
	Follow     string     `yaml:"follow,omitempty" json:"follow"`
	Tags       string     `yaml:"tags,omitempty" json:"tags,omitempty"`
	Branch     string     `yaml:"branch,omitempty" json:"branch,omitempty"`
	Image      *Image     `yaml:"image,omitempty" json:"image,omitempty"`
	Patches    []Patch    `yaml:"patches,omitempty" json:"patches,omitempty"`
	UpstreamPR string     `yaml:"upstream_pr,omitempty" json:"upstream_pr,omitempty"`
	Consumers  []Consumer `yaml:"consumers,omitempty" json:"consumers,omitempty"`
}

type Image struct {
	Dockerfile string            `yaml:"dockerfile,omitempty" json:"dockerfile,omitempty"`
	Context    string            `yaml:"context,omitempty" json:"context,omitempty"`
	Platforms  []string          `yaml:"platforms,omitempty" json:"platforms,omitempty"`
	BuildArgs  map[string]string `yaml:"build_args,omitempty" json:"build_args,omitempty"`
}

type Patch struct {
	File     string `yaml:"file" json:"file"`
	Why      string `yaml:"why" json:"why"`
	Upstream string `yaml:"upstream,omitempty" json:"upstream,omitempty"`
}

type Consumer struct {
	Where string `yaml:"where" json:"where"`
	What  string `yaml:"what,omitempty" json:"what,omitempty"`
}

var ownerRepo = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

// ParseSpec reads and checks a .fork.yaml.
func ParseSpec(b []byte) (*Spec, error) {
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf(".fork.yaml: %w", err)
	}
	if s.Follow == "" {
		s.Follow = "release"
	}
	return &s, s.Check()
}

// Check reports what is wrong with a spec.
func (s *Spec) Check() error {
	var errs []error
	if !ownerRepo.MatchString(s.Upstream) {
		errs = append(errs, errors.New("upstream must be owner/repo"))
	}
	if strings.TrimSpace(s.Why) == "" {
		errs = append(errs, errors.New("why is required"))
	}
	switch s.Follow {
	case "release", "branch", "none":
	default:
		errs = append(errs, fmt.Errorf("follow must be release, branch or none, not %q", s.Follow))
	}
	if s.Tags != "" {
		if _, err := regexp.Compile(s.Tags); err != nil {
			errs = append(errs, fmt.Errorf("tags: %w", err))
		}
	}
	for i, p := range s.Patches {
		if p.File == "" || strings.Contains(p.File, "/") || !strings.HasSuffix(p.File, ".patch") {
			errs = append(errs, fmt.Errorf("patches[%d].file must be a .patch file name", i))
		}
	}
	return errors.Join(errs...)
}

// Marshal renders a new spec. Used when a fork is created.
func (s *Spec) Marshal() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString("# Managed by fork-keeper. Schema: https://github.com/jorisdejosselin/fork-keeper/blob/main/schema/fork.schema.json\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	return buf.Bytes(), enc.Close()
}

// AddPatchEntry appends a patch to the patches list of an existing
// .fork.yaml, keeping its comments and layout.
func AddPatchEntry(doc []byte, p Patch) ([]byte, error) {
	return editSpec(doc, func(root *yaml.Node) error {
		list := mapValue(root, "patches")
		if list == nil {
			root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "patches"}, &yaml.Node{Kind: yaml.SequenceNode})
			list = root.Content[len(root.Content)-1]
		}
		var n yaml.Node
		if err := n.Encode(p); err != nil {
			return err
		}
		list.Kind, list.Style = yaml.SequenceNode, 0
		list.Content = append(list.Content, &n)
		return nil
	})
}

// SetPatchUpstream records the upstream pull request or issue of a patch.
func SetPatchUpstream(doc []byte, file, url string) ([]byte, error) {
	return editSpec(doc, func(root *yaml.Node) error {
		list := mapValue(root, "patches")
		if list == nil {
			return fmt.Errorf("no patches in .fork.yaml")
		}
		for _, item := range list.Content {
			if f := mapValue(item, "file"); f != nil && f.Value == file {
				if u := mapValue(item, "upstream"); u != nil {
					u.Value = url
				} else {
					item.Content = append(item.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: "upstream"}, &yaml.Node{Kind: yaml.ScalarNode, Value: url})
				}
				return nil
			}
		}
		return fmt.Errorf("no patch %s in .fork.yaml", file)
	})
}

func editSpec(doc []byte, edit func(*yaml.Node) error) ([]byte, error) {
	var d yaml.Node
	if err := yaml.Unmarshal(doc, &d); err != nil {
		return nil, err
	}
	if d.Kind != yaml.DocumentNode || len(d.Content) != 1 || d.Content[0].Kind != yaml.MappingNode {
		return nil, errors.New(".fork.yaml is not a mapping")
	}
	if err := edit(d.Content[0]); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&d); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	if _, err := ParseSpec(buf.Bytes()); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

// DefaultTags matches the release tags the sync workflow follows by default.
const DefaultTags = `^v?[0-9]+(\.[0-9]+)*$`

// NewestTag picks the highest version among tags that match pattern, comparing
// numeric parts as numbers (v1.10 > v1.9).
func NewestTag(tags []string, pattern string) (string, error) {
	if pattern == "" {
		pattern = DefaultTags
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	best := ""
	for _, t := range tags {
		if re.MatchString(t) && (best == "" || compareVersions(t, best) > 0) {
			best = t
		}
	}
	return best, nil
}

var digits = regexp.MustCompile(`\d+|\D+`)

func compareVersions(a, b string) int {
	pa, pb := digits.FindAllString(a, -1), digits.FindAllString(b, -1)
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, ea := strconv.Atoi(pa[i])
		nb, eb := strconv.Atoi(pb[i])
		switch {
		case ea == nil && eb == nil && na != nb:
			if na < nb {
				return -1
			}
			return 1
		case (ea != nil || eb != nil) && pa[i] != pb[i]:
			return strings.Compare(pa[i], pb[i])
		}
	}
	return len(pa) - len(pb)
}
