/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package vind

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/e2e-framework/klient"
)

const fakeVCluster = `#!/bin/sh
printf '%s\n' "$@" "KUBECONFIG=$KUBECONFIG" >> "$VIND_RECORD"
case "$1" in
create)
  case "$VIND_FAILURE" in
  create) echo 'create failed' >&2; exit 1 ;;
  cancel) exec sleep 30 ;;
  esac ;;
connect)
  cat <<'CONFIG'
apiVersion: v1
kind: Config
current-context: private
clusters:
- name: test
  cluster:
    server: https://127.0.0.1:1
contexts:
- name: private
  context:
    cluster: test
    user: test
users:
- name: test
  user:
    token: fake
CONFIG
  ;;
esac
`

const fakeDocker = `#!/bin/sh
printf '%s\n' "$@" >> "$VIND_RECORD"
if [ "$1 $2 $3 $4" = "container rm --force $VIND_DOCKER_FAIL" ]; then
  exit 1
fi
case "$1 $2" in
'ps -a') printf '%s\n' "$VIND_CONTAINERS" ;;
'volume ls') printf '%s\n' "$VIND_VOLUMES" ;;
'network ls') printf '%s\n' "$VIND_NETWORKS" ;;
'logs '*) echo diagnostic-log ;;
'exec '*)
  if [ "$VIND_JOURNAL_FAIL" = 1 ]; then
    echo 'container is not running' >&2; exit 1
  fi
  echo journal-log ;;
esac
`

func fakeCluster(t *testing.T) (cluster *Cluster, readCommands func() string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake executables require a Unix shell")
	}
	dir := t.TempDir()
	for name, script := range map[string]string{"vcluster": fakeVCluster, "docker": fakeDocker} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	record := filepath.Join(dir, "record")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("VIND_RECORD", record)
	t.Setenv("VIND_JOURNAL_FAIL", "")
	for _, key := range []string{"VIND_FAILURE", "VIND_DOCKER_FAIL", "VIND_CONTAINERS", "VIND_VOLUMES", "VIND_NETWORKS"} {
		t.Setenv(key, "")
	}
	c := NewCluster("example")
	t.Cleanup(func() {
		if err := c.Destroy(context.Background()); err != nil {
			t.Error(err)
		}
	})
	return c, func() string {
		t.Helper()
		data, err := os.ReadFile(record)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
}

func TestIsolatedLifecycle(t *testing.T) {
	c, commands := fakeCluster(t)
	t.Setenv("KUBECONFIG", "untouched")
	path, err := c.CreateWithConfig(t.Context(), "values with spaces.yaml")
	if err != nil {
		t.Fatal(err)
	}
	other := NewCluster("example")
	t.Cleanup(func() {
		if err := other.Destroy(context.Background()); err != nil {
			t.Error(err)
		}
	})
	otherPath, err := other.Create(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if path == otherPath || c.Name() == other.Name() || os.Getenv("KUBECONFIG") != "untouched" {
		t.Fatal("clusters share state or modified the caller's kubeconfig")
	}
	config := c.KubernetesRestConfig()
	if c.GetKubectlContext() != "private" || config == nil || config.Host != "https://127.0.0.1:1" {
		t.Fatal("missing private client configuration")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("kubeconfig permissions: got %o, want 0o600", info.Mode().Perm())
	}
	if _, err := c.GenerateKubeconfig(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--values\nvalues with spaces.yaml\n", "--driver\ndocker\n--config\n", "--connect=false\n", "--print\n", "KUBECONFIG=" + path} {
		if !strings.Contains(commands(), want) {
			t.Errorf("missing argument sequence %q", want)
		}
	}
	if err := c.Destroy(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected kubeconfig removal, got %v", err)
	}
	if err := c.Destroy(context.Background()); err != nil {
		t.Fatalf("repeated destroy: %v", err)
	}
}

func TestCreateFailureCleanup(t *testing.T) {
	for _, failure := range []string{"create", "cancel"} {
		t.Run(failure, func(t *testing.T) {
			c, commands := fakeCluster(t)
			t.Setenv("VIND_FAILURE", failure)
			ctx := t.Context()
			if failure == "cancel" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancel()
			}
			_, err := c.Create(ctx)
			if err == nil || (failure == "cancel" && !errors.Is(err, context.DeadlineExceeded)) {
				t.Fatalf("unexpected creation error: %v", err)
			}
			if c.owned || !strings.Contains(commands(), "delete\n") {
				t.Fatal("failed creation did not clean up")
			}
		})
	}
}

func TestDestroyRetryAndLogs(t *testing.T) {
	c, commands := fakeCluster(t)
	if _, err := c.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	controlPlane := "vcluster.cp." + c.Name()
	loadBalancer := "vcluster.lb." + c.Name() + ".default.http"
	t.Setenv("VIND_CONTAINERS", controlPlane+"\n"+loadBalancer+"\nvcluster.cp.someone-else")
	t.Setenv("VIND_VOLUMES", controlPlane+".var\nvcluster.cp.someone-else.var")
	network := "vcluster." + c.Name()
	t.Setenv("VIND_NETWORKS", network+"\nvcluster.someone-else")
	dest := t.TempDir()
	if err := c.ExportLogs(t.Context(), dest); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{loadBalancer + ".log": "diagnostic-log", controlPlane + ".journal.log": "journal-log"} {
		data, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || strings.TrimSpace(string(data)) != want {
			t.Errorf("%s: expected %q, got %q (%v)", name, want, data, err)
		}
	}
	physical := c.Name()
	t.Setenv("VIND_DOCKER_FAIL", controlPlane)
	if err := c.Destroy(t.Context()); err == nil || !c.owned || c.Name() != physical {
		t.Fatal("failed cleanup must retain ownership for retry")
	}
	got := commands()
	if strings.Contains(got, "someone-else") {
		t.Fatal("touched unrelated cluster resources")
	}
	for _, want := range []string{"container\nrm\n--force\n" + loadBalancer, "volume\nrm\n" + controlPlane + ".var", "network\nrm\n" + network} {
		if !strings.Contains(got, want) {
			t.Errorf("missing cleanup command %q", want)
		}
	}
	t.Setenv("VIND_DOCKER_FAIL", "")
	if err := c.Destroy(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.Name() != "" {
		t.Errorf("name after successful cleanup = %q, want empty", c.Name())
	}
}

func TestExportLogsContinuesAfterJournalFailure(t *testing.T) {
	c, _ := fakeCluster(t)
	if _, err := c.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	controlPlane := "vcluster.cp." + c.Name()
	loadBalancer := "vcluster.lb." + c.Name() + ".default.http"
	t.Setenv("VIND_CONTAINERS", controlPlane+"\n"+loadBalancer)
	t.Setenv("VIND_JOURNAL_FAIL", "1")
	dest := t.TempDir()
	if err := c.ExportLogs(t.Context(), dest); err == nil || !strings.Contains(err.Error(), "container is not running") {
		t.Fatalf("expected journal failure, got %v", err)
	}
	for _, name := range []string{controlPlane, loadBalancer} {
		data, err := os.ReadFile(filepath.Join(dest, name+".log"))
		if err != nil || strings.TrimSpace(string(data)) != "diagnostic-log" {
			t.Errorf("expected container logs for %s, got %q (%v)", name, data, err)
		}
	}
}

func TestReadinessFailureCleansUp(t *testing.T) {
	c, _ := fakeCluster(t)
	if _, err := c.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	client, err := klient.New(c.KubernetesRestConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := c.WaitForControlPlane(ctx, client); err == nil || c.owned {
		t.Fatalf("expected cancelled readiness to clean up: %v", err)
	}
}

func TestRejectLifecycleOverrides(t *testing.T) {
	c, _ := fakeCluster(t)
	for _, args := range [][]string{{"--driver", "helm"}, {"--upgrade"}, {"--config", "elsewhere"}, {"--values"}} {
		if _, err := c.Create(t.Context(), args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}
