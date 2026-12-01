// Package fill gets what an install needs from outside the airgap, for
// production (cmd/fill) and the e2e alike. Fetch, with internet, writes it
// all into one archive; Push, next to the nodes, puts the archive's files/
// where Ansible copies them from and its images into the registry the
// nodes read. Ansible then only copies.
//
// The archive is a plain tar:
//
//	versions.yaml  the versions file it was fetched from, first
//	files/         every download, helm.tar and registry.tar
//	images/<hex>/  an OCI layout of each image of the cluster, by digest
package fill

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cnpg-e2e/e2e/registry"
	"cnpg-e2e/e2e/versions"
)

// Dir is where Push puts the files, from the root of the checkout.
const Dir = "files"

// versionsName is the versions file in the archive.
const versionsName = "versions.yaml"

// Fetch writes the archive of the versions file data: it downloads every
// file, builds the wrapper charts and copies every image of the cluster.
// It is the only step that reads from the sources.
func Fetch(ctx context.Context, data []byte, archive string) (err error) {
	m, err := versions.Parse(data)
	if err != nil {
		return err
	}
	reg, ok := m.Images["registry"]
	if !ok {
		return errors.New("no images.registry in the versions file")
	}
	tmp, err := os.MkdirTemp("", "fill-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	files := filepath.Join(tmp, Dir)
	if err := os.MkdirAll(files, 0o755); err != nil {
		return err
	}
	for _, f := range []struct {
		name, key string
		d         versions.Download
	}{
		{"k3s", "k3s.binary", m.K3s.Binary},
		{"k3s-install.sh", "k3s.install", m.K3s.Install},
		{"k3s-airgap-images-amd64.tar.zst", "k3s.airgap", m.K3s.Airgap},
		{"k3s-rotate-ca.sh", "k3s.rotate-ca", m.K3s.RotateCA},
		{"container-selinux.rpm", "selinux.container-selinux", m.SELinux["container-selinux"]},
		{"k3s-selinux.rpm", "selinux.k3s-selinux", m.SELinux["k3s-selinux"]},
		{"helm.tar.gz", "nodeTools.helm", m.NodeTools["helm"]},
		{"helm-diff.tgz", "nodeTools.helm-diff", m.NodeTools["helm-diff"]},
		{"helmfile.tar.gz", "nodeTools.helmfile", m.NodeTools["helmfile"]},
	} {
		if f.d.URL == "" || f.d.SHA256 == "" {
			return fmt.Errorf("no %s with url and sha256 in the versions file", f.key)
		}
		if err := Download(ctx, f.d, filepath.Join(files, f.name)); err != nil {
			return err
		}
	}
	for gz, dir := range map[string]string{"helm.tar.gz": "helm", "helm-diff.tgz": "helm-diff", "helmfile.tar.gz": "helmfile"} {
		if err := Untar(filepath.Join(files, gz), filepath.Join(files, dir)); err != nil {
			return err
		}
	}
	if err := pack(ctx, m, data, filepath.Join(files, "helm.tar")); err != nil {
		return err
	}
	images := filepath.Join(tmp, "images")
	if err := registry.Save(ctx, m.Pinned, images); err != nil {
		return err
	}
	var export bytes.Buffer
	if err := registry.Export(ctx, images, reg.Digest, reg.Ref(), &export); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(files, "registry.tar"), export.Bytes(), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(tmp, versionsName), data, 0o644); err != nil {
		return err
	}
	return writeTar(tmp, archive, versionsName, Dir, "images")
}

// Push copies the archive's images into the registry at host, then puts
// its files/ into Dir, anew. It unpacks the whole archive next to Dir
// first, and leaves Dir as it was when the archive misses any file. The
// archive must not be in Dir.
func Push(ctx context.Context, archive, host string, plainHTTP bool) (err error) {
	dir, err := filepath.Abs(Dir)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(archive)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(dir, abs); err != nil || filepath.IsLocal(rel) {
		return errors.Join(err, fmt.Errorf("%s is in %s, which push replaces", archive, Dir))
	}
	data, err := Versions(archive)
	if err != nil {
		return err
	}
	m, err := versions.Parse(data)
	if err != nil {
		return fmt.Errorf("the versions file of %s: %w", archive, err)
	}
	staging, err := os.MkdirTemp(filepath.Dir(dir), ".fill-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(staging)) }()
	if err := readTar(archive, staging); err != nil {
		return err
	}
	// A tar cut between two files reads without an error. The layouts of
	// the images come last in the archive, each with oci-layout as its last
	// file, so the archive is whole when every one of them is.
	images := filepath.Join(staging, "images")
	for _, image := range m.Pinned {
		_, digest, _ := strings.Cut(image, "@")
		_, hex, _ := strings.Cut(digest, ":")
		if _, err := os.Stat(filepath.Join(images, hex, "oci-layout")); err != nil {
			return fmt.Errorf("%s is not complete: %w", archive, err)
		}
	}
	var plain []string
	if plainHTTP {
		plain = append(plain, host)
	}
	if err := registry.Push(ctx, registry.Client(plain...), m.Pinned, images, host); err != nil {
		return err
	}
	if err := os.RemoveAll(Dir); err != nil {
		return err
	}
	return os.Rename(filepath.Join(staging, Dir), Dir)
}

// Versions is the versions file in the archive.
func Versions(archive string) ([]byte, error) {
	var buf bytes.Buffer
	err := Extract(archive, versionsName, &buf)
	return buf.Bytes(), err
}

// Extract writes the file name of the archive to w.
func Extract(archive, name string, w io.Writer) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	r := tar.NewReader(f)
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			err = fmt.Errorf("%s has no %s", archive, name)
		} else if err == nil && h.Name != name {
			continue
		} else if err == nil {
			_, err = io.Copy(w, r)
		}
		return errors.Join(err, f.Close())
	}
}

// Download fetches d into file and checks its sha256, unless file has it
// already. A GET that gets no answer or a server error is tried up to five
// times in ten minutes: hosts such as raw.githubusercontent.com answer 503
// now and then.
func Download(ctx context.Context, d versions.Download, file string) error {
	if data, err := os.ReadFile(file); err == nil && sum(data) == d.SHA256 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	data, status, err := get(ctx, d.URL)
	for try := 1; err != nil && status/100 != 4 && try < 5; try++ {
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(time.Duration(try) * 5 * time.Second):
		}
		data, status, err = get(ctx, d.URL)
	}
	if err != nil {
		return err
	}
	if got := sum(data); got != d.SHA256 {
		return fmt.Errorf("%s has the sha256 %s, not %s", d.URL, got, d.SHA256)
	}
	return os.WriteFile(file, data, 0o644)
}

// get returns the body of url, or the status of an answer other than 200.
func get(ctx context.Context, url string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, errors.Join(fmt.Errorf("GET %s: %s", url, resp.Status), resp.Body.Close())
	}
	data, err := io.ReadAll(resp.Body)
	return data, 0, errors.Join(err, resp.Body.Close())
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

// Untar unpacks a tar.gz archive into dir, anew.
func Untar(archive, dir string) error {
	data, err := os.ReadFile(archive)
	if err != nil {
		return err
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s: %w", archive, err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return unpack(tar.NewReader(z), archive, dir)
}

// readTar unpacks a plain tar archive into dir.
func readTar(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	return errors.Join(unpack(tar.NewReader(f), archive, dir), f.Close())
}

// unpack writes each file of the archive under dir, and none outside it.
func unpack(r *tar.Reader, archive, dir string) error {
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("%s: %w", archive, err)
		}
		if !filepath.IsLocal(h.Name) {
			return fmt.Errorf("%s: %s is outside the archive", archive, h.Name)
		}
		file := filepath.Join(dir, h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(file, 0o755)
		case tar.TypeReg:
			err = writeFile(file, r, fs.FileMode(h.Mode)&0o755|0o644)
		}
		if err != nil {
			return err
		}
	}
}

func writeFile(file string, r io.Reader, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}

// writeTar writes the files and directories names of dir, in that order,
// into a plain tar archive, the same bytes for the same content.
func writeTar(dir, archive string, names ...string) error {
	f, err := os.Create(archive)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(f)
	for _, name := range names {
		err = filepath.WalkDir(filepath.Join(dir, name), func(file string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(dir, file)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			src, err := os.Open(file)
			if err != nil {
				return err
			}
			err = tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: int64(info.Mode().Perm()), Size: info.Size(), ModTime: time.Unix(0, 0)})
			if err == nil {
				_, err = io.Copy(tw, src)
			}
			return errors.Join(err, src.Close())
		})
		if err != nil {
			break
		}
	}
	return errors.Join(err, tw.Close(), f.Close())
}

// pack writes helm/ of the checkout and the versions file data into one tar
// archive, laid out as in the checkout, the same bytes for the same
// content. Each wrapper chart, helm/charts/cnpg-<key>, gets its upstream
// chart charts.<key> as its dependency in Chart.yaml and in charts/.
// Chart.lock holds the time of a build, which the install needs not.
func pack(ctx context.Context, m *versions.Manifest, data []byte, file string) error {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(name string, content []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content)), ModTime: time.Unix(0, 0)}); err != nil {
			return err
		}
		_, err := tw.Write(content)
		return err
	}
	keys := make([]string, 0, len(m.Charts))
	for key := range m.Charts {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	wrappers := map[string]bool{}
	for _, key := range keys {
		c := m.Charts[key]
		dir := "helm/charts/cnpg-" + key
		chart, err := os.ReadFile(dir + "/Chart.yaml")
		if err != nil {
			return fmt.Errorf("charts.%s: %w", key, err)
		}
		name, repo := path.Base(c.Repository), "oci://"+c.Registry
		if d := path.Dir(c.Repository); d != "." {
			repo += "/" + d
		}
		chart = fmt.Appendf(chart, "dependencies:\n  - name: %s\n    version: %q\n    repository: %s\n", name, c.Tag, repo)
		var upstream bytes.Buffer
		if err := registry.Chart(ctx, c.Name()+":"+c.Tag, &upstream); err != nil {
			return err
		}
		if err := errors.Join(add(dir+"/Chart.yaml", chart), add(dir+"/charts/"+name+"-"+c.Tag+".tgz", upstream.Bytes())); err != nil {
			return err
		}
		wrappers[dir+"/Chart.yaml"] = true
	}
	err := filepath.WalkDir("helm", func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		name := filepath.ToSlash(file)
		// helm/charts/<chart>/charts/ and Chart.lock, as an earlier build
		// with helm wrote them, and the Chart.yaml files written above.
		parts := strings.Split(name, "/")
		built := len(parts) > 4 && parts[1] == "charts" && parts[3] == "charts"
		if built || path.Base(name) == "Chart.lock" || wrappers[name] {
			return nil
		}
		content, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		return add(name, content)
	})
	if err := errors.Join(err, add(versions.File, data), tw.Close()); err != nil {
		return err
	}
	return os.WriteFile(file, buf.Bytes(), 0o644)
}
