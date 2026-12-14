// Command reasonr-deploy checks and renders a ReasonR platform's
// environments (plan 0042 of reasonr-compiler).
//
//	reasonr-deploy check [-C platform] [-m components.yaml] [env…]
//	reasonr-deploy render [-C platform] [-o dir] env
//	reasonr-deploy needs [-C platform] env
//	reasonr-deploy secrets [-C platform] env
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/tycheg/reasonr-deploy/internal/check"
	"github.com/tycheg/reasonr-deploy/internal/env"
	"github.com/tycheg/reasonr-deploy/internal/needs"
	"github.com/tycheg/reasonr-deploy/internal/render"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	// -C before the command applies to it.
	if len(args) >= 3 && args[0] == "-C" {
		args = append([]string{args[2], "-C", args[1]}, args[3:]...)
	}
	if len(args) == 0 {
		usage(stderr)
		return 2
	}
	switch args[0] {
	case "check":
		return checkCmd(args[1:], stdout, stderr)
	case "render":
		return renderCmd(args[1:], stdout, stderr)
	case "needs":
		return needsCmd(args[1:], stdout, stderr)
	case "secrets":
		return secretsCmd(args[1:], stdout, stderr)
	case "image":
		return imageCmd(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		usage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "reasonr-deploy: unknown command %q\n", args[0])
	usage(stderr)
	return 2
}

func usage(w io.Writer) {
	fmt.Fprint(w, `reasonr-deploy checks and renders a platform's environments.

  check [env…]   each environment (all by default) against the platform:
                 the dependencies the engine uses and only those, their
                 placements, hosts, versions, the variables the engine
                 reads, the artifact
  render env     an Ansible environment's inventory, variables and playbook
                 for the collection reasonr.platform (-o, default
                 .deploy/<env>)
  needs env      the dependencies the platform needs, and why
  secrets env    makes the files of the secrets marked generate that are
                 missing (a local or a scratch environment)

Flags:
  -C dir         the platform's directory (default .)
  -m file        the manifest (default src/engine/components.yaml)
`)
}

func flags(name string, stderr io.Writer) (*flag.FlagSet, *string, *string) {
	fl := flag.NewFlagSet(name, flag.ContinueOnError)
	fl.SetOutput(stderr)
	root := fl.String("C", ".", "the platform's directory")
	manifest := fl.String("m", "", "the manifest")
	return fl, root, manifest
}

func manifestOf(root, m string) string {
	if m == "" {
		return filepath.Join(root, "src", "engine", "components.yaml")
	}
	return m
}

func checkCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, manifest := flags("check", stderr)
	if err := fl.Parse(args); err != nil {
		return 2
	}
	names := fl.Args()
	if len(names) == 0 {
		var err error
		if names, err = env.List(*root); err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
			return 2
		}
	}
	code := 0
	for _, name := range names {
		e, err := env.Load(*root, name)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
			code = 1
			continue
		}
		ps := check.Environment(e, manifestOf(*root, *manifest))
		errors := 0
		for _, p := range ps {
			fmt.Fprintf(stdout, "%s: %s\n", name, p)
			if p.Error {
				errors++
			}
		}
		if errors > 0 {
			code = 1
		} else {
			fmt.Fprintf(stdout, "%s: ok (%s; %d dependencies)\n", name, e.Deploy, len(e.Dependencies))
		}
	}
	return code
}

func renderCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, manifest := flags("render", stderr)
	out := fl.String("o", "", "the output directory")
	repo := fl.String("repo", "", "kubernetes: the git repository Argo CD reads the rendered environment from")
	revision := fl.String("revision", "HEAD", "kubernetes: its revision")
	path := fl.String("path", "", "kubernetes: the rendered directory's path in it (default: -o relative to the platform)")
	if err := fl.Parse(args); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "reasonr-deploy: render takes the environment: reasonr-deploy render staging")
		return 2
	}
	e, err := env.Load(*root, fl.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	for _, p := range check.Environment(e, manifestOf(*root, *manifest)) {
		if p.Error {
			fmt.Fprintf(stderr, "reasonr-deploy: %s: %s\n", e.Name, p)
			return 1
		}
	}
	if *out == "" {
		*out = filepath.Join(*root, ".deploy", e.Name)
	}
	var files []string
	if e.Deploy == env.Kubernetes {
		p := *path
		if p == "" {
			p, _ = filepath.Rel(*root, *out)
		}
		files, err = render.Kubernetes(e, *out, render.GitOps{Repo: *repo, Revision: *revision, Path: p})
	} else {
		files, err = render.Ansible(e, *out)
	}
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 1
	}
	for _, f := range files {
		fmt.Fprintln(stdout, f)
	}
	return 0
}

func needsCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, _ := flags("needs", stderr)
	if err := fl.Parse(args); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "reasonr-deploy: needs takes the environment")
		return 2
	}
	e, err := env.Load(*root, fl.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	s, err := needs.Config(e.ConfigFile())
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	for _, n := range s.Names() {
		fmt.Fprintf(stdout, "%s: %v\n", n, s[n].Why)
	}
	return 0
}

// imageCmd is reasonr-deploy image [-C platform] env: the engine's image of
// a Kubernetes environment — the artifact's image with the model and its
// modules — built by docker.
func imageCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, _ := flags("image", stderr)
	if err := fl.Parse(args); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "reasonr-deploy: image takes the environment")
		return 2
	}
	e, err := env.Load(*root, fl.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	dir := filepath.Join(*root, ".deploy", e.Name+"-image")
	if err := render.AppContext(e, dir); err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: image: %v\n", err)
		return 1
	}
	cmd := exec.Command("docker", "build", "-q", "-t", render.AppImage(e), dir)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: image: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, render.AppImage(e))
	return 0
}

func secretsCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, _ := flags("secrets", stderr)
	kube := fl.Bool("kubernetes", false, "print the environment's Kubernetes Secrets, for kubectl apply -f -")
	if err := fl.Parse(args); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, "reasonr-deploy: secrets takes the environment")
		return 2
	}
	e, err := env.Load(*root, fl.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	made, err := render.Generate(e)
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 1
	}
	if *kube {
		data, err := render.KubernetesSecrets(e)
		if err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
			return 1
		}
		_, _ = stdout.Write(data)
		return 0
	}
	for _, f := range made {
		fmt.Fprintln(stdout, f)
	}
	return 0
}
