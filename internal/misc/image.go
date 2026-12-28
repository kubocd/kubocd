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

package misc

import (
	"fmt"
	kv1alpha1 "kubocd/api/v1alpha1"
	"strings"
)

// DecodeOCIReference parses a registry-qualified OCI image or artifact reference
// (with an optional leading "oci://" scheme, IPv4/DNS/bracketed-IPv6 host and port,
// repository path, optional ":tag", and optional "@algorithm:encoded" digest).
// If neither a tag nor a digest is specified, tag defaults to "latest".
func DecodeOCIReference(image string) (repo string, tag string, digest string, err error) {
	orig := image
	image = kv1alpha1.StripOCIScheme(image)
	if image == "" {
		return "", "", "", fmt.Errorf("invalid image name: %s", orig)
	}
	if strings.Contains(image, "://") || strings.Contains(image, "//") {
		return "", "", "", fmt.Errorf("invalid image name: %s", orig)
	}
	for i := 0; i < len(image); i++ {
		c := image[i]
		if c <= 0x20 || c >= 0x7f || c == '\\' || c == '?' || c == '#' {
			return "", "", "", fmt.Errorf("invalid image name: %s", orig)
		}
	}

	refPart, digestPart, hasDigest := strings.Cut(image, "@")
	if hasDigest {
		if !isValidOCIDigest(digestPart) {
			return "", "", "", fmt.Errorf("invalid image name: %s", orig)
		}
		digest = digestPart
	}

	hostPort, rest, hasSlash := strings.Cut(refPart, "/")
	if !hasSlash || hostPort == "" || rest == "" {
		return "", "", "", fmt.Errorf("invalid image name: %s", orig)
	}
	if !isValidOCIHostPort(hostPort) {
		return "", "", "", fmt.Errorf("invalid image name: %s", orig)
	}

	pathPart, tagPart, hasTag := strings.Cut(rest, ":")
	if !isValidOCIRepoPath(pathPart) {
		return "", "", "", fmt.Errorf("invalid image name: %s", orig)
	}
	if hasTag {
		if err := kv1alpha1.ValidateOCITag(tagPart); err != nil {
			return "", "", "", fmt.Errorf("invalid image name: %s", orig)
		}
		tag = tagPart
	} else if !hasDigest {
		tag = "latest"
	}

	repo = hostPort + "/" + pathPart
	return repo, tag, digest, nil
}

// DecodeImageUrl splits a registry-qualified OCI reference into repository and
// tag/digest reference while rejecting malformed or unqualified inputs.
func DecodeImageUrl(image string) (repo string, tag string, err error) {
	repo, parsedTag, digest, err := DecodeOCIReference(image)
	if err != nil {
		return "", "", err
	}
	if digest != "" {
		if parsedTag != "" {
			return repo, parsedTag + "@" + digest, nil
		}
		return repo, digest, nil
	}
	return repo, parsedTag, nil
}

func isValidOCIHostPort(hostPort string) bool {
	if strings.HasPrefix(hostPort, "[") {
		closeIdx := strings.IndexByte(hostPort, ']')
		if closeIdx <= 1 {
			return false
		}
		ipv6 := hostPort[1:closeIdx]
		if !strings.Contains(ipv6, ":") || strings.ContainsAny(ipv6, "[]") {
			return false
		}
		rem := hostPort[closeIdx+1:]
		if rem == "" {
			return true
		}
		if !strings.HasPrefix(rem, ":") {
			return false
		}
		return isAllDigits(rem[1:])
	}
	if strings.ContainsAny(hostPort, "[]") {
		return false
	}
	host, port, hasColon := strings.Cut(hostPort, ":")
	if host == "" {
		return false
	}
	if !hasColon {
		return true
	}
	return isAllDigits(port)
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidOCIRepoPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsAny(p, "[]") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func isValidOCIDigest(d string) bool {
	alg, encoded, ok := strings.Cut(d, ":")
	if !ok || alg == "" || encoded == "" || strings.ContainsAny(d, "@/") {
		return false
	}
	for i := 0; i < len(alg); i++ {
		c := alg[i]
		isLowerNum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if i == 0 && !isLowerNum {
			return false
		}
		if !isLowerNum && c != '+' && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	for i := 0; i < len(encoded); i++ {
		c := encoded[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '=' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}
