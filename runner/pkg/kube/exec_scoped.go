package kube

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/google/shlex"

	"github.com/nudgebee/nudgebee-agent/pkg/cmdout"
)

// ScopedActionName is the action that runs a kubectl command as one of the
// chart's runner.scopedIdentities. It is its own action, not a param of
// kubectl_command_executor, so an agent that predates it answers "action not
// registered" instead of ignoring the identity and running the command as
// the reader or writer.
const ScopedActionName = "kubectl_command_executor_scoped"

// ScopedIdentityParam names the scoped identity (runner.scopedIdentities[].name)
// a ScopedActionName request runs as. Required.
const ScopedIdentityParam = "k8s_service_account"

// DefaultScopedWorkDir is where scoped commands get their working directory
// and HOME when the chart does not set SCOPED_KUBECTL_DIR.
const DefaultScopedWorkDir = "/scoped-kubectl"

// scopedVerbs are the verbs a scoped command may use. A nil set allows every
// subcommand; otherwise the subcommand must be listed and sit right after the
// verb (firstVerbAndSubcommand). Anything else, including cp, exec, attach,
// port-forward, proxy, debug, edit, apply, create, replace, run, plugin,
// config, kustomize and plugins on PATH, is refused.
var scopedVerbs = map[string]map[string]struct{}{
	"get": nil, "describe": nil, "logs": nil, "top": nil, "explain": nil,
	"api-resources": nil, "api-versions": nil, "events": nil,
	"auth":     {"can-i": {}},
	"scale":    nil,
	"rollout":  nil,
	"annotate": nil, "label": nil,
	"delete": nil,
	"cordon": nil, "uncordon": nil, "drain": nil,
	"patch": nil,
	"set":   {"image": {}, "resources": {}, "env": {}},
}

// scopedRefusedLongFlags read local files, write files into the working
// directory, or take values from somewhere other than the command line.
var scopedRefusedLongFlags = []string{
	"--filename", "--kustomize", "--recursive",
	"--from-file", "--from-env-file", "--env-file", "--patch-file",
	"--from", "--resolve",
	"--profile", "--profile-output",
}

// scopedRefusedShorthands are the single-letter forms of the refused flags:
// -f (--filename), -k (--kustomize), -R (--recursive).
var scopedRefusedShorthands = map[byte]string{'f': "-f", 'k': "-k", 'R': "-R"}

// ScopedKubectl runs kubectl as a scoped identity: a token minted for that
// identity's ServiceAccount alone, a fresh empty working directory and HOME,
// and a strict verb and flag allowlist, so a command can neither read the
// runner's files nor run as anyone but the identity it names.
type ScopedKubectl struct {
	BinaryPath string // default "kubectl"
	// Cluster is where the kubeconfig points; only Server, CAFile/CAData,
	// Namespace and Dir are used.
	Cluster Credentials
	// Declared reports whether name is one of runner.scopedIdentities.
	Declared func(name string) bool
	// Token mints a token for the declared identity name, proving it the
	// first time; an error refuses the command.
	Token func(ctx context.Context, name string) (string, error)
	// WorkDir is the parent of each command's working directory.
	WorkDir string
}

// Run validates every segment of command, mints one token for identity and
// runs the chain with it.
func (s *ScopedKubectl) Run(ctx context.Context, command, outputEncoding, identity string) (map[string]any, error) {
	if identity == "" {
		return nil, fmt.Errorf("kubectl: %s is required", ScopedIdentityParam)
	}
	if s.Declared == nil || !s.Declared(identity) {
		return nil, fmt.Errorf("kubectl: %s %q is not declared on this agent (runner.scopedIdentities)", ScopedIdentityParam, identity)
	}
	segments, err := parseScoped(command)
	if err != nil {
		return nil, err
	}
	token, err := s.Token(ctx, identity)
	if err != nil {
		return nil, fmt.Errorf("kubectl: %w", err)
	}
	workDir := s.WorkDir
	if workDir == "" {
		workDir = DefaultScopedWorkDir
	}
	cluster := s.Cluster
	cluster.Reader = func() (string, error) { return token, nil }
	cluster.Writer = nil
	prepare := func(_ cmdSegment, cmd *exec.Cmd) (func(), error) {
		path, done, err := cluster.kubeconfig(identityReader)
		if err != nil {
			return nil, err
		}
		dir, err := os.MkdirTemp(workDir, "run-")
		if err != nil {
			done()
			return nil, fmt.Errorf("kubectl: working directory: %w", err)
		}
		cmd.Dir = dir
		cmd.Env = scopedEnv(path, dir)
		return func() { done(); _ = os.RemoveAll(dir) }, nil
	}
	return runSegments(ctx, kubectlBinary(s.BinaryPath), segments, cmdout.New(outputEncoding), prepare)
}

// scopedEnvPassthrough are the only variables of the runner's environment a
// scoped kubectl sees: what it needs to find binaries, reach the API server
// through a proxy, and trust a private CA. Nothing else (credentials, the
// runner's configuration) reaches the command.
var scopedEnvPassthrough = map[string]bool{
	"PATH": true, "TZ": true,
	"HTTPS_PROXY": true, "https_proxy": true, "HTTP_PROXY": true, "http_proxy": true,
	"NO_PROXY": true, "no_proxy": true,
	"SSL_CERT_DIR": true, "SSL_CERT_FILE": true,
}

// scopedEnv is the environment of a scoped kubectl: scopedEnvPassthrough,
// KUBECONFIG set to the command's own kubeconfig, HOME to its own empty
// directory (kubectl keeps its cache and kuberc there) and kuberc off.
func scopedEnv(kubeconfig, home string) []string {
	var out []string
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); scopedEnvPassthrough[name] {
			out = append(out, e)
		}
	}
	return append(out, "KUBECONFIG="+kubeconfig, "HOME="+home, "KUBERC=off")
}

// parseScoped splits command into chain segments and validates every one
// before any runs.
func parseScoped(command string) ([]cmdSegment, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("kubectl: command is required")
	}
	tokens, err := shlex.Split(command)
	if err != nil {
		return nil, fmt.Errorf("kubectl: parse command: %w", err)
	}
	for _, t := range tokens {
		if _, bad := rejectedShellTokens[t]; bad {
			return nil, fmt.Errorf("kubectl: shell operator %q is not supported; chain commands with && , || or ; (no pipes or redirects)", t)
		}
	}
	segments, err := splitSegments(tokens)
	if err != nil {
		return nil, err
	}
	for i, seg := range segments {
		if err := validateScopedSegment(seg.args); err != nil {
			return nil, err
		}
		segments[i].identity = identityReader // the scoped token, see Run
	}
	return segments, nil
}

func validateScopedSegment(args []string) error {
	verb, subcommand, err := firstVerbAndSubcommand(args)
	if err != nil {
		return err
	}
	if verb == "" {
		return errors.New("kubectl: no verb found (only flags supplied)")
	}
	subcommands, ok := scopedVerbs[verb]
	if !ok {
		return fmt.Errorf("kubectl: verb %q is not available to a scoped identity (allowed: %s)", verb, strings.Join(scopedVerbList(), ", "))
	}
	if subcommands != nil {
		if _, ok := subcommands[subcommand]; !ok {
			return fmt.Errorf("kubectl: a scoped identity may run %q only as %s, with the subcommand right after it", verb, strings.Join(prefixed(verb, sortedKeys(subcommands)), ", "))
		}
	}
	if err := checkScopedFlags(args); err != nil {
		return err
	}
	if err := checkSplitModeArgs(verb, args); err != nil {
		return err
	}
	return checkSecretAccess(verb, args)
}

// checkScopedFlags refuses the flags in scopedRefusedLongFlags and
// scopedRefusedShorthands in every spelling (`--filename=x`, `--patch_file=x`,
// `-f x`, `-fx`, `-f/x`, clustered `-Rf x`), and `--`, after which kubectl
// stops reading flags.
func checkScopedFlags(args []string) error {
	for _, a := range args {
		if a == "--" {
			return errors.New("kubectl: `--` is not allowed for a scoped identity")
		}
		if strings.HasPrefix(a, "--") {
			a = normalizeFlag(a)
			for _, f := range scopedRefusedLongFlags {
				if a == f || strings.HasPrefix(a, f+"=") {
					return fmt.Errorf("kubectl: flag %s is not available to a scoped identity (no local files; give values inline)", f)
				}
			}
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			continue
		}
		// pflag reads a shorthand cluster letter by letter until the first
		// letter that takes a value; the rest of the token is that value.
		for i := 1; i < len(a); i++ {
			if a[i] == '=' {
				break
			}
			if f, bad := scopedRefusedShorthands[a[i]]; bad {
				return fmt.Errorf("kubectl: flag %s is not available to a scoped identity (no local files; give values inline)", f)
			}
			// -p is a value flag for patch but --previous (bool) for logs:
			// read on past it, so `logs -pf` is refused too.
			if !boolShorthands[a[i]] && a[i] != 'p' {
				break
			}
		}
	}
	return nil
}

func scopedVerbList() []string {
	var out []string
	for _, v := range sortedKeys(func() map[string]struct{} {
		m := make(map[string]struct{}, len(scopedVerbs))
		for k := range scopedVerbs {
			m[k] = struct{}{}
		}
		return m
	}()) {
		if subs := scopedVerbs[v]; subs != nil {
			out = append(out, prefixed(v, sortedKeys(subs))...)
			continue
		}
		out = append(out, v)
	}
	return out
}

func prefixed(verb string, subs []string) []string {
	out := make([]string, len(subs))
	for i, s := range subs {
		out[i] = verb + " " + s
	}
	return out
}
