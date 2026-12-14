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
package main

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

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
