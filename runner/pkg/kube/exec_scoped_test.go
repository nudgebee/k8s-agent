package kube

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scopedKubectlBin prints its token, working directory, HOME, KUBERC and args.
func scopedKubectlBin(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "kubectl")
	script := `#!/bin/sh
echo "TOKEN=$(grep 'token:' "$KUBECONFIG" | sed 's/.*token: //')"
echo "PWD=$(pwd)"
echo "HOME=$HOME"
echo "KUBERC=$KUBERC"
echo "LEAK=$NB_SECRET_PROBE"
echo "FILES=$(ls -A)"
echo "ARGS=$*"
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func scopedExecutor(t *testing.T) (*ScopedKubectl, *[]string) {
	t.Helper()
	var minted []string
	work := filepath.Join(t.TempDir(), "scoped")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	return &ScopedKubectl{
		BinaryPath: scopedKubectlBin(t),
		Cluster:    Credentials{Server: "https://192.0.2.10", Namespace: "nb", Dir: filepath.Join(t.TempDir(), "kc")},
		Declared:   func(name string) bool { return name == "ns-a-reader" },
		Token: func(_ context.Context, name string) (string, error) {
			minted = append(minted, name)
			return "scoped-token-" + name, nil
		},
		WorkDir: work,
	}, &minted
}

func TestScoped_RunsAsTheScopedIdentityInItsOwnDirectory(t *testing.T) {
	s, minted := scopedExecutor(t)
	t.Setenv("KUBERC", "/tmp/evil-kuberc")
	t.Setenv("HOME", "/tmp")
	t.Setenv("NB_SECRET_PROBE", "runner-only")
	res, err := s.Run(context.Background(), "kubectl get pods -n ns-a && get deploy -n ns-a", "", "ns-a-reader")
	if err != nil {
		t.Fatal(err)
	}
	out := stdoutOf(t, res)
	if strings.Count(out, "TOKEN=\"scoped-token-ns-a-reader\"") != 2 {
		t.Fatalf("every segment must run with the scoped token:\n%s", out)
	}
	if len(*minted) != 1 {
		t.Fatalf("minted %v, want one token per command", *minted)
	}
	var pwds []string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "PWD="):
			pwd := strings.TrimPrefix(line, "PWD=")
			if filepath.Dir(pwd) != s.WorkDir && filepath.Dir(pwd) != "/private"+s.WorkDir {
				t.Fatalf("working directory %q not under %q", pwd, s.WorkDir)
			}
			pwds = append(pwds, pwd)
		case strings.HasPrefix(line, "HOME="):
			if home := strings.TrimPrefix(line, "HOME="); !strings.Contains(home, s.WorkDir) {
				t.Fatalf("HOME = %q, want the command's own directory", home)
			}
		case strings.HasPrefix(line, "KUBERC="):
			if line != "KUBERC=off" {
				t.Fatalf("%s, want kuberc off", line)
			}
		case strings.HasPrefix(line, "LEAK="):
			if line != "LEAK=" {
				t.Fatalf("runner environment reached the command: %s", line)
			}
		case strings.HasPrefix(line, "FILES="):
			if line != "FILES=" {
				t.Fatalf("working directory not empty: %s", line)
			}
		}
	}
	if len(pwds) != 2 || pwds[0] == pwds[1] {
		t.Fatalf("each segment needs a fresh directory, got %v", pwds)
	}
	if entries, _ := os.ReadDir(s.WorkDir); len(entries) != 0 {
		t.Fatalf("working directories left behind: %v", entries)
	}
}

func TestScoped_UndeclaredIdentityRefusedWithoutToken(t *testing.T) {
	s, minted := scopedExecutor(t)
	for _, name := range []string{"", "reader", "writer", "exec", "ns-b"} {
		if _, err := s.Run(context.Background(), "get pods", "", name); err == nil {
			t.Fatalf("identity %q accepted", name)
		}
	}
	if len(*minted) != 0 {
		t.Fatalf("minted tokens for refused identities: %v", *minted)
	}
}

func TestScoped_TokenFailureNeverRuns(t *testing.T) {
	s, _ := scopedExecutor(t)
	s.Token = func(context.Context, string) (string, error) { return "", errors.New("proof failed") }
	res, err := s.Run(context.Background(), "get pods", "", "ns-a-reader")
	if err == nil || !strings.Contains(err.Error(), "proof failed") || res != nil {
		t.Fatalf("res=%v err=%v, want the token error and nothing run", res, err)
	}
}

func TestScoped_AllowedCommands(t *testing.T) {
	s, _ := scopedExecutor(t)
	for _, cmd := range []string{
		"get pods -n ns-a -o wide",
		"describe pod x -n ns-a",
		"logs x -n ns-a --tail=50",
		"logs x -n ns-a -c app", "logs x -cf -n ns-a", "logs x -p -n ns-a",
		"top pods -n ns-a",
		"explain deployment.spec",
		"api-resources",
		"api-versions",
		"events -n ns-a --for pod/x",
		"auth can-i delete pods -n ns-a",
		"scale deploy/x --replicas=2 -n ns-a",
		"rollout restart deploy/x -n ns-a",
		"rollout status deploy/x -n ns-a",
		"annotate deploy x a=b -n ns-a",
		"label pod x a=b -n ns-a",
		"delete pod x -n ns-a",
		"cordon node-1", "uncordon node-1", "drain node-1 --ignore-daemonsets",
		`patch deploy x -n ns-a -p '{"spec":{"replicas":1}}'`,
		"set image deploy/x app=registry.example.com/app:1.2 -n ns-a",
		"set resources deploy/x --limits=cpu=200m -n ns-a",
		"set env deploy/x FOO=bar -n ns-a",
		"get pods -Aw",
		"-n ns-a get pods",
	} {
		if _, err := s.Run(context.Background(), cmd, "", "ns-a-reader"); err != nil {
			t.Errorf("%q refused: %v", cmd, err)
		}
	}
}

// K3 and K6: everything here is refused before a token is minted or kubectl
// runs.
func TestScoped_RefusedCommands(t *testing.T) {
	s, minted := scopedExecutor(t)
	for _, cmd := range []string{
		// Not allowlisted.
		"cp /var/run x:/x", "cp . ns-a/pod:/x", "exec x -- cat /etc/passwd", "attach x",
		"port-forward x 8080:80", "proxy", "debug node/x", "edit deploy x", "apply -k .",
		"create cm x --from-literal=a=b", "replace -f x.yaml", "run x --image=busybox",
		"plugin list", "config view", "kustomize .", "version", "cluster-info", "auth whoami",
		"auth reconcile -f x", "set subject rolebinding x --user=y", "set -n ns-a image deploy/x a=b",
		"foo", "kubectl",
		// File, value-source and profile flags in every spelling.
		"apply -f /tmp/x.yaml", "delete -f /tmp/x.yaml", "delete --filename=/tmp/x.yaml",
		"delete -f/tmp/x.yaml", "delete -Rf /tmp/dir", "delete -fR /tmp/dir", "get pods -Af x",
		"delete -k dir", "delete --kustomize dir", "get pods -R", "get pods --recursive",
		"create cm x --from-file=/var/run/secrets/token",
		"set env deploy/x --from=secret/db", "set env deploy/x --from-env-file=x",
		"set env deploy/x --env-file=x", "set env deploy/x --resolve",
		"patch deploy x --patch-file=/tmp/p.json", "patch deploy x --patch-file /tmp/p.json",
		"get pods --profile=cpu", "get pods --profile-output=/tmp/x",
		"logs x -f", "logs -f x", "logs x -pf",
		"get pods -- x",
		// Identity and endpoint flags (K6).
		"get pods --as=system:admin", "get pods --token=x", "get pods --kubeconfig=/tmp/x",
		"get pods --context=x", "get pods --server=https://198.51.100.1", "get pods -s https://198.51.100.1",
		"get pods --user=x", "get pods -v=9", "get pods --v=9",
		// kubectl reads `_` as `-` in a flag name.
		"patch deploy x --patch_file=/tmp/p.json", "patch deploy x --patch_file /tmp/p.json",
		"get pods --insecure_skip_tls_verify", "get pods --client_certificate=/tmp/c.crt",
		"get pods --as_group=system:masters", "set env deploy/x --from_env_file=x",
		// Secrets and local credential files (checkSecretAccess).
		"get secrets -n ns-a", "get secret/x -n ns-a", "get pods -o go-template-file=/tmp/x",
		"get pods -o jsonpath-file=/var/run/secrets/kubernetes.io/serviceaccount/token",
		"get --raw /api/v1/namespaces/ns-a/secrets",
		"get pods -Ao jsonpath-file=/proc/self/environ", "get pods -Aogo-template-file=/etc/passwd",
		"get pods -wo=custom-columns-file=/etc/hosts", "get pods -Ao templatefile=/etc/hosts",
		"get pods -A -o go-template-file=/etc/hosts",
		// Shell operators and malformed chains.
		"get pods | sh", "get pods > /tmp/x", "get pods && exec x -- sh", "get pods &&",
		"",
	} {
		if _, err := s.Run(context.Background(), cmd, "", "ns-a-reader"); err == nil {
			t.Errorf("%q accepted", cmd)
		}
	}
	if len(*minted) != 0 {
		t.Fatalf("minted tokens for refused commands: %v", *minted)
	}
}

func TestScoped_NoWorkDirFailsClosed(t *testing.T) {
	s, _ := scopedExecutor(t)
	s.WorkDir = filepath.Join(t.TempDir(), "missing")
	if _, err := s.Run(context.Background(), "get pods", "", "ns-a-reader"); err == nil || !strings.Contains(err.Error(), "working directory") {
		t.Fatalf("err = %v, want a working directory error", err)
	}
}
