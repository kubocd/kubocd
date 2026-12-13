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

package controller

import (
	"container/list"
	kv1alpha1 "kubocd/api/v1alpha1"
	"kubocd/internal/kuboschema"
	"sync"

	"k8s.io/apimachinery/pkg/types"
)

const maxCompiledContracts = 512

type contractCacheKey struct {
	kind            kv1alpha1.Kind
	uid             types.UID
	resourceVersion string
}

type compiledContractEntry struct {
	defaultValues map[string]interface{}
	schema        map[string]interface{}
	goSchema      *kuboschema.Schema
	err           error
}

type compiledContractClaimEntry struct {
	claim *contractClaim
	err   error
}

type lruCache[K comparable, V any] struct {
	mu       sync.Mutex
	capacity int
	entries  map[K]*list.Element
	order    *list.List
}

type lruItem[K comparable, V any] struct {
	key   K
	value V
}

func newLRUCache[K comparable, V any](capacity int) *lruCache[K, V] {
	return &lruCache[K, V]{
		capacity: capacity,
		entries:  make(map[K]*list.Element, capacity),
		order:    list.New(),
	}
}

func (c *lruCache[K, V]) get(key K) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*lruItem[K, V]).value, true
	}
	var zero V
	return zero, false
}

func (c *lruCache[K, V]) put(key K, value V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		elem.Value.(*lruItem[K, V]).value = value
		return
	}
	elem := c.order.PushFront(&lruItem[K, V]{key: key, value: value})
	c.entries[key] = elem
	if c.order.Len() > c.capacity {
		oldest := c.order.Back()
		if oldest != nil {
			c.order.Remove(oldest)
			delete(c.entries, oldest.Value.(*lruItem[K, V]).key)
		}
	}
}

func (c *lruCache[K, V]) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[K]*list.Element, c.capacity)
	c.order.Init()
}

var (
	compiledContractCache      = newLRUCache[contractCacheKey, compiledContractEntry](maxCompiledContracts)
	compiledContractClaimCache = newLRUCache[contractCacheKey, compiledContractClaimEntry](maxCompiledContracts)
)

func cacheKeyForContract(contract kv1alpha1.ContractFacade) (contractCacheKey, bool) {
	uid := contract.GetUID()
	rv := contract.GetResourceVersion()
	if uid == "" || rv == "" {
		return contractCacheKey{}, false
	}
	return contractCacheKey{
		kind:            contract.GetKind(),
		uid:             uid,
		resourceVersion: rv,
	}, true
}
