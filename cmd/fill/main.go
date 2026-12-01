// Command fill gets what ansible/install.yml needs from outside the
// airgap, from the root of the checkout, in two steps.
//
//	go run ./cmd/fill fetch [-versions <file>] [-o <archive>]
//	go run ./cmd/fill push [-plain-http] <archive> <registry host:port>
//
// fetch, on a machine with internet and a docker login to each registry of
// the versions file that asks for one, downloads every file of the
// versions file, builds the wrapper charts of helm/ and copies every image
// of the cluster into one archive, fill.tar by default. push, next to the
// nodes, puts the archive's files into
// files/, where Ansible copies them from, and copies its images into the
// registry the nodes read, such as the writable Distribution on their S3
// bucket.
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"

	"cnpg-e2e/e2e/fill"
	"cnpg-e2e/e2e/versions"
)

const usage = "usage: fill fetch [-versions <file>] [-o <archive>] | fill push [-plain-http] <archive> <registry host:port>"

func main() {
	err := run(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err != nil {
		log.Fatal("fill: ", err)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	ctx := context.Background()
	flags := flag.NewFlagSet("fill "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "fetch":
		file := flags.String("versions", versions.File, "the versions file")
		out := flags.String("o", "fill.tar", "the archive to write")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New(usage)
		}
		data, err := os.ReadFile(*file)
		if err != nil {
			return err
		}
		return fill.Fetch(ctx, data, *out)
	case "push":
		plain := flags.Bool("plain-http", false, "reach the registry over HTTP")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 2 {
			return errors.New(usage)
		}
		return fill.Push(ctx, flags.Arg(0), flags.Arg(1), *plain)
	}
	return errors.New(usage)
}
