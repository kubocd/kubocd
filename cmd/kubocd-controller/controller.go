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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/cache"
	"kubocd/internal/configstore"
	"kubocd/internal/controller"
	"kubocd/internal/global"
	"kubocd/internal/k8sapi"
	"kubocd/internal/misc"
	"kubocd/internal/rolestore"
	"math"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcache "sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

var controllerRootLog logr.Logger

var controllerParams struct {
	logConfig misc.LogConfig

	probeAddr            string
	enableLeaderElection bool
	enableHTTP2          bool

	metricsAddr     string
	secureMetrics   bool
	metricsCertPath string
	metricsCertName string
	metricsCertKey  string

	rootDataFolder            string
	sourceControllerOverride  string
	helmRepoAdvAddr           string
	helmRepoBindAddr          string
	helmRepoReadHeaderTimeout time.Duration
	helmRepoIdleTimeout       time.Duration

	allowDNSLookups                 bool
	allowDebugDumps                 bool
	allowLeaderElectWithChartServer bool

	packageLimits           controller.PackageLimits
	maxCachedPackages       int
	maxCachedPackagesSize   int64
	maxServerPublishedBytes int64

	featureGates []string
	// Resolved from featureGates by PersistentPreRun. Always hold an entry for each known gate.
	gates map[string]bool

	ociRepositoryOptions controller.OCIRepositoryOptions
}

func newReleaseReconciler(mgr ctrl.Manager, packageFetcher *controller.PackageFetcher, serverRoot string,
	theConfigStore configstore.ConfigStore, roleStore rolestore.RoleStore,
	myPodNamespace string, configPublished chan<- event.GenericEvent) *controller.ReleaseReconciler {
	return &controller.ReleaseReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		//nolint:staticcheck // ReleaseReconciler uses record.EventRecorder for core/v1 events.
		EventRecorder:   mgr.GetEventRecorderFor("release"),
		Logger:          controllerRootLog.WithName("ReleaseReconciler"),
		Fetcher:         packageFetcher,
		ServerRoot:      serverRoot,
		HelmRepoAdvAddr: controllerParams.helmRepoAdvAddr,
		PackageCache: cache.NewCache(time.Second*60, controllerParams.maxCachedPackages,
			controllerParams.maxCachedPackagesSize, controllerRootLog.WithName("PackageCache")),
		ConfigStore:             theConfigStore,
		RoleStore:               roleStore,
		SeedRoleStore:           true,
		SeedConfigStore:         true,
		MyPodNamespace:          myPodNamespace,
		ConfigPublished:         configPublished,
		AllowDNSLookups:         controllerParams.allowDNSLookups,
		AllowDebugDumps:         controllerParams.allowDebugDumps,
		ConnectionsGate:         controllerParams.gates[featureGateConnections],
		OCIRepositoryOptions:    controllerParams.ociRepositoryOptions,
		MaxServerPublishedBytes: controllerParams.maxServerPublishedBytes,
	}
}

// WARNING: All features behind a gate are EXPERIMENTAL. Their resources, fields and behavior may change, or be
// removed, in any future release without prior notice and without a migration path.

const featureGateConnections = "connections"

var knownFeatureGates = []string{featureGateConnections}

// parseFeatureGates convert the '--featureGates' entries ('<name>=<bool>') in a map, with all known gates defined.
func parseFeatureGates(entries []string) (map[string]bool, error) {
	gates := make(map[string]bool, len(knownFeatureGates))
	for _, name := range knownFeatureGates {
		gates[name] = false
	}
	for _, entry := range entries {
		name, value, found := strings.Cut(entry, "=")
		if !found {
			return nil, fmt.Errorf("invalid feature gate '%s': expected '<name>=true|false'", entry)
		}
		if _, ok := gates[name]; !ok {
			return nil, fmt.Errorf("unknown feature gate '%s'. Valid names are: %s", name, strings.Join(knownFeatureGates, ", "))
		}
		enabled, err := strconv.ParseBool(value)
		if err != nil {
			return nil, fmt.Errorf("invalid value '%s' for feature gate '%s': expected true or false", value, name)
		}
		gates[name] = enabled
	}
	return gates, nil
}

func init() {
	controllerCmd.PersistentFlags().BoolVar(&controllerParams.ociRepositoryOptions.AllowRedirectVerifyDrop,
		"allowRedirectVerifyDrop", false,
		"Allow a matching packageRedirect without verify to remove Release signature verification.")

	controllerCmd.PersistentFlags().BoolVar(&controllerParams.ociRepositoryOptions.AllowReleaseInsecureSource,
		"allowReleaseInsecureSource", false,
		"Allow Release package sources to use insecure HTTP without a matching packageRedirect.")

	controllerCmd.PersistentFlags().BoolVar(&controllerParams.ociRepositoryOptions.RestrictPackageSources,
		"restrictPackageSources", false,
		"Restrict Release OCI package repositories to Config.spec.allowedPackageSources (fail-closed when empty).")

	controllerCmd.PersistentFlags().StringVar(&controllerParams.ociRepositoryOptions.ExecutionIdentity,
		"executionIdentity", "",
		"Uniform ServiceAccount name stamped on every generated HelmRelease (empty disables identity pinning).")

	controllerCmd.PersistentFlags().StringVar(&controllerParams.logConfig.Level, "logLevel", "INFO", "Log level")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.logConfig.Mode, "logMode", "dev", "Log mode: 'dev' or 'json'")

	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.probeAddr, "healthProbeBindAddress", ":8081",
		"The address the probe endpoint binds to.")
	controllerCmd.PersistentFlags().BoolVar(
		&controllerParams.enableLeaderElection, "leaderElect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	controllerCmd.PersistentFlags().BoolVar(
		&controllerParams.enableHTTP2, "enableHttp2", false,
		"If set, HTTP/2 will be enabled for the metrics server")

	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.metricsAddr, "metricsBindAddress", "0",
		"The address the metrics endpoint binds to. Use :8443 for HTTPS or :8080 for HTTP, "+
			"or leave as 0 to disable the metrics service.")
	controllerCmd.PersistentFlags().BoolVar(
		&controllerParams.secureMetrics, "metricsSecure", true,
		"If set, the metrics endpoint is served securely via HTTPS. "+
			"Use --metricsSecure=false to use HTTP instead.")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.metricsCertPath, "metricsCertPath", "",
		"The directory that contains the metrics server certificate.")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.metricsCertName, "metricsCertName", "tls.crt",
		"The name of the metrics server certificate file.")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.metricsCertKey, "metricsCertKey", "tls.key",
		"The name of the metrics server key file.")

	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.rootDataFolder, "rootDataFolder", "/works", "Root data folder")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.sourceControllerOverride, "sourceControllerOverride", "",
		"Override source controller fetch entry point. In the form <X.X.X.X:PORT")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.helmRepoAdvAddr, "helmRepoAdvAddr", "",
		"The advertised network address of our helm repository file server.")
	controllerCmd.PersistentFlags().StringVar(
		&controllerParams.helmRepoBindAddr, "helmRepoBindAddr", ":9090",
		"The address the static helm repository server binds to.")
	controllerCmd.PersistentFlags().DurationVar(&controllerParams.helmRepoReadHeaderTimeout,
		"helmRepoReadHeaderTimeout", 5*time.Second,
		"Maximum time to read the headers of a chart request. 0 disables the limit.")
	controllerCmd.PersistentFlags().DurationVar(&controllerParams.helmRepoIdleTimeout,
		"helmRepoIdleTimeout", 60*time.Second,
		"Maximum idle time between chart requests on a keep-alive connection. 0 disables the limit.")

	controllerCmd.PersistentFlags().BoolVar(&controllerParams.allowDNSLookups, "allowDNSLookups", false,
		"Let the templates of all packages resolve host names with resolveDNS. Release parameters never can.")
	controllerCmd.PersistentFlags().BoolVar(&controllerParams.allowDebugDumps, "allowDebugDumps", false,
		"Allow Release.spec.debug.dumpContext and dumpParameters to write resolved data into Release.status.")
	controllerCmd.PersistentFlags().BoolVar(
		&controllerParams.allowLeaderElectWithChartServer, "allowLeaderElectWithChartServer", false,
		"Allow --leaderElect=true while the internal HTTP chart server is active.")

	controllerCmd.PersistentFlags().Int64Var(&controllerParams.packageLimits.ArtifactSize, "maxPackageArtifactSize",
		controller.DefaultPackageLimits.ArtifactSize,
		"The most bytes of a package archive, as source-controller serves it. A larger one is refused.")
	controllerCmd.PersistentFlags().Int64Var(&controllerParams.packageLimits.ContentSize, "maxPackageContentSize",
		controller.DefaultPackageLimits.ContentSize,
		"The most bytes that the files of a package archive hold once extracted. More is refused.")
	controllerCmd.PersistentFlags().IntVar(&controllerParams.packageLimits.Entries, "maxPackageEntries",
		controller.DefaultPackageLimits.Entries,
		"The most entries (files, folders, links) of a package archive. More are refused.")
	controllerCmd.PersistentFlags().Int64Var(&controllerParams.packageLimits.ManifestSize, "maxPackageManifestSize",
		controller.DefaultPackageLimits.ManifestSize,
		"The most bytes of the original.yaml of a package, and of its status.yaml. A larger one is refused.")
	controllerCmd.PersistentFlags().IntVar(&controllerParams.maxCachedPackages, "maxCachedPackages", 100,
		"The most packages kept loaded in memory. Beyond, the oldest one is loaded again from its files when needed.")
	controllerCmd.PersistentFlags().Int64Var(&controllerParams.maxCachedPackagesSize, "maxCachedPackagesSize", 4<<20,
		"The most bytes of original.yaml and status.yaml that the packages kept loaded in memory come from.")
	controllerCmd.PersistentFlags().Int64Var(&controllerParams.maxServerPublishedBytes, "maxServerPublishedBytes",
		controller.DefaultMaxServerPublishedBytes,
		"Maximum cumulative bytes of published chart archives and package metadata under the internal chart server.")

	controllerCmd.PersistentFlags().StringSliceVar(&controllerParams.featureGates, "featureGates", nil,
		fmt.Sprintf("Comma separated list of EXPERIMENTAL features to activate, "+
			"as '<name>=true|false'. Valid names: %s", strings.Join(knownFeatureGates, ", ")))
}

//nolint:lll // RBAC markers must be on one line.
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update,namespace=kubocd,roleName=leader-election-role

var controllerCmd = &cobra.Command{
	Use:     "kubocd-controller",
	Short:   "KuboCD Kubernetes controller",
	Version: global.Version,
	Args:    cobra.NoArgs,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		var err error
		controllerRootLog, err = misc.HandleLog(&controllerParams.logConfig)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Unable to load logging configuration: %v\n", err)
			os.Exit(2)
		}
		controllerParams.gates, err = parseFeatureGates(controllerParams.featureGates)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Unable to parse feature gates: %v\n", err)
			os.Exit(2)
		}
		if err := controller.ValidateExecutionIdentity(controllerParams.ociRepositoryOptions.ExecutionIdentity); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Invalid executionIdentity: %v\n", err)
			os.Exit(2)
		}
		if err := controllerParams.packageLimits.Validate(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Invalid package limits: %v\n", err)
			os.Exit(2)
		}
		if controllerParams.maxCachedPackages <= 0 || controllerParams.maxCachedPackagesSize <= 0 ||
			controllerParams.maxCachedPackagesSize > math.MaxInt64/2 {
			_, _ = fmt.Fprintln(os.Stderr, "Invalid package cache: both of its limits must be positive, and not too large")
			os.Exit(2)
		}
		if controllerParams.maxServerPublishedBytes <= 0 || controllerParams.maxServerPublishedBytes > math.MaxInt64/2 {
			_, _ = fmt.Fprintln(os.Stderr, "Invalid maxServerPublishedBytes: must be positive and not too large")
			os.Exit(2)
		}
		if controllerParams.helmRepoReadHeaderTimeout < 0 || controllerParams.helmRepoIdleTimeout < 0 {
			_, _ = fmt.Fprintln(os.Stderr, "Invalid helm repository server timeouts: durations must not be negative")
			os.Exit(2)
		}
	},
	Run: func(cmd *cobra.Command, args []string) {
		var tlsOpts []func(*tls.Config)

		ctrl.SetLogger(controllerRootLog)
		setupLog := ctrl.Log.WithName("setup")

		controllerRootLog.Info("kubocd controller start",
			"version", global.Version, "build", global.BuildTs, "logLevel", controllerParams.logConfig.Level)

		if controllerParams.helmRepoAdvAddr == "" {
			setupLog.Error(nil, "'helmRepoAdvAddr' is required")
			os.Exit(2)
		}
		if err := validateLeaderElectChartServer(
			controllerParams.enableLeaderElection,
			controllerParams.helmRepoBindAddr,
			controllerParams.allowLeaderElectWithChartServer,
		); err != nil {
			setupLog.Error(err, "invalid controller startup flags")
			os.Exit(2)
		}

		myPodNamespace := os.Getenv("MY_POD_NAMESPACE")
		if myPodNamespace == "" {
			setupLog.Error(nil, "'MY_POD_NAMESPACE' environment variable must be set")
			os.Exit(2)
		}

		// if the enable-http2 flag is false (the default), http/2 should be disabled
		// due to its vulnerabilities. More specifically, disabling http/2 will
		// prevent from being vulnerable to the HTTP/2 Stream Cancellation and
		// Rapid Reset CVEs. For more information see:
		// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
		// - https://github.com/advisories/GHSA-4374-p667-p6c8
		disableHTTP2 := func(c *tls.Config) {
			setupLog.Info("disabling http/2")
			c.NextProtos = []string{"http/1.1"}
		}

		if !controllerParams.enableHTTP2 {
			tlsOpts = append(tlsOpts, disableHTTP2)
		}
		// Create watchers for metrics certificates
		var metricsCertWatcher *certwatcher.CertWatcher

		// The Metrics options configure the server. More info:
		// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.0/pkg/metrics/server
		// - https://book.kubebuilder.io/reference/metrics.html
		metricsServerOptions := metricsserver.Options{
			BindAddress:   controllerParams.metricsAddr,
			SecureServing: controllerParams.secureMetrics,
			TLSOpts:       tlsOpts,
		}

		if controllerParams.secureMetrics {
			// FilterProvider is used to protect the metrics endpoint with authn/authz.
			// These configurations ensure that only authorized users and service accounts
			// can access the metrics endpoint. More info:
			// https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.20.0/pkg/metrics/filters#WithAuthenticationAndAuthorization
			metricsServerOptions.FilterProvider = filters.WithAuthenticationAndAuthorization
		}

		// If the certificate is not specified, controller-runtime will automatically
		// generate self-signed certificates for the metrics server. While convenient for development and testing,
		// this setup is not recommended for production.
		if len(controllerParams.metricsCertPath) > 0 {
			setupLog.Info("Initializing metrics certificate watcher using provided certificates",
				"metricsCertPath", controllerParams.metricsCertPath,
				"metricsCertName", controllerParams.metricsCertName,
				"metricsCertKey", controllerParams.metricsCertKey)

			var err error
			metricsCertWatcher, err = certwatcher.New(
				filepath.Join(controllerParams.metricsCertPath, controllerParams.metricsCertName),
				filepath.Join(controllerParams.metricsCertPath, controllerParams.metricsCertKey),
			)
			if err != nil {
				setupLog.Error(err, "to initialize metrics certificate watcher", "error", err)
				os.Exit(1)
			}

			metricsServerOptions.TLSOpts = append(metricsServerOptions.TLSOpts, func(config *tls.Config) {
				config.GetCertificate = metricsCertWatcher.GetCertificate
			})
		}

		mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
			Scheme:                 scheme,
			Metrics:                metricsServerOptions,
			HealthProbeBindAddress: controllerParams.probeAddr,
			LeaderElection:         controllerParams.enableLeaderElection,
			LeaderElectionID:       "26cd80d1.kubocd.kubotal.io",
			Cache: ctrlcache.Options{
				ByObject: map[client.Object]ctrlcache.ByObject{
					&kubocdv1alpha1.Config{}: {
						Namespaces: map[string]ctrlcache.Config{
							myPodNamespace: {},
						},
					},
				},
			},
		})
		if err != nil {
			setupLog.Error(err, "unable to start manager")
			os.Exit(1)
		}

		fetchRetry := 9
		packageFetcher := controller.NewPackageFetcher(controllerParams.packageLimits, fetchRetry,
			controllerParams.sourceControllerOverride)

		serverRoot := path.Join(controllerParams.rootDataFolder, "server")
		if err := cleanStaleServerTempDirs(serverRoot); err != nil {
			setupLog.Error(err, "unable to clean stale chart server staging directories")
			os.Exit(1)
		}

		// We need to set up our own kubeClient, as mgr.GetClient() will not be usable until manager is started
		kubeClient, err := k8sapi.GetKubeClientFromConfig(ctrl.GetConfigOrDie(), scheme)
		if err != nil {
			setupLog.Error(err, "unable to create kube client")
			os.Exit(1)
		}

		theConfigStore := configstore.New()
		err = theConfigStore.Init(context.Background(), kubeClient, myPodNamespace)
		if err != nil {
			setupLog.Error(err, "error while loading config resources")
			os.Exit(1)
		}
		roleStore := rolestore.New(theConfigStore, controllerRootLog.WithName("roleStore"))

		// ---------------------------------------------------------------- EXPERIMENTAL 'connections' feature gate
		// All Connection/Claim/ClusterContract indexes, informers, watches, and reconcilers are
		// registered strictly when the connections feature gate is enabled, keeping default RBAC free of
		// those API groups.
		connectionsEnabled := controllerParams.gates[featureGateConnections]
		if connectionsEnabled {
			controllerRootLog.Info("EXPERIMENTAL feature gate is activated", "gate", featureGateConnections)

			err = mgr.GetFieldIndexer().IndexField(
				context.Background(), &kubocdv1alpha1.Connection{}, controller.ContractIndexOnConnection,
				func(rawObj client.Object) []string {
					connection := rawObj.(*kubocdv1alpha1.Connection)
					return []string{connection.Spec.Contract}
				})
			if err != nil {
				setupLog.Error(err, "Unable to index Connection by Contract")
				os.Exit(1)
			}

			err = mgr.GetFieldIndexer().IndexField(
				context.Background(), &kubocdv1alpha1.Connection{}, controller.ReleaseIndexOnOutputConnection,
				func(rawObj client.Object) []string {
					return controller.OutputConnectionReleaseKeys(rawObj.(*kubocdv1alpha1.Connection))
				})
			if err != nil {
				setupLog.Error(err, "Unable to index Connection by Release")
				os.Exit(1)
			}

			// ----------------------------------------------------------------------- ClusterContract controller setup

			clusterContractReconciler := &controller.ClusterContractReconciler{
				Client: mgr.GetClient(),
				//nolint:staticcheck // ClusterContractReconciler uses record.EventRecorder for core/v1 events.
				EventRecorder: mgr.GetEventRecorderFor("clusterContract"),
				Logger:        controllerRootLog.WithName("clusterContractReconciler"),
			}

			err = ctrl.NewControllerManagedBy(mgr).
				For(&kubocdv1alpha1.ClusterContract{}).
				Named("kubocd-cluster-contract-controller").
				Complete(clusterContractReconciler)
			if err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "clusterContract")
				os.Exit(1)
			}

			// ---------------------------------------------------------------------------- Connection controller setup

			connectionReconciler := &controller.ConnectionReconciler{
				Client: mgr.GetClient(),
				//nolint:staticcheck // ConnectionReconciler uses record.EventRecorder for core/v1 events.
				EventRecorder: mgr.GetEventRecorderFor("connection"),
				Logger:        controllerRootLog.WithName("connectionReconciler"),
			}

			err = ctrl.NewControllerManagedBy(mgr).
				For(&kubocdv1alpha1.Connection{}).
				Named("kubocd-connection-controller").
				Watches(&kubocdv1alpha1.ClusterContract{}, handler.EnqueueRequestsFromMapFunc(
					findConnectionFromContract(mgr.GetClient(), controllerRootLog))).
				Complete(connectionReconciler)
			if err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "connection")
				os.Exit(1)
			}

			// --------------------------------------------------------------------------------- Claim controller setup

			if err := indexClaims(mgr.GetFieldIndexer()); err != nil {
				setupLog.Error(err, "Unable to index Claims")
				os.Exit(1)
			}

			claimReconciler := &controller.ClaimReconciler{
				Client: mgr.GetClient(),
				//nolint:staticcheck // ClaimReconciler uses record.EventRecorder for core/v1 events.
				EventRecorder: mgr.GetEventRecorderFor("claim"),
				Logger:        controllerRootLog.WithName("claimReconciler"),
			}

			err = ctrl.NewControllerManagedBy(mgr).
				For(&kubocdv1alpha1.Claim{}).
				Named("kubocd-claim-controller").
				Watches(&kubocdv1alpha1.Connection{}, handler.EnqueueRequestsFromMapFunc(
					findClaimFromConnection(mgr.GetClient(), controllerRootLog))).
				Watches(&kubocdv1alpha1.ClusterContract{}, handler.EnqueueRequestsFromMapFunc(
					findClaimFromContract(mgr.GetClient(), controllerRootLog))).
				Complete(claimReconciler)
			if err != nil {
				setupLog.Error(err, "unable to create controller", "controller", "claim")
				os.Exit(1)
			}
		}

		// -------------------------------------------------------------------------------------- Config controller setup
		configPublished := make(chan event.GenericEvent, 1)
		configReconciler := &controller.ConfigReconciler{
			Client: mgr.GetClient(),
			//nolint:staticcheck // ConfigReconciler uses record.EventRecorder for core/v1 events.
			EventRecorder:  mgr.GetEventRecorderFor("config"),
			Logger:         controllerRootLog.WithName("ConfigReconciler"),
			ConfigStore:    theConfigStore,
			MyPodNamespace: myPodNamespace,
			Published:      configPublished,
		}

		err = ctrl.NewControllerManagedBy(mgr).
			For(&kubocdv1alpha1.Config{}).
			Named("kubocd-config").
			Complete(configReconciler)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Config")
			os.Exit(1)
		}

		// ------------------------------------------------------------------------------- Release controller setup
		if err := indexReleases(mgr.GetFieldIndexer(), connectionsEnabled); err != nil {
			setupLog.Error(err, "Unable to index the Releases")
			os.Exit(1)
		}

		if controllerParams.allowDNSLookups {
			controllerRootLog.Info("Package templates may resolve host names with resolveDNS")
		}
		releaseReconciler := newReleaseReconciler(
			mgr, packageFetcher, serverRoot, theConfigStore, roleStore, myPodNamespace, configPublished)

		err = releaseController(
			mgr, releaseReconciler, theConfigStore, configPublished, myPodNamespace, connectionsEnabled, controllerRootLog)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Release")
			os.Exit(1)
		}

		// -------------------------------------------------------------------------------------- Context controller setup

		err = mgr.GetFieldIndexer().IndexField(
			context.Background(), &kubocdv1alpha1.Context{}, parentIndexOnChild, func(rawObj client.Object) []string {
				child := rawObj.(*kubocdv1alpha1.Context)
				if len(child.Spec.Parents) > controller.MaxContextParents {
					return nil
				}
				parents := make([]string, len(child.Spec.Parents))
				for i, parent := range child.Spec.Parents {
					ns := parent.Namespace
					if ns == "" {
						ns = child.Namespace
					}
					parents[i] = fmt.Sprintf("%s:%s", ns, parent.Name)
				}
				return parents
			})
		if err != nil {
			setupLog.Error(err, "Unable to index Context by parent Context")
			os.Exit(1)
		}

		contextReconciler := &controller.ContextReconciler{
			Client: mgr.GetClient(),
			//nolint:staticcheck // ContextReconciler uses record.EventRecorder for core/v1 events.
			EventRecorder: mgr.GetEventRecorderFor("context"),
			Logger:        controllerRootLog.WithName("ContextReconciler"),
		}

		err = ctrl.NewControllerManagedBy(mgr).
			For(&kubocdv1alpha1.Context{}).
			Named("kubocd-context").
			Watches(&kubocdv1alpha1.Context{}, handler.EnqueueRequestsFromMapFunc(
				findChildFromParent(mgr.GetClient(), controllerRootLog))).
			Complete(contextReconciler)
		if err != nil {
			setupLog.Error(err, "unable to create controller", "controller", "Context")
			os.Exit(1)
		}

		// ----------------------------------------------------------------------------------------------------
		if metricsCertWatcher != nil {
			setupLog.Info("Adding metrics certificate watcher to manager")
			if err := mgr.Add(metricsCertWatcher); err != nil {
				setupLog.Error(err, "unable to add metrics certificate watcher to manager")
				os.Exit(1)
			}
		}

		var cacheSynced atomic.Bool
		if err := mgr.Add(&cacheSyncRunnable{cache: mgr.GetCache(), synced: &cacheSynced}); err != nil {
			setupLog.Error(err, "unable to add cache sync runnable")
			os.Exit(1)
		}
		if err := mgr.Add(&configStoreSyncRunnable{
			cache:          mgr.GetCache(),
			reader:         mgr.GetClient(),
			configStore:    theConfigStore,
			myPodNamespace: myPodNamespace,
			published:      configPublished,
			logger:         controllerRootLog.WithName("configStoreSync"),
		}); err != nil {
			setupLog.Error(err, "unable to add config store sync runnable")
			os.Exit(1)
		}

		var chartServerReady atomic.Bool
		if controllerParams.helmRepoBindAddr != "0" {
			chartServer := &helmRepoServerRunnable{
				serverRoot:         serverRoot,
				bindAddr:           controllerParams.helmRepoBindAddr,
				readHeaderTimeout:  controllerParams.helmRepoReadHeaderTimeout,
				idleTimeout:        controllerParams.helmRepoIdleTimeout,
				needLeaderElection: controllerParams.enableLeaderElection,
				ready:              &chartServerReady,
				logger:             controllerRootLog.WithName("helmRepositoryServer"),
			}
			if err := mgr.Add(chartServer); err != nil {
				setupLog.Error(err, "unable to add helm repository server runnable")
				os.Exit(1)
			}
		} else {
			chartServerReady.Store(true)
		}

		if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
			setupLog.Error(err, "unable to set up health check")
			os.Exit(1)
		}
		if err := mgr.AddReadyzCheck("cache-sync", func(_ *http.Request) error {
			if !cacheSynced.Load() {
				return errors.New("informer cache not synced")
			}
			return nil
		}); err != nil {
			setupLog.Error(err, "unable to set up cache-sync ready check")
			os.Exit(1)
		}
		if controllerParams.helmRepoBindAddr != "0" && !controllerParams.enableLeaderElection {
			if err := mgr.AddReadyzCheck("chart-server", func(_ *http.Request) error {
				if !chartServerReady.Load() {
					return errors.New("helm repository server not ready")
				}
				return nil
			}); err != nil {
				setupLog.Error(err, "unable to set up chart-server ready check")
				os.Exit(1)
			}
		}

		setupLog.Info("starting manager")
		if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
			setupLog.Error(err, "problem running manager")
			os.Exit(1)
		}

	},
}

type cacheSyncRunnable struct {
	cache  ctrlcache.Cache
	synced *atomic.Bool
}

func (c *cacheSyncRunnable) NeedLeaderElection() bool { return false }

func (c *cacheSyncRunnable) Start(ctx context.Context) error {
	if c.cache.WaitForCacheSync(ctx) {
		c.synced.Store(true)
	}
	<-ctx.Done()
	return nil
}

// configStoreSyncRunnable resynchronizes ConfigStore from the synced informer cache
// after leader election (and startup cache sync) so Config deletions or edits that
// occurred before leadership was acquired take effect even when zero Config objects remain.
type configStoreSyncRunnable struct {
	cache          ctrlcache.Cache
	reader         client.Reader
	configStore    configstore.ConfigStore
	myPodNamespace string
	published      chan<- event.GenericEvent
	logger         logr.Logger
}

func (c *configStoreSyncRunnable) NeedLeaderElection() bool { return true }

func (c *configStoreSyncRunnable) Start(ctx context.Context) error {
	if !c.cache.WaitForCacheSync(ctx) {
		return nil
	}
	configs := &kubocdv1alpha1.ConfigList{}
	if err := c.reader.List(ctx, configs, client.InNamespace(c.myPodNamespace)); err != nil {
		return fmt.Errorf("sync config store from Config cache: %w", err)
	}
	prevVersion := c.configStore.Version()
	if err := c.configStore.AddConfigs(configs, c.myPodNamespace); err != nil {
		return err
	}
	if c.published != nil && c.configStore.Version() != prevVersion {
		c.logger.V(0).Info("Resynchronized ConfigStore after cache sync / leader election")
		select {
		case c.published <- event.GenericEvent{Object: &kubocdv1alpha1.Config{
			ObjectMeta: metav1.ObjectMeta{Namespace: c.myPodNamespace, Name: "resync"}}}:
		default:
		}
	}
	<-ctx.Done()
	return nil
}

const (
	defaultChartServerWriteTimeout = 30 * time.Second
	maxChartServerConns            = 128
)

type helmRepoServerRunnable struct {
	serverRoot         string
	bindAddr           string
	readHeaderTimeout  time.Duration
	idleTimeout        time.Duration
	writeTimeout       time.Duration
	maxConns           int
	needLeaderElection bool
	ready              *atomic.Bool
	logger             logr.Logger
}

func (h *helmRepoServerRunnable) NeedLeaderElection() bool { return h.needLeaderElection }

func cleanStaleServerTempDirs(serverRoot string) error {
	if err := os.RemoveAll(filepath.Join(serverRoot, "staging")); err != nil {
		return fmt.Errorf("clean stale staging directory: %w", err)
	}
	hrRoot := filepath.Join(serverRoot, "hr")
	nsEntries, err := os.ReadDir(hrRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read helm repository root: %w", err)
	}
	for _, nsEntry := range nsEntries {
		if !nsEntry.IsDir() {
			continue
		}
		relEntries, err := os.ReadDir(filepath.Join(hrRoot, nsEntry.Name()))
		if err != nil {
			continue
		}
		for _, relEntry := range relEntries {
			if !relEntry.IsDir() {
				continue
			}
			relDir := filepath.Join(hrRoot, nsEntry.Name(), relEntry.Name())
			digestEntries, err := os.ReadDir(relDir)
			if err != nil {
				continue
			}
			for _, d := range digestEntries {
				if strings.HasPrefix(d.Name(), ".pub-") {
					_ = os.RemoveAll(filepath.Join(relDir, d.Name()))
				}
			}
		}
	}
	return nil
}

func (h *helmRepoServerRunnable) Start(ctx context.Context) error {
	hrRoot := filepath.Join(h.serverRoot, "hr")
	if err := os.MkdirAll(hrRoot, 0o700); err != nil {
		return fmt.Errorf("create helm repository root: %w", err)
	}
	ln, err := net.Listen("tcp", h.bindAddr)
	if err != nil {
		return fmt.Errorf("bind helm repository server on %s: %w", h.bindAddr, err)
	}
	maxConns := h.maxConns
	if maxConns <= 0 {
		maxConns = maxChartServerConns
	}
	boundedLn := misc.NewLimitListener(ln, maxConns)
	h.logger.Info("starting helm repository file server", "bindAddress", ln.Addr().String(), "path", hrRoot)
	writeTimeout := h.writeTimeout
	if writeTimeout == 0 {
		writeTimeout = defaultChartServerWriteTimeout
	}
	server := &http.Server{
		Handler:      helmRepositoryHandler(h.serverRoot, h.logger),
		WriteTimeout: writeTimeout,
	}
	if h.readHeaderTimeout > 0 {
		server.ReadHeaderTimeout = h.readHeaderTimeout
	}
	if h.idleTimeout > 0 {
		server.IdleTimeout = h.idleTimeout
	}
	// ReadTimeout stays unset because zero ReadHeaderTimeout/IdleTimeout fall back to it,
	// while WriteTimeout bounds hung response writers without truncating legitimate downloads.
	serveErr := make(chan error, 1)
	go func() {
		err := server.Serve(boundedLn)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()
	h.ready.Store(true)
	defer h.ready.Store(false)

	select {
	case err := <-serveErr:
		return err
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
		}
		return <-serveErr
	}
}

func newLimitListener(l net.Listener, n int) net.Listener {
	return misc.NewLimitListener(l, n)
}

var chartDigestSegmentPattern = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

// helmRepositoryHandler serves ONLY verified Helm chart files (<ns>/<rel>/<digest>/index.yaml and *.tgz)
// mounted strictly under /hr/ from <serverRoot>/hr. Metadata directories (<serverRoot>/meta, staging),
// dotfiles, non-chart files, and directory listings always return 404.
func helmRepositoryHandler(serverRoot string, logger logr.Logger) http.Handler {
	hrRoot := filepath.Join(serverRoot, "hr")
	mux := http.NewServeMux()
	handler := RequestDumpMiddleware(http.StripPrefix("/hr/", chartFilesHandler(hrRoot)), logger.WithName("repoServer"))
	mux.Handle("/hr/", handler)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			w.Header().Set("Connection", "close")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now())
			w.Header().Set("Connection", "close")
			http.Error(w, "request body not allowed", http.StatusBadRequest)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func chartFilesHandler(hrRoot string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		relPath, ok := allowedChartRequestPath(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		root, err := os.OpenRoot(hrRoot)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer func() { _ = root.Close() }()
		info, err := root.Lstat(relPath)
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		f, err := root.Open(relPath)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer func() { _ = f.Close() }()
		http.ServeContent(w, r, info.Name(), info.ModTime(), f)
	})
}

const chartIndexFileName = "index.yaml"

func allowedChartRequestPath(raw string) (string, bool) {
	if raw == "" || strings.Contains(raw, `\`) || strings.Contains(raw, "\x00") {
		return "", false
	}
	parts := strings.Split(raw, "/")
	if len(parts) != 4 {
		return "", false
	}
	ns, rel, digest, file := parts[0], parts[1], parts[2], parts[3]
	for _, seg := range []string{ns, rel, digest, file} {
		if seg == "" || seg == "." || seg == ".." || strings.HasPrefix(seg, ".") {
			return "", false
		}
	}
	if !chartDigestSegmentPattern.MatchString(digest) {
		return "", false
	}
	if file != chartIndexFileName && !strings.HasSuffix(file, ".tgz") {
		return "", false
	}
	cleaned := filepath.FromSlash(path.Join(ns, rel, digest, file))
	if !filepath.IsLocal(cleaned) {
		return "", false
	}
	return cleaned, true
}

// RequestDumpMiddleware logs the incoming request
func RequestDumpMiddleware(next http.Handler, logger logr.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logger.V(1).Info("HTTP Request", "path", r.URL.Path, "method", r.Method)
		// Pass to next handler
		next.ServeHTTP(w, r)
	})
}

func validateLeaderElectChartServer(
	enableLeaderElection bool, helmRepoBindAddr string, allowLeaderElectWithChartServer bool,
) error {
	if enableLeaderElection && helmRepoBindAddr != "0" && !allowLeaderElectWithChartServer {
		return errors.New("refusing --leaderElect=true while the internal HTTP chart server is active: " +
			"run single-replica with --leaderElect=false or pass --allowLeaderElectWithChartServer")
	}
	return nil
}
