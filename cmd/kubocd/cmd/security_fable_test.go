/*
Copyright 2026 Kubotal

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

//nolint:goconst // test inputs read better inline
package cmd

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

func TestFableS4ChartServerStartupCleansStaleStagingAndTempDirs(t *testing.T) {
	serverRoot := t.TempDir()
	staleStage := filepath.Join(serverRoot, "staging", "pkg-leftover-123")
	stalePub := filepath.Join(serverRoot, "hr", "apps", "demo", ".pub-leftover")
	staleOld := filepath.Join(serverRoot, "hr", "apps", "demo", ".pub-leftover.old")
	liveDigest := filepath.Join(serverRoot, "hr", "apps", "demo", "sha256-live")
	for _, dir := range []string{staleStage, stalePub, staleOld, liveDigest} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(liveDigest, "index.yaml"), []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Synchronous pre-Start cleanup removes stale staging and temp publish dirs before any reconciler starts.
	if err := cleanStaleServerTempDirs(serverRoot); err != nil {
		t.Fatalf("cleanStaleServerTempDirs returned error: %v", err)
	}

	// Starting the chart server runnable must NOT touch an active staging dir created concurrently.
	activeStage := filepath.Join(serverRoot, "staging", "pkg-active-in-flight")
	if err := os.MkdirAll(activeStage, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var ready atomic.Bool
	runnable := &helmRepoServerRunnable{
		serverRoot: serverRoot,
		bindAddr:   "127.0.0.1:0",
		ready:      &ready,
		logger:     logr.Discard(),
	}
	done := make(chan error, 1)
	go func() { done <- runnable.Start(ctx) }()
	eventually(t, "chart server ready", 5*time.Second, ready.Load)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("helmRepoServerRunnable.Start returned error: %v", err)
	}

	for _, removed := range []string{staleStage, stalePub, staleOld} {
		if _, err := os.Stat(removed); !os.IsNotExist(err) {
			t.Fatalf("expected stale path %q to be cleaned before startup, stat err=%v", removed, err)
		}
	}
	if _, err := os.Stat(activeStage); err != nil {
		t.Fatalf("expected active staging dir created after startup cleanup to stay intact, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(liveDigest, "index.yaml")); err != nil {
		t.Fatalf("expected live published digest to be preserved, err=%v", err)
	}
}

func TestFableMinorLimitListenerCapsConcurrentConnections(t *testing.T) {
	rawLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := newLimitListener(rawLn, 2)
	defer func() { _ = ln.Close() }()

	accepted := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted <- c
		}
	}()

	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c1.Close() }()
	s1 := <-accepted

	c2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	s2 := <-accepted
	defer func() { _ = s2.Close() }()

	// Third connection must wait until a slot is released.
	c3, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c3.Close() }()
	select {
	case s3 := <-accepted:
		_ = s3.Close()
		t.Fatal("limitListener accepted 3rd connection while cap was 2")
	case <-time.After(150 * time.Millisecond):
	}

	// Closing s1 releases a slot and admits c3 immediately.
	_ = s1.Close()
	select {
	case s3 := <-accepted:
		_ = s3.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("limitListener did not admit 3rd connection after releasing a slot")
	}
}

func TestFableMinorWebhookEnableHTTP2NegotiatesProtocol(t *testing.T) {
	for name, enableH2 := range map[string]bool{
		"http2_disabled": false,
		"http2_enabled":  true,
	} {
		t.Run(name, func(t *testing.T) {
			certDir := t.TempDir()
			certPEM, keyPEM := generateSelfSignedCertPair(t, 2001)
			if err := os.WriteFile(filepath.Join(certDir, "tls.crt"), certPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(certDir, "tls.key"), keyPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			whLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			probeLn, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				_ = whLn.Close()
				t.Fatal(err)
			}
			whAddr := whLn.Addr().String()
			probeAddr := probeLn.Addr().String()

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() {
				done <- runWebhookServer(ctx, webhookServerConfig{
					webhookAddr:     whAddr,
					probeAddr:       probeAddr,
					metricsAddr:     "0",
					enableHTTP2:     enableH2,
					webhookCertPath: certDir,
					webhookCertName: "tls.crt",
					webhookCertKey:  "tls.key",
					webhookListener: whLn,
					probeListener:   probeLn,
				}, logr.Discard())
			}()
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Errorf("runWebhookServer exited with error: %v", err)
				}
			})

			probeClient := &http.Client{Timeout: 2 * time.Second}
			eventually(t, "webhook ready", 5*time.Second, func() bool {
				resp, err := probeClient.Get("http://" + probeAddr + "/readyz")
				if err != nil {
					return false
				}
				_, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				return resp.StatusCode == http.StatusOK
			})

			clientProtocols := &http.Protocols{}
			clientProtocols.SetHTTP1(true)
			clientProtocols.SetHTTP2(true)
			tr := &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
				Protocols:       clientProtocols,
			}
			client := &http.Client{Timeout: 2 * time.Second, Transport: tr}
			resp, err := client.Get("https://" + whAddr + "/nonexistent")
			if err != nil {
				t.Fatalf("webhook request failed: %v", err)
			}
			_, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()

			wantMajor := 1
			if enableH2 {
				wantMajor = 2
			}
			if resp.ProtoMajor != wantMajor {
				t.Fatalf("enableHTTP2=%v: got HTTP/%d, want HTTP/%d", enableH2, resp.ProtoMajor, wantMajor)
			}
		})
	}
}
