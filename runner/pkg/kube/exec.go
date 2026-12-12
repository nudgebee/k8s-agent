package kube

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"

	"github.com/google/shlex"

	"github.com/nudgebee/nudgebee-agent/pkg/cmdout"
)

// allowedKubectlVerbs is the closed list of subcommands the agent will run
// when handling a `kubectl_command_executor` action. Limits blast radius:
// even if a misauthenticated request slips through, it can only read.
//
// Mutating verbs (apply, delete, patch, edit, drain, cordon, scale, replace,
// rollout) belong in pkg/mutate with explicit named actions and RSA partial-
// keys auth — NOT here.
var allowedKubectlVerbs = map[string]struct{}{
	"get":           {},
	"describe":      {},
	"logs":          {},
	"top":           {},
	"explain":       {},
	"api-resources": {},
	"api-versions":  {},
	"version":       {},
	"cluster-info":  {},
	// `kubectl events` is the dedicated events command that superseded `kubectl get events`
	// in 1.25. It reads the same objects `get` already reads here, with the filtering an
	// investigation actually wants (--for pod/x, --types=Warning), and has no mutating form
	// or subcommand. Leaving it out only pushes callers back to the clumsier spelling.
	"events": {},

	// Verbs below are read-only only for SOME subcommands; readOnlySubcommands
	// scopes each one. Listing them here alone would admit `config set-context`,
	// `auth reconcile` and `rollout undo`.
	"config":  {},
	"auth":    {},
	"rollout": {},
}

// readOnlySubcommands scopes the verbs whose subcommands are not uniformly
// read-only. A verb present here is accepted only when its subcommand is in the
// set; a verb in allowedKubectlVerbs but absent here is accepted whatever
// follows it (`get`, `describe`, `logs` … take resources, not subcommands).
//
// `rollout history` and `rollout status` are the reason this map exists.
// llm-server classifies both as reads and sends them (tool_kubectl.go,
// kubectlRequestType), while the verb-level check here rejected the whole
// `rollout` verb — so the agent returned "verb not in read-only allowlist" for
// a genuinely read-only command. Worse, that rejection reaches the model inside
// a successful-looking response, so it reads as data rather than as a failure.
var readOnlySubcommands = map[string]map[string]struct{}{
	"rollout": {
		"history": {},
		"status":  {},
	},
	"config": {
		"view":            {},
		"current-context": {},
		"get-contexts":    {},
		"get-clusters":    {},
		"get-users":       {},
	},
	"auth": {
		"can-i":  {},
		"whoami": {},
	},
}

// KubectlExecutor runs kubectl as an external process. It expects the kubectl
// binary to be on PATH inside the agent image (the Dockerfile installs it).
type KubectlExecutor struct {
	BinaryPath string // default "kubectl"

	// AllowWrite lifts the read-only verb allowlist when true. Gated by the
	// chart's runner.enableWritePermissions (KUBECTL_ALLOW_WRITE) — the same
	// switch that grants the service account its write RBAC, so the runner
	// allowlist and the cluster RBAC stay in lockstep. When false (default),
	// only the read verbs in allowedKubectlVerbs are permitted; mutations must
	// go through pkg/mutate. When true, any verb is allowed and the API
	// server's RBAC becomes the enforcement boundary.
	AllowWrite bool

	// Credentials, when set, runs each segment with its own short-lived
	// kubeconfig for the reader or writer identity (exec_identity.go).
	Credentials *Credentials
}

// firstVerbAndSubcommand returns the kubectl verb and, only when it is the very next
// token, the subcommand. Leading global flags are skipped (`-n ns`, `--namespace=ns`,
// `--context c`, `-o yaml`, ...): kubectl accepts them before the verb, so
// `kubectl -n foo get pods` has verb "get", not "-n". Both are "" when no such token
// is found.
//
// The subcommand is REQUIRED to be adjacent to the verb, and a flag between the two
// yields "". Anything looser lets a mutation through: real kubectl resolves
// `kubectl rollout --selector history restart deployment` to `rollout restart`, because
// Cobra assumes an unrecognized flag at the level it is resolving takes a value and
// swallows the next token. A parser that instead scans for "the next token that does not
// start with a dash" reads `history` there and calls the command a read. verbFlagsWithValue
// cannot save this: it lists the GLOBAL flags, while the flag doing the damage belongs to
// the mutating subcommand (--to-revision, --selector, --current), and enumerating every
// local flag of every kubectl subcommand is exactly the drift-prone table this avoids.
//
// Rejecting `kubectl rollout -n ns history deploy/x` is the cost. It is valid kubectl and
// nobody writes it; on a security boundary, refusing what we cannot parse the way kubectl
// does beats guessing.
//
// The second value is meaningful only for the verbs in readOnlySubcommands; for every
// other verb it is a resource name and is ignored.
//
// Flags that take a separate-token value (`-n foo`, `--context bar`) would
// otherwise leave the value looking like a verb; verbFlagsWithValue lists the
// global flags whose value is a following token so we can skip it. Flags using
// `=` (`--namespace=foo`) carry their value inline and need no lookahead.
func firstVerbAndSubcommand(args []string) (verb, subcommand string, err error) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			verb = a
			// The subcommand must be ADJACENT. A flag here yields "", which
			// validateSegment rejects for a scoped verb — see the note above.
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				subcommand = args[i+1]
			}
			return verb, subcommand, nil
		}
		// A `--flag=value` / `-o=value` token is self-contained: it consumes no following
		// token, so it cannot shift which token we read as the verb. Safe even when the flag
		// itself is one we do not know.
		if strings.Contains(a, "=") {
			continue
		}
		takesValue, known := globalFlags[normalizeFlag(a)]
		if !known {
			// Fail closed. We cannot tell whether an unknown flag swallows the next token, and
			// guessing either way picks the wrong verb for half the inputs — one of which is a
			// mutation approved as a read.
			return "", "", fmt.Errorf("kubectl: unrecognized flag %q before the verb; write it as %s=VALUE, or move it after the verb", a, a)
		}
		if takesValue {
			i++
		}
	}
	return "", "", nil
}

// globalFlags are the kubectl flags that may legitimately precede the verb, mapped to whether
// each consumes the FOLLOWING token as its value. Sourced from `kubectl options` (v1.34), plus
// -o/--output, which is not global but is written that way often enough to accept.
//
// Completeness is deliberately not a security property here. An unrecognized flag before the
// verb is REFUSED (see firstVerbAndSubcommand), so a flag kubectl adds in a later release costs
// a clear error rather than a silent bypass. That inversion is the whole point: the previous
// table was missing --tls-server-name, and
//
//	kubectl --tls-server-name get rollout undo deployment/api
//
// parsed here as verb "get" with resource "rollout" — allowed — while kubectl swallowed `get`
// as the flag's value and ran `rollout undo`. Any value-taking flag absent from a
// skip-what-I-know table does the same, so the table had to stop being the thing that decides.
//
// (`--profile get ...`, the shape first reported, does NOT execute: kubectl validates the
// profile name and dies with "unknown profile 'get'". --tls-server-name and --log-file take
// arbitrary strings and do.)
var globalFlags = map[string]bool{
	// Value-taking.
	"--as": true, "--as-group": true, "--as-uid": true, "--as-user-extra": true,
	"--cache-dir": true, "--certificate-authority": true,
	"--client-certificate": true, "--client-key": true,
	"--cluster": true, "--context": true,
	"--kubeconfig": true, "--kuberc": true,
	"--log-flush-frequency": true,
	"-n":                    true, "--namespace": true,
	"--password": true,
	"--profile":  true, "--profile-output": true,
	"--request-timeout": true,
	"-s":                true, "--server": true,
	"--tls-server-name": true,
	"--token":           true,
	"--user":            true, "--username": true,
	"-v": true, "--v": true,
	"--vmodule": true,
	"-o":        true, "--output": true,
	// Legacy klog flags, still accepted by some builds; all take a value.
	"--log-file": true, "--log-dir": true, "--log-file-max-size": true,
	"--log-backtrace-at": true, "--stderrthreshold": true, "--logging-format": true,

	// Boolean — consume no following token.
	"--disable-compression": false, "--insecure-skip-tls-verify": false,
	"--match-server-version": false, "--warnings-as-errors": false,
	"--alsologtostderr": false, "--logtostderr": false,
	"--skip-headers": false, "--skip-log-headers": false,
	"--add-dir-header": false, "--one-output": false,
}

// rejectedShellTokens are shell metacharacters we refuse rather than silently
// mis-execute. kubectl is exec'd directly (no shell), so a pipe or redirect
// would not do what the author expects — and worse, a pipe hands output to a
// non-kubectl binary, escaping the per-command verb allowlist. Sequential
// chaining (&&, ||, ;) IS supported (see runSegments); these are not.
var rejectedShellTokens = map[string]struct{}{
	"|": {}, "|&": {},
	">": {}, ">>": {}, "<": {}, "<<": {}, "<<<": {},
	"&": {}, "&>": {}, "&>>": {},
}

// segmentSeparators are the sequential list operators that may chain kubectl
// commands. They map to shell short-circuit semantics in shouldRunSegment.
var segmentSeparators = map[string]struct{}{
	"&&": {}, "||": {}, ";": {},
}

// cmdSegment is one kubectl invocation within a chained command, together with
// the operator that precedes it ("" for the first segment).
type cmdSegment struct {
	op   string   // "", "&&", "||", ";"
	args []string // verb + args, leading "kubectl" already stripped
	// identity is set when the executor has Credentials: "reader" or "writer".
	identity string
}

// Run parses the command string, validates the verb of every chained segment
// against the allowlist, and executes kubectl. A command may chain multiple
// invocations with &&, || and ; (matching shell short-circuit semantics);
// pipes and redirects are rejected. Stdout, stderr, and exit code are returned
// together — callers consume all three.
func (k *KubectlExecutor) Run(ctx context.Context, command string) (map[string]any, error) {
	return k.RunEncoded(ctx, command, "")
}

// RunEncoded is Run with stdout collected in outputEncoding (see pkg/cmdout):
// "" returns it as text in "stdout"; cmdout.Gzip compresses it as kubectl
// writes it and returns it in "stdout_gzip_b64", so output of any size is
// neither held nor sent raw.
func (k *KubectlExecutor) RunEncoded(ctx context.Context, command, outputEncoding string) (map[string]any, error) {
	return k.RunAs(ctx, command, outputEncoding, "")
}

// RunAs is RunEncoded with an identity hint (IdentityParam): "" lets the
// executor classify each segment, "read" runs every segment as the reader,
// "write" as the writer. See exec_identity.go for when each is allowed.
func (k *KubectlExecutor) RunAs(ctx context.Context, command, outputEncoding, identity string) (map[string]any, error) {
	segments, err := k.parse(command, identity)
	if err != nil {
		return nil, err
	}

	return runSegments(ctx, kubectlBinary(k.BinaryPath), segments, cmdout.New(outputEncoding), k.prepareSegment)
}

func kubectlBinary(path string) string {
	if path == "" {
		return "kubectl"
	}
	return path
}

// prepareSegment gives a segment its identity's kubeconfig when the executor
// has per-command credentials. Never run a segment without its own
// kubeconfig: falling back to the process credential would run it as the
// runner.
func (k *KubectlExecutor) prepareSegment(seg cmdSegment, cmd *exec.Cmd) (func(), error) {
	if k.Credentials == nil {
		return func() {}, nil
	}
	path, done, err := k.Credentials.kubeconfig(seg.identity)
	if err != nil {
		return nil, err
	}
	cmd.Env = envWithKubeconfig(path)
	return done, nil
}

// parse splits command into its chained segments and validates every one
// against this executor's mode, before any of them runs.
func (k *KubectlExecutor) parse(command, identityHint string) ([]cmdSegment, error) {
	if err := k.checkIdentityHint(identityHint); err != nil {
		return nil, err
	}
	if command == "" {
		return nil, errors.New("kubectl: command is required")
	}
	tokens, err := shlex.Split(command)
	if err != nil {
		return nil, fmt.Errorf("kubectl: parse command: %w", err)
	}

	// Reject pipes/redirects up front. shlex yields these as standalone tokens,
	// so an operator quoted inside an argument (e.g. a label value) is untouched.
	for _, t := range tokens {
		if _, bad := rejectedShellTokens[t]; bad {
			return nil, fmt.Errorf("kubectl: shell operator %q is not supported; chain commands with && , || or ; (no pipes or redirects)", t)
		}
	}

	segments, err := splitSegments(tokens)
	if err != nil {
		return nil, err
	}

	// Validate every segment BEFORE running any, so a chain such as
	// `get pods && delete pod foo` is rejected atomically — the read-only verb
	// allowlist must hold for each command, not merely the first one.
	for i, seg := range segments {
		if err := k.validateSegment(seg.args); err != nil {
			return nil, err
		}
		if k.Credentials != nil {
			verb, subcommand, _ := firstVerbAndSubcommand(seg.args)
			if err := checkSplitModeArgs(verb, seg.args); err != nil {
				return nil, err
			}
			id, err := k.segmentIdentity(verb, subcommand, seg.args, identityHint)
			if err != nil {
				return nil, err
			}
			segments[i].identity = id
		}
	}

	return segments, nil
}

// IsReadOnlyCommand reports whether command passes the read-only executor's
// checks, i.e. would run with runner.enableWritePermissions off. The auth
// layer uses it so a kubectl write needs a relay signature while reads do not.
// Unparseable commands are not read-only.
func IsReadOnlyCommand(command string) bool {
	_, err := (&KubectlExecutor{}).parse(command, "")
	return err == nil
}

// splitSegments partitions shlex tokens into command segments on the sequential
// operators && || ; . A leading "kubectl" is stripped from each segment. Empty
// segments (a leading/trailing/doubled operator) are an error.
func splitSegments(tokens []string) ([]cmdSegment, error) {
	var segments []cmdSegment
	op := "" // operator preceding the segment currently being accumulated
	var cur []string

	flush := func(nextOp string) error {
		args := cur
		if len(args) > 0 && args[0] == "kubectl" {
			args = args[1:]
		}
		if len(args) == 0 {
			// A trailing ";" is a valid shell no-op ("kubectl get pods ;") — drop it.
			if op == ";" && nextOp == "" {
				return nil
			}
			// Nothing but a prefix: an empty command or a bare "kubectl".
			if op == "" && nextOp == "" {
				return errors.New("kubectl: empty command after stripping prefix")
			}
			// A leading, trailing, or doubled && / || is genuinely malformed.
			return errors.New("kubectl: empty command segment; && , || and ; each need a command on both sides")
		}
		segments = append(segments, cmdSegment{op: op, args: args})
		op = nextOp
		cur = nil
		return nil
	}

	for _, t := range tokens {
		if _, isSep := segmentSeparators[t]; isSep {
			if err := flush(t); err != nil {
				return nil, err
			}
			continue
		}
		cur = append(cur, t)
	}
	if err := flush(""); err != nil {
		return nil, err
	}
	return segments, nil
}

// validateSegment resolves the verb past leading global flags, refuses Secret
// access in every mode (secretpolicy.go), and enforces the read-only allowlist
// when write mode is off.
func (k *KubectlExecutor) validateSegment(args []string) error {
	verb, subcommand, err := firstVerbAndSubcommand(args)
	if err != nil {
		return err
	}
	if verb == "" {
		return errors.New("kubectl: no verb found (only flags supplied)")
	}
	// Before the write-mode early return: write RBAC does not license Secret access.
	if err := checkSecretAccess(verb, args); err != nil {
		return err
	}
	if k.AllowWrite {
		return nil
	}
	if _, ok := allowedKubectlVerbs[verb]; !ok {
		return fmt.Errorf("kubectl: verb %q not in read-only allowlist; enable runner.enableWritePermissions for writes, or route mutating actions through pkg/mutate", verb)
	}
	if subcommands, scoped := readOnlySubcommands[verb]; scoped {
		if _, ok := subcommands[subcommand]; !ok {
			if subcommand == "" {
				return fmt.Errorf("kubectl: %q needs one of its read-only subcommands (%s) immediately after it, with no flag in between", verb, strings.Join(sortedKeys(subcommands), ", "))
			}
			return fmt.Errorf("kubectl: %q is not a read-only subcommand of %q (allowed: %s); enable runner.enableWritePermissions for writes, or route mutating actions through pkg/mutate", subcommand, verb, strings.Join(sortedKeys(subcommands), ", "))
		}
	}
	return nil
}

// sortedKeys gives the error message a stable subcommand list; map iteration
// order would otherwise reorder it on every call.
func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// shouldRunSegment applies shell short-circuit semantics: a segment after && runs
// only when the previous command succeeded, after || only when it failed, and
// after ; always. &&/|| are equal-precedence and left-associative, so evaluating
// left-to-right against the carried exit code reproduces bash for mixed chains.
func shouldRunSegment(op string, prevExit int) bool {
	switch op {
	case "&&":
		return prevExit == 0
	case "||":
		return prevExit != 0
	default: // ";" — unconditional
		return true
	}
}

// execResult packages the aggregated stdout/stderr and the running exit code
// into the map shape the action handler consumes. runErr is the chain's own
// error, returned alongside the partial output; it takes precedence over a
// failure to finish the stdout encoding.
func execResult(stdout *cmdout.Output, stderr *strings.Builder, exitCode int, runErr error) (map[string]any, error) {
	res := map[string]any{
		"stderr":    stderr.String(),
		"exit_code": exitCode,
	}
	if err := stdout.AddTo(res); err != nil && runErr == nil {
		return res, fmt.Errorf("kubectl: encode stdout: %w", err)
	}
	return res, runErr
}

// runSegments executes segments in order, honoring &&/||/; short-circuiting, and
// aggregates their output. exit_code is the status of the last command that
// actually ran (skipped segments carry the prior status forward, as in a shell).
// A cancelled or timed-out context stops the chain and propagates its error.
// prepare sets up each segment's command (credential, environment, working
// directory) and returns its cleanup; an error stops the chain before that
// segment runs.
func runSegments(ctx context.Context, bin string, segments []cmdSegment, stdout *cmdout.Output, prepare func(cmdSegment, *exec.Cmd) (func(), error)) (map[string]any, error) {
	// strings.Builder, not bytes.Buffer: String() hands its buffer over without
	// copying it, and command output can be hundreds of MB.
	var stderr strings.Builder
	exitCode := 0 // status carried between segments for &&/|| short-circuit

	for i, seg := range segments {
		// Don't start another kubectl once the context is done (deadline/cancel).
		if err := ctx.Err(); err != nil {
			return execResult(stdout, &stderr, exitCode, err)
		}
		if i > 0 && !shouldRunSegment(seg.op, exitCode) {
			continue
		}

		// Verb allowlist enforced per segment in validateSegment above.
		cmd := exec.CommandContext(ctx, bin, seg.args...) //nolint:gosec // verb-allowlist enforced per segment
		cmd.Stdout = stdout
		cmd.Stderr = &stderr
		cleanup, err := prepare(seg, cmd)
		if err != nil {
			return execResult(stdout, &stderr, exitCode, err)
		}
		runErr := cmd.Run()
		cleanup()

		// ProcessState is nil if the process never started (e.g. kubectl not on
		// PATH); the real-exec-failure branch below turns that into an error.
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		} else {
			exitCode = -1
		}

		// A cancelled/timed-out context kills the process, so cmd.Run returns an
		// ExitError that must NOT be mistaken for a normal non-zero kubectl exit
		// (which we'd otherwise surface as data or, on the last segment, as
		// success). Propagate the context error and stop the chain.
		if err := ctx.Err(); err != nil {
			return execResult(stdout, &stderr, exitCode, err)
		}

		if runErr != nil {
			// kubectl returns non-zero for cases the caller may want to inspect
			// (e.g. "not found"); surface those as data via exit_code. A real
			// exec failure (binary missing) is a hard error and stops the chain.
			var exitErr *exec.ExitError
			if !errors.As(runErr, &exitErr) {
				return execResult(stdout, &stderr, exitCode, fmt.Errorf("kubectl exec: %w", runErr))
			}
		}
	}

	return execResult(stdout, &stderr, exitCode, nil)
}
