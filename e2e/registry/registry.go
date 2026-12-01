// Package registry reads images and charts from registries with the logins
// of docker login, keeps images in OCI layouts and pushes them, keeping
// their digests.
package registry

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/regclient/regclient"
	"github.com/regclient/regclient/config"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/ref"
)

// Client is a registry client with the logins of docker login, with a
// token per repository on every host. It reaches each host of plainHTTP
// over HTTP. Make a new one for each repository a login reads as well:
// with one client for several, dhi.io answered unauthorized from the
// second repository on.
func Client(plainHTTP ...string) *regclient.RegClient {
	opts := []regclient.Opt{
		regclient.WithConfigHostDefault(config.Host{RepoAuth: true}),
		// Docker Hub is set up before the default applies.
		regclient.WithConfigHost(config.Host{Name: config.DockerRegistry, RepoAuth: true}),
		regclient.WithDockerCreds(), regclient.WithUserAgent("cnpg-e2e"),
	}
	for _, host := range plainHTTP {
		opts = append(opts, regclient.WithConfigHost(config.Host{Name: host, TLS: config.TLSDisabled}))
	}
	return regclient.New(opts...)
}

// layout is the OCI layout under dir that keeps the image of digest.
func layout(dir, digest string) string {
	_, hex, _ := strings.Cut(digest, ":")
	return "ocidir://" + filepath.Join(dir, hex) + "@" + digest
}

// Save copies each image, as repository@digest, into an OCI layout of its
// own under dir. The digests are of linux/amd64 images, not of indexes, so
// only that image is copied.
func Save(ctx context.Context, images []string, dir string) error {
	for _, image := range images {
		_, digest, _ := strings.Cut(image, "@")
		if err := copyImage(ctx, Client(), image, layout(dir, digest)); err != nil {
			return err
		}
	}
	return nil
}

// Push copies each image, as repository@digest, from its layout under dir
// to the registry at host, under the same path without the source's host.
// A node that sends every pull to that registry finds it there by its
// digest.
func Push(ctx context.Context, rc *regclient.RegClient, images []string, dir, host string) error {
	for _, image := range images {
		repo, digest, _ := strings.Cut(image, "@")
		_, path, _ := strings.Cut(repo, "/")
		if err := copyImage(ctx, rc, layout(dir, digest), host+"/"+path+"@"+digest); err != nil {
			return err
		}
	}
	return nil
}

// Export writes the image of digest from its layout under dir as an
// archive that k3s imports from its images directory, under name, the
// reference its pod asks for.
func Export(ctx context.Context, dir, digest, name string, w io.Writer) error {
	from, err := ref.New(layout(dir, digest))
	if err != nil {
		return err
	}
	to, err := ref.New(name)
	if err != nil {
		return err
	}
	if err := Client().ImageExport(ctx, from, w, regclient.ImageWithExportRef(to)); err != nil {
		return fmt.Errorf("exporting %s: %w", name, err)
	}
	return nil
}

// helmChart is the media type of the chart archive in a chart's manifest.
const helmChart = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"

// Chart writes the archive of the chart, as registry/repository:tag, as
// helm pull would.
func Chart(ctx context.Context, chart string, w io.Writer) error {
	r, err := ref.New(chart)
	if err != nil {
		return err
	}
	rc := Client()
	m, err := rc.ManifestGet(ctx, r)
	if err != nil {
		return fmt.Errorf("%s: %w", chart, err)
	}
	image, ok := m.(manifest.Imager)
	if !ok {
		return fmt.Errorf("%s is not an image manifest", chart)
	}
	layers, err := image.GetLayers()
	if err != nil {
		return fmt.Errorf("%s: %w", chart, err)
	}
	for _, l := range layers {
		if l.MediaType != helmChart {
			continue
		}
		b, err := rc.BlobGet(ctx, r, l)
		if err != nil {
			return fmt.Errorf("%s: %w", chart, err)
		}
		_, err = io.Copy(w, b)
		return errors.Join(err, b.Close())
	}
	return fmt.Errorf("%s has no layer %s", chart, helmChart)
}

func copyImage(ctx context.Context, rc *regclient.RegClient, src, dst string) error {
	from, err := ref.New(src)
	if err != nil {
		return err
	}
	to, err := ref.New(dst)
	if err != nil {
		return err
	}
	if err := rc.ImageCopy(ctx, from, to); err != nil {
		return fmt.Errorf("copying %s to %s: %w", src, dst, err)
	}
	return nil
}
