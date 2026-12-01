package fill

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An archive keeps its files in order, with their modes, and Versions and
// Extract read them back.
func TestArchive(t *testing.T) {
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{versionsName: 0o644, "files/helm/helm": 0o755, "images/ab/index.json": 0o644} {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), "fill.tar")
	if err := writeTar(dir, archive, versionsName, Dir, "images"); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	}()
	var names []string
	r := tar.NewReader(f)
	for h, err := r.Next(); err == nil; h, err = r.Next() {
		names = append(names, h.Name+" "+os.FileMode(h.Mode).String())
	}
	if got := strings.Join(names, ", "); got != "versions.yaml -rw-r--r--, files/helm/helm -rwxr-xr-x, images/ab/index.json -rw-r--r--" {
		t.Errorf("the archive holds %s", got)
	}
	data, err := Versions(archive)
	if err != nil || string(data) != versionsName {
		t.Errorf("Versions: %q, %v", data, err)
	}
	var helm bytes.Buffer
	if err := Extract(archive, "files/helm/helm", &helm); err != nil || helm.String() != "files/helm/helm" {
		t.Errorf("Extract: %q, %v", helm.String(), err)
	}
	if err := Extract(archive, "files/none", &helm); err == nil || !strings.Contains(err.Error(), "has no files/none") {
		t.Errorf("Extract of a missing file: %v", err)
	}
}

// unpack writes nothing outside where it unpacks.
func TestUnpackOutside(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "../x", Mode: 0o644, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	err := unpack(tar.NewReader(&buf), "a.tar", func(name string) string { return filepath.Join(dir, name) })
	if err == nil || !strings.Contains(err.Error(), "outside the archive") {
		t.Errorf("unpack of ../x: %v", err)
	}
}
