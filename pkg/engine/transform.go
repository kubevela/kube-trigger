/*
Copyright 2026 The KubeVela Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

SPDX-License-Identifier: Apache-2.0
*/

package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"
)

const lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"

var secretResource = schema.GroupVersionResource{Version: "v1", Resource: "secrets"}

// hashedPrefix marks a Secret value the cache holds as its hash.
const hashedPrefix = "sha256:"

// cacheTransform trims what a watch caches: managedFields and kubectl's copy
// of the last applied object, which no trigger reads, and, unless keepSecrets,
// a Secret's values, kept only as hashes so a change still shows.
func cacheTransform(gvr schema.GroupVersionResource, keepSecrets bool) cache.TransformFunc {
	hashSecrets := gvr == secretResource && !keepSecrets
	return func(in interface{}) (interface{}, error) {
		u, ok := in.(*unstructured.Unstructured)
		if !ok {
			return in, nil
		}
		u.SetManagedFields(nil)
		if a := u.GetAnnotations(); a != nil {
			if _, ok := a[lastAppliedAnnotation]; ok {
				delete(a, lastAppliedAnnotation)
				u.SetAnnotations(a)
			}
		}
		if hashSecrets {
			hashSecretData(u.Object)
		}
		return u, nil
	}
}

// hashSecretData replaces each value with its hash. A value already hashed is
// left as it is, since an informer may transform an object more than once;
// base64 has no colon, so no Secret value starts with hashedPrefix.
func hashSecretData(obj map[string]interface{}) {
	delete(obj, "stringData")
	data, ok := obj["data"].(map[string]interface{})
	if !ok {
		return
	}
	for k, v := range data {
		s, _ := v.(string)
		if strings.HasPrefix(s, hashedPrefix) {
			continue
		}
		sum := sha256.Sum256([]byte(s))
		data[k] = hashedPrefix + hex.EncodeToString(sum[:8])
	}
}
