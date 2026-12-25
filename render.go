package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"text/template"
)

var templates = map[string]*template.Template{}

func init() {
	defs := map[string]string{
		"Spa":           spaTemplate,
		"Api":           apiTemplate,
		"Sql":           sqlTemplate,
		"NoSql":         nosqlTemplate,
		"ObjectStorage": objectstorageTemplate,
		"Topic":         topicTemplate,
		"Subscription":  subscriptionTemplate,
		"Wordpress":     wordpressTemplate,
		"WorkflowSpace": workflowSpaceTemplate,
	}
	for kind, tmpl := range defs {
		templates[kind] = template.Must(template.New(kind).Funcs(template.FuncMap{"q": quote}).Parse(tmpl))
	}
}

// quote renders a param as JSON, which is valid YAML on one line.
// Every value a Contributor sends passes through it, so none can start a new key or document.
func quote(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}

// RenderResource renders a platform XR YAML manifest from a writeRequest.
func RenderResource(r writeRequest) (string, error) {
	tmpl, ok := templates[r.Kind]
	if !ok {
		return "", fmt.Errorf("unknown kind: %s", r.Kind)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, r); err != nil {
		return "", fmt.Errorf("render %s: %w", r.Kind, err)
	}
	return buf.String(), nil
}

// RenderNamespace renders a namespace manifest.
//
// Shipping the Namespace as a file opts the workspace out of the ApplicationSet's
// managedNamespaceMetadata, which only labels a namespace ArgoCD creates itself,
// so both labels admission policy reads are set here instead.
//
// The sync-wave puts the Namespace in the last prune wave, because a namespace
// that starts terminating while managed resources still hold finalizers
// deadlocks and never finishes.
//
// The sandbox label lets Traefik's sandbox listener take this namespace's routes.
func RenderNamespace(name string) string {
	sandboxLabel := ""
	if strings.HasPrefix(name, guestPrefix) {
		sandboxLabel = "\n    platform.local.lab/sandbox: \"true\""
	}
	return fmt.Sprintf(`apiVersion: v1
kind: Namespace
metadata:
  name: %[1]s
  labels:
    platform.local.lab/workloads: "true"%[2]s
    pod-security.kubernetes.io/enforce: restricted
    pod-security.kubernetes.io/warn: restricted
    pod-security.kubernetes.io/audit: restricted
    istio-injection: enabled
  annotations:
    argocd.argoproj.io/sync-wave: "-1"
`, name, sandboxLabel)
}

// ────────────────────────────────────────────────
// Templates - one per platform resource kind
// ────────────────────────────────────────────────

const spaTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: Spa
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
  annotations:
    # A Spa naming an apiProxies target is rejected if that Api is not admitted
    # yet, so the Spa waits a wave. Namespace is -1, Api is 0, this is 1.
    argocd.argoproj.io/sync-wave: "1"
spec:
  parameters:
    image: {{ .Params.image | q }}
{{- if .Params.repo }}
    repo: {{ .Params.repo | q }}
{{- end }}
    host: {{ .Params.host | q }}
    replicas: {{ or .Params.replicas 1 | q }}
{{- if .Params.size }}
    size: {{ .Params.size | q }}
{{- end }}
{{- if .Params.contentSecurityPolicy }}
    contentSecurityPolicy: {{ .Params.contentSecurityPolicy | q }}
{{- end }}
{{- if .Params.proxiedApi }}
    apiProxies:
      - path: /api/
        app: {{ .Params.proxiedApi | q }}
{{- end }}
`

const apiTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: Api
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
  annotations:
    # AWS binding secrets need a second render pass to pick up the RolesAnywhere
    # profile ARN. Crossplane's 1m default poll made most sandboxes wait a full
    # extra minute for that pass - this bounds the wait to 5s.
    crossplane.io/poll-interval: "5s"
spec:
  parameters:
    image: {{ .Params.image | q }}
{{- if .Params.repo }}
    repo: {{ .Params.repo | q }}
{{- end }}
    port: {{ or .Params.port 8080 | q }}
{{- if .Params.metricsPort }}
    metricsPort: {{ .Params.metricsPort | q }}
{{- end }}
    replicas: {{ or .Params.replicas 1 | q }}
{{- if .Params.size }}
    size: {{ .Params.size | q }}
{{- end }}
{{- if .Params.host }}
    host: {{ .Params.host | q }}
{{- end }}
{{- if .Params.sqlRef }}
    sqlRef:
      name: {{ .Params.sqlRef | q }}
      backend: private-cloud
{{- end }}
{{- if .Params.nosqlRef }}
    nosqlRef:
      name: {{ .Params.nosqlRef | q }}
{{- end }}
{{- if .Params.objectStorageRefs }}
    objectStorageRefs:
      - name: {{ .Params.objectStorageRefs | q }}
{{- end }}
{{- if .Params.topicRef }}
    topicRef:
      name: {{ .Params.topicRef | q }}
{{- end }}
{{- if .Params.subscriptionRef }}
    subscriptionRef:
      name: {{ .Params.subscriptionRef | q }}
{{- end }}
{{- if .Params.cache }}
    cache:
      enabled: true
      backend: private-cloud
{{- end }}
{{- if .Params.readinessCheckPath }}
    readinessCheckPath: {{ .Params.readinessCheckPath | q }}
{{- end }}
{{- if .Params.workflowSpaceRef }}
    workflowSpaceRef:
      name: {{ .Params.workflowSpaceRef | q }}
{{- end }}
{{- if .Params.callerSpa }}
    provides:
      - name: demo
        auth: mesh
        allowedCallers:
          - namespace: {{ .Params.namespace | q }}
            app: {{ .Params.callerSpa | q }}
{{- end }}
`

const sqlTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: Sql
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    backend: {{ or .Params.backend "private-cloud" | q }}
    dataRetention: {{ or .Params.dataRetention "delete" | q }}
{{- if .Params.size }}
    size: {{ .Params.size | q }}
{{- end }}
{{- if .Params.storageSize }}
    storageSize: {{ .Params.storageSize | q }}
{{- end }}
{{- if .Params.consumerServiceAccounts }}
    consumerServiceAccounts:
{{- range .Params.consumerServiceAccounts }}
      - {{ . | q }}
{{- end }}
{{- end }}
`

const nosqlTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: NoSql
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    dataRetention: {{ or .Params.dataRetention "delete" | q }}
{{- if .Params.partitionKey }}
    partitionKey: {{ .Params.partitionKey | q }}
{{- end }}
{{- if .Params.partitionKeyType }}
    partitionKeyType: {{ .Params.partitionKeyType | q }}
{{- end }}
`

const objectstorageTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: ObjectStorage
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    dataRetention: {{ or .Params.dataRetention "delete" | q }}
`

const topicTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: Topic
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    streamName: {{ .Params.streamName | q }}
    subjects:
{{- range .Params.subjects }}
      - {{ . | q }}
{{- end }}
    retention: {{ or .Params.retention "limits" | q }}
    maxAge: {{ or .Params.maxAge "720h" | q }}
`

const subscriptionTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: Subscription
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    topicRef:
      name: {{ .Params.topicRef | q }}
{{- if .Params.filterSubject }}
    filterSubject: {{ .Params.filterSubject | q }}
{{- end }}
    deliverPolicy: {{ or .Params.deliverPolicy "all" | q }}
    ackPolicy: {{ or .Params.ackPolicy "explicit" | q }}
`

const wordpressTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: Wordpress
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    host: {{ .Params.host | q }}
    dataRetention: {{ or .Params.dataRetention "retain" | q }}
    size: {{ or .Params.size "sm" | q }}
{{- if .Params.storageSize }}
    storageSize: {{ .Params.storageSize | q }}
{{- end }}
{{- if .Params.dbStorageSize }}
    dbStorageSize: {{ .Params.dbStorageSize | q }}
{{- end }}
`

const workflowSpaceTemplate = `apiVersion: platform.local.lab/v1alpha1
kind: WorkflowSpace
metadata:
  name: {{ .Name | q }}
  namespace: {{ .Params.namespace | q }}
spec:
  parameters:
    # Temporal keeps closed workflows at least a day. The sandbox is gone long before.
    retention: "24h"
{{- if .Params.description }}
    description: {{ .Params.description | q }}
{{- end }}
`
