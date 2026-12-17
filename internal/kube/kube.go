// Package kube provides shared Kubernetes client configuration.
package kube

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

// Config uses the same kubeconfig resolution for workload creation and observation.
func Config(path string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = path
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
}

// Client is a placeholder for the shared cluster client. Provisioners and
// Runners will accept this (via core.RunCtx) once implemented.
type Client struct {
	// TODO: wrap client-go (kubernetes.Interface, dynamic client, rest.Config).
}

// PreserveKubeconfig keeps relative KUBECONFIG entries pointed at the same cluster when a tool changes directory.
func PreserveKubeconfig(cmd *exec.Cmd) error {
	paths := filepath.SplitList(os.Getenv("KUBECONFIG"))
	changed := false
	for i, path := range paths {
		if path == "" || filepath.IsAbs(path) {
			continue
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		paths[i] = absolute
		changed = true
	}
	if changed {
		cmd.Env = append(cmd.Environ(), "KUBECONFIG="+strings.Join(paths, string(os.PathListSeparator)))
	}
	return nil
}
