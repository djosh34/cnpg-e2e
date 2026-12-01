package main

import (
	"context"
	"os"
	"path/filepath"

	"cnpg-e2e/e2e/fill"
	"cnpg-e2e/e2e/versions"
)

// installTools puts kubectl and kubectl-cnpg of the versions file into this
// user's cache, first on PATH.
func installTools(ctx context.Context, lab versions.Lab) error {
	dir, err := cacheFile("tools")
	if err == nil {
		err = os.MkdirAll(dir, 0o755)
	}
	if err != nil {
		return err
	}
	kubectl := filepath.Join(dir, "kubectl")
	err = fill.Download(ctx, lab.Kubectl, kubectl)
	if err == nil {
		err = os.Chmod(kubectl, 0o755)
	}
	if err == nil {
		err = fill.Download(ctx, lab.KubectlCNPG, filepath.Join(dir, "kubectl-cnpg.tar.gz"))
	}
	if err == nil {
		err = fill.Untar(filepath.Join(dir, "kubectl-cnpg.tar.gz"), filepath.Join(dir, "cnpg"))
	}
	if err != nil {
		return err
	}
	return os.Setenv("PATH", dir+string(os.PathListSeparator)+filepath.Join(dir, "cnpg")+string(os.PathListSeparator)+os.Getenv("PATH"))
}
