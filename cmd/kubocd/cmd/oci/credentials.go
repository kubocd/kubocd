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

package oci

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
)

const (
	ociHTTPTimeout       = 5 * time.Minute
	maxOCIResponseBytes  = 256 << 20 // 256 MiB per individual HTTP response
	maxOCIPullTotalBytes = 512 << 20 // 512 MiB cumulative across an OCI client pull
)

const CredentialHelp = "Allow OCI authentication over HTTP, including token services and redirects. " +
	"Disabled by default; anonymous HTTP token flows remain supported. " +
	"Does not select HTTP, disable certificate checks, or relax Git protections."

const credentialTLSMessage = "OCI credentials require HTTPS; " +
	"use --allowInsecureCredentials to allow authentication over HTTP"
const credentialDowngradeMessage = "OCI HTTPS-to-HTTP redirect with credentials is not allowed; " +
	"use --allowInsecureCredentials to allow authentication over HTTP"

type CredentialOptions struct {
	AllowInsecureCredentials bool
}

func NewRegistryClient(registry string, plainHTTP, anonymous bool, options CredentialOptions) (*auth.Client, error) {
	credential := auth.Credential{}
	if !anonymous {
		user, secret, err := GetCredentials(registry)
		if err != nil {
			return nil, fmt.Errorf("failed to get credentials for repository '%s': %w", registry, err)
		}
		if secret != "" {
			credential.Username, credential.Password = user, secret
		}
	}
	configured := credential != (auth.Credential{})
	if plainHTTP && configured && !options.AllowInsecureCredentials {
		return nil, errors.New(credentialTLSMessage)
	}
	cumulativeLeft := new(atomic.Int64)
	cumulativeLeft.Store(maxOCIPullTotalBytes)
	policy := credentialTransport{
		base:           retry.NewTransport(http.DefaultTransport),
		configured:     configured,
		allow:          options.AllowInsecureCredentials,
		cumulativeLeft: cumulativeLeft,
	}
	var header http.Header
	if !configured {
		header = auth.DefaultClient.Header.Clone()
	}
	return &auth.Client{
		Client: &http.Client{Transport: policy, CheckRedirect: policy.checkRedirect, Timeout: ociHTTPTimeout},
		Header: header,
		Cache:  auth.NewCache(), Credential: auth.StaticCredential(registry, credential),
	}, nil
}

type credentialTransport struct {
	base           http.RoundTripper
	configured     bool
	allow          bool
	cumulativeLeft *atomic.Int64
}

func (t credentialTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Token requests can put credentials in a body; an empty Authorization header is not sufficient.
	if !t.allow && (t.configured || req.URL.User != nil) && !strings.EqualFold(req.URL.Scheme, "https") {
		return nil, errors.New(credentialTLSMessage)
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp == nil || resp.Body == nil {
		return resp, err
	}
	resp.Body = &limitedOCIReadCloser{body: resp.Body, left: maxOCIResponseBytes, cumulativeLeft: t.cumulativeLeft}
	return resp, nil
}

type limitedOCIReadCloser struct {
	body           io.ReadCloser
	left           int64
	cumulativeLeft *atomic.Int64
}

func (l *limitedOCIReadCloser) Read(p []byte) (int, error) {
	if l.left <= 0 {
		var probe [1]byte
		n, err := l.body.Read(probe[:])
		if n > 0 {
			return 0, fmt.Errorf("OCI response exceeds %d bytes", maxOCIResponseBytes)
		}
		return 0, err
	}
	if int64(len(p)) > l.left {
		p = p[:l.left]
	}
	n, err := l.body.Read(p)
	l.left -= int64(n)
	if n > 0 && l.cumulativeLeft != nil && l.cumulativeLeft.Add(-int64(n)) < 0 {
		return 0, fmt.Errorf("cumulative OCI pull responses exceed %d bytes", maxOCIPullTotalBytes)
	}
	return n, err
}

func (l *limitedOCIReadCloser) Close() error {
	return l.body.Close()
}
func (t credentialTransport) checkRedirect(req *http.Request, via []*http.Request) error {
	req.Header.Del("Referer")
	if len(via) >= 10 {
		return errors.New("OCI redirect limit exceeded")
	}
	protected := t.configured || req.URL.User != nil
	for _, previous := range via {
		protected = protected || previous.URL.User != nil
	}
	if !t.allow && protected && len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") &&
		strings.EqualFold(req.URL.Scheme, "http") {
		return errors.New(credentialDowngradeMessage)
	}
	if LeftInitialOrigin(req.URL, via) {
		// Once a redirect chain leaves the initial origin, never restore credentials on later hops
		// (including A -> B -> A bounces controlled by an untrusted intermediate host).
		req.Header.Del("Authorization")
		req.Header.Del("Proxy-Authorization")
		req.Header.Del("Cookie")
		if req.URL.User != nil {
			return errors.New("OCI redirect to a different origin with URL userinfo is not allowed")
		}
	}
	return nil
}

type ociOrigin struct {
	scheme, host string
	port         int
}

func redirectOCIOrigin(u *url.URL) (ociOrigin, bool) {
	host := u.Hostname()
	if host == "" {
		return ociOrigin{}, false
	}
	// Do not fold Unicode hosts before net/http applies IDNA to the actual destination.
	ascii := true
	for i := 0; i < len(host); i++ {
		if host[i] >= 128 {
			ascii = false
			break
		}
	}
	if ascii {
		host = strings.ToLower(host)
	}
	scheme := strings.ToLower(u.Scheme)
	port := 443
	switch scheme {
	case "http":
		port = 80
	case "https":
	default:
		return ociOrigin{}, false
	}
	if raw := u.Port(); raw != "" {
		var err error
		port, err = strconv.Atoi(raw)
		if err != nil || port < 1 || port > 65535 {
			return ociOrigin{}, false
		}
	}
	return ociOrigin{scheme: scheme, host: host, port: port}, true
}

// SameOrigin reports whether a and b share the same HTTP(S) scheme, host, and effective port.
func SameOrigin(a, b *url.URL) bool {
	return sameOCIOrigin(a, b)
}

// LeftInitialOrigin reports whether next or any intermediate redirect hop in via
// left via[0]'s HTTP(S) origin.
func LeftInitialOrigin(next *url.URL, via []*http.Request) bool {
	if len(via) == 0 {
		return false
	}
	initial := via[0].URL
	if !sameOCIOrigin(next, initial) {
		return true
	}
	for _, hop := range via[1:] {
		if !sameOCIOrigin(hop.URL, initial) {
			return true
		}
	}
	return false
}

func sameOCIOrigin(a, b *url.URL) bool {
	originA, validA := redirectOCIOrigin(a)
	originB, validB := redirectOCIOrigin(b)
	return validA && validB && originA == originB
}
