package registry

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"cnpg-e2e/e2e/versions"
	"github.com/regclient/regclient"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/platform"
	"github.com/regclient/regclient/types/ref"
)

// Update is the versions file data with the digest of each image and chart
// at its tag, where the file names it. With latest it first moves each tag
// to the newest of the same kind (see newestTag). It copies nothing.
func Update(ctx context.Context, data []byte, latest bool) ([]byte, error) {
	return versions.Update(data, func(from versions.Image) (versions.Image, error) {
		rc := Client()
		to := from
		if latest {
			tags, err := tagList(ctx, rc, from.Name())
			if err != nil {
				return from, err
			}
			if to.Tag, err = newestTag(tags, from.Tag); err != nil {
				return from, fmt.Errorf("%s: %w", from.Name(), err)
			}
		}
		digest, err := amd64Digest(ctx, rc, to.Name()+":"+to.Tag)
		if err != nil {
			return from, err
		}
		if from.Digest != "" {
			// An image; a chart is pinned by its version alone.
			to.Digest = digest
		}
		log.Printf("update: %s:%s@%s", to.Name(), to.Tag, digest)
		return to, nil
	})
}

// tagList is every tag of the repository src.
func tagList(ctx context.Context, rc *regclient.RegClient, src string) ([]string, error) {
	r, err := ref.New(src)
	if err != nil {
		return nil, err
	}
	tl, err := rc.TagList(ctx, r)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", src, err)
	}
	return tl.GetTags()
}

// versionTag is a tag that starts with a version: an optional v, numbers
// with dots, then the rest, such as -debian13.
var versionTag = regexp.MustCompile(`^(v?)([0-9]+(?:\.[0-9]+)*)(.*)$`)

// newestTag is the newest of tags of the same kind as current: the same
// first number, as many numbers and the same text around them. For
// 18.7-debian13 it may be 18.8-debian13, never 19.1-debian13, 18.8 or
// 18.8-alpine3.24. A new first number can need more than a new image, such
// as a PostgreSQL major upgrade, so it stays a change by hand. It is
// current when no tag is newer.
func newestTag(tags []string, current string) (string, error) {
	want := versionTag.FindStringSubmatch(current)
	if want == nil {
		return "", fmt.Errorf("the tag %s does not start with a version", current)
	}
	wantNums, err := numbers(want[2])
	if err != nil {
		return "", err
	}
	best, bestNums := current, wantNums
	for _, t := range tags {
		got := versionTag.FindStringSubmatch(t)
		if got == nil || got[1] != want[1] || got[3] != want[3] {
			continue
		}
		nums, err := numbers(got[2])
		if err != nil || len(nums) != len(wantNums) || nums[0] != wantNums[0] {
			continue
		}
		if slices.Compare(nums, bestNums) > 0 {
			best, bestNums = t, nums
		}
	}
	return best, nil
}

// numbers are the numbers of a version such as 1.21.3.
func numbers(version string) ([]int, error) {
	var nums []int
	for _, f := range strings.Split(version, ".") {
		n, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		nums = append(nums, n)
	}
	return nums, nil
}

// amd64Digest is the digest of the linux/amd64 image of the image or chart
// src, by tag, which the nodes run, or of the chart itself.
func amd64Digest(ctx context.Context, rc *regclient.RegClient, src string) (string, error) {
	r, err := ref.New(src)
	if err != nil {
		return "", err
	}
	m, err := rc.ManifestGet(ctx, r)
	if err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	if !m.IsList() {
		return m.GetDescriptor().Digest.String(), nil
	}
	amd64, err := manifest.GetPlatformDesc(m, &platform.Platform{OS: "linux", Architecture: "amd64"})
	if err != nil {
		return "", fmt.Errorf("%s: %w", src, err)
	}
	return amd64.Digest.String(), nil
}
