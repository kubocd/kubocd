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
	"kubocd/internal/global"
	"kubocd/internal/misc"
	webhookkubocdv1alpha1 "kubocd/internal/webhook/v1alpha1"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	http11NextProto               = "http/1.1"
	defaultWebhookBindAddr        = ":9443"
	defaultWebhookMaxBodyBytes    = 4 << 20 // 4 MiB
	defaultWebhookReadHeaderTO    = 5 * time.Second
	defaultWebhookReadTimeout     = 15 * time.Second
	defaultWebhookWriteTimeout    = 15 * time.Second
	defaultWebhookIdleTimeout     = 15 * time.Second
	defaultWebhookMaxHeaderBytes  = 1 << 20
	releaseWebhookValidatePath    = "/validate-kubocd-kubotal-io-v1alpha1-release"
	contextWebhookValidatePath    = "/validate-kubocd-kubotal-io-v1alpha1-context"
	defaultWebhookCertDirFallback = "/tmp/k8s-webhook-server/serving-certs"
)

var webhookRootLog logr.Logger

type webhookServerConfig struct {
	webhookAddr string
	probeAddr   string
	enableHTTP2 bool

	metricsAddr     string
	secureMetrics   bool
	metricsCertPath string
	metricsCertName string
	metricsCertKey  string

	webhookCertPath string
	webhookCertName string
	webhookCertKey  string

	maxBodyBytes      int64
	readHeaderTimeout time.Duration
	readTimeout       time.Duration
	writeTimeout      time.Duration
	idleTimeout       time.Duration

	// Optional listeners for deterministic testing (bound externally when non-nil).
	webhookListener net.Listener
	probeListener   net.Listener
	// Optional ready notification callback for testing.
	onReady func(webhookAddr, probeAddr string)
}

var webhookParams struct {
	logConfig misc.LogConfig

	webhookAddr string
	probeAddr   string
	enableHTTP2 bool

	metricsAddr     string
	secureMetrics   bool
	metricsCertPath string
	metricsCertName string
	metricsCertKey  string

	webhookCertPath string
	webhookCertName string
	webhookCertKey  string
}

func init() {
	webhookCmd.PersistentFlags().StringVar(&webhookParams.logConfig.Level, "logLevel", "INFO", "Log level")
	webhookCmd.PersistentFlags().StringVar(&webhookParams.logConfig.Mode, "logMode", "dev", "Log mode: 'dev' or 'json'")

	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.webhookAddr,
		"webhookBindAddress",
		defaultWebhookBindAddr,
		"The address the webhook TLS endpoint binds to.",
	)
	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.probeAddr, "healthProbeBindAddress", ":8081",
		"The address the probe endpoint binds to.")
	webhookCmd.PersistentFlags().BoolVar(
		&webhookParams.enableHTTP2, "enableHttp2", false,
		"If set, HTTP/2 will be enabled for the metrics and webhook servers")

	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.metricsAddr, "metricsBindAddress", "0",
		"The address the metrics endpoint binds to. Use :8443 for HTTPS or :8080 for HTTP, "+
			"or leave as 0 to disable the metrics service.")
	webhookCmd.PersistentFlags().BoolVar(
		&webhookParams.secureMetrics, "metricsSecure", true,
		"If set, the metrics endpoint is served securely via HTTPS. "+
			"Use --metricsSecure=false to use HTTP instead.")
	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.metricsCertPath, "metricsCertPath", "",
		"The directory that contains the metrics server certificate.")
	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.metricsCertName, "metricsCertName", "tls.crt",
		"The name of the metrics server certificate file.")
	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.metricsCertKey, "metricsCertKey", "tls.key",
		"The name of the metrics server key file.")

	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.webhookCertPath, "webhookCertPath", "",
		"The directory that contains the webhook certificate.")
	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.webhookCertName, "webhookCertName", "tls.crt",
		"The name of the webhook certificate file.")
	webhookCmd.PersistentFlags().StringVar(
		&webhookParams.webhookCertKey, "webhookCertKey", "tls.key",
		"The name of the webhook key file.")
}

var webhookCmd = &cobra.Command{
	Use:     "kubocd-webhook",
	Short:   "KuboCD Kubernetes validating webhook server",
	Version: global.Version,
	Args:    cobra.NoArgs,
	PersistentPreRun: func(cmd *cobra.Command, args []string) {
		var err error
		webhookRootLog, err = misc.HandleLog(&webhookParams.logConfig)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Unable to load logging configuration: %v\n", err)
			os.Exit(2)
		}
	},
	Run: func(cmd *cobra.Command, args []string) {
		ctrl.SetLogger(webhookRootLog)
		setupLog := ctrl.Log.WithName("setup")

		webhookRootLog.Info("kubocd webhook server start",
			"version", global.Version, "build", global.BuildTs, "logLevel", webhookParams.logConfig.Level)

		cfg := webhookServerConfig{
			webhookAddr:       webhookParams.webhookAddr,
			probeAddr:         webhookParams.probeAddr,
			enableHTTP2:       webhookParams.enableHTTP2,
			metricsAddr:       webhookParams.metricsAddr,
			secureMetrics:     webhookParams.secureMetrics,
			metricsCertPath:   webhookParams.metricsCertPath,
			metricsCertName:   webhookParams.metricsCertName,
			metricsCertKey:    webhookParams.metricsCertKey,
			webhookCertPath:   webhookParams.webhookCertPath,
			webhookCertName:   webhookParams.webhookCertName,
			webhookCertKey:    webhookParams.webhookCertKey,
			maxBodyBytes:      defaultWebhookMaxBodyBytes,
			readHeaderTimeout: defaultWebhookReadHeaderTO,
			readTimeout:       defaultWebhookReadTimeout,
			writeTimeout:      defaultWebhookWriteTimeout,
			idleTimeout:       defaultWebhookIdleTimeout,
		}
		if err := runWebhookServer(ctrl.SetupSignalHandler(), cfg, setupLog); err != nil {
			setupLog.Error(err, "problem running webhook server")
			os.Exit(1)
		}
	},
}

func runWebhookServer(ctx context.Context, cfg webhookServerConfig, logger logr.Logger) error {
	cfg = applyWebhookDefaults(cfg)

	webhookCertWatcher, err := certwatcher.New(
		filepath.Join(cfg.webhookCertPath, cfg.webhookCertName),
		filepath.Join(cfg.webhookCertPath, cfg.webhookCertKey),
	)
	if err != nil {
		return fmt.Errorf("initialize webhook certificate watcher: %w", err)
	}

	tlsConfig := &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: webhookCertWatcher.GetCertificate,
	}
	protocols := &http.Protocols{}
	protocols.SetHTTP1(true)
	if cfg.enableHTTP2 {
		protocols.SetHTTP2(true)
		tlsConfig.NextProtos = []string{"h2", http11NextProto}
	} else {
		logger.Info("disabling http/2")
		tlsConfig.NextProtos = []string{http11NextProto}
	}

	webhookHTTPServer := &http.Server{
		Addr:              cfg.webhookAddr,
		Handler:           newWebhookMux(cfg.maxBodyBytes, logger),
		TLSConfig:         tlsConfig,
		Protocols:         protocols,
		ReadHeaderTimeout: cfg.readHeaderTimeout,
		ReadTimeout:       cfg.readTimeout,
		WriteTimeout:      cfg.writeTimeout,
		IdleTimeout:       cfg.idleTimeout,
		MaxHeaderBytes:    defaultWebhookMaxHeaderBytes,
	}
	if !cfg.enableHTTP2 {
		webhookHTTPServer.TLSNextProto = make(map[string]func(*http.Server, *tls.Conn, http.Handler))
	}

	rawWebhookLn := cfg.webhookListener
	if rawWebhookLn == nil {
		rawWebhookLn, err = net.Listen("tcp", cfg.webhookAddr)
		if err != nil {
			return fmt.Errorf("bind webhook listener on %s: %w", cfg.webhookAddr, err)
		}
	}
	rawWebhookLn = misc.NewLimitListener(rawWebhookLn, 256)

	var ready atomic.Bool
	probeServer, probeLn, err := buildWebhookProbeServer(cfg, &ready)
	if err != nil {
		_ = rawWebhookLn.Close()
		return err
	}

	metricsSrv, metricsCertWatcher, err := buildWebhookMetricsServer(cfg)
	if err != nil {
		_ = rawWebhookLn.Close()
		if probeLn != nil {
			_ = probeLn.Close()
		}
		return err
	}

	g, gCtx := errgroup.WithContext(ctx)
	g.Go(func() error { return webhookCertWatcher.Start(gCtx) })
	if metricsCertWatcher != nil {
		g.Go(func() error { return metricsCertWatcher.Start(gCtx) })
	}
	if metricsSrv != nil {
		g.Go(func() error { return metricsSrv.Start(gCtx) })
	}
	g.Go(func() error {
		logger.Info("starting standalone webhook TLS server", "bindAddress", rawWebhookLn.Addr().String())
		serveErr := webhookHTTPServer.ServeTLS(rawWebhookLn, "", "")
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		return nil
	})
	if probeServer != nil && probeLn != nil {
		g.Go(func() error {
			logger.Info("starting webhook probe server", "bindAddress", probeLn.Addr().String())
			if serveErr := probeServer.Serve(probeLn); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				return serveErr
			}
			return nil
		})
	}

	ready.Store(true)
	if cfg.onReady != nil {
		probeAddrStr := ""
		if probeLn != nil {
			probeAddrStr = probeLn.Addr().String()
		}
		cfg.onReady(rawWebhookLn.Addr().String(), probeAddrStr)
	}

	g.Go(func() error {
		<-gCtx.Done()
		ready.Store(false)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var wg errgroup.Group
		wg.Go(func() error {
			if err := webhookHTTPServer.Shutdown(shutdownCtx); err != nil {
				_ = webhookHTTPServer.Close()
			}
			return nil
		})
		if probeServer != nil {
			wg.Go(func() error {
				if err := probeServer.Shutdown(shutdownCtx); err != nil {
					_ = probeServer.Close()
				}
				return nil
			})
		}
		return wg.Wait()
	})

	return g.Wait()
}

func applyWebhookDefaults(cfg webhookServerConfig) webhookServerConfig {
	if cfg.webhookAddr == "" {
		cfg.webhookAddr = defaultWebhookBindAddr
	}
	if cfg.maxBodyBytes <= 0 {
		cfg.maxBodyBytes = defaultWebhookMaxBodyBytes
	}
	if cfg.readHeaderTimeout <= 0 {
		cfg.readHeaderTimeout = defaultWebhookReadHeaderTO
	}
	if cfg.readTimeout <= 0 {
		cfg.readTimeout = defaultWebhookReadTimeout
	}
	if cfg.writeTimeout <= 0 {
		cfg.writeTimeout = defaultWebhookWriteTimeout
	}
	if cfg.idleTimeout <= 0 {
		cfg.idleTimeout = defaultWebhookIdleTimeout
	}
	if cfg.webhookCertPath == "" {
		cfg.webhookCertPath = defaultWebhookCertDirFallback
	}
	if cfg.webhookCertName == "" {
		cfg.webhookCertName = "tls.crt"
	}
	if cfg.webhookCertKey == "" {
		cfg.webhookCertKey = "tls.key"
	}
	return cfg
}

func buildWebhookProbeServer(cfg webhookServerConfig, ready *atomic.Bool) (*http.Server, net.Listener, error) {
	if cfg.probeAddr == "" || cfg.probeAddr == "0" {
		return nil, nil, nil
	}
	probeMux := http.NewServeMux()
	probeMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	probeMux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready.Load() {
			http.Error(w, "webhook server not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	probeServer := &http.Server{
		Addr:              cfg.probeAddr,
		Handler:           probeMux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    defaultWebhookMaxHeaderBytes,
	}
	probeLn := cfg.probeListener
	if probeLn == nil {
		var err error
		probeLn, err = net.Listen("tcp", cfg.probeAddr)
		if err != nil {
			return nil, nil, fmt.Errorf("bind probe listener on %s: %w", cfg.probeAddr, err)
		}
	}
	return probeServer, misc.NewLimitListener(probeLn, 64), nil
}

// buildWebhookMetricsServer loads kubeconfig ONLY when secured metrics are explicitly enabled.
// In the default posture (metricsAddr == "0"), no ServiceAccount token or API server access is needed.
func buildWebhookMetricsServer(cfg webhookServerConfig) (metricsserver.Server, *certwatcher.CertWatcher, error) {
	if cfg.metricsAddr == "" || cfg.metricsAddr == "0" {
		return nil, nil, nil
	}
	var metricsTLSOpts []func(*tls.Config)
	metricsTLSOpts = append(metricsTLSOpts, func(c *tls.Config) {
		c.MinVersion = tls.VersionTLS12
	})
	if !cfg.enableHTTP2 {
		metricsTLSOpts = append(metricsTLSOpts, func(c *tls.Config) {
			c.NextProtos = []string{http11NextProto}
		})
	}
	var metricsCertWatcher *certwatcher.CertWatcher
	var err error
	if cfg.metricsCertPath != "" {
		metricsCertWatcher, err = certwatcher.New(
			filepath.Join(cfg.metricsCertPath, cfg.metricsCertName),
			filepath.Join(cfg.metricsCertPath, cfg.metricsCertKey),
		)
		if err != nil {
			return nil, nil, fmt.Errorf("initialize metrics certificate watcher: %w", err)
		}
		metricsTLSOpts = append(metricsTLSOpts, func(c *tls.Config) {
			c.GetCertificate = metricsCertWatcher.GetCertificate
		})
	}
	metricsOpts := metricsserver.Options{
		BindAddress:   cfg.metricsAddr,
		SecureServing: cfg.secureMetrics,
		TLSOpts:       metricsTLSOpts,
	}
	var restCfg *rest.Config
	var httpClient *http.Client
	if cfg.secureMetrics {
		metricsOpts.FilterProvider = filters.WithAuthenticationAndAuthorization
		restCfg, err = ctrl.GetConfig()
		if err != nil {
			return nil, nil, fmt.Errorf("load kubeconfig for secured webhook metrics: %w", err)
		}
		httpClient, err = rest.HTTPClientFor(restCfg)
		if err != nil {
			return nil, nil, fmt.Errorf("build HTTP client for secured webhook metrics: %w", err)
		}
	}
	metricsSrv, err := metricsserver.NewServer(metricsOpts, restCfg, httpClient)
	if err != nil {
		return nil, nil, fmt.Errorf("create webhook metrics server: %w", err)
	}
	return metricsSrv, metricsCertWatcher, nil
}

func newWebhookMux(maxBodyBytes int64, logger logr.Logger) http.Handler {
	releaseHandler := admission.WithValidator(
		scheme,
		webhookkubocdv1alpha1.NewReleaseCustomValidator(logger.WithName("release-webhook-validator")),
	)
	contextHandler := admission.WithValidator(
		scheme,
		webhookkubocdv1alpha1.NewContextCustomValidator(logger.WithName("context-webhook-validator")),
	)
	mux := http.NewServeMux()
	mux.Handle(releaseWebhookValidatePath, limitRequestBody(releaseHandler, maxBodyBytes))
	mux.Handle(contextWebhookValidatePath, limitRequestBody(contextHandler, maxBodyBytes))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != releaseWebhookValidatePath && r.URL.Path != contextWebhookValidatePath {
			w.Header().Set("Connection", "close")
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func limitRequestBody(next http.Handler, maxBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Connection", "close")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.ContentLength > maxBytes {
			w.Header().Set("Connection", "close")
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		next.ServeHTTP(w, r)
	})
}
