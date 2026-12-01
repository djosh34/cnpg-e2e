// Command e2e runs one scenario of e2e/features on this machine's Docker,
// from the root of the checkout, with only Go and Docker:
//
//	go run ./e2e -fill <archive> [-baseline <archive>] [-push] <scenario>
//	go run ./e2e list [<scenario>...]
//	go run ./e2e [-fill <archive>] baseline <main's versions file>
//	go run ./e2e report
//
// A scenario installs from the archive of go run ./cmd/fill fetch and runs
// on the versions file in it; it reads nothing from the sources but the
// lab's images and tools. The upgrade first installs the -baseline
// archive, fetched from the versions file that baseline prints: main's
// with k3s.previous of the run's as its k3s, the -fill archive's or else
// versions/versions.yaml. A scenario on a
// running cluster starts from the cache of the merge base with
// origin/main, in lab.cache of the versions file, when git and the cache
// have it. -push saves the cluster after install passed as that cache,
// which needs a docker login with the right to push there.
//
// list prints the scenarios as JSON, all or those named. report prints the
// report.yaml of every scenario in results/. A run writes its files to
// results/<scenario>/.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"
)

const featuresDir = "e2e/features"

func main() {
	var o options
	flag.StringVar(&o.fill, "fill", "", "the archive of go run ./cmd/fill fetch to install")
	flag.StringVar(&o.baseline, "baseline", "", "the archive the upgrade installs first")
	flag.BoolVar(&o.push, "push", false, "save the cluster after install passed as the cache of this commit, and push it")
	flag.Parse()
	err := run(o, flag.Args())
	if err != nil {
		say(os.Stderr, "e2e: %v\n", err)
		os.Exit(1)
	}
}

// options are the flags of a scenario.
type options struct {
	fill, baseline string
	push           bool
}

func run(o options, args []string) error {
	all, err := scenarios()
	if err != nil {
		return err
	}
	switch {
	case len(args) > 0 && args[0] == "list":
		names := args[1:]
		if len(names) == 0 {
			names = all
		}
		for _, name := range names {
			if !slices.Contains(all, name) {
				return fmt.Errorf("no scenario %s", name)
			}
		}
		out, err := json.Marshal(names)
		say(os.Stdout, "%s\n", out)
		return err
	case len(args) == 1 && args[0] == "report":
		return report(all)
	case len(args) == 2 && args[0] == "baseline":
		return printBaseline(args[1], o.fill)
	case len(args) != 1:
		return errors.New("usage: go run ./e2e -fill <archive> [-baseline <archive>] [-push] <scenario> | list [<scenario>...] | baseline <main's versions file> | report")
	case !slices.Contains(all, args[0]):
		return fmt.Errorf("no scenario %s; go run ./e2e list names them", args[0])
	case o.push && args[0] != "install":
		return errors.New("only install pushes")
	case o.fill == "":
		return errors.New("no -fill <archive>; make one with go run ./cmd/fill fetch")
	}
	if o.baseline == "" {
		upgrade, err := installsMain(args[0])
		if err != nil {
			return err
		}
		if upgrade {
			return errors.New("the upgrade needs -baseline <archive>: go run ./e2e baseline <main's versions file> prints its versions file, and go run ./cmd/fill fetch -versions <that file> -o <archive> makes it")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 90*time.Minute)
	defer cancel()
	return runScenario(ctx, args[0], o)
}

var tagLine = regexp.MustCompile(`(?m)^\s*@([a-z0-9-]+)\s*$`)

// scenarios are the tags of the feature files, but always.
func scenarios() ([]string, error) {
	files, err := filepath.Glob(filepath.Join(featuresDir, "*.feature"))
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no %s/*.feature; run from the root of the checkout", featuresDir)
	}
	var names []string
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		for _, m := range tagLine.FindAllStringSubmatch(string(data), -1) {
			if m[1] != "always" {
				names = append(names, m[1])
			}
		}
	}
	slices.Sort(names)
	return names, nil
}

// installsMain is whether the scenario tagged @name installs main's
// versions file, from the -baseline archive: whether its lines, up to the
// next tag, say so.
func installsMain(name string) (bool, error) {
	files, err := filepath.Glob(filepath.Join(featuresDir, "*.feature"))
	if err != nil {
		return false, err
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return false, err
		}
		tags := tagLine.FindAllStringSubmatchIndex(string(data), -1)
		for i, m := range tags {
			if string(data[m[2]:m[3]]) != name {
				continue
			}
			end := len(data)
			if i+1 < len(tags) {
				end = tags[i+1][0]
			}
			return strings.Contains(string(data[m[1]:end]), "main's versions file is installed"), nil
		}
	}
	return false, nil
}

// outcome is a scenario's entry of report.yaml.
type outcome struct {
	Name   string `yaml:"name"`
	Result string `yaml:"result"`
	Error  string `yaml:"error,omitempty"`
	// Whether it started from the cache, or why not.
	Cache string `yaml:"cache,omitempty"`
}

// report prints the outcome of every scenario, from results/*/report.yaml.
func report(all []string) error {
	var outcomes []outcome
	for _, name := range all {
		o := outcome{Name: name, Result: "no report"}
		if data, err := os.ReadFile(filepath.Join("results", name, "report.yaml")); err == nil {
			if err := yaml.Unmarshal(data, &o); err != nil {
				return fmt.Errorf("the report of %s: %w", name, err)
			}
		}
		outcomes = append(outcomes, o)
	}
	out, err := yaml.Marshal(map[string]any{"scenarios": outcomes})
	say(os.Stdout, "%s", out)
	return err
}
