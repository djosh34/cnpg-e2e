// Package versions reads versions/versions.yaml. helm/helmfile.yaml.gotmpl
// reads the same file and gives each release its images from it.
package versions

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// File is the default versions file, from the root of the checkout.
const File = "versions/versions.yaml"

type Manifest struct {
	K3s       K3s                 `yaml:"k3s"`
	SELinux   map[string]Download `yaml:"selinux"`
	NodeTools map[string]Download `yaml:"nodeTools"`
	Charts    map[string]Chart    `yaml:"charts"`
	Images    map[string]Image    `yaml:"images"`
	Lab       Lab                 `yaml:"lab"`

	// Every image of the cluster as repository@digest, each once, with
	// the repository in full, as Repository writes it.
	Pinned []string `yaml:"-"`
}

type K3s struct {
	Version  string   `yaml:"version"`
	Binary   Download `yaml:"binary"`
	Install  Download `yaml:"install"`
	Airgap   Download `yaml:"airgap"`
	RotateCA Download `yaml:"rotate-ca"`
	// The images of the airgap tarball, which k3s imports by tag.
	Images []string `yaml:"images"`
}

type Download struct {
	URL    string `yaml:"url"`
	SHA256 string `yaml:"sha256"`
}

// Image is an image by tag and the digest of its linux/amd64 image. A
// chart is the same without the digest.
type Image struct {
	Registry   string `yaml:"registry"`
	Repository string `yaml:"repository"`
	Tag        string `yaml:"tag"`
	Digest     string `yaml:"digest,omitempty"`
}

type Chart = Image

// Name is the image's registry and repository.
func (i Image) Name() string { return i.Registry + "/" + i.Repository }

// Ref is the image by tag and digest, as a chart runs it.
func (i Image) Ref() string { return i.Name() + ":" + i.Tag + "@" + i.Digest }

// Pin is the image by digest alone, with its repository in full.
func (i Image) Pin() string { return Repository(i.Name()) + "@" + i.Digest }

// Lab is what the e2e lab runs: the images and the tools, besides the
// cluster.
type Lab struct {
	// Where the cache is kept: registry and repository, no tag or digest.
	Cache        Image    `yaml:"cache"`
	Node         Image    `yaml:"node"`
	Controller   Image    `yaml:"controller"`
	AnsibleCore  string   `yaml:"ansible-core"`
	VM           Image    `yaml:"vm"`
	VMDisk       Download `yaml:"vm-disk"`
	DNS          Image    `yaml:"dns"`
	ACME         Image    `yaml:"acme"`
	S3           Image    `yaml:"s3"`
	OTel         Image    `yaml:"otel"`
	Prometheus   Image    `yaml:"prometheus"`
	Alertmanager Image    `yaml:"alertmanager"`
	Grafana      Image    `yaml:"grafana"`
	Ryuk         Image    `yaml:"ryuk"`
	Kubectl      Download `yaml:"kubectl"`
	KubectlCNPG  Download `yaml:"kubectl-cnpg"`
}

// An exact chart version, not a range, which helm would resolve to a newer
// chart.
var exactVersion = regexp.MustCompile(`^v?[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?(\+[0-9A-Za-z.-]+)?$`)

var digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// check fails unless the image has a registry, a repository, a tag and,
// with pinned, a digest, or without it no digest.
func (i Image) check(path string, pinned bool) error {
	switch {
	case i.Registry == "" || i.Repository == "" || i.Tag == "":
		return fmt.Errorf("%s needs registry, repository and tag", path)
	case pinned && !digest.MatchString(i.Digest):
		return fmt.Errorf("%s needs a digest sha256:<64 hex digits>, not %q", path, i.Digest)
	case !pinned && i.Digest != "":
		return fmt.Errorf("%s is a chart and has no digest", path)
	}
	return nil
}

// Parse reads a versions file and checks that each chart has an exact
// version and each image of the cluster a digest.
func Parse(data []byte) (*Manifest, error) {
	var m Manifest
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	var errs []error
	if len(m.Images) == 0 {
		errs = append(errs, errors.New("no images"))
	}
	for name, c := range m.Charts {
		errs = append(errs, c.check("charts."+name, false))
		if !exactVersion.MatchString(c.Tag) {
			errs = append(errs, fmt.Errorf("charts.%s needs an exact version as its tag, not %q", name, c.Tag))
		}
	}
	for name, i := range m.Images {
		errs = append(errs, i.check("images."+name, true))
		m.Pinned = append(m.Pinned, i.Pin())
	}
	slices.Sort(m.Pinned)
	m.Pinned = slices.Compact(m.Pinned)
	return &m, errors.Join(errs...)
}

// Check fails on each lab pin that is missing, by its name. The cache is
// optional.
func (l Lab) Check() error {
	var errs []error
	for name, i := range map[string]Image{
		"node": l.Node, "controller": l.Controller, "vm": l.VM, "dns": l.DNS, "acme": l.ACME, "s3": l.S3,
		"otel": l.OTel, "prometheus": l.Prometheus, "alertmanager": l.Alertmanager, "grafana": l.Grafana, "ryuk": l.Ryuk,
	} {
		errs = append(errs, i.check("lab."+name, true))
	}
	for name, d := range map[string]Download{"vm-disk": l.VMDisk, "kubectl": l.Kubectl, "kubectl-cnpg": l.KubectlCNPG} {
		if d.URL == "" || d.SHA256 == "" {
			errs = append(errs, fmt.Errorf("lab.%s needs url and sha256", name))
		}
	}
	if l.AnsibleCore == "" {
		errs = append(errs, errors.New("no lab.ansible-core"))
	}
	return errors.Join(errs...)
}

// Update is the versions file with each image under images and each chart
// moved to what move gives for it, by tag and digest, with every comment
// and line kept. A chart has no digest. move runs once per image and chart;
// lab is not moved.
func Update(data []byte, move func(Image) (Image, error)) ([]byte, error) {
	if _, err := Parse(data); err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	root := fields(doc.Content[0])
	var edits []edit
	for _, section := range []string{"charts", "images"} {
		n := root[section]
		if n == nil {
			continue
		}
		for i := 1; i < len(n.Content); i += 2 {
			var from Image
			if err := n.Content[i].Decode(&from); err != nil {
				return nil, err
			}
			to, err := move(from)
			if err != nil {
				return nil, err
			}
			f := fields(n.Content[i])
			if to.Tag != from.Tag {
				if f["tag"] == nil {
					return nil, fmt.Errorf("%s.%s has no tag of its own to set", section, n.Content[i-1].Value)
				}
				edits = append(edits, edit{f["tag"], to.Tag})
			}
			if to.Digest != from.Digest {
				if f["digest"] == nil {
					return nil, fmt.Errorf("%s.%s has no digest to set", section, n.Content[i-1].Value)
				}
				edits = append(edits, edit{f["digest"], to.Digest})
			}
		}
	}
	out, err := apply(data, edits)
	if err != nil {
		return nil, err
	}
	if _, err := Parse(out); err != nil {
		return nil, fmt.Errorf("the new versions file: %w", err)
	}
	return out, nil
}

func fields(n *yaml.Node) map[string]*yaml.Node {
	f := map[string]*yaml.Node{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		f[n.Content[i].Value] = n.Content[i+1]
	}
	return f
}

// edit sets the scalar at its node's place in the file to value.
type edit struct {
	at    *yaml.Node
	value string
}

// apply makes the edits in data, each in place of its scalar's text, in its
// quotes.
func apply(data []byte, edits []edit) ([]byte, error) {
	// From the end, so an edit leaves the places of the others as they are.
	slices.SortFunc(edits, func(a, b edit) int {
		if a.at.Line != b.at.Line {
			return b.at.Line - a.at.Line
		}
		return b.at.Column - a.at.Column
	})
	lines := strings.SplitAfter(string(data), "\n")
	for _, e := range edits {
		quote := ""
		switch e.at.Style {
		case 0:
		case yaml.DoubleQuotedStyle:
			quote = `"`
		case yaml.SingleQuotedStyle:
			quote = "'"
		default:
			return nil, fmt.Errorf("line %d: the scalar %q is not plain or quoted", e.at.Line, e.at.Value)
		}
		line, col := e.at.Line-1, e.at.Column-1
		old := quote + e.at.Value + quote
		if line >= len(lines) || col > len(lines[line]) || !strings.HasPrefix(lines[line][col:], old) {
			return nil, fmt.Errorf("line %d: no %s at column %d", e.at.Line, old, e.at.Column)
		}
		lines[line] = lines[line][:col] + quote + e.value + quote + lines[line][col+len(old):]
	}
	return []byte(strings.Join(lines, "")), nil
}

// Repository is the full form of an image name without its tag, with
// docker.io and library/ where the name leaves them out, as containerd
// writes them.
func Repository(name string) string {
	// A tag is after the last colon, unless that colon is in host:port.
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	first, rest, ok := strings.Cut(name, "/")
	if !ok {
		return "docker.io/library/" + name
	}
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		return "docker.io/" + name
	}
	if first == "docker.io" && !strings.Contains(rest, "/") {
		return "docker.io/library/" + rest
	}
	return name
}

func tag(name string) string {
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		return name[i+1:]
	}
	return ""
}

// Reference is the full form of an image reference by tag, such as
// docker.io/rancher/mirrored-pause:3.10.2.
func Reference(ref string) string {
	if t := tag(ref); t != "" {
		return Repository(ref) + ":" + t
	}
	return Repository(ref)
}
