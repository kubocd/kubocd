/*
Copyright 2025 Kubotal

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

package k8sapi

import (
	"fmt"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

//
//var (
//	Scheme = runtime.NewScheme()
//)
//
//func init() {
//	utilruntime.Must(clientgoscheme.AddToScheme(Scheme))
//}

func GetRestConfig() (*rest.Config, error) {
	return GetRestConfigForPath("")
}

// GetRestConfigForPath resolves a Kubernetes REST configuration from an explicit
// kubeconfig path, the KUBECONFIG environment variable (including multi-file lists),
// $HOME/.kube/config, or in-cluster configuration without requiring HOME when an
// explicit path, KUBECONFIG, or in-cluster config is available.
func GetRestConfigForPath(kubeconfigPath string) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfigPath != "" {
		info, err := os.Stat(kubeconfigPath)
		if err != nil {
			return nil, fmt.Errorf("unable to access kubeconfig %q: %w", kubeconfigPath, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("kubeconfig path %q is a directory", kubeconfigPath)
		}
		rules.ExplicitPath = kubeconfigPath
	} else if envKC := os.Getenv("KUBECONFIG"); envKC == "" {
		home, homeErr := os.UserHomeDir()
		if homeErr != nil || home == "" {
			config, inClusterErr := rest.InClusterConfig()
			if inClusterErr == nil {
				return config, nil
			}
			return nil, fmt.Errorf("unable to build kubernetes config (in-cluster: %w, home directory: %v)",
				inClusterErr, homeErr)
		}
		rules.Precedence = []string{filepath.Join(home, ".kube", "config")}
	}
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, &clientcmd.ConfigOverrides{}).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("unable to build kubernetes config: %w", err)
	}
	return config, nil
}

func GetKubeClientFromConfig(config *rest.Config, scheme *runtime.Scheme) (client.Client, error) {
	kubeClient, err := client.New(config, client.Options{
		Scheme: scheme,
	})
	if err != nil {
		return nil, fmt.Errorf("unable to build kubernetes client: %w", err)
	}
	return kubeClient, nil
}

func GetKubeClient(scheme *runtime.Scheme) (client.Client, error) {
	config, err := GetRestConfig()
	if err != nil {
		return nil, err
	}
	return GetKubeClientFromConfig(config, scheme)
}
