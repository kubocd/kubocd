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

package cmd

import (
	"context"
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/cmd/kubocd/cmd/helmrepo"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/pck"
	"kubocd/internal/archiveio"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"kubocd/internal/k8sapi"
	"kubocd/internal/misc"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

func init() {
	dumpOciCmd.PersistentFlags().BoolVar(&ociParams.allowInsecureCredentials,
		"allowInsecureCredentials", false, oci.CredentialHelp)
	dumpHrCmd.PersistentFlags().BoolVar(&dumpHrParams.allowInsecureCredentials,
		"allowInsecureCredentials", false, oci.CredentialHelp)
	dumpPackageCmd.PersistentFlags().BoolVar(&dumpPackageParams.sourceOptions.AllowInsecureCredentials,
		"allowInsecureCredentials", false, oci.CredentialHelp)
	ociParams.archiveLimits = registerArchiveFlags(dumpOciCmd)
	dumpHrParams.archiveLimits = registerArchiveFlags(dumpHrCmd)
	dumpPackageParams.sourceOptions.ArchiveLimits = registerArchiveFlags(dumpPackageCmd)

	dumpCmd.AddCommand(dumpOciCmd)
	dumpCmd.AddCommand(dumpHrCmd)
	dumpCmd.AddCommand(dumpPackageCmd)
	dumpCmd.AddCommand(dumpContextCmd)
	dumpCmd.AddCommand(dumpConfigCmd)
}

var dumpParams struct {
	workDir string
}

func init() {
	dumpCmd.PersistentFlags().StringVarP(&dumpParams.workDir, "workDir", "w", "", "working directory. Default to $HOME/.kubocd")

}

var dumpCmd = &cobra.Command{
	Use:   "dump",
	Args:  cobra.NoArgs,
	Short: "Dump resources",
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		// ------------------------------------------- Setup working folder
		if dumpParams.workDir == "" {
			dir, err := os.UserHomeDir()
			if err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "Unable to determine home directory: %v\n", err)
				os.Exit(1)
			}
			dumpParams.workDir = fmt.Sprintf("%s/.kubocd", dir)
		}
	},
}

// ---------------------------------------------------------------------------- dumpOci

var ociParams struct {
	allowInsecureCredentials bool
	archiveLimits            *archiveio.Limits
	insecure                 bool
	anonymous                bool
	chart                    bool
	output                   string
}

func init() {
	dumpOciCmd.PersistentFlags().BoolVarP(&ociParams.insecure, "insecure", "i", false,
		"Use HTTP instead of HTTPS; authentication over HTTP requires --allowInsecureCredentials")
	dumpOciCmd.PersistentFlags().BoolVarP(&ociParams.anonymous, "anonymous", "a", false, "Connect anonymously. To check 'public' image status")
	dumpOciCmd.PersistentFlags().BoolVarP(&ociParams.chart, "chart", "c", false, "unpack charts in output directory")
	dumpOciCmd.PersistentFlags().StringVarP(&ociParams.output, "output", "o", "./.charts", "Output chart directory")

}

var dumpOciCmd = &cobra.Command{
	Use:    "oci repo:version",
	Short:  "Dump OCI metadata",
	Args:   cobra.ExactArgs(1),
	Hidden: true,
	Example: `	Download locally KuboCD OCI helm chart
	$  kubocd dump oci oci://quay.io/kubocd/charts/kubocd-wh:v0.3.0 --chart`,
	Run: func(command *cobra.Command, args []string) {

		err := func() error {
			imageRepo, imageTag, err := misc.DecodeImageUrl(args[0])
			if err != nil {
				return err
			}
			op := &oci.Operation{
				AllowInsecureCredentials: ociParams.allowInsecureCredentials,
				ArchiveLimits:            ociParams.archiveLimits,
				WorkDir:                  dumpParams.workDir,
				ImageRepo:                imageRepo,
				ImageTag:                 imageTag,
				Insecure:                 ociParams.insecure,
				Anonymous:                ociParams.anonymous,
				Chart:                    ociParams.chart,
				Output:                   ociParams.output,
			}
			return oci.DumpOci(op)
		}()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err)
			os.Exit(1)
		}
	},
}

// --------------------------------------------------------------------------- dump helmRepo

var dumpHrParams struct {
	allowInsecureCredentials bool
	archiveLimits            *archiveio.Limits
	output                   string
	chart                    bool
}

func init() {
	dumpHrCmd.PersistentFlags().BoolVarP(&dumpHrParams.chart, "chart", "c", false, "unpack charts in output directory")
	dumpHrCmd.PersistentFlags().StringVarP(&dumpHrParams.output, "output", "o", "./.charts", "Output chart directory")
}

var dumpHrCmd = &cobra.Command{
	Use:     "helmRepository repoUrl [chartName [version]]",
	Short:   "Dump helm chart",
	Args:    cobra.RangeArgs(1, 3),
	Aliases: []string{"hr", "HelmRepository", "helmrepository", "helmRepo", "HelmRepo", "helmrepo"},
	Example: `	List charts from helm repositories
	$ kubocd dump helmRepository https://stefanprodan.github.io/podinfo

	List all versions for a chart
	$ kubocd dump helmRepository https://stefanprodan.github.io/podinfo podinfo

	View chart information
	$ kubocd dump helmRepository https://stefanprodan.github.io/podinfo podinfo 6.8.0
	
	Download locally the chart
	$ kubocd dump helmRepository https://stefanprodan.github.io/podinfo podinfo 6.8.0 --chart`,

	Run: func(command *cobra.Command, args []string) {
		err := func() error {
			if dumpHrParams.chart && dumpHrParams.output == "" {
				return fmt.Errorf("--output is required when --charts is specified")
			}
			op := &helmrepo.Operation{
				AllowInsecureCredentials: dumpHrParams.allowInsecureCredentials,
				ArchiveLimits:            dumpHrParams.archiveLimits,
				WorkDir:                  dumpParams.workDir,
				RepoUrl:                  args[0],
				Output:                   dumpHrParams.output,
				Chart:                    dumpHrParams.chart,
			}
			if len(args) > 1 {
				op.ChartName = args[1]
			}
			if len(args) > 2 {
				op.ChartVersion = args[2]
			}
			return helmrepo.DumpHelmRepo(op)
		}()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err)
			os.Exit(1)
		}
	},
}

// --------------------------------------------------------------------------------- dump package

var dumpPackageParams struct {
	sourceOptions cmn.SourceOptions
	output        string
	insecure      bool
	anonymous     bool
	charts        bool
}

func init() {
	dumpPackageCmd.PersistentFlags().BoolVar(&dumpPackageParams.sourceOptions.AllowExternalLinks,
		"allowExternalLinks", false,
		"Allow Git and local charts to read files and file:// dependencies outside their source root; "+
			"special files remain refused.")
	dumpPackageCmd.PersistentFlags().BoolVarP(&dumpPackageParams.insecure, "insecure", "i", false,
		"Use HTTP instead of HTTPS; authentication over HTTP requires --allowInsecureCredentials")
	dumpPackageCmd.PersistentFlags().BoolVarP(&dumpPackageParams.anonymous, "anonymous", "a", false, "Connect anonymously to the registry. To check 'public' image status")
	dumpPackageCmd.PersistentFlags().BoolVarP(&dumpPackageParams.charts, "charts", "c", false, "unpack charts in output directory")
	dumpPackageCmd.PersistentFlags().StringVarP(&dumpPackageParams.output, "output", "o", "./.dump",
		"Output directory; an empty value prints to stdout (requires --charts=false)")
}

var dumpPackageCmd = &cobra.Command{
	Use:     "package <package.yaml|oci://repo:version>",
	Short:   "Dump KuboCD Package",
	Long:    "Dump KuboCD Package.\n\n" + cmn.ChartSourceHelp,
	Args:    cobra.ExactArgs(1),
	Aliases: []string{"pck", "Package", "Pck", "pack", "Pack"},
	Example: `	Dump package content from an OCI image repository	
	$ kubocd dump package oci://quay.io/kubodoc/packages/podinfo:6.7.1-p01

	Dump package content from a manifest
	$ kubocd dump package podinfo-p01.yaml

	Dump package content from a manifest and fetch Helm charts
	$ kubocd dump package podinfo-p01.yaml --charts`,

	Run: func(command *cobra.Command, args []string) {
		err := func() error {
			output := dumpPackageParams.output
			if dumpPackageParams.charts && dumpPackageParams.output == "" {
				return fmt.Errorf("--output is required when --charts is specified")
			}
			return pck.Dump(args[0], dumpParams.workDir, dumpPackageParams.insecure, dumpPackageParams.anonymous,
				dumpPackageParams.charts, output, dumpPackageParams.sourceOptions)
		}()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err)
			os.Exit(1)
		}

	},
}

// --------------------------------------------------------------------------------- dump context

var dumpContextParams struct {
	contexts           []string
	skipDefaultContext bool
	namespace          string
	kubocdNamespace    string
}

func init() {
	dumpContextCmd.PersistentFlags().BoolVarP(&dumpContextParams.skipDefaultContext, "skipDefaultContext", "", false, "Don't use default context")
	dumpContextCmd.PersistentFlags().StringVarP(&dumpContextParams.namespace, "namespace", "n", "default", "namespace")
	dumpContextCmd.PersistentFlags().StringArrayVarP(&dumpContextParams.contexts, "context", "c", []string{}, "context as 'namespace:name'. May be repeated.")
	dumpContextCmd.PersistentFlags().StringVarP(&dumpContextParams.kubocdNamespace, "kubocdNamespace", "", "kubocd", "The namespace where the kubocd controller is installed in (To fetch configs resources)")
}

var dumpContextCmd = &cobra.Command{
	Use:     "context",
	Short:   "Dump KuboCD context",
	Args:    cobra.NoArgs,
	Aliases: []string{"ctx", "Context", "Ctx"},
	Example: `	Display the context for an application in the default namespace:
	$ kubocd dump context

	Display the context for an application in the project03 namespace:
	$ kubocd dump context --namespace project03

	Aggregate specific contexts:
	$ kubocd dump context --skipDefaultContext --context contexts:cluster --context project01:project01`,

	Run: func(command *cobra.Command, args []string) {
		err := func() error {
			k8sClient, err := k8sapi.GetKubeClient(scheme)
			if err != nil {
				return fmt.Errorf("error getting kubernetes client: %w", err)
			}
			ctx := context.Background()
			// ------------------------------------------------------------------------ handle config
			configStore := configstore.New()
			err = configStore.Init(ctx, k8sClient, dumpContextParams.kubocdNamespace)
			if err != nil {
				return fmt.Errorf("could not fetch config(s): %w", err)
			}
			// ------------------------------------------------------------- Setup context list
			contexts := make([]kv1alpha1.NamespacedName, len(dumpContextParams.contexts))
			for i, context := range dumpContextParams.contexts {
				x := strings.Split(context, ":")
				if len(x) != 2 {
					return fmt.Errorf("invalid context: %s", context)
				}
				contexts[i] = kv1alpha1.NamespacedName{
					Namespace: x[0],
					Name:      x[1],
				}
			}
			// ------------------------------------------------------------Setup a fake release to comply t
			release := &kv1alpha1.Release{
				Spec: kv1alpha1.ReleaseSpec{
					Contexts:           contexts,
					SkipDefaultContext: dumpContextParams.skipDefaultContext,
				},
			}
			release.SetNamespace(dumpContextParams.namespace)
			// --------------------------------------------------------------- compute context
			context, _, err := controller.ComputeContext(ctx, k8sClient, release, configStore, nil)
			if err != nil {
				return fmt.Errorf("could not compute context: %w", err)
			}
			cmn.Dump("", "", context)
			return nil
		}()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err.Error())
			os.Exit(1)
		}
	},
}

// --------------------------------------------------------------------------------- dump config

var dumpConfigParams struct {
	kubocdNamespace string
}

func init() {
	dumpConfigCmd.PersistentFlags().StringVarP(&dumpConfigParams.kubocdNamespace, "kubocdNamespace", "", "kubocd", "The namespace where the kubocd controller is installed in (To fetch configs resources)")
}

var dumpConfigCmd = &cobra.Command{
	Use:     "config",
	Short:   "Dump KuboCD global configuration",
	Args:    cobra.NoArgs,
	Aliases: []string{"Config"},
	Example: `	Display the global KuboCD configuration.
	$ kubocd dump config`,

	Run: func(command *cobra.Command, args []string) {
		err := func() error {
			k8sClient, err := k8sapi.GetKubeClient(scheme)
			if err != nil {
				return fmt.Errorf("error getting kubernetes client: %w", err)
			}
			ctx := context.Background()
			// ------------------------------------------------------------------------ handle config
			configStore := configstore.New()
			err = configStore.Init(ctx, k8sClient, dumpConfigParams.kubocdNamespace)
			if err != nil {
				return fmt.Errorf("could not fetch config(s): %w", err)
			}
			cmn.Dump("", "", configStore.ObjectMap())
			return nil
		}()
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "ERROR: %s\n", err.Error())
			os.Exit(1)
		}
	},
}
