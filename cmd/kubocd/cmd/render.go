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
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	kapi "kubocd/api/v1alpha1"
	"kubocd/cmd/kubocd/cmd/cmn"
	"kubocd/cmd/kubocd/cmd/oci"
	"kubocd/cmd/kubocd/cmd/tgz"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"kubocd/internal/global"
	"kubocd/internal/k8sapi"
	"kubocd/internal/kubopackage"
	"kubocd/internal/misc"
	"kubocd/internal/rolestore"
	"kubocd/internal/tmpl"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	fluxv2 "github.com/fluxcd/helm-controller/api/v2"
	sourcev1 "github.com/fluxcd/source-controller/api/v1"
	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	renderHelmTimeout  = 2 * time.Minute
	maxHelmStdoutBytes = 64 << 20
	maxHelmStderrBytes = 4 << 20
)

var renderParams struct {
	sourceOptions   cmn.SourceOptions
	output          string
	workDir         string
	kubocdNamespace string
	namespace       string
	debug           bool
	trace           bool
	allowDNSLookups bool
	skipVerify      bool

	ociRepositoryOptions controller.OCIRepositoryOptions
}

var renderLog logr.Logger

func init() {
	renderCmd.PersistentFlags().BoolVar(&renderParams.sourceOptions.AllowInsecureCredentials,
		"allowInsecureCredentials", false, oci.CredentialHelp)
	renderParams.sourceOptions.ArchiveLimits = registerArchiveFlags(renderCmd)
	renderCmd.PersistentFlags().BoolVar(&renderParams.sourceOptions.AllowExternalLinks, "allowExternalLinks", false,
		"Allow Git and local charts to read files and file:// dependencies outside their source root; "+
			"special files remain refused.")

	renderCmd.PersistentFlags().BoolVar(&renderParams.ociRepositoryOptions.AllowRedirectVerifyDrop,
		"allowRedirectVerifyDrop", false,
		"Allow a matching packageRedirect without verify to remove Release signature verification.")

	renderCmd.PersistentFlags().BoolVar(&renderParams.ociRepositoryOptions.AllowReleaseInsecureSource,
		"allowReleaseInsecureSource", false,
		"Allow Release package sources to use insecure HTTP without a matching packageRedirect.")

	renderCmd.PersistentFlags().BoolVar(&renderParams.ociRepositoryOptions.RestrictPackageSources,
		"restrictPackageSources", false,
		"Require Release package sources (after packageRedirects) to match Config.spec.allowedPackageSources.")

	renderCmd.PersistentFlags().StringVar(&renderParams.ociRepositoryOptions.ExecutionIdentity,
		"executionIdentity", "",
		"Uniform ServiceAccount name stamped on every generated HelmRelease (empty disables identity pinning).")

	renderCmd.PersistentFlags().StringVarP(&renderParams.output, "output", "o", "./.render",
		"Output directory; an empty value prints top-level dumps to stdout and leaves charts/, modules/ "+
			"and connection append files in the current directory")
	renderCmd.PersistentFlags().StringVarP(&renderParams.workDir, "workDir", "w", "",
		"Working directory (default: temporary directory removed on exit)")
	renderCmd.PersistentFlags().StringVarP(&renderParams.kubocdNamespace, "kubocdNamespace", "", "kubocd", "The namespace where the kubocd controller is installed in (To fetch configs resources)")
	renderCmd.PersistentFlags().StringVarP(&renderParams.namespace, "namespace", "n", "default", "Value to set if release.metadata.namespace is empty")
	renderCmd.PersistentFlags().BoolVar(&renderParams.debug, "debug", false, "Enable debug logging")
	renderCmd.PersistentFlags().BoolVar(&renderParams.trace, "trace", false, "Enable trace logging")
	renderCmd.PersistentFlags().BoolVar(&renderParams.allowDNSLookups, "allowDNSLookups", false,
		"Let the package templates resolve host names with resolveDNS, as the controller option of the same name")
	renderCmd.PersistentFlags().BoolVar(&renderParams.skipVerify, "skipVerify", false,
		"Skip OCI package signature verification when spec.package.verify is set (insecure, prints a warning)")
}

// renderPackageFunctions returns the functions of the package templates,
// under the resolveDNS policy of --allowDNSLookups.
func renderPackageFunctions() tmpl.Functions {
	return tmpl.PackageFunctions(renderParams.allowDNSLookups)
}

var renderCmd = &cobra.Command{
	Use:   "render <Release manifest> [<package manifest>]",
	Short: "Render a KuboCD release",
	Long: "Render a KuboCD release.\n\n" +
		"Note: claim preview relaxes contract oneOf schemas by instance type, " +
		"so contracts with very large or deeply nested oneOf combinators may hit " +
		"roughly half of the controller schema budgets.\n\n" +
		cmn.ChartSourceHelp,
	Args: cobra.RangeArgs(1, 2),
	Example: `	Preview a Release.
	$ render releases/podinfo2-ctx.yaml

	Preview a Release using an alternate package manifest.
	$ kubocd render releases/podinfo1.yaml packages/podinfo-p01.yaml`,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		var err error
		// logger is just used for some functions shared,with the release reconciler. So currently, we hard code mode.
		level := "info"
		if renderParams.debug {
			level = "debug"
		}
		if renderParams.trace {
			level = "trace"
		}
		renderLog, err = misc.HandleLog(&misc.LogConfig{
			Level: level,
			Mode:  "dev",
		})
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Unable to set logging configuration: %v\n", err)
			os.Exit(2)
		}
	},
	Run: func(cmd *cobra.Command, args []string) {
		err := func() error {
			if err := controller.ValidateExecutionIdentity(renderParams.ociRepositoryOptions.ExecutionIdentity); err != nil {
				return err
			}
			renderLog.V(1).Info("Debug mode set")
			renderLog.V(2).Info("Trace mode set")
			output := renderParams.output

			release := &kapi.Release{}
			err := misc.LoadYaml(args[0], release)
			if err != nil {
				return fmt.Errorf("error loading release: %w", err)
			}
			if output != "" {
				if err := misc.ValidateSafeOutputDirName(release.Name); err != nil {
					return fmt.Errorf(
						"error ensuring output file exists: invalid output name: "+
							"must stay a single segment within its trusted parent: %w",
						err,
					)
				}
			}
			if rerr := controller.ValidateReleaseSpecStatic(release); rerr != nil {
				return fmt.Errorf("invalid release: %w", rerr.GetBaseError())
			}
			target, output, err := misc.PrepareOutput(output, release.Name)
			if err != nil {
				return fmt.Errorf("error ensuring output file exists: %w", err)
			}
			defer func() { _ = target.Root.Close() }()
			workDir, cleanupWorkDir, err := cmn.ResolveWorkDir(renderParams.workDir)
			if err != nil {
				return err
			}
			defer cleanupWorkDir()
			work, err := misc.OpenRootedDir(workDir)
			if err != nil {
				return err
			}
			defer func() { _ = work.Root.Close() }()
			if release.Namespace == "" {
				release.Namespace = renderParams.namespace
			}
			k8sClient, err := k8sapi.GetKubeClient(scheme)
			if err != nil {
				return fmt.Errorf("error getting kubernetes client: %w", err)
			}

			// ------------------------------------------------------------------------ handle config
			configStore := configstore.New()
			err = configStore.Init(context.Background(), k8sClient, renderParams.kubocdNamespace)
			if err != nil {
				return fmt.Errorf("could not fetch config(s): %w", err)
			}
			if err := cmn.DumpErr(output, "configs.yaml", configStore.ObjectMap()); err != nil {
				return err
			}

			//------------------------------------------------------------------------- Groom release
			controller.GroomRelease(release, renderLog, configStore)
			if err := cmn.DumpErr(output, "release.yaml", release); err != nil {
				return err
			}

			ociRepository := &sourcev1.OCIRepository{
				TypeMeta: metav1.TypeMeta{
					Kind:       sourcev1.OCIRepositoryKind,
					APIVersion: sourcev1.GroupVersion.String(),
				},
				ObjectMeta: metav1.ObjectMeta{
					Namespace: release.Namespace,
					Name:      fmt.Sprintf(controller.OciRepositoryNameFormat, release.Name),
				},
			}
			err = controller.PopulateOciRepository(ociRepository, release, global.PackageContentMediaType, "extract",
				configStore, renderParams.ociRepositoryOptions)
			if err != nil {
				return fmt.Errorf("could not populate OCI repository: %w", err)
			}

			// ----------------------------------------------------------------------- Retrieve package
			packageFolder := ""
			pkgOriginal := &kubopackage.Package{}
			pkgContainer := &kubopackage.PckContainer{}
			chartsDir, err := target.Child("charts")
			if err != nil {
				return err
			}
			var errorOnContainer error
			if len(args) == 2 {
				err = misc.LoadYaml(args[1], pkgOriginal)
				if err != nil {
					return fmt.Errorf("error loading package: %w", err)
				}
				abs, err := filepath.Abs(args[1])
				if err != nil {
					return fmt.Errorf("error getting absolute path of package: %w", err)
				}
				packageFolder = filepath.Dir(abs)

				// Status is computed right after, to have a groomed version of the package
				errorOnContainer = pkgContainer.SetPackage(pkgOriginal, nil, "0.0.0@sha256:0000000000000000000000000",
					configStore, renderPackageFunctions())
				// Compute status to give the map module->helmChart (Need to fetch helm charts)
				if errorOnContainer == nil {
					if err := fetchRenderCharts(work, target, pkgContainer, packageFolder); err != nil {
						return err
					}
				}

			} else {
				if err := checkRenderVerification(ociRepository, renderParams.skipVerify, os.Stderr); err != nil {
					return err
				}
				op := &oci.Operation{
					AllowInsecureCredentials: renderParams.sourceOptions.AllowInsecureCredentials,
					ArchiveLimits:            renderParams.sourceOptions.ArchiveLimits,
					WorkDir:                  workDir,
					ImageRepo:                strings.TrimPrefix(ociRepository.Spec.URL, "oci://"),
					ImageTag:                 ociReference(ociRepository.Spec.Reference),
					Insecure:                 ociRepository.Spec.Insecure,
					Anonymous:                false,
				}
				archive, err := oci.GetContentFromOci("# ", op, global.PackageContentMediaType)
				if err != nil {
					return fmt.Errorf("error getting OCI content: %w", err)
				}
				renderLog.V(1).Info("OCI fetched successfully", "archive", archive)
				//fmt.Printf("# Fetched OCI image content: %s\n\n", archive)
				archiveName, err := work.Relative(archive)
				if err != nil {
					return err
				}
				status := &kubopackage.Status{}
				if err := readRenderPackageMetadata(work, archiveName, pkgOriginal, status); err != nil {
					return err
				}

				errorOnContainer = pkgContainer.SetPackage(pkgOriginal, status, "0.0.0@sha256:0000000000000000000000000",
					configStore, renderPackageFunctions())
				if errorOnContainer == nil {
					renderLog.V(1).Info("Setting package in pkgContainer OK")
					if err := extractRenderPackage(work, archiveName, target, pkgContainer.Package, status); err != nil {
						return err
					}
				}

			}
			cmn.SanitizePackageURLCredentials(pkgOriginal)
			cmn.SanitizePackageURLCredentials(pkgContainer.Package)
			for _, item := range []struct {
				name string
				val  interface{}
			}{
				{"package.yaml", pkgContainer.Package},
				{"default-parameters.yaml", pkgContainer.DefaultParameters},
				{"default-context.yaml", pkgContainer.DefaultContext},
			} {
				if err := cmn.DumpErr(output, item.name, item.val); err != nil {
					return err
				}
			}

			// We better to stop AFTER dump, to ease error solving
			if errorOnContainer != nil {
				return fmt.Errorf("error while storing package in cache: %w", errorOnContainer)
			}
			if err := cmn.DumpErr(output, "status.yaml", pkgContainer.Status); err != nil {
				return err
			}

			// ------------------------------------------------------------------------ handle context
			kcontext, contextList, err := controller.ComputeContext(context.Background(), k8sClient, release, configStore, pkgContainer.DefaultContext)
			if err != nil {
				return fmt.Errorf("could not compute context: %w", err)
			}
			if err := cmn.DumpErr(output, "context.yaml", kcontext); err != nil {
				return err
			}
			err = pkgContainer.ValidateContext(kcontext)
			if err != nil {
				return fmt.Errorf("could not validate context: %w", err)
			}
			// ----------------------------------------------------------------------- Handle parameters
			parameters, err := controller.HandleParameters(release, kcontext, configStore, pkgContainer)
			if err != nil {
				return err
			}
			if err := cmn.DumpErr(output, "parameters.yaml", parameters); err != nil {
				return err
			}

			// -------------------------------------------------------------------- Build model without input
			model, err := controller.BuildModel(kcontext, parameters, release, configStore)
			if err != nil {
				return err
			}

			// -------------------------------------------------------------------- Render inputs
			inputsRendered, err := pkgContainer.Package.RenderInputs(model, release.Namespace)
			if err != nil {
				return err
			}
			if err := cmn.DumpErr(output, "inputs.yaml", inputsRendered); err != nil {
				return err
			}
			// ------------------------------- Inputs of the connection parameters and of the claims, as the controller does
			inputs := inputsRendered
			generatedInputs, refBindings, err := controller.GenerateRefInputs(pkgContainer.ParamConnectionDecls,
				pkgContainer.ContextConnectionDecls, parameters, kcontext, release.Namespace, inputs)
			if err != nil {
				return err
			}
			inputs = append(inputs, generatedInputs...)
			claims, err := controller.PreviewClaims(context.Background(), k8sClient, release, pkgContainer.ParamClaimDecls,
				parameters, inputs, configStore.GetTrustedRoleNamespaces()...)
			if err != nil {
				return err
			}
			if err := cmn.DumpErr(output, "claims.yaml", claims.Previews); err != nil {
				return err
			}
			inputs = append(inputs, claims.Inputs...)
			refBindings = append(refBindings, claims.Bindings...)
			// -------------------------------------------------------------------- Enrich model with inputs
			helper := &buildInputModelHelper{
				Client: k8sClient,
			}

			buildInputModelResult, err := controller.BuildInputModel(context.Background(), helper, release.Namespace, inputs)
			if err != nil {
				return err
			}
			if err := cmn.DumpErr(
				output, "watchedInputConnections.yaml", buildInputModelResult.WatchedInputConnections,
			); err != nil {
				return err
			}
			if len(buildInputModelResult.Messages) > 0 {
				return fmt.Errorf("missing connection(s):\n  %s", strings.Join(buildInputModelResult.Messages, "\n  "))
			}
			maps.Copy(buildInputModelResult.InputModel, claims.Values)
			err = controller.ApplyRefBindings(refBindings, buildInputModelResult.InputModel, parameters, kcontext)
			if err != nil {
				return err
			}
			model["Inputs"] = buildInputModelResult.InputModel
			model["InputLists"] = buildInputModelResult.InputListModel
			// -------------------------------------------------------------------- Render all values

			if err := cmn.DumpErr(output, "model.yaml", model); err != nil {
				return err
			}
			rendered, err := pkgContainer.Package.Render(model, release)
			if err != nil {
				return fmt.Errorf("could not render package: %w", err)
			}
			if err := controller.ValidateOutputAllowedNamespacesAgainstOutputs(release, rendered.Outputs); err != nil {
				return err
			}
			if err := controller.ValidateReleaseDerivedPackageNames(release, pkgContainer.Package); err != nil {
				return err
			}
			rendered.Inputs = inputsRendered // Just for the dump.
			roles := misc.RemoveDuplicates(append(rendered.Roles, release.Spec.Roles...))
			if err := rolestore.ValidateRoleList("roles", roles, rolestore.MaxReleaseRoles); err != nil {
				return err
			}
			dependencies := misc.RemoveDuplicates(append(rendered.Dependencies, release.Spec.Dependencies...))
			if err := rolestore.ValidateRoleList("dependencies", dependencies, rolestore.MaxReleaseDependencies); err != nil {
				return err
			}
			for _, item := range []struct {
				name string
				val  interface{}
			}{
				{"rendered.yaml", rendered},
				{"roles.yaml", roles},
				{"dependencies.yaml", dependencies},
				{"ociRepository.yaml", ociRepository},
				{"usage.txt", rendered.Usage},
			} {
				if err := cmn.DumpErr(output, item.name, item.val); err != nil {
					return err
				}
			}

			// -------------------------------------------------------------------------Generate Helm repository
			helmRepositoryName := fmt.Sprintf(controller.HelmRepositoryNameFormat, release.Name)
			helmRepositoryNamespace := release.Namespace
			helmRepository := &sourcev1.HelmRepository{
				TypeMeta: metav1.TypeMeta{
					APIVersion: sourcev1.GroupVersion.String(),
					Kind:       sourcev1.HelmRepositoryKind,
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      helmRepositoryName,
					Namespace: helmRepositoryNamespace,
				},
			}
			helmRepositoryPath := path.Join("hr", release.Namespace, release.Name)
			repoUrl := fmt.Sprintf("http://%s/%s", "HelmRepoAdvAddr", helmRepositoryPath)
			controller.PopulateHelmRepository(helmRepository, release, repoUrl)
			if err := cmn.DumpErr(output, "helmRepository.yaml", helmRepository); err != nil {
				return err
			}

			// ---------------------------------------------------------------------- Generate stuff by module
			err = previewModulesAt(target, chartsDir, release, pkgContainer, rendered, helmRepositoryName, configStore,
				renderParams.ociRepositoryOptions.ExecutionIdentity, runHelm, os.Stderr)
			if err != nil {
				return err
			}
			// --------------------------------------------------------------------- Generate output connections
			for idx, outputRendered := range rendered.Outputs {
				allowedNamespaces, err := kapi.NormalizeAllowedNamespaces(release.Spec.OutputAllowedNamespaces[outputRendered.Name])
				if err != nil {
					return fmt.Errorf("output[%d]: %w", idx, err)
				}
				connection := &kapi.Connection{
					TypeMeta: metav1.TypeMeta{
						APIVersion: kapi.GroupVersion.String(),
						Kind:       string(kapi.KindConnection),
					},
					ObjectMeta: metav1.ObjectMeta{
						Namespace: release.Namespace,
						Name:      controller.BuildConnectionName(release.Name, outputRendered.Name),
					},
				}
				if err := controller.PopulateConnection(connection, outputRendered, allowedNamespaces); err != nil {
					return fmt.Errorf("output[%d]: %w", idx, err)
				}
				if err := cmn.DumpAppend(target, "outputConnections.yaml", connection); err != nil {
					return fmt.Errorf("output[%d]: could not append connection: %w", idx, err)
				}
			}

			// ---------------------------------------------------------------------- display relevant context
			fmt.Printf("Contexts: %s\n", misc.FlattenNamespacedNames(contextList))
			return nil
		}()
		if err != nil {
			cmn.PrintCLIError(err)
			os.Exit(1)
		}
	},
}

// helmCommand runs helm with args, and returns its standard output and its
// standard error.
type helmCommand func(args ...string) (stdout []byte, stderr []byte, err error)

func ociReference(ref *sourcev1.OCIRepositoryRef) string {
	if ref == nil {
		return ""
	}
	if ref.Digest != "" {
		return ref.Digest
	}
	return ref.Tag
}

// checkRenderVerification fails closed when ociRepository requires signature verification
// unless skipVerify is explicitly enabled, in which case a warning is printed to warnOut.
func checkRenderVerification(ociRepository *sourcev1.OCIRepository, skipVerify bool, warnOut io.Writer) error {
	if ociRepository == nil || ociRepository.Spec.Verify == nil {
		return nil
	}
	if !skipVerify {
		return fmt.Errorf("release requires OCI signature verification (spec.package.verify is set), " +
			"which 'kubocd render' does not perform: re-run with --skipVerify to preview without signature verification")
	}
	ref := ociReference(ociRepository.Spec.Reference)
	sep := ":"
	if strings.Contains(ref, ":") {
		sep = "@"
	}
	_, _ = fmt.Fprintf(warnOut,
		"WARNING: skipping OCI signature verification for %s%s%s (--skipVerify)\n",
		misc.SanitizePrintableText(ociRepository.Spec.URL), sep, misc.SanitizePrintableText(ref))
	return nil
}

var errSubprocessOutputLimit = errors.New("subprocess output exceeded limit")

type limitedSubprocessBuffer struct {
	buf      bytes.Buffer
	limit    int
	exceeded bool
	cancel   context.CancelFunc
}

func (b *limitedSubprocessBuffer) Write(p []byte) (int, error) {
	rem := b.limit - b.buf.Len()
	if len(p) > rem {
		if rem > 0 {
			_, _ = b.buf.Write(p[:rem])
		}
		b.exceeded = true
		if b.cancel != nil {
			b.cancel()
		}
		return 0, errSubprocessOutputLimit
	}
	return b.buf.Write(p)
}

// runHelm runs the helm found on the PATH with an explicit execution timeout
// and bounded stdout (64 MiB) and stderr (4 MiB) buffers.
func runHelm(args ...string) ([]byte, []byte, error) {
	return runHelmWithLimits(renderHelmTimeout, maxHelmStdoutBytes, maxHelmStderrBytes, args...)
}

func runHelmWithLimits(timeout time.Duration, maxStdout, maxStderr int, args ...string) ([]byte, []byte, error) {
	env, cleanup, err := cmn.IsolatedHelmEnv("kubocd-helm-tpl-*", false)
	if err != nil {
		return nil, nil, err
	}
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stdout := &limitedSubprocessBuffer{limit: maxStdout, cancel: cancel}
	stderr := &limitedSubprocessBuffer{limit: maxStderr, cancel: cancel}
	command := exec.CommandContext(ctx, "helm", args...)
	command.Env = env
	command.Stdout = stdout
	command.Stderr = stderr
	err = command.Run()
	if stdout.exceeded {
		return nil, stderr.buf.Bytes(), fmt.Errorf("helm stdout exceeded limit of %d bytes", maxStdout)
	}
	if stderr.exceeded {
		return nil, stderr.buf.Bytes(), fmt.Errorf("helm stderr exceeded limit of %d bytes", maxStderr)
	}
	return stdout.buf.Bytes(), stderr.buf.Bytes(), err
}

// fluxReleaseName returns the name under which helm-controller installs
// helmRelease, matching controller.TruncateFluxReleaseName.
func fluxReleaseName(helmRelease *fluxv2.HelmRelease) string {
	return controller.TruncateFluxReleaseName(helmRelease.GetReleaseName())
}

// previewModules writes, for each enabled module of the package, in
// <output>/modules/<module>: the HelmRelease that the controller builds, the
// values of its spec, and the manifests that helm renders from the chart with
// these values, in the namespace and under the release name where Flux
// installs that HelmRelease. When helm succeeds, what it writes on its
// standard error goes to diagnostics. When it fails, both of its outputs are
// printed with the command.
func previewModules(output string, chartsDir string, release *kapi.Release, pkgContainer *kubopackage.PckContainer,
	rendered *kubopackage.Rendered, helmRepositoryName string, configStore configstore.ConfigStore,
	helm helmCommand, diagnostics io.Writer) error {
	target, err := misc.OpenRootedDir(output)
	if err != nil {
		return err
	}
	defer func() { _ = target.Root.Close() }()
	relative, err := target.Relative(chartsDir)
	if err != nil {
		return err
	}
	charts, err := target.Child(relative)
	if err != nil {
		return err
	}
	return previewModulesAt(target, charts, release, pkgContainer, rendered, helmRepositoryName, configStore,
		renderParams.ociRepositoryOptions.ExecutionIdentity, helm, diagnostics)
}

func previewModulesAt(output, chartsDir misc.RootedDir, release *kapi.Release, pkgContainer *kubopackage.PckContainer,
	rendered *kubopackage.Rendered, helmRepositoryName string, configStore configstore.ConfigStore,
	executionIdentity string, helm helmCommand, diagnostics io.Writer) error {
	modules, err := output.Child("modules")
	if err != nil {
		return err
	}
	helmReleaseNameByModuleName := make(map[string]string)
	for _, module := range pkgContainer.Package.Modules {
		helmReleaseNameByModuleName[module.Name] = controller.BuildHelmReleaseName(release.Name, module.Name)
	}
	for _, module := range pkgContainer.Package.Modules {
		if !rendered.ModuleRenderedByName[module.Name].Enabled {
			continue
		}
		if err := misc.ValidateSafePathSegment(module.Name); err != nil {
			return fmt.Errorf("invalid module name: must stay a single segment within its trusted parent: %w", err)
		}
		destination, err := misc.PrepareDir(modules, module.Name)
		if err != nil {
			return fmt.Errorf("could not ensure empty manifests folder: %w", err)
		}
		out := destination.Path()
		helmRelease := &fluxv2.HelmRelease{
			TypeMeta: metav1.TypeMeta{
				APIVersion: fluxv2.GroupVersion.String(),
				Kind:       fluxv2.HelmReleaseKind,
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      controller.BuildHelmReleaseName(release.Name, module.Name),
				Namespace: release.Namespace,
			},
		}
		err = controller.PopulateHelmRelease(helmRelease, release, pkgContainer, rendered, helmRepositoryName, module,
			helmReleaseNameByModuleName, configStore, executionIdentity)
		if err != nil {
			return fmt.Errorf("could not build helm release for module %s: %w", module.Name, err)
		}
		if err := cmn.DumpErr(out, "helmRelease.yaml", helmRelease); err != nil {
			return err
		}
		values := helmRelease.GetValues()
		if values == nil {
			values = map[string]interface{}{}
		}
		if err := cmn.DumpErr(out, "values.yaml", values); err != nil {
			return err
		}

		chartDir, err := chartsDir.Child(module.Name)
		if err != nil {
			return err
		}
		if err := validatePreviewChart(chartDir); err != nil {
			return err
		}
		chartFolder, err := digFolderAt(chartDir, "Chart.yaml")
		if err != nil {
			return fmt.Errorf("could not determine chart folder: %w", err)
		}
		releaseNS := helmRelease.GetReleaseNamespace()
		if err := validateHelmNamespace(releaseNS); err != nil {
			return fmt.Errorf("module %s: %w", module.Name, err)
		}
		releaseName := fluxReleaseName(helmRelease)
		if err := validateHelmReleaseName(releaseName); err != nil {
			return fmt.Errorf("module %s: %w", module.Name, err)
		}
		if chartFolder == "" || strings.HasPrefix(chartFolder, "-") {
			return fmt.Errorf("module %s: invalid chart folder path %q", module.Name, chartFolder)
		}
		valuesFile := path.Join(out, "values.yaml")
		args := []string{"template", "-n", releaseNS, "--values", valuesFile, "--", releaseName, chartFolder}
		manifests, messages, err := helm(args...)
		if len(messages) > 0 {
			if writeErr := destination.WriteFile("helm-error.log", messages, 0o600); writeErr != nil {
				return fmt.Errorf("could not write helm diagnostics log for module %s: %w", module.Name, writeErr)
			}
		}
		if err != nil {
			if len(messages) > 0 {
				_, _ = fmt.Fprintf(diagnostics, "helm template failed for module %s, details written to %s\n",
					module.Name, filepath.Join(out, "helm-error.log"))
			}
			return fmt.Errorf("failed to generate manifest: %w", err)
		}
		if err := cmn.DumpTxtErr(out, "manifests.yaml", string(manifests)); err != nil {
			return err
		}
	}
	return nil
}

func validateHelmNamespace(ns string) error {
	if ns == "" || strings.HasPrefix(ns, "-") || len(validation.IsDNS1123Label(ns)) > 0 {
		return fmt.Errorf("invalid Helm target namespace %q", ns)
	}
	return nil
}

func validateHelmReleaseName(name string) error {
	if name == "" || len(name) > 53 || strings.HasPrefix(name, "-") || len(validation.IsDNS1123Subdomain(name)) > 0 {
		return fmt.Errorf("invalid Helm release name %q", name)
	}
	return nil
}

func DigFolderForFile(inFolder string, lookedUpFile string) (string, error) {
	root, err := misc.OpenRootedDir(inFolder)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Root.Close() }()
	return digFolderAt(root, lookedUpFile)
}

func validatePreviewChart(folder misc.RootedDir) error {
	entries, err := folder.ReadDir(".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			child, err := folder.Child(entry.Name())
			if err != nil {
				return err
			}
			if err := validatePreviewChart(child); err != nil {
				return err
			}
		} else if !entry.Type().IsRegular() {
			return fmt.Errorf("path %q is not a regular file", filepath.Join(folder.Rel, entry.Name()))
		}
	}
	return nil
}

func digFolderAt(folder misc.RootedDir, lookedUpFile string) (string, error) {
	queue := []misc.RootedDir{folder}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		entries, err := cur.ReadDir(".")
		if err != nil {
			return "", err
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("path %q is not a regular file", entry.Name())
			}
			if !entry.IsDir() && entry.Name() == lookedUpFile {
				f, err := cur.OpenRegular(entry.Name())
				if err != nil {
					return "", err
				}
				if err := f.Close(); err != nil {
					return "", err
				}
				return cur.Path(), nil
			}
		}
		for _, entry := range entries {
			if entry.IsDir() {
				child, err := cur.Child(entry.Name())
				if err != nil {
					return "", err
				}
				queue = append(queue, child)
			}
		}
	}
	return "", nil
}

type buildInputModelHelper struct {
	client.Client
}

var _ controller.BuildInputModelHelper = &buildInputModelHelper{}

func (h *buildInputModelHelper) FindConnectionsFromContract(ctx context.Context, namespace string, contract string) ([]kapi.Connection, controller.ReconcileError) {
	// No field indexer is configured for the render command, so we list all connections
	// in the namespace and filter on the contract
	connections := kapi.ConnectionList{}
	err := h.List(ctx, &connections, &client.ListOptions{Namespace: namespace})
	if err != nil {
		return nil, controller.NewReconcileError(fmt.Errorf("FindConnectionsFromContract(): unable to list connections: %w", err), false, "")
	}
	result := make([]kapi.Connection, 0, len(connections.Items))
	for _, connection := range connections.Items {
		if connection.Spec.Contract == contract {
			result = append(result, connection)
		}
	}
	return result, nil
}

func (h *buildInputModelHelper) FindOutputConnectionsFromRelease(
	ctx context.Context, release *kapi.Release,
) ([]kapi.Connection, controller.ReconcileError) {
	// No field indexer is configured for the render command, so we list all connections
	// in the release namespace and filter by controller owner reference.
	connections := kapi.ConnectionList{}
	err := h.List(ctx, &connections, &client.ListOptions{Namespace: release.Namespace})
	if err != nil {
		return nil, controller.NewReconcileError(fmt.Errorf("FindOutputConnectionFromRelease(): unable to list connections: %w", err), false, "")
	}
	result := make([]kapi.Connection, 0, len(connections.Items))
	for i := range connections.Items {
		if metav1.IsControlledBy(&connections.Items[i], release) {
			result = append(result, connections.Items[i])
		}
	}
	return result, nil
}

func fetchRenderCharts(work, target misc.RootedDir, container *kubopackage.PckContainer, packageFolder string) error {
	assembly, err := misc.PrepareDir(work, "assembly")
	if err != nil {
		return fmt.Errorf("error ensuring assembly path: %w", err)
	}
	_, container.Status, err = cmn.FetchArchivesAt("", container.Package, assembly, work, packageFolder,
		renderParams.sourceOptions)
	if err != nil {
		return fmt.Errorf("could not fetch package archive: %w", err)
	}
	return cmn.ExtractPackageCharts(assembly, target, container.Status, renderParams.sourceOptions.ArchiveLimits)
}

func readRenderPackageMetadata(work misc.RootedDir, archiveName string,
	original *kubopackage.Package, status *kubopackage.Status) error {
	if err := tgz.UnmarshalDataAt(work, archiveName, "original.yaml", original,
		renderParams.sourceOptions.ArchiveLimits); err != nil {
		return fmt.Errorf("error unmarshalling OCI content (original.yaml): %w", err)
	}
	renderLog.V(1).Info("Unmarshalled original.yaml")
	if err := tgz.UnmarshalDataAt(work, archiveName, "status.yaml", status,
		renderParams.sourceOptions.ArchiveLimits); err != nil {
		return fmt.Errorf("error unmarshalling OCI content (status.yaml): %w", err)
	}
	renderLog.V(1).Info("Unmarshalled status.yaml")
	return nil
}

func extractRenderPackage(work misc.RootedDir, archiveName string,
	target misc.RootedDir, pkg *kubopackage.Package, status *kubopackage.Status) error {
	manifest, err := misc.PrepareDir(work, "manifest.tar")
	if err != nil {
		return err
	}
	if err := tgz.ExtractAllAt(work, archiveName, manifest, renderParams.sourceOptions.ArchiveLimits); err != nil {
		return err
	}
	var allowed map[string]bool
	if pkg != nil {
		allowed = make(map[string]bool, len(pkg.Modules))
		for _, m := range pkg.Modules {
			if m != nil && m.Name != "" {
				allowed[m.Name] = true
			}
		}
	}
	return cmn.ExtractPackageChartsForModules(manifest, target, status, allowed, renderParams.sourceOptions.ArchiveLimits)
}
