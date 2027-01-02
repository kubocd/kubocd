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

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"kubocd/internal/misc"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

const (
	// MaxContextRawBytes caps the raw JSON size of a single Context payload decoded by the controller.
	MaxContextRawBytes = 1 << 20
	// MaxMergedContextBytes caps cumulative raw JSON bytes merged across Context parents or Release.spec.contexts.
	MaxMergedContextBytes = 4 << 20
	// MaxMergedContextNodes caps cumulative decoded JSON value nodes across Context parents or Release.spec.contexts.
	MaxMergedContextNodes = 100000
	// MaxContextStatusBytes caps marshaled Context.status.context below etcd's 1.5 MiB request limit.
	MaxContextStatusBytes = 1 << 20
	// MaxContextObjectPayloadBytes caps combined Context.spec.context + Context.status.context below etcd's 1.5 MiB limit.
	MaxContextObjectPayloadBytes = 1280 << 10
	// MaxReleaseDebugDumpBytes caps optional Release.status.{context,parameters} debug dumps below etcd's 1.5 MiB limit.
	MaxReleaseDebugDumpBytes = 256 << 10
	// MaxConnectionValuesBytes caps cumulative raw Connection.spec.values decoded in one Release BuildInputModel pass.
	MaxConnectionValuesBytes = 4 << 20
	// MaxSpecPatchRawBytes caps the raw JSON size of a single specPatch payload.
	MaxSpecPatchRawBytes = 1 << 20
	// MaxCRDJSONDepth caps nesting depth for controller-decoded apiextensionsv1.JSON payloads.
	MaxCRDJSONDepth = 64
	// MaxCRDJSONNodes caps JSON nodes for controller-decoded apiextensionsv1.JSON payloads.
	MaxCRDJSONNodes       = 50000
	reasonContextTooLarge = "ContextTooLarge"
)

var errContextTooLarge = errors.New("context exceeds maximum size limit")

// contextDecodeError identifies a decoding failure without its diagnostic,
// which can quote Context values.
func contextDecodeError() error {
	return errors.New("context decoding error, message withheld, as it can quote the data")
}

type contextMergeBudget struct {
	usedBytes     int
	usedNodes     int
	maxSingle     int
	maxTotalBytes int
	maxTotalNodes int
}

func newContextMergeBudget(maxSingle, maxTotalBytes, maxTotalNodes int) *contextMergeBudget {
	return &contextMergeBudget{
		maxSingle:     maxSingle,
		maxTotalBytes: maxTotalBytes,
		maxTotalNodes: maxTotalNodes,
	}
}

// merge decodes addon and merges it into the owned accumulator map base in place
// (O(|addon|) instead of cloning base on each step) while enforcing per-entry and
// cumulative raw byte, JSON depth, and decoded node limits.
func (b *contextMergeBudget) merge(base map[string]interface{}, addon *apiextensionsv1.JSON) (map[string]interface{}, error) {
	if addon == nil {
		return base, nil
	}
	trimmed := bytes.TrimSpace(addon.Raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) || bytes.Equal(trimmed, []byte("null")) {
		return base, nil
	}
	n := len(addon.Raw)
	if n > b.maxSingle {
		return nil, fmt.Errorf("%w: single context exceeds %d bytes", errContextTooLarge, b.maxSingle)
	}
	if n > b.maxTotalBytes-b.usedBytes {
		return nil, fmt.Errorf("%w: cumulative merged contexts exceed %d bytes", errContextTooLarge, b.maxTotalBytes)
	}
	nodes, err := misc.CountJSONBounds(trimmed, MaxCRDJSONDepth, MaxCRDJSONNodes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errContextTooLarge, err)
	}
	if b.maxTotalNodes > 0 && nodes > b.maxTotalNodes-b.usedNodes {
		return nil, fmt.Errorf("%w: cumulative merged contexts exceed %d nodes", errContextTooLarge, b.maxTotalNodes)
	}
	inc := make(map[string]interface{})
	if trimmed[0] == '{' {
		if err := json.Unmarshal(trimmed, &inc); err != nil {
			return nil, contextDecodeError()
		}
	} else {
		if err := yaml.Unmarshal(addon.Raw, &inc); err != nil {
			return nil, contextDecodeError()
		}
	}
	b.usedBytes += n
	b.usedNodes += nodes
	return misc.MergeMapsInPlace(base, inc), nil
}
