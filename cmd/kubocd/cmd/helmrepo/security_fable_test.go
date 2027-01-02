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

package helmrepo

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestBoundedHTTPGetterRedactsCredentialsInErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "denied", http.StatusUnauthorized)
	}))
	defer srv.Close()

	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	const secretUser = "ci-bot"
	const secretPass = "s3cr3t-helm-token-42"
	u.User = url.UserPassword(secretUser, secretPass)
	u.Path = "/index.yaml"
	u.RawQuery = "token=query-secret"

	g := &boundedHTTPGetter{timeout: 5 * time.Second, maxBytes: 1024, allowInsecure: true}
	_, err = g.Get(u.String())
	if err == nil {
		t.Fatal("expected HTTP 401 error")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected HTTP 401 status error, got: %v", err)
	}
	if strings.Contains(err.Error(), secretPass) || strings.Contains(err.Error(), secretUser) ||
		strings.Contains(err.Error(), "query-secret") {
		t.Fatalf("boundedHTTPGetter leaked URL credentials/query in error: %v", err)
	}
}

type staticRoundTripper struct {
	resp *http.Response
}

func (s staticRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return s.resp, nil
}

func TestBoundedRoundTripperEnforcesOCISizeCap(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "https://registry.example/v2/repo/blobs/sha256:abc", nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("oversized Content-Length rejected before read", func(t *testing.T) {
		rt := &boundedRoundTripper{
			base: staticRoundTripper{resp: &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: 2048,
				Body:          io.NopCloser(bytes.NewReader(make([]byte, 2048))),
			}},
			maxBytes: 1024,
		}
		if _, err := rt.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "exceeds 1024 bytes") {
			t.Fatalf("expected Content-Length cap error, got %v", err)
		}
	})

	t.Run("oversized streaming body rejected without Content-Length", func(t *testing.T) {
		rt := &boundedRoundTripper{
			base: staticRoundTripper{resp: &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Body:          io.NopCloser(bytes.NewReader(make([]byte, 2048))),
			}},
			maxBytes: 1024,
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatalf("unexpected RoundTrip error: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if _, err := io.ReadAll(resp.Body); err == nil || !strings.Contains(err.Error(), "exceeds 1024 bytes") {
			t.Fatalf("expected streaming cap error, got %v", err)
		}
	})

	t.Run("body at exact cap succeeds", func(t *testing.T) {
		payload := bytes.Repeat([]byte("a"), 1024)
		rt := &boundedRoundTripper{
			base: staticRoundTripper{resp: &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: -1,
				Body:          io.NopCloser(bytes.NewReader(payload)),
			}},
			maxBytes: 1024,
		}
		resp, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		got, err := io.ReadAll(resp.Body)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("exact cap read failed: len=%d err=%v", len(got), err)
		}
	})
}
