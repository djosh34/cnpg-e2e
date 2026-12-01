// Command update writes into the versions file the digest of each image and
// chart of the cluster at its tag, read where the file names it. With
// -latest it first takes the newest tag of each with the same first number
// and suffix, such as 18.8-debian13 for 18.7-debian13: the nightly runs it
// so. It copies nothing, and leaves lab alone.
//
//	go run ./cmd/update [-versions <file>] [-latest]
//
// It needs a docker login to each registry of the file that asks for one.
package main

import (
	"context"
	"flag"
	"log"
	"os"

	"cnpg-e2e/e2e/registry"
	"cnpg-e2e/e2e/versions"
)

func main() {
	file := flag.String("versions", versions.File, "the versions file")
	latest := flag.Bool("latest", false, "move each image and chart to the newest tag of the same kind")
	flag.Parse()
	data, err := os.ReadFile(*file)
	if err == nil {
		data, err = registry.Update(context.Background(), data, *latest)
	}
	if err == nil {
		err = os.WriteFile(*file, data, 0o644)
	}
	if err != nil {
		log.Fatal("update: ", err)
	}
}
