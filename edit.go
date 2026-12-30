package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"
)

// editableParams lists the settings a Contributor can change on a running resource.
// Every other setting is fixed at create, set by CI, or kept out of the form.
// The schema endpoint marks these fields, so the form and this check always agree.
var editableParams = map[string][]string{
	"Api": {
		"size", "replicas", "port", "host", "readinessCheckPath", "metricsPort", "cache",
		"sqlRef", "nosqlRef", "objectStorageRefs", "topicRef", "subscriptionRef", "workflowSpaceRef",
		"managedSecretRefs", "consumes", "provides", "slo", "configFrom", "callsClusterApi", "repo",
	},
	"Spa":            {"size", "replicas", "host", "contentSecurityPolicy", "apiProxies", "slo", "repo"},
	"Sql":            {"size", "storageSize", "consumerServiceAccounts"},
	"NoSql":          {"dataRetention"},
	"ObjectStorage":  {"dataRetention"},
	"Wordpress":      {"size", "host", "storageSize", "dbStorageSize", "consumes", "slo"},
	"Topic":          {"subjects", "retention", "maxAge"},
	"Subscription":   {"filterSubject", "deliverPolicy", "ackPolicy"},
	"WorkflowSpace":  {"description", "retention"},
	"GraphApi":       {"size", "replicas", "graph", "slo"},
	"FederatedGraph": {"host", "replicas", "graphRef", "slo"},
	"ManagedSecret":  {"keys", "dataRetention"},
}

// editError is a refusal the person editing can act on, so its text goes in the response.
type editError string

func (e editError) Error() string { return string(e) }

// handleEditResource changes only the settings sent, leaving the rest of the file as it is.
// The body is a JSON merge patch on spec.parameters: null removes a setting.
func (a *app) handleEditResource(w http.ResponseWriter, r *http.Request) {
	if !requireContributor(w, r) {
		return
	}
	tenant, name := r.PathValue("name"), r.PathValue("resource")
	if !validWorkspaceName.MatchString(tenant) || !validWorkspaceName.MatchString(name) || isInfraFile(name+".yaml") {
		http.Error(w, "invalid workspace or resource name", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	var patch map[string]any
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil || len(patch) == 0 {
		http.Error(w, "send at least one setting to change", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	path := fmt.Sprintf("%s/%s.yaml", tenant, name)
	message := fmt.Sprintf("chore(%s): change %s on %s", tenant, strings.Join(slices.Sorted(maps.Keys(patch)), ", "), name)
	err := a.gh.editFile(ctx, path, message, func(content []byte) ([]byte, error) {
		if content == nil {
			return nil, errNotFound
		}
		return editXR(content, patch)
	})

	var refused editError
	switch {
	case errors.As(err, &refused):
		http.Error(w, refused.Error(), http.StatusUnprocessableEntity)
		return
	case errors.Is(err, errNotFound):
		http.Error(w, "resource not found", http.StatusNotFound)
		return
	case err != nil:
		slog.Error("edit resource", "path", path, "err", err)
		http.Error(w, "failed to save", http.StatusBadGateway)
		return
	}

	a.forgetResources(tenant)
	slog.Info("edited", "path", path)
	w.WriteHeader(http.StatusAccepted)
}

// editXR merges a patch into spec.parameters. Comments and every other setting survive.
func editXR(content []byte, patch map[string]any) ([]byte, error) {
	before := parseXR(content)
	if before == nil {
		return nil, editError("this file is not a platform resource")
	}
	for key := range patch {
		if !slices.Contains(editableParams[before.Kind], key) {
			return nil, editError(fmt.Sprintf("%q can't be changed here", key))
		}
	}
	if err := checkStorage(before.Spec, patch); err != nil {
		return nil, err
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return nil, err
	}
	params := child(child(doc.Content[0], "spec"), "parameters")
	if params == nil {
		return nil, editError("this resource has no settings to change")
	}
	if err := mergeNode(params, patch); err != nil {
		return nil, err
	}

	if _, needsCheck := templates[before.Kind]; needsCheck && before.Kind != "WorkflowSpace" {
		var merged map[string]any
		if err := params.Decode(&merged); err != nil {
			return nil, err
		}
		if err := validate(writeRequest{Kind: before.Kind, Name: before.Name, Params: merged}); err != nil {
			return nil, editError(err.Error())
		}
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	// The library can write odd text, such as a leading tab, in a form it can't read back.
	if parseXR(out.Bytes()) == nil {
		return nil, editError("a value has characters that can't be saved")
	}
	return out.Bytes(), nil
}

// mergeNode follows RFC 7396: objects merge, null removes, anything else replaces.
func mergeNode(target *yaml.Node, patch map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(patch)) {
		value, old := patch[key], child(target, key)
		if value == nil {
			if i := slices.Index(target.Content, old); i > 0 {
				target.Content = slices.Delete(target.Content, i-1, i+1)
			}
			continue
		}
		if old == nil {
			name := &yaml.Node{}
			name.SetString(key)
			old = &yaml.Node{}
			target.Content = append(target.Content, name, old)
		}
		if sub, ok := value.(map[string]any); ok {
			if old.Kind != yaml.MappingNode {
				*old = yaml.Node{Kind: yaml.MappingNode}
			}
			if err := mergeNode(old, sub); err != nil {
				return err
			}
			continue
		}
		if list, ok := value.([]any); ok && old.Kind == yaml.SequenceNode {
			if err := mergeList(old, list); err != nil {
				return err
			}
			continue
		}
		comment := old.LineComment
		if err := old.Encode(value); err != nil {
			return err
		}
		old.LineComment = comment
	}
	return nil
}

// mergeList replaces a list. Entries that stay the same keep their comments and layout.
func mergeList(target *yaml.Node, list []any) error {
	kept := make(map[string][]*yaml.Node)
	for _, node := range target.Content {
		var value any
		if err := node.Decode(&value); err != nil {
			return err
		}
		text, err := json.Marshal(value)
		if err != nil {
			return err
		}
		kept[string(text)] = append(kept[string(text)], node)
	}
	entries := make([]*yaml.Node, 0, len(list))
	for _, value := range list {
		text, err := json.Marshal(value)
		if err != nil {
			return err
		}
		if same := kept[string(text)]; len(same) > 0 {
			entries, kept[string(text)] = append(entries, same[0]), same[1:]
			continue
		}
		node := &yaml.Node{}
		if err := node.Encode(value); err != nil {
			return err
		}
		entries = append(entries, node)
	}
	target.Content = entries
	return nil
}

// child returns the value of a key, or nil when it is not there.
func child(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

// checkStorage refuses a smaller disk here, because the cluster would refuse it after the commit.
func checkStorage(params, patch map[string]any) error {
	for _, key := range []string{"storageSize", "dbStorageSize"} {
		value, sent := patch[key]
		if !sent {
			continue
		}
		text, _ := value.(string)
		size, err := resource.ParseQuantity(text)
		if err != nil {
			return editError(key + " needs a size such as 10Gi")
		}
		old, _ := params[key].(string)
		if was, err := resource.ParseQuantity(old); err == nil && size.Cmp(was) < 0 {
			return editError(fmt.Sprintf("Storage can only grow. It is %s now", old))
		}
	}
	return nil
}

// forgetResources drops a workspace's cached listing after a write.
func (a *app) forgetResources(workspace string) {
	a.resourceCacheMu.Lock()
	delete(a.resourceCache, workspace)
	a.resourceCacheMu.Unlock()
}
