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

//nolint:goconst // adversarial security test fixtures are clearer inline
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	kubocdv1alpha1 "kubocd/api/v1alpha1"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func eventually(t *testing.T, what string, timeout time.Duration, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatalf("timeout waiting for %s", what)
}

func generateSelfSignedCertPair(t *testing.T, serial int64) (certPEM []byte, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

// TestATK1B13StandaloneWebhookNoKubeconfigAndHardening verifies R4 (A6-05 + S4-02):
// standalone webhook runs with NO kubeconfig or SA token, serves TLS 1.2+, hot-reloads certs,
// enforces Release/Context delete validation, caps body size, and kills slow-body attacks.
func TestATK1B13StandaloneWebhookNoKubeconfigAndHardening(t *testing.T) {
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "nonexistent-kubeconfig"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	certDir := t.TempDir()
	cert1, key1 := generateSelfSignedCertPair(t, 1001)
	if err := os.WriteFile(filepath.Join(certDir, "tls.crt"), cert1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "tls.key"), key1, 0o600); err != nil {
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
			webhookAddr:       whAddr,
			probeAddr:         probeAddr,
			metricsAddr:       "0",
			webhookCertPath:   certDir,
			webhookCertName:   "tls.crt",
			webhookCertKey:    "tls.key",
			webhookListener:   whLn,
			probeListener:     probeLn,
			maxBodyBytes:      8192,
			readHeaderTimeout: 500 * time.Millisecond,
			readTimeout:       600 * time.Millisecond,
			writeTimeout:      2 * time.Second,
			idleTimeout:       5 * time.Second,
		}, logr.Discard())
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runWebhookServer exited with error: %v", err)
		}
	})

	httpClient := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}

	// 1. Wait for /readyz and /healthz on standalone probe server.
	eventually(t, "standalone webhook /readyz", 5*time.Second, func() bool {
		resp, err := httpClient.Get("http://" + probeAddr + "/readyz")
		if err != nil {
			return false
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	resp, err := httpClient.Get("http://" + probeAddr + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status=%d, want 200", resp.StatusCode)
	}

	// 2. Verify TLS 1.2+ minimum and initial certificate serial 1001.
	tlsConn, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("TLS dial failed: %v", err)
	}
	initialSerial := tlsConn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
	_ = tlsConn.Close()
	if initialSerial != 1001 {
		t.Fatalf("initial cert serial=%d, want 1001", initialSerial)
	}
	if _, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true, MaxVersion: tls.VersionTLS11}); err == nil {
		t.Fatal("webhook accepted TLS 1.1 connection")
	}

	// 3. Send real DELETE AdmissionReview for protected Release (denied) and unprotected Release (allowed).
	sendReview := func(t *testing.T, path string, oldObj interface{}) *admissionv1.AdmissionReview {
		t.Helper()
		rawObj, err := json.Marshal(oldObj)
		if err != nil {
			t.Fatal(err)
		}
		reqBody, err := json.Marshal(&admissionv1.AdmissionReview{
			TypeMeta: metav1.TypeMeta{APIVersion: "admission.k8s.io/v1", Kind: "AdmissionReview"},
			Request: &admissionv1.AdmissionRequest{
				UID:       "req-1",
				Operation: admissionv1.Delete,
				OldObject: runtime.RawExtension{Raw: rawObj},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := httpClient.Post("https://"+whAddr+path, "application/json", bytes.NewReader(reqBody))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("admission status=%d, want 200", resp.StatusCode)
		}
		var out admissionv1.AdmissionReview
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return &out
	}

	tr, fa := true, false
	protectedRel := &kubocdv1alpha1.Release{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubocdv1alpha1.GroupVersion.String(), Kind: "Release"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "prod"},
		Spec:       kubocdv1alpha1.ReleaseSpec{Protected: &tr},
	}
	if out := sendReview(t, releaseWebhookValidatePath, protectedRel); out.Response == nil || out.Response.Allowed {
		t.Fatalf("protected Release delete was allowed: %+v", out.Response)
	}
	unprotectedRel := &kubocdv1alpha1.Release{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubocdv1alpha1.GroupVersion.String(), Kind: "Release"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "dev"},
		Spec:       kubocdv1alpha1.ReleaseSpec{Protected: &fa},
	}
	if out := sendReview(t, releaseWebhookValidatePath, unprotectedRel); out.Response == nil || !out.Response.Allowed {
		t.Fatalf("unprotected Release delete was denied: %+v", out.Response)
	}
	protectedCtx := &kubocdv1alpha1.Context{
		TypeMeta:   metav1.TypeMeta{APIVersion: kubocdv1alpha1.GroupVersion.String(), Kind: "Context"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "apps", Name: "shared"},
		Spec:       kubocdv1alpha1.ContextSpec{Protected: true},
	}
	if out := sendReview(t, contextWebhookValidatePath, protectedCtx); out.Response == nil || out.Response.Allowed {
		t.Fatalf("protected Context delete was allowed: %+v", out.Response)
	}

	// 4. Oversized body (>8192 bytes) and slow-body DoS (S4-02).
	assertWebhookRejectsOversizedAndSlowBody(t, httpClient, whAddr)

	// 5. Live certificate hot-reload via certwatcher (serial 1001 -> 2002).
	assertWebhookCertHotReload(t, certDir, whAddr)
}

func assertWebhookRejectsOversizedAndSlowBody(t *testing.T, httpClient *http.Client, whAddr string) {
	t.Helper()
	hugeBody := bytes.Repeat([]byte("a"), 16384)
	url := "https://" + whAddr + releaseWebhookValidatePath
	overResp, err := httpClient.Post(url, "application/json", bytes.NewReader(hugeBody))
	if err != nil {
		t.Fatal(err)
	}
	overBytes, _ := io.ReadAll(overResp.Body)
	_ = overResp.Body.Close()
	if overResp.StatusCode == http.StatusOK && !strings.Contains(string(overBytes), `"allowed":false`) {
		t.Fatalf("oversized body was accepted: status=%d body=%s", overResp.StatusCode, overBytes)
	}

	slowConn, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slowConn.Close() }()
	_ = slowConn.SetDeadline(time.Now().Add(3 * time.Second))
	reqHead := "POST " + releaseWebhookValidatePath + " HTTP/1.1\r\n" +
		"Host: webhook\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{"
	if _, err := io.WriteString(slowConn, reqHead); err != nil {
		t.Fatal(err)
	}
	stopTrickle := make(chan struct{})
	go func() {
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopTrickle:
				return
			case <-ticker.C:
				if _, wErr := io.WriteString(slowConn, " "); wErr != nil {
					return
				}
			}
		}
	}()
	reader := bufio.NewReader(slowConn)
	_, readErr := reader.ReadByte()
	close(stopTrickle)
	if netErr, ok := readErr.(net.Error); ok && netErr.Timeout() {
		t.Fatalf("webhook retained slow-body connection past readTimeout: %v", readErr)
	}
}

func assertWebhookCertHotReload(t *testing.T, certDir, whAddr string) {
	t.Helper()
	cert2, key2 := generateSelfSignedCertPair(t, 2002)
	if err := os.WriteFile(filepath.Join(certDir, "tls.crt"), cert2, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(certDir, "tls.key"), key2, 0o600); err != nil {
		t.Fatal(err)
	}
	eventually(t, "certwatcher hot-reload to serial 2002", 15*time.Second, func() bool {
		conn, err := tls.Dial("tcp", whAddr, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64() == 2002
	})
}

func TestWebhookMuxClosesRejectedConnections(t *testing.T) {
	handler := newWebhookMux(64, logr.Discard())

	cases := []struct {
		name       string
		method     string
		path       string
		body       []byte
		wantStatus int
		wantClose  bool
	}{
		{
			name:       "404 unknown path closes connection",
			method:     http.MethodGet,
			path:       "/unknown",
			wantStatus: http.StatusNotFound,
			wantClose:  true,
		},
		{
			name:       "405 non-POST closes connection",
			method:     http.MethodGet,
			path:       releaseWebhookValidatePath,
			wantStatus: http.StatusMethodNotAllowed,
			wantClose:  true,
		},
		{
			name:       "413 oversized content length closes connection",
			method:     http.MethodPost,
			path:       releaseWebhookValidatePath,
			body:       bytes.Repeat([]byte("a"), 65),
			wantStatus: http.StatusRequestEntityTooLarge,
			wantClose:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			gotClose := strings.EqualFold(rec.Header().Get("Connection"), "close")
			if gotClose != tc.wantClose {
				t.Fatalf("Connection header = %q, want close=%v", rec.Header().Get("Connection"), tc.wantClose)
			}
		})
	}
}
