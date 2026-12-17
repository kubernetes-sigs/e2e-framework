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

// Package vind provisions Docker-backed vClusters using the vcluster CLI.
// It requires the vcluster executable and a local Docker daemon. On Linux,
// pod networking also requires the host's bridge and br_netfilter modules.
// Host-local workload images require Docker's containerd image store and use
// ImagePullPolicy IfNotPresent. Vind is intended for development and CI.
package vind

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/e2e-framework/klient"
	"sigs.k8s.io/e2e-framework/klient/wait"
	"sigs.k8s.io/e2e-framework/pkg/types"
)

// TestedVersion is the CLI and vCluster version used to validate this provider.
const TestedVersion = "v0.38.0"

const (
	dockerContainer = "container"
	dockerNetwork   = "network"
)

// Cluster owns one ephemeral cluster. Methods must not be called concurrently.
// A random suffix isolates the physical cluster from other runs with the same logical name.
type Cluster struct {
	name        string
	physical    string
	path        string
	version     string
	dir         string
	kubeconfig  string
	kubeContext string
	rc          *rest.Config
	owned       bool
}

var _ types.E2EClusterProvider = (*Cluster)(nil)

func NewCluster(name string) *Cluster {
	return &Cluster{name: name}
}

func NewProvider() types.E2EClusterProvider {
	return &Cluster{}
}

func WithPath(path string) types.ClusterOpts {
	return func(p types.E2EClusterProvider) {
		p.WithPath(path)
	}
}

// WithName sets the logical cluster name. Create requires a name of 1–38
// characters that starts with a lowercase ASCII letter and contains only
// lowercase ASCII letters, digits, or hyphens. When using envconf.RandomName,
// use a prefix that starts with a lowercase letter, as in envconf.RandomName("vind", 16).
func (c *Cluster) WithName(n string) types.E2EClusterProvider {
	c.name = n
	return c
}

// WithVersion selects the vCluster release, not the Kubernetes version.
// The Docker driver accepts versions with or without a leading "v",
// such as "v0.38.0" or "0.38.0".
func (c *Cluster) WithVersion(v string) types.E2EClusterProvider {
	c.version = v
	return c
}

func (c *Cluster) WithPath(p string) types.E2EClusterProvider {
	c.path = p
	return c
}

func (c *Cluster) WithOpts(opts ...types.ClusterOpts) types.E2EClusterProvider {
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Cluster) SetDefaults() types.E2EClusterProvider {
	if c.path == "" {
		c.path = "vcluster"
	}
	if c.version == "" {
		c.version = TestedVersion
	}
	return c
}

func (c *Cluster) GetKubeconfig() string {
	return c.kubeconfig
}

func (c *Cluster) GetKubectlContext() string {
	return c.kubeContext
}

func (c *Cluster) KubernetesRestConfig() *rest.Config {
	if c.rc == nil {
		return nil
	}
	return rest.CopyConfig(c.rc)
}

func (c *Cluster) Name() string {
	return c.physical
}

func (c *Cluster) run(ctx context.Context, binary string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	// A child of the CLI can inherit its output pipes and outlive cancellation.
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(), "KUBECONFIG="+c.kubeconfig)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		// Arguments can contain values passed with --set; do not echo them.
		return nil, fmt.Errorf("%s %s: %w: %s", binary, args[0], err, stderr.String())
	}
	return out.Bytes(), nil
}

func (c *Cluster) cli(ctx context.Context, args ...string) ([]byte, error) {
	args = append(args, "--driver", "docker", "--config", filepath.Join(c.dir, "config.json"))
	return c.run(ctx, c.path, args...)
}

var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,37}$`)

// Create provisions the cluster and returns its kubeconfig path.
// The logical name must meet the requirements documented by [Cluster.WithName].
// Optional arguments must be separate flag/value pairs, such as
// "--values", "config.yaml" or "--set", "key=value". No other flags are accepted.
func (c *Cluster) Create(ctx context.Context, args ...string) (path string, err error) {
	c.SetDefaults()
	if c.dir != "" {
		return "", errors.New("vind provider already used; destroy before reuse")
	}
	if !validName.MatchString(c.name) {
		return "", errors.New("vind name must start with a lowercase letter and contain at most 38 lowercase letters, digits or hyphens")
	}
	// Restrict overrides so driver, ownership, output and config cannot be redirected.
	for i := 0; i < len(args); i += 2 {
		if i+1 >= len(args) || (args[i] != "--values" && args[i] != "--set") {
			return "", errors.New("vind Create accepts only --values and --set value pairs")
		}
	}
	if _, err = exec.LookPath(c.path); err != nil {
		return "", err
	}
	if _, err = exec.LookPath("docker"); err != nil {
		return "", err
	}
	var token [12]byte
	if _, err = rand.Read(token[:]); err != nil {
		return "", err
	}
	c.physical = c.name + "-" + hex.EncodeToString(token[:])
	c.dir, err = os.MkdirTemp("", "e2e-vind-")
	if err != nil {
		return "", err
	}
	c.kubeconfig = filepath.Join(c.dir, "kubeconfig")
	c.owned = true
	defer func() {
		if err != nil {
			err = c.cleanupFailure(err)
		}
	}()
	command := make([]string, 0, 5+len(args))
	command = append(command, "create", c.physical, "--connect=false", "--chart-version", c.version)
	command = append(command, args...)
	if _, err = c.cli(ctx, command...); err != nil {
		return "", err
	}
	return c.generate(ctx)
}

func (c *Cluster) CreateWithConfig(ctx context.Context, path string) (string, error) {
	if path == "" {
		return c.Create(ctx)
	}
	return c.Create(ctx, "--values", path)
}

func (c *Cluster) generate(ctx context.Context) (string, error) {
	if !c.owned {
		return "", errors.New("vind cluster is not owned by this provider")
	}
	raw, err := c.cli(ctx, "connect", c.physical, "--print")
	if err != nil {
		return "", err
	}
	cfg, err := clientcmd.Load(raw)
	if err != nil {
		return "", err
	}
	rc, err := clientcmd.NewDefaultClientConfig(*cfg, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(c.kubeconfig, raw, 0o600); err != nil {
		return "", err
	}
	c.rc = rc
	c.kubeContext = cfg.CurrentContext
	return c.kubeconfig, nil
}

func (c *Cluster) GenerateKubeconfig(args ...string) (string, error) {
	if len(args) != 0 {
		return "", errors.New("vind GenerateKubeconfig accepts no overrides")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	return c.generate(ctx)
}

func (c *Cluster) cleanupFailure(cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := c.Destroy(ctx); err != nil {
		return errors.Join(cause, fmt.Errorf("vind cleanup failed (retry Destroy): %w", err))
	}
	return cause
}

// WaitForControlPlane waits for the Kubernetes API server to report readiness.
// It does not wait for schedulable nodes or working cluster DNS.
// On failure, it attempts to destroy the cluster, so [Cluster.ExportLogs]
// may not be able to collect logs afterward.
func (c *Cluster) WaitForControlPlane(ctx context.Context, client klient.Client) error {
	cl, err := kubernetes.NewForConfig(client.RESTConfig())
	if err != nil {
		return c.cleanupFailure(err)
	}
	err = wait.For(func(ctx context.Context) (bool, error) {
		data, e := cl.Discovery().RESTClient().Get().AbsPath("/readyz").DoRaw(ctx)
		return e == nil && strings.TrimSpace(string(data)) == "ok", nil
	}, wait.WithContext(ctx), wait.WithImmediate())
	if err != nil {
		return c.cleanupFailure(err)
	}
	return nil
}

// ownedResources enumerates only names in this instance's random namespace.
func (c *Cluster) ownedResources(ctx context.Context, kind string) ([]string, error) {
	args := []string{kind, "ls", "--format", "{{.Name}}"}
	if kind == dockerContainer {
		args = []string{"ps", "-a", "--format", "{{.Names}}"}
	}
	raw, err := c.run(ctx, "docker", args...)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, n := range strings.Fields(string(raw)) {
		cp := "vcluster.cp." + c.physical
		if (kind == dockerNetwork && n == "vcluster."+c.physical) ||
			(kind != dockerNetwork && (n == cp ||
				strings.HasPrefix(n, cp+".") ||
				strings.HasPrefix(n, "vcluster.node."+c.physical+".") ||
				strings.HasPrefix(n, "vcluster.lb."+c.physical+"."))) {
			names = append(names, n)
		}
	}
	return names, nil
}

// Destroy is retryable, including after interrupted creation or partial CLI deletion.
func (c *Cluster) Destroy(ctx context.Context) error {
	if !c.owned {
		return nil
	}
	_, cliErr := c.cli(ctx, "delete", c.physical, "--ignore-not-found", "--delete-context=false")
	// v0.38.0 may return early when the control plane is absent, or warn about
	// volume/network failures. Enumerate and remove leftovers explicitly.
	var cleanupErr error
	for _, kind := range []string{dockerContainer, "volume", dockerNetwork} {
		names, err := c.ownedResources(ctx, kind)
		if err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("list Docker %ss: %w", kind, err))
			continue
		}
		for _, n := range names {
			args := []string{kind, "rm"}
			if kind == dockerContainer {
				args = append(args, "--force")
			}
			args = append(args, n)
			if _, err = c.run(ctx, "docker", args...); err != nil {
				cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove Docker %s %q: %w", kind, n, err))
			}
		}
	}
	if cleanupErr != nil {
		return errors.Join(cliErr, cleanupErr)
	}
	if err := os.RemoveAll(c.dir); err != nil {
		return err
	}
	c.owned = false
	c.physical = ""
	c.dir = ""
	c.kubeconfig = ""
	c.kubeContext = ""
	c.rc = nil
	return nil
}

// ExportLogs attempts to collect logs from every owned container and returns any errors together.
func (c *Cluster) ExportLogs(ctx context.Context, dest string) error {
	if !c.owned {
		return errors.New("vind cluster is not owned by this provider")
	}
	names, err := c.ownedResources(ctx, dockerContainer)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return errors.New("no vind containers available for log export")
	}
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return err
	}
	var exportErr error
	for _, n := range names {
		cmd := exec.CommandContext(ctx, "docker", "logs", n)
		cmd.WaitDelay = 5 * time.Second
		raw, err := cmd.CombinedOutput()
		if err != nil {
			exportErr = errors.Join(exportErr, fmt.Errorf("logs %s: %w: %s", n, err, raw))
		} else if err := os.WriteFile(filepath.Join(dest, n+".log"), raw, 0o600); err != nil {
			exportErr = errors.Join(exportErr, err)
		}
		// The control plane runs under systemd; docker logs alone contains
		// mostly init output, not Kubernetes diagnostics.
		if n == "vcluster.cp."+c.physical {
			raw, err := c.run(ctx, "docker", "exec", n, "journalctl", "--no-pager", "-u", "vcluster", "-u", "kubelet")
			if err != nil {
				exportErr = errors.Join(exportErr, fmt.Errorf("journal logs %s: %w", n, err))
			} else if err := os.WriteFile(filepath.Join(dest, n+".journal.log"), raw, 0o600); err != nil {
				exportErr = errors.Join(exportErr, err)
			}
		}
	}
	return exportErr
}
