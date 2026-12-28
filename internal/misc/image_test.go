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

package misc

import (
	"reflect"
	"testing"
)

func TestDecodeOCIReferenceAndDecodeImageUrl(t *testing.T) {
	const (
		testTagLatest    = "latest"
		testTagV1        = "1.0"
		testTagV2        = "2.0"
		testSampleDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	)
	valid := []struct {
		input      string
		wantRepo   string
		wantTag    string
		wantDigest string
		wantURLTag string
	}{
		{
			input:      "quay.io/kubocd/packages/demo:0.1.0",
			wantRepo:   "quay.io/kubocd/packages/demo",
			wantTag:    "0.1.0",
			wantDigest: "",
			wantURLTag: "0.1.0",
		},
		{
			input:      "oci://docker.io/bitnami/redis",
			wantRepo:   "docker.io/bitnami/redis",
			wantTag:    testTagLatest,
			wantDigest: "",
			wantURLTag: testTagLatest,
		},
		{
			input:      "registry.local:5000/team/app:2.0",
			wantRepo:   "registry.local:5000/team/app",
			wantTag:    testTagV2,
			wantDigest: "",
			wantURLTag: testTagV2,
		},
		{
			input:      "[::1]:5000/team/app:2.0",
			wantRepo:   "[::1]:5000/team/app",
			wantTag:    testTagV2,
			wantDigest: "",
			wantURLTag: testTagV2,
		},
		{
			input:      "[2001:db8::1]/team/app",
			wantRepo:   "[2001:db8::1]/team/app",
			wantTag:    testTagLatest,
			wantDigest: "",
			wantURLTag: testTagLatest,
		},
		{
			input:      "127.0.0.1:65535/team/app:1.0",
			wantRepo:   "127.0.0.1:65535/team/app",
			wantTag:    testTagV1,
			wantDigest: "",
			wantURLTag: testTagV1,
		},
		{
			input:      "quay.io/org/img@" + testSampleDigest,
			wantRepo:   "quay.io/org/img",
			wantTag:    "",
			wantDigest: testSampleDigest,
			wantURLTag: testSampleDigest,
		},
		{
			input:      "quay.io/org/img:1.0@" + testSampleDigest,
			wantRepo:   "quay.io/org/img",
			wantTag:    testTagV1,
			wantDigest: testSampleDigest,
			wantURLTag: testTagV1 + "@" + testSampleDigest,
		},
	}
	for _, tc := range valid {
		repo, tag, digest, err := DecodeOCIReference(tc.input)
		if err != nil {
			t.Fatalf("DecodeOCIReference(%q) unexpected error: %v", tc.input, err)
		}
		if repo != tc.wantRepo || tag != tc.wantTag || digest != tc.wantDigest {
			t.Fatalf("DecodeOCIReference(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.input, repo, tag, digest, tc.wantRepo, tc.wantTag, tc.wantDigest)
		}
		urlRepo, urlTag, err := DecodeImageUrl(tc.input)
		if err != nil || urlRepo != tc.wantRepo || urlTag != tc.wantURLTag {
			t.Fatalf("DecodeImageUrl(%q) = (%q, %q, %v), want (%q, %q, nil)",
				tc.input, urlRepo, urlTag, err, tc.wantRepo, tc.wantURLTag)
		}
	}

	invalid := []string{
		"",
		"oci://",
		"alpine",
		"a:b",
		"registry.internal:5000",
		"a:secret:b:c",
		"a:b/c:d:",
		"quay.io/org/img:",
		"quay.io//org/img:1.0",
		"quay.io/org/../evil:1.0",
		"quay.io/org/./evil:1.0",
		"quay.io:0/org/img:1.0",
		"quay.io:0443/org/img:1.0",
		"[2001:db8::1]:0443/org/img:1.0",
		"quay.io:65536/org/img:1.0",
		"quay.io:notaport/org/img:1.0",
		"quay.io./org/img:1.0",
		"-bad.host/org/img:1.0",
		"[::1:5000/org/img:1.0",
		"[fe80::1%25eth0]:5000/org/img:1.0",
		"quay.io/org/img@sha256",
		"quay.io/org/img@:abcd",
		"https://quay.io/org/img:1.0",
	}
	for _, bad := range invalid {
		if _, _, err := DecodeImageUrl(bad); err == nil {
			t.Errorf("DecodeImageUrl(%q) expected error, got nil", bad)
		}
	}
}

func TestRemoveDuplicatesDoesNotMutateCaller(t *testing.T) {
	in := []string{"c", "a", "b", "a"}
	orig := []string{"c", "a", "b", "a"}
	got := RemoveDuplicates(in)
	want := []string{"a", "b", "c"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RemoveDuplicates() = %v, want %v", got, want)
	}
	if !reflect.DeepEqual(in, orig) {
		t.Fatalf("RemoveDuplicates() mutated input slice: got %v, want %v", in, orig)
	}
}
