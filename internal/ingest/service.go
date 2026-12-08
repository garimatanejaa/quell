package ingest

import (
	"regexp"
	"strings"
)

// serviceKeys are fields that name the service, in order of preference.
// Dotted names are looked up both as flat keys and as nested objects.
var serviceKeys = []string{
	"service", "service.name", "service_name", "serviceName", "app", "application",
	"deployment_name", "deployment",
	"kubernetes.labels.app", "kubernetes.labels.app.kubernetes.io/name", "kubernetes.labels.app_kubernetes_io/name",
	"kubernetes.container_name", "kubernetes.container.name", "container_name",
	"kubernetes.pod_name", "kubernetes.pod.name", "pod_name", "pod",
}

// serviceOf names the service a JSON log line came from, or "".
func serviceOf(obj map[string]any) string {
	for _, k := range serviceKeys {
		if s := lookup(obj, k); s != "" {
			return ServiceName(s)
		}
	}
	// Fluent Bit tags: kubernetes.var.log.containers.<pod>_<namespace>_<container>-<id>.log
	for _, k := range []string{"tag_key", "tag", "kubernetes_tag"} {
		if s, ok := obj[k].(string); ok {
			if m := tagRe.FindStringSubmatch(s); m != nil {
				return ServiceName(m[1])
			}
		}
	}
	return ""
}

var tagRe = regexp.MustCompile(`containers\.([a-z0-9][a-z0-9.-]*?)_[a-z0-9-]+_`)

// lookup reads a string at a dotted key: as one flat key, or by walking
// nested objects ("kubernetes.labels.app").
func lookup(obj map[string]any, key string) string {
	if s, ok := obj[key].(string); ok {
		return s
	}
	head, rest, ok := strings.Cut(key, ".")
	if !ok {
		return ""
	}
	if inner, ok := obj[head].(map[string]any); ok {
		// The rest may itself be a flat key with dots, as in
		// labels {"app.kubernetes.io/name": ...}.
		return lookup(inner, rest)
	}
	return ""
}

// Pod names end in a ReplicaSet hash and a random suffix
// (booking-service-7dbc898cb-jz4wb), or a StatefulSet ordinal (kafka-0).
// Kubernetes draws those from an alphabet without vowels, so a real word
// at the end of a name (admin-panel) is never taken for one.
var (
	podSuffixRe = regexp.MustCompile(`-(?:[bcdfghjklmnpqrstvwxz2456789]{6,10}-)?[bcdfghjklmnpqrstvwxz2456789]{5}$`)
	ordinalRe   = regexp.MustCompile(`-\d+$`)
)

// ServiceName turns a pod or deployment name into the service's name:
// booking-service-7dbc898cb-jz4wb and booking-service-deployment both
// become booking-service.
func ServiceName(s string) string {
	s = strings.TrimSpace(s)
	s = podSuffixRe.ReplaceAllString(s, "")
	s = ordinalRe.ReplaceAllString(s, "")
	return strings.TrimSuffix(s, "-deployment")
}
