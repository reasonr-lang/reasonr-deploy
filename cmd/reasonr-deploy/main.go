// Command reasonr-deploy checks and renders a ReasonR platform's
// environments (plan 0042 of reasonr-compiler).
//
//	reasonr-deploy check [-C platform] [-m components.yaml] [env…]
//	reasonr-deploy render [-C platform] [-o dir] [--repo URL --path P] [--image ref] [--preview name] env
//	reasonr-deploy image [-C platform] [--tag T] [--registry R] [--push] env
//	reasonr-deploy restore [-C platform] [--to time] [--into name] env
//	reasonr-deploy drill [-C platform] [--to time] env
//	reasonr-deploy needs [-C platform] env
//	reasonr-deploy secrets [-C platform] [--kubernetes [--preview name]] env
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/reasonr-lang/reasonr-deploy/ci"
	"github.com/reasonr-lang/reasonr-deploy/internal/check"
	"github.com/reasonr-lang/reasonr-deploy/internal/env"
	"github.com/reasonr-lang/reasonr-deploy/internal/needs"
	"github.com/reasonr-lang/reasonr-deploy/internal/probe"
	"github.com/reasonr-lang/reasonr-deploy/internal/render"
	"github.com/reasonr-lang/reasonr-deploy/internal/restore"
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
	case "restore":
		return restoreCmd("restore", args[1:], stdout, stderr)
	case "drill":
		return restoreCmd("drill", args[1:], stdout, stderr)
	case "probe":
		return probeCmd(args[1:], stdout, stderr)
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
                 for the collection reasonr.platform, or a Kubernetes
                 environment's GitOps tree for Argo CD (-o, default
                 .deploy/<env>; --repo, --path, --image, --preview)
  image env      a Kubernetes environment's engine image: the artifact's
                 with the model and its modules (--tag, --registry,
                 --push)
  probe          an update's downtime (compiler plan 0046): the load of
                 deploy/probe.yaml on the environment's API until
                 --duration or a signal, repeated as the apps repeat;
                 exit 1 when an action failed or p99 passed --p99 (2s);
                 --url and --sso reach the API and the token elsewhere
  restore env    the environment's backups restored into <env>-<into> beside
                 it, every store to one point (--to, the latest by default),
                 the forget journal replayed before any traffic
  drill env      the restore checked, its time to recover measured, then
                 deleted: the monthly drill
  needs env      the dependencies the platform needs, and why
  secrets env    makes the files of the secrets marked generate that are
                 missing (a local or a scratch environment); --kubernetes
                 prints them as Kubernetes Secrets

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
	image := fl.String("image", "", "kubernetes: the engine's image (reasonr-deploy image prints it) in place of the artifact's")
	preview := fl.String("preview", "", "kubernetes: a pull request's preview environment <env>-<preview>, in its own namespace")
	restoreFrom := fl.String("restore-from", "", "kubernetes: made from this environment's backups (with --preview: beside it)")
	restoreTo := fl.String("restore-to", "", "kubernetes: --restore-from to this time (RFC 3339); the latest by default")
	hold := fl.Bool("hold", false, "kubernetes: the engine at no replicas (a restore before its forget journal is replayed)")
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
		if *preview != "" {
			*out += "-" + *preview
		}
	}
	var files []string
	if e.Deploy == env.Kubernetes {
		p := *path
		if p == "" {
			p, _ = filepath.Rel(*root, *out)
		}
		g := render.GitOps{Repo: *repo, Revision: *revision, Path: p, Image: *image, Preview: *preview, Hold: *hold}
		if hostsParts(e) {
			// The hosts' addresses, beside the playbook (Argo CD leaves
			// EndpointSlices out): kubectl apply -f after it.
			g.Endpoints, _ = filepath.Abs(filepath.Join(*root, ".deploy", e.Name+"-hosts", "endpoints.yaml"))
		}
		if *restoreFrom != "" {
			from, err := env.Load(*root, *restoreFrom)
			if err != nil {
				fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
				return 2
			}
			p, err := restore.Make(from, *restoreTo, time.Now().UTC())
			if err != nil {
				fmt.Fprintf(stderr, "reasonr-deploy: restore: %v\n", err)
				return 1
			}
			g.Restore = &render.Restore{From: from.Name, To: *restoreTo, Since: p.Since.Format(time.RFC3339), JournalEnv: p.JournalEnv, Tenants: p.Tenants}
		}
		files, err = render.Kubernetes(e, *out, g)
		// Its parts on hosts (C2): the collection's playbook beside, out of
		// the GitOps repository.
		if err == nil && hostsParts(e) {
			var more []string
			more, err = render.Ansible(e, filepath.Join(*root, ".deploy", e.Name+"-hosts"))
			files = append(files, more...)
		}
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

// hostsParts reports whether a Kubernetes environment places parts on
// hosts.
func hostsParts(e *env.Environment) bool {
	for _, d := range e.Dependencies {
		if d.Placement == env.Systemd || d.Placement == env.Compose {
			return true
		}
	}
	return false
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

// imageCmd is reasonr-deploy image [-C platform] [--tag T] [--push] env:
// the engine's image of a Kubernetes environment — the artifact's image
// with the model and its modules — built by docker. --tag makes the tag
// <artifact's tag>-T, so a rollout sees a new image; --registry names it
// in a registry; --push pushes it and prints it by digest.
func imageCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, _ := flags("image", stderr)
	tag := fl.String("tag", "", "the build's suffix of the image's tag, e.g. the model's commit")
	push := fl.Bool("push", false, "push the image and print it by digest")
	registry := fl.String("registry", "", "the registry the image is named in: <registry>/<name>-app:<tag>")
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
	image := render.AppImage(e)
	if *registry != "" {
		name := image[strings.LastIndex(image, "/")+1:]
		image = strings.TrimSuffix(*registry, "/") + "/" + name
	}
	if *tag != "" {
		image += "-" + *tag
	}
	docker := func(out io.Writer, args ...string) error {
		cmd := exec.Command("docker", args...)
		cmd.Stdout, cmd.Stderr = out, stderr
		return cmd.Run()
	}
	if err := docker(io.Discard, "build", "-q", "-t", image, dir); err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: image: %v\n", err)
		return 1
	}
	if *push {
		var digest strings.Builder
		if err := docker(stderr, "push", "-q", image); err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: image: %v\n", err)
			return 1
		}
		if err := docker(&digest, "image", "inspect", "--format", "{{index .RepoDigests 0}}", image); err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: image: %v\n", err)
			return 1
		}
		image = strings.TrimSpace(digest.String())
	}
	fmt.Fprintln(stdout, image)
	return 0
}

// restoreCmd is reasonr-deploy restore|drill: the plan keeping the three
// rules of plan 0042 §8, then ci/restore.sh (Kubernetes) with the
// GitOps repository GITOPS_URL.
func restoreCmd(name string, args []string, stdout, stderr io.Writer) int {
	fl, root, _ := flags(name, stderr)
	to := fl.String("to", "", "the point every store goes to (RFC 3339); the latest by default")
	into := fl.String("into", "restore", "restore: the environment made beside, <env>-<into>")
	if err := fl.Parse(args); err != nil || fl.NArg() != 1 {
		fmt.Fprintf(stderr, "reasonr-deploy: %s takes the environment\n", name)
		return 2
	}
	e, err := env.Load(*root, fl.Arg(0))
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	p, err := restore.Make(e, *to, time.Now().UTC())
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %s: %v\n", name, err)
		return 1
	}
	fmt.Fprintf(stdout, "%s %s %s\n", name, e.Name, p)
	if name == "drill" {
		*into = "drill"
	}
	if e.Deploy != env.Kubernetes {
		// Compose and Linux services: the collection's role restore, after
		// the environment is rendered (its inventory and variables).
		out := filepath.Join(*root, ".deploy", e.Name)
		if _, err := render.Ansible(e, out); err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
			return 1
		}
		book, err := render.AnsibleRestore(out, *into, *to, p.Since.Format(time.RFC3339), p.JournalEnv, p.Tenants, name == "drill", os.Getenv("CHECK"))
		if err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
			return 1
		}
		cmd := exec.Command("ansible-playbook", "-i", filepath.Join(out, "inventory.yml"), book)
		cmd.Stdout, cmd.Stderr = stdout, stderr
		cmd.Env = append(os.Environ(), "ANSIBLE_HOST_KEY_CHECKING=False")
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(stderr, "reasonr-deploy: %s: %v (ANSIBLE_COLLECTIONS_PATH names reasonr-deploy's ansible/)\n", name, err)
			return 1
		}
		return 0
	}
	if os.Getenv("GITOPS_URL") == "" {
		fmt.Fprintf(stderr, "reasonr-deploy: %s: set GITOPS_URL (and GITOPS_TOKEN): the GitOps repository Argo CD reads\n", name)
		return 2
	}
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 1
	}
	cmd := exec.Command("bash", "-c", ci.Restore)
	cmd.Dir, cmd.Stdout, cmd.Stderr = *root, stdout, stderr
	cmd.Env = append(os.Environ(), "ENVIRONMENT="+e.Name, "INTO="+*into, "TO="+*to, "REASONR_DEPLOY_BIN="+self,
		"REASONR_DEPLOY_PLATFORM="+runtime.GOOS+"/"+runtime.GOARCH, "TENANTS="+strings.Join(p.Tenants, " "),
		fmt.Sprintf("DRILL=%t", name == "drill"))
	if err := cmd.Run(); err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %s: %v\n", name, err)
		return 1
	}
	return 0
}

func secretsCmd(args []string, stdout, stderr io.Writer) int {
	fl, root, _ := flags("secrets", stderr)
	kube := fl.Bool("kubernetes", false, "print the environment's Kubernetes Secrets, for kubectl apply -f -")
	preview := fl.String("preview", "", "--kubernetes: in a pull request's preview environment's namespace")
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
		data, err := render.KubernetesSecrets(e, *preview)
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

// probeCmd runs a probe while an update is applied, then prints its report
// as JSON.
func probeCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("reasonr-deploy probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "deploy/probe.yaml", "the probe")
	dur := fs.Duration("duration", time.Hour, "the longest run; a signal ends it sooner")
	budget := fs.Duration("p99", 2*time.Second, "the latency budget during the update")
	api := fs.String("url", "", "the API instead of the probe's url")
	sso := fs.String("sso", "", "the token's scheme and host instead of the probe's")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	c, err := probe.Load(*config)
	if err == nil {
		err = c.Reach(*api, *sso)
	}
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *dur)
	defer cancel()
	rep, err := probe.Run(ctx, c, nil)
	if err != nil {
		fmt.Fprintf(stderr, "reasonr-deploy: %v\n", err)
		return 2
	}
	out, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Fprintln(stdout, string(out))
	if !rep.Passed(*budget) {
		fmt.Fprintf(stderr, "reasonr-deploy probe: downtime — %d failed actions, p99 %s (budget %s)\n", rep.Failed, rep.P99, *budget)
		return 1
	}
	return 0
}
