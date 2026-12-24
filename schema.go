package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var xrdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.crossplane.io",
	Version:  "v2",
	Resource: "compositeresourcedefinitions",
}

func (a *app) handleGetSchema(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")

	plural, ok := pluralForKind(kind)
	if !ok {
		http.Error(w, fmt.Sprintf("unknown kind: %q", kind), http.StatusBadRequest)
		return
	}
	xrdName := plural + "." + xrGroup

	if a.dynClient == nil {
		http.Error(w, "k8s unavailable", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	xrd, err := a.dynClient.Resource(xrdGVR).Get(ctx, xrdName, metav1.GetOptions{})
	if err != nil {
		slog.Warn("get schema", "kind", kind, "err", err)
		http.Error(w, "schema not found", http.StatusNotFound)
		return
	}

	params := extractParametersSchema(xrd)
	markEditable(params, kind)
	writeJSON(w, params)
}

// extractParametersSchema pulls spec.versions[0].schema.openAPIV3Schema.properties.spec.properties.parameters
// from an XRD and returns it as a plain map for the Angular client.
func extractParametersSchema(xrd *unstructured.Unstructured) map[string]any {
	versions, _, _ := unstructured.NestedSlice(xrd.Object, "spec", "versions")
	if len(versions) == 0 {
		return nil
	}
	v, ok := versions[0].(map[string]any)
	if !ok {
		return nil
	}

	params, _, _ := nestedMap(v,
		"schema", "openAPIV3Schema",
		"properties", "spec",
		"properties", "parameters",
	)
	return params
}

// markEditable flags the settings handleEditResource accepts, so the form offers only those.
func markEditable(params map[string]any, kind string) {
	for _, key := range editableParams[kind] {
		if field, ok, _ := nestedMap(params, "properties", key); ok {
			field["editable"] = true
		}
	}
}

// nestedMap walks a chain of keys through nested map[string]any values.
func nestedMap(obj map[string]any, keys ...string) (map[string]any, bool, error) {
	cur := obj
	for _, k := range keys {
		v, ok := cur[k]
		if !ok {
			return nil, false, nil
		}
		next, ok := v.(map[string]any)
		if !ok {
			return nil, false, fmt.Errorf("key %q is not an object", k)
		}
		cur = next
	}
	return cur, true, nil
}

// handleGetResourceValues fetches live spec.parameters from the cluster for a named XR.
func (a *app) handleGetResourceValues(w http.ResponseWriter, r *http.Request) {
	tenant := r.PathValue("name")
	resource := r.PathValue("resource")
	if !validWorkspaceName.MatchString(tenant) || !validWorkspaceName.MatchString(resource) {
		http.Error(w, "invalid workspace or resource name", http.StatusBadRequest)
		return
	}

	if a.dynClient == nil {
		http.Error(w, "k8s unavailable", http.StatusServiceUnavailable)
		return
	}

	// ?kind= is needed when two kinds share a name, e.g. a GraphApi and the
	// Api it composes. Without it, kind comes from the broadcaster cache.
	kind := r.URL.Query().Get("kind")
	if kind == "" {
		a.bcast.mu.RLock()
		for _, v := range a.bcast.cache {
			if v.Workspace == tenant && v.Name == resource {
				kind = v.Kind
				break
			}
		}
		a.bcast.mu.RUnlock()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	plural, ok := pluralForKind(kind)
	if !ok {
		// Fallback: scan all known plurals to find the resource.
		params, found := findResourceParams(ctx, a.dynClient, tenant, resource)
		if !found {
			http.Error(w, "resource not found in cluster", http.StatusNotFound)
			return
		}
		delete(params, "namespace")
		writeJSON(w, params)
		return
	}

	gvr := schema.GroupVersionResource{Group: xrGroup, Version: xrVersion, Resource: plural}
	obj, err := xrClient(a.dynClient, gvr, tenant).Get(ctx, resource, metav1.GetOptions{})
	if err != nil {
		slog.Warn("get resource values", "workspace", tenant, "resource", resource, "err", err)
		http.Error(w, "resource not found in cluster", http.StatusNotFound)
		return
	}

	params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	delete(params, "namespace")
	writeJSON(w, params)
}

// Every platform XRD is Namespaced, so all XR Get calls need a namespace.
func xrClient(client dynamic.Interface, gvr schema.GroupVersionResource, namespace string) dynamic.ResourceInterface {
	return client.Resource(gvr).Namespace(namespace)
}

// findResourceParams scans all known XR plurals to locate a resource by name+namespace.
func findResourceParams(ctx context.Context, client dynamic.Interface, tenant, name string) (map[string]any, bool) {
	for _, res := range watchedResources {
		gvr := schema.GroupVersionResource{Group: xrGroup, Version: xrVersion, Resource: res.plural}
		obj, err := xrClient(client, gvr, tenant).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		t, _, _ := unstructured.NestedString(obj.Object, "spec", "parameters", "namespace")
		// t == "" means this kind has no namespace param (e.g. Topic, Subscription) - accept the match.
		if t != "" && t != tenant {
			continue
		}
		params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
		return params, true
	}
	return nil, false
}
