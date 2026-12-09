package config

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
)

const (
	DefaultProbeImage                  = "nicolaka/netshoot:latest"
	DefaultProbeConfigMapName          = "traffic-operator-config"
	ProbeImageConfigMapKey             = "DEFAULT_PROBE_IMAGE"
	ProbeResourcesConfigMapKey         = "PROBE_RESOURCES"
	ProbePodSecurityConfigMapKey       = "PROBE_POD_SECURITY_CONTEXT"
	ProbeContainerSecurityConfigMapKey = "PROBE_CONTAINER_SECURITY_CONTEXT"
	ServiceAccountNamespacePath        = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	ConfigMapNameEnvironmentVar        = "TRAFFIC_OPERATOR_CONFIGMAP_NAME"
	PodNamespaceEnvironmentVar         = "POD_NAMESPACE"
)

const probeAllCapabilities corev1.Capability = "ALL"

type Settings struct {
	DefaultProbeImage string
	ConfigMapName     string
	Namespace         string
}

type ProbeJobSettings struct {
	DefaultProbeImage        string
	Resources                corev1.ResourceRequirements
	PodSecurityContext       corev1.PodSecurityContext
	ContainerSecurityContext corev1.SecurityContext
}

type probePodSecurityContext struct {
	RunAsNonRoot   *bool                `json:"runAsNonRoot"`
	RunAsUser      *int64               `json:"runAsUser"`
	RunAsGroup     *int64               `json:"runAsGroup"`
	SeccompProfile *probeSeccompProfile `json:"seccompProfile"`
}

type probeSeccompProfile struct {
	Type corev1.SeccompProfileType `json:"type"`
}

type probeContainerSecurityContext struct {
	AllowPrivilegeEscalation *bool              `json:"allowPrivilegeEscalation"`
	ReadOnlyRootFilesystem   *bool              `json:"readOnlyRootFilesystem"`
	Capabilities             *probeCapabilities `json:"capabilities"`
}

type probeCapabilities struct {
	Add  []corev1.Capability `json:"add,omitempty"`
	Drop []corev1.Capability `json:"drop,omitempty"`
}

func DefaultProbeJobSettings() ProbeJobSettings {
	podSecurity := defaultProbePodSecurityContext()
	containerSecurity := defaultProbeContainerSecurityContext()
	return ProbeJobSettings{
		DefaultProbeImage: DefaultProbeImage,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("10m"),
				corev1.ResourceMemory: resource.MustParse("32Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("500m"),
				corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
		PodSecurityContext:       toPodSecurityContext(podSecurity),
		ContainerSecurityContext: toContainerSecurityContext(containerSecurity),
	}
}

func DefaultProbeConfigMapData(defaultImage string) (map[string]string, error) {
	settings := DefaultProbeJobSettings()
	if strings.TrimSpace(defaultImage) != "" {
		settings.DefaultProbeImage = strings.TrimSpace(defaultImage)
	}

	resources, err := json.Marshal(settings.Resources)
	if err != nil {
		return nil, fmt.Errorf("encode default probe resources: %w", err)
	}
	podSecurity, err := json.Marshal(defaultProbePodSecurityContext())
	if err != nil {
		return nil, fmt.Errorf("encode default probe pod security context: %w", err)
	}
	containerSecurity, err := json.Marshal(defaultProbeContainerSecurityContext())
	if err != nil {
		return nil, fmt.Errorf("encode default probe container security context: %w", err)
	}
	return map[string]string{
		ProbeImageConfigMapKey:             settings.DefaultProbeImage,
		ProbeResourcesConfigMapKey:         string(resources),
		ProbePodSecurityConfigMapKey:       string(podSecurity),
		ProbeContainerSecurityConfigMapKey: string(containerSecurity),
	}, nil
}

func LoadProbeJobSettings(data map[string]string) (ProbeJobSettings, error) {
	defaults := DefaultProbeJobSettings()
	settings := defaults

	image := strings.TrimSpace(data[ProbeImageConfigMapKey])
	if image == "" {
		return ProbeJobSettings{}, fmt.Errorf("ConfigMap key %s is required", ProbeImageConfigMapKey)
	}
	settings.DefaultProbeImage = image

	if value, ok := data[ProbeResourcesConfigMapKey]; ok {
		if err := decodeConfigJSON(ProbeResourcesConfigMapKey, value, &settings.Resources); err != nil {
			return ProbeJobSettings{}, err
		}
	}
	podSecurity := defaultProbePodSecurityContext()
	if value, ok := data[ProbePodSecurityConfigMapKey]; ok {
		if err := decodeConfigJSON(ProbePodSecurityConfigMapKey, value, &podSecurity); err != nil {
			return ProbeJobSettings{}, err
		}
	}
	containerSecurity := defaultProbeContainerSecurityContext()
	if value, ok := data[ProbeContainerSecurityConfigMapKey]; ok {
		if err := decodeConfigJSON(ProbeContainerSecurityConfigMapKey, value, &containerSecurity); err != nil {
			return ProbeJobSettings{}, err
		}
	}
	if err := validateProbeResources(settings.Resources); err != nil {
		return ProbeJobSettings{}, err
	}
	if err := validateProbeSecurityContexts(podSecurity, containerSecurity); err != nil {
		return ProbeJobSettings{}, err
	}
	settings.PodSecurityContext = toPodSecurityContext(podSecurity)
	settings.ContainerSecurityContext = toContainerSecurityContext(containerSecurity)
	return settings, nil
}

func defaultProbePodSecurityContext() probePodSecurityContext {
	return probePodSecurityContext{
		RunAsNonRoot:   ptr.To(true),
		RunAsUser:      ptr.To(int64(65534)),
		RunAsGroup:     ptr.To(int64(65534)),
		SeccompProfile: &probeSeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func defaultProbeContainerSecurityContext() probeContainerSecurityContext {
	return probeContainerSecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities: &probeCapabilities{
			Drop: []corev1.Capability{probeAllCapabilities},
		},
	}
}

func toPodSecurityContext(config probePodSecurityContext) corev1.PodSecurityContext {
	return corev1.PodSecurityContext{
		RunAsNonRoot: config.RunAsNonRoot,
		RunAsUser:    config.RunAsUser,
		RunAsGroup:   config.RunAsGroup,
		SeccompProfile: &corev1.SeccompProfile{
			Type: config.SeccompProfile.Type,
		},
	}
}

func toContainerSecurityContext(config probeContainerSecurityContext) corev1.SecurityContext {
	return corev1.SecurityContext{
		AllowPrivilegeEscalation: config.AllowPrivilegeEscalation,
		ReadOnlyRootFilesystem:   config.ReadOnlyRootFilesystem,
		Capabilities: &corev1.Capabilities{
			Add:  append([]corev1.Capability(nil), config.Capabilities.Add...),
			Drop: append([]corev1.Capability(nil), config.Capabilities.Drop...),
		},
	}
}

func decodeConfigJSON(key, value string, destination any) error {
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return fmt.Errorf("parse ConfigMap key %s: %w", key, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return fmt.Errorf("parse ConfigMap key %s: multiple JSON values", key)
		}
		return fmt.Errorf("parse ConfigMap key %s: %w", key, err)
	}
	return nil
}

func validateProbeResources(resources corev1.ResourceRequirements) error {
	if resources.Requests == nil || resources.Limits == nil {
		return fmt.Errorf("probe resources must specify CPU and memory requests and limits")
	}
	var zero resource.Quantity
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		request, requestExists := resources.Requests[name]
		limit, limitExists := resources.Limits[name]
		if !requestExists || !limitExists {
			return fmt.Errorf("probe resources must specify %s requests and limits", name)
		}
		if request.Cmp(zero) <= 0 || limit.Cmp(zero) <= 0 {
			return fmt.Errorf("probe resource %s requests and limits must be positive", name)
		}
	}
	for name, request := range resources.Requests {
		if request.Cmp(zero) < 0 {
			return fmt.Errorf("probe resource %s request cannot be negative", name)
		}
		if limit, exists := resources.Limits[name]; exists && request.Cmp(limit) > 0 {
			return fmt.Errorf("probe resource %s request exceeds its limit", name)
		}
	}
	for name, limit := range resources.Limits {
		if limit.Cmp(zero) < 0 {
			return fmt.Errorf("probe resource %s limit cannot be negative", name)
		}
	}
	return nil
}

func validateProbeSecurityContexts(pod probePodSecurityContext, container probeContainerSecurityContext) error {
	if pod.RunAsNonRoot == nil || !*pod.RunAsNonRoot ||
		pod.RunAsUser == nil || *pod.RunAsUser <= 0 ||
		pod.RunAsGroup == nil || *pod.RunAsGroup <= 0 ||
		pod.SeccompProfile == nil || pod.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		return fmt.Errorf("probe pod security context must enforce non-root execution and RuntimeDefault seccomp")
	}
	if container.AllowPrivilegeEscalation == nil || *container.AllowPrivilegeEscalation ||
		container.ReadOnlyRootFilesystem == nil || !*container.ReadOnlyRootFilesystem ||
		container.Capabilities == nil || len(container.Capabilities.Add) > 0 ||
		!containsCapability(container.Capabilities.Drop, probeAllCapabilities) {
		return fmt.Errorf("probe container security context must disable privilege escalation, use a read-only root filesystem, and drop all capabilities")
	}
	return nil
}

func containsCapability(capabilities []corev1.Capability, target corev1.Capability) bool {
	for _, capability := range capabilities {
		if capability == target {
			return true
		}
	}
	return false
}

func Load() (Settings, error) {
	return load(os.Getenv, os.ReadFile)
}

func load(getenv func(string) string, readFile func(string) ([]byte, error)) (Settings, error) {
	settings := Settings{
		DefaultProbeImage: strings.TrimSpace(getenv(ProbeImageConfigMapKey)),
		ConfigMapName:     strings.TrimSpace(getenv(ConfigMapNameEnvironmentVar)),
		Namespace:         strings.TrimSpace(getenv(PodNamespaceEnvironmentVar)),
	}
	if settings.DefaultProbeImage == "" {
		settings.DefaultProbeImage = DefaultProbeImage
	}
	if settings.ConfigMapName == "" {
		settings.ConfigMapName = DefaultProbeConfigMapName
	}
	if settings.Namespace == "" {
		namespaceBytes, err := readFile(ServiceAccountNamespacePath)
		if err != nil {
			return Settings{}, fmt.Errorf(
				"determine operator namespace from %s or %s: %w",
				PodNamespaceEnvironmentVar,
				ServiceAccountNamespacePath,
				err,
			)
		}
		settings.Namespace = strings.TrimSpace(string(namespaceBytes))
		if settings.Namespace == "" {
			return Settings{}, fmt.Errorf("operator namespace is empty in %s", ServiceAccountNamespacePath)
		}
	}
	return settings, nil
}
