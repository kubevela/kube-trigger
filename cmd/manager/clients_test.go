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

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

const gatewayPrefix = "/apis/cluster.core.oam.dev/v1alpha1/clustergateways/"

// fakeGateway serves discovery for each cluster behind cluster-gateway's proxy
// path, and records which clusters were asked.
type fakeGateway struct {
	mu    sync.Mutex
	asked map[string]int
	// kinds is what each cluster's core group serves.
	kinds map[string][]string
}

func (g *fakeGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cluster, path := "local", r.URL.Path
	if rest, ok := strings.CutPrefix(path, gatewayPrefix); ok {
		cluster, path, _ = strings.Cut(rest, "/proxy")
	}
	g.mu.Lock()
	g.asked[cluster]++
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	var out interface{}
	switch path {
	case "/api":
		out = metav1.APIVersions{TypeMeta: metav1.TypeMeta{Kind: "APIVersions"}, Versions: []string{"v1"}}
	case "/apis":
		out = metav1.APIGroupList{TypeMeta: metav1.TypeMeta{Kind: "APIGroupList", APIVersion: "v1"}}
	case "/api/v1":
		list := metav1.APIResourceList{TypeMeta: metav1.TypeMeta{Kind: "APIResourceList"}, GroupVersion: "v1"}
		for _, k := range g.kinds[cluster] {
			list.APIResources = append(list.APIResources, metav1.APIResource{Name: strings.ToLower(k) + "s", Kind: k,
				Namespaced: true, Verbs: metav1.Verbs{"list", "watch"}})
		}
		out = list
	default:
		http.NotFound(w, r)
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}

func TestARemoteClusterResolvesKindsAgainstItself(t *testing.T) {
	g := &fakeGateway{asked: map[string]int{}, kinds: map[string][]string{"prod": {"Widget"}}}
	srv := httptest.NewServer(g)
	defer srv.Close()
	local := meta.NewDefaultRESTMapper(nil)
	clients, err := gatewayClients(&rest.Config{Host: srv.URL}, local)
	require.NoError(t, err)

	_, m, err := clients(context.Background(), "local")
	require.NoError(t, err)
	require.Same(t, local, m, "the local cluster keeps the manager's own mapper")

	_, prod, err := clients(context.Background(), "prod")
	require.NoError(t, err)
	mapping, err := prod.RESTMapping(schema.GroupKind{Kind: "Widget"}, "v1")
	require.NoError(t, err, "Widget is installed on prod only")
	require.Equal(t, "widgets", mapping.Resource.Resource)
	g.mu.Lock()
	require.NotZero(t, g.asked["prod"])
	require.Zero(t, g.asked["local"], "discovery for prod never asks the hub")
	g.mu.Unlock()

	_, again, err := clients(context.Background(), "prod")
	require.NoError(t, err)
	require.Same(t, prod, again, "one mapper per cluster")
}
