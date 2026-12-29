package kube

import (
	"fmt"
	"net/url"
	"path"
	"strings"
)

// Secret-access policy for kubectl_command_executor and get_resource.
//
// The agent is the one boundary every relay caller crosses, so Secret values
// are refused here regardless of what any caller filtered upstream, and
// regardless of runner.enableWritePermissions. The rules mirror the kubectl
// denylist the backend applies before relaying, so a command refused there is
// refused here too, and a command that slips past it still stops here.

// secretBearingKinds are resource kinds whose objects hold credentials, in
// every spelling kubectl accepts: singular, plural and the short names the
// External Secrets Operator and Secrets Store CSI CRDs declare. `ss` is
// SecretStore — statefulsets are `sts`.
var secretBearingKinds = map[string]struct{}{
	"secret": {}, "secrets": {},
	"sealedsecret": {}, "sealedsecrets": {},
	"externalsecret": {}, "externalsecrets": {}, "es": {},
	"secretproviderclass": {}, "secretproviderclasses": {}, "spc": {}, "spcs": {},
	"clustersecretstore": {}, "clustersecretstores": {}, "css": {},
	"secretstore": {}, "secretstores": {}, "ss": {},
}

// secretBearingAPIResources are the same kinds as they appear in an API path
// (`--raw /api/v1/namespaces/x/secrets`): always the plural resource name.
var secretBearingAPIResources = map[string]struct{}{
	"secrets":               {},
	"sealedsecrets":         {},
	"externalsecrets":       {},
	"secretproviderclasses": {},
	"clustersecretstores":   {},
	"secretstores":          {},
}

// secretBearingGroupResources are custom resources that carry credentials
// inline in their spec, by API group. Unlike the kinds above they are not
// refused for kubectl (their names are not distinctive enough to match
// without the group); they are refused where the group is known: the runner's
// custom-resource watch. runner.customResourceRead leaves the same two out of
// its default grant for the same reason.
var secretBearingGroupResources = map[string]map[string]struct{}{
	"operator.victoriametrics.com": {"vmusers": {}, "vmalertmanagers": {}},
}

// IsSecretBearingResource reports whether objects of group/resource (the
// plural resource name) hold credentials: a secret-bearing resource name in
// any group — matched without the group, so a miss cannot leak — or a
// group-qualified one from secretBearingGroupResources.
func IsSecretBearingResource(group, resource string) bool {
	r := strings.ToLower(resource)
	if _, ok := secretBearingAPIResources[r]; ok {
		return true
	}
	_, ok := secretBearingGroupResources[strings.ToLower(group)][r]
	return ok
}

// resourceTakingVerbs are the subcommands whose positional arguments name
// resource kinds. Read and write verbs both: write mode must not create, edit
// or delete Secrets through this path either.
var resourceTakingVerbs = map[string]struct{}{
	"get": {}, "describe": {}, "top": {}, "explain": {}, "wait": {},
	"create": {}, "delete": {}, "edit": {}, "apply": {}, "replace": {},
	"scale": {}, "rollout": {}, "set": {},
	"label": {}, "annotate": {}, "patch": {}, "diff": {},
}

// mountedSecretPaths are where kubelet mounts ServiceAccount tokens and Secret
// volumes. A kubectl argument naming one reads a local credential file on the
// agent pod (`-f`, `--token-file`, a template file) or, via exec, a target pod.
// No leading slash, so a relative spelling (`../var/run/secrets/...`, or
// `var/run/secrets/...` from a workdir of /) matches too.
var mountedSecretPaths = []string{
	"var/run/secrets",
	"run/secrets",
	"var/lib/kubelet/pods",
	"kubernetes.io/serviceaccount",
	// Per-command kubeconfigs of split identities (exec_identity.go).
	"tmp/nb-kubeconfig",
}

// checkSecretAccess refuses a kubectl segment (verb + args, "kubectl" already
// stripped) that would read or write a secret-bearing resource or a local
// credential file. It runs before the read-only allowlist and in write mode.
func checkSecretAccess(verb string, args []string) error {
	if err := checkRawPaths(args); err != nil {
		return err
	}
	if err := checkOutputFormats(args); err != nil {
		return err
	}
	if p := mountedSecretPathIn(args); p != "" {
		return fmt.Errorf("kubectl: reading mounted secret paths (%s) is blocked", p)
	}
	if verb == "create" && containsToken(args, "token") {
		return fmt.Errorf("kubectl: minting ServiceAccount tokens (create token) is blocked")
	}
	if _, ok := resourceTakingVerbs[verb]; !ok {
		return nil
	}
	if kind := secretBearingKindIn(args); kind != "" {
		return fmt.Errorf("kubectl: access to %q is blocked. Secret-bearing kinds (secrets, sealedsecrets, externalsecrets, secretstores, secretproviderclasses) are not readable through the agent", kind)
	}
	return nil
}

// pflag parse-state bitmask for secretBearingKindIn. Tracking the full set of
// reachable states (rather than guessing unknown flag arity) lets us skip a
// space-separated `-n <ns>` / `--namespace <ns>` value if and only if every
// possible parse of preceding flags agrees that this token is the namespace
// value (`states == secretKindStNsVal`).
const (
	secretKindStReady   uint8 = 1 << iota // flag or positional expected (before `--`)
	secretKindStVal                       // value of a non-namespace flag expected
	secretKindStNsVal                     // value of `-n` / `--namespace` expected
	secretKindStAfterDD                   // `--` ended flag parsing; remaining args are positional
)

// secretKindBoolLongFlags are kubectl long flags verified to be boolean across
// all 17 resource-taking verbs and their subcommands. Any flag that takes a
// value on any resource-taking verb (such as `--containers`, which is boolean
// on `top pods` but string on `set env` / `set resources`, or `--dry-run`) MUST
// NOT appear here; unlisted booleans merely fail closed immediately before `-n`.
// Note: `-w` in boolShorthands is value-taking on `kubectl proxy` (`--www`),
// which is outside resourceTakingVerbs and containerCommandVerbs.
var secretKindBoolLongFlags = map[string]bool{
	"--all": true, "--all-namespaces": true,
	"--disable-compression": true, "--force": true, "--force-conflicts": true,
	"--help": true, "--ignore-not-found": true, "--insecure-skip-tls-verify": true,
	"--list": true, "--local": true, "--match-server-version": true,
	"--no-headers": true, "--now": true, "--overwrite": true, "--prune": true,
	"--recursive": true, "--server-print": true, "--server-side": true,
	"--show-events": true, "--show-kind": true, "--show-labels": true,
	"--show-managed-fields": true, "--show-swap": true, "--sum": true,
	"--use-protocol-buffers": true, "--wait": true, "--warnings-as-errors": true,
	"--watch": true, "--watch-only": true,
}

// isNamespaceFlag reports whether flag (without `=value`) is `-n`,
// `--namespace`, or a single-dash cluster of verified boolShorthands ending in
// `n` (such as `-wn`, `-Rn`). Exact case: `-N` and `--NAMESPACE` are not
// namespace flags.
func isNamespaceFlag(flag string) bool {
	if flag == "-n" || normalizeFlag(flag) == "--namespace" {
		return true
	}
	if len(flag) < 2 || flag[0] != '-' || flag[1] == '-' || flag[len(flag)-1] != 'n' {
		return false
	}
	for i := 1; i < len(flag)-1; i++ {
		if !boolShorthands[flag[i]] {
			return false
		}
	}
	return true
}

// isBoolShortCluster reports whether tok is a single-dash cluster composed
// solely of verified boolShorthands (never consuming the next argument).
func isBoolShortCluster(tok string) bool {
	if len(tok) < 2 || tok[0] != '-' || tok[1] == '-' {
		return false
	}
	for i := 1; i < len(tok); i++ {
		if !boolShorthands[tok[i]] {
			return false
		}
	}
	return true
}

// secretBearingKindIn returns the first secret-bearing kind named by a
// positional token or `--flag=value` (`--from=secret/db`), or "". Each checked
// value is split on `,` first (`pods,secrets`), then stripped of `/name` and
// `.group` (`secret/x`, `secrets.v1.`).
//
// Inline `--namespace=`, `-n=`, and `--context=` values are bound to the flag
// itself and skipped (split mode still rejects `--context` in
// checkSplitModeArgs). A space-separated `-n <ns>` / `--namespace <ns>` value
// is skipped only when the pflag state machine proves the token is
// unconditionally consumed as the namespace value (never after `--`, never
// when an unknown or value-taking flag immediately precedes `-n`).
func secretBearingKindIn(args []string) string {
	states := secretKindStReady
	for _, a := range args {
		if states != secretKindStNsVal {
			if kind := secretKindInArg(a, states); kind != "" {
				return kind
			}
		}
		states = stepSecretKindState(states, a)
	}
	return ""
}

func secretKindInArg(a string, states uint8) string {
	if !strings.HasPrefix(a, "-") {
		return secretKindInToken(a)
	}
	// When `--` may already have ended flag parsing (AfterDD or Ready|AfterDD),
	// check the raw token as positional (e.g. `kubectl get -- -n,secrets`).
	if states&secretKindStAfterDD != 0 {
		if kind := secretKindInToken(a); kind != "" {
			return kind
		}
	}
	// When flag parsing is still reachable (not strictly AfterDD), check inline
	// `--flag=value` (e.g. `--field-manager -- --from=secret/db`), skipping
	// `-n=`, `--namespace=`, and `--context=`.
	if states != secretKindStAfterDD {
		if flag, v, hasEq := strings.Cut(a, "="); hasEq {
			if !isNamespaceFlag(flag) && normalizeFlag(flag) != "--context" {
				return secretKindInToken(v)
			}
		}
	}
	return ""
}

func secretKindInToken(a string) string {
	for _, part := range strings.Split(a, ",") {
		part, _, _ = strings.Cut(part, "/")
		part, _, _ = strings.Cut(part, ".")
		part = strings.ToLower(part)
		if _, ok := secretBearingKinds[part]; ok {
			return part
		}
	}
	return ""
}

func stepSecretKindState(states uint8, tok string) uint8 {
	var next uint8
	if states&secretKindStAfterDD != 0 {
		next |= secretKindStAfterDD
	}
	if states&(secretKindStVal|secretKindStNsVal) != 0 {
		next |= secretKindStReady
	}
	if states&secretKindStReady != 0 {
		switch {
		case tok == "--":
			next |= secretKindStAfterDD
		case !strings.HasPrefix(tok, "-") || tok == "-" || strings.Contains(tok, "="):
			next |= secretKindStReady
		case isNamespaceFlag(tok):
			next |= secretKindStNsVal
		case secretKindBoolLongFlags[normalizeFlag(tok)] || isBoolShortCluster(tok):
			next |= secretKindStReady
		default:
			// Value-taking or unknown non-`=` flag: could consume 0 or 1
			// following argument under pflag, so stay fail-closed.
			next |= secretKindStReady | secretKindStVal
		}
	}
	return next
}

// checkRawPaths refuses `--raw PATH` / `--raw=PATH` when PATH addresses a
// secret-bearing resource or ServiceAccount token minting. `--raw` skips
// kubectl's resource parsing, so the kind check above never sees the path.
// The path is percent-decoded first: the API server decodes it before routing,
// so `%73ecrets` reaches the secrets handler. Both the path as written and its
// cleaned form are checked, so dot segments and doubled slashes
// (`serviceaccounts/sa/./token`) cannot shift a segment out of place.
func checkRawPaths(args []string) error {
	for i, a := range args {
		var raw string
		switch {
		case a == "--raw" && i+1 < len(args):
			raw = args[i+1]
		case strings.HasPrefix(a, "--raw="):
			raw = strings.TrimPrefix(a, "--raw=")
		default:
			continue
		}
		p, _, _ := strings.Cut(raw, "?")
		decoded, err := url.PathUnescape(p)
		if err != nil {
			return fmt.Errorf("kubectl: --raw path %q is not a valid URL path", raw)
		}
		decoded = strings.ToLower(decoded)
		for _, form := range []string{decoded, path.Clean(decoded)} {
			segs := strings.Split(form, "/")
			for j, s := range segs {
				if _, ok := secretBearingAPIResources[s]; ok {
					return fmt.Errorf("kubectl: --raw access to %q is blocked. Secret-bearing resources are not readable through the agent", s)
				}
				if s == "token" && j >= 2 && segs[j-2] == "serviceaccounts" {
					return fmt.Errorf("kubectl: --raw access to ServiceAccount tokens is blocked")
				}
			}
		}
	}
	return nil
}

// checkOutputFormats refuses file-backed output formats (`-o jsonpath-file=`,
// `go-template-file`, `custom-columns-file`, `templatefile`). They make kubectl
// read a file from the agent pod's filesystem as a template, and a parse error
// echoes its content — the runner's own ServiceAccount token included.
func checkOutputFormats(args []string) error {
	for i, a := range args {
		var v string
		switch {
		case (a == "-o" || a == "--output") && i+1 < len(args):
			v = args[i+1]
		case strings.HasPrefix(a, "--output="):
			v = strings.TrimPrefix(a, "--output=")
		case len(a) > 1 && a[0] == '-' && a[1] != '-':
			// A shorthand cluster: pflag reads bool letters (`-A`, `-w`, ...)
			// until the first value-taking one, so `-Ao x`, `-Aox` and `-wo=x`
			// all set -o. -p is read past too (a bool for logs).
			val, ok := clusteredShortValue(a, 'o')
			if !ok {
				continue
			}
			if val == "" && i+1 < len(args) {
				val = args[i+1]
			}
			v = val
		default:
			continue
		}
		format, _, _ := strings.Cut(v, "=")
		format = strings.ToLower(format)
		if strings.HasSuffix(format, "-file") || format == "templatefile" {
			return fmt.Errorf("kubectl: output format %q reads a local file and is blocked; pass the template inline (e.g. -o jsonpath='{...}')", format)
		}
	}
	return nil
}

// clusteredShortValue returns the value a single-dash token gives the
// shorthand flag, and whether the token sets it: "" when the value is the
// next argument.
func clusteredShortValue(a string, flag byte) (string, bool) {
	for i := 1; i < len(a); i++ {
		switch {
		case a[i] == flag:
			return strings.TrimPrefix(a[i+1:], "="), true
		case a[i] == '=':
			return "", false
		case !boolShorthands[a[i]] && a[i] != 'p':
			return "", false
		}
	}
	return "", false
}

// mountedSecretPathIn returns the mounted-secret path an argument names, or "".
// Arguments are cleaned first so `/var/run/../run/secrets` still matches.
func mountedSecretPathIn(args []string) string {
	for _, a := range args {
		candidates := []string{a}
		if strings.Contains(a, "/") {
			// A flag carries its path after `=` (`--token-file=/var/...`); clean
			// that part, since path.Clean on the whole token would not resolve it.
			_, v, hasEq := strings.Cut(a, "=")
			if !hasEq {
				v = a
			}
			candidates = append(candidates, path.Clean(v))
		}
		for _, c := range candidates {
			for _, p := range mountedSecretPaths {
				if strings.Contains(c, p) {
					return p
				}
			}
		}
	}
	return ""
}

func containsToken(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// redactSecretData blanks the values of a core/v1 Secret in place, keeping its
// keys so callers can still count and name them.
// The last-applied-configuration annotation is dropped: `kubectl apply` stores
// the full manifest there, values included.
func redactSecretData(obj map[string]any) {
	for _, field := range []string{"data", "stringData"} {
		m, ok := obj[field].(map[string]any)
		if !ok {
			continue
		}
		for k := range m {
			m[k] = ""
		}
	}
	meta, _ := obj["metadata"].(map[string]any)
	if ann, ok := meta["annotations"].(map[string]any); ok {
		delete(ann, "kubectl.kubernetes.io/last-applied-configuration")
	}
}
