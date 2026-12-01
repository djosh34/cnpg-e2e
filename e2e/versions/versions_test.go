package versions

import (
	"os"
	"slices"
	"strings"
	"testing"
)

const file = "../../" + File

func TestRepository(t *testing.T) {
	for name, want := range map[string]string{
		"busybox":                      "docker.io/library/busybox",
		"busybox:1.37":                 "docker.io/library/busybox",
		"otel/opentelemetry-collector": "docker.io/otel/opentelemetry-collector",
		"docker.io/busybox":            "docker.io/library/busybox",
		"ghcr.io/cloudnative-pg/cloudnative-pg:1.30.1": "ghcr.io/cloudnative-pg/cloudnative-pg",
		"localhost:5000/app:1":                         "localhost:5000/app",
		"registry.example:5000/app":                    "registry.example:5000/app",
	} {
		if got := Repository(name); got != want {
			t.Errorf("Repository(%q) = %q, want %q", name, got, want)
		}
	}
	if got := Reference("rancher/mirrored-pause:3.10.2"); got != "docker.io/rancher/mirrored-pause:3.10.2" {
		t.Errorf("Reference: %q", got)
	}
}

// Every image is registry, repository, tag and digest, every chart the same
// without a digest, none in the cache's repository, and the lab is
// complete.
func TestVersionsFile(t *testing.T) {
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	if p := m.Images["postgres"].Pin(); !slices.Contains(m.Pinned, p) || !strings.HasPrefix(p, "dhi.io/postgres@sha256:") {
		t.Errorf("Pinned has no %s: %q", p, m.Pinned)
	}
	if err := m.Lab.Check(); err != nil {
		t.Error(err)
	}
	cache := m.Lab.Cache.Name()
	if m.Lab.Cache.Registry == "" || m.Lab.Cache.Repository == "" || m.Lab.Cache.Tag != "" || m.Lab.Cache.Digest != "" {
		t.Errorf("lab.cache is not registry and repository alone: %+v", m.Lab.Cache)
	}
	for name, i := range m.Images {
		if strings.HasPrefix(i.Name(), cache) {
			t.Errorf("images.%s is in the cache's repository: %s", name, i.Name())
		}
	}
	for name, c := range m.Charts {
		if strings.HasPrefix(c.Name(), cache) {
			t.Errorf("charts.%s is in the cache's repository: %s", name, c.Name())
		}
	}
}

func TestParseErrors(t *testing.T) {
	for doc, want := range map[string]string{
		"images:\n  a: {registry: r, repository: a, tag: \"1\"}\n":                                    "images.a needs a digest",
		"images:\n  a: {repository: a, tag: \"1\", digest: sha256:" + strings.Repeat("a", 64) + "}\n": "images.a needs registry, repository and tag",
		"charts:\n  c: {registry: r, repository: c, tag: 1.x}\n":                                      "charts.c needs an exact version",
		"charts:\n  c: {registry: r, repository: c, tag: 1.0.0, digest: sha256:a}\n":                  "charts.c is a chart and has no digest",
		"k3s: {}\n": "no images",
	} {
		if _, err := Parse([]byte(doc)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Parse(%q) = %v, want %q", doc, err, want)
		}
	}
}

// Update moves each image and chart where move says, in place, and leaves
// every other line, lab's included, as it is.
func TestUpdate(t *testing.T) {
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	same, err := Update(data, func(i Image) (Image, error) { return i, nil })
	if err != nil || string(same) != string(data) {
		t.Fatalf("Update with no move changed the file: %v", err)
	}
	m, err := Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	calls := map[Image]int{}
	out, err := Update(data, func(i Image) (Image, error) {
		calls[i]++
		if strings.HasPrefix(i.Name(), m.Lab.Cache.Name()) || i == m.Lab.Ryuk {
			t.Errorf("move of %s", i.Name())
		}
		if i.Digest == "" {
			i.Tag += "-new"
			return i, nil
		}
		i.Tag, i.Digest = "9.9", digest
		return i, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != len(m.Images)+len(m.Charts) {
		t.Errorf("%d moves, not one for each of %d images and %d charts", len(calls), len(m.Images), len(m.Charts))
	}
	moved, err := Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if c := moved.Charts["cert-manager"]; c.Tag != "1.21.3-new" || c.Digest != "" {
		t.Errorf("the cert-manager chart: %+v", c)
	}
	if p := moved.Images["postgres"]; p.Ref() != "dhi.io/postgres:9.9@"+digest {
		t.Errorf("images.postgres: %s", p.Ref())
	}
	if moved.Lab != m.Lab {
		t.Errorf("lab moved: %+v", moved.Lab)
	}
	before, after := strings.Split(string(data), "\n"), strings.Split(string(out), "\n")
	if len(before) != len(after) {
		t.Fatalf("%d lines, then %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] && !strings.Contains(after[i], "9.9") && !strings.Contains(after[i], digest) && !strings.Contains(after[i], "-new") {
			t.Errorf("line %d changed to %q", i+1, after[i])
		}
	}
}
