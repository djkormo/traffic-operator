package config

import (
	"fmt"
	"os"
	"strings"
)

const (
	DefaultProbeImage           = "nicolaka/netshoot:latest"
	DefaultProbeConfigMapName   = "traffic-operator-config"
	ProbeImageConfigMapKey      = "DEFAULT_PROBE_IMAGE"
	ServiceAccountNamespacePath = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
	ConfigMapNameEnvironmentVar = "TRAFFIC_OPERATOR_CONFIGMAP_NAME"
	PodNamespaceEnvironmentVar  = "POD_NAMESPACE"
	HelmReleaseEnvironmentVar   = "HELM_RELEASE_NAME"
)

type Settings struct {
	DefaultProbeImage string
	ConfigMapName     string
	Namespace         string
	HelmReleaseName   string
}

func Load() (Settings, error) {
	return load(os.Getenv, os.ReadFile)
}

func load(getenv func(string) string, readFile func(string) ([]byte, error)) (Settings, error) {
	settings := Settings{
		DefaultProbeImage: strings.TrimSpace(getenv(ProbeImageConfigMapKey)),
		ConfigMapName:     strings.TrimSpace(getenv(ConfigMapNameEnvironmentVar)),
		Namespace:         strings.TrimSpace(getenv(PodNamespaceEnvironmentVar)),
		HelmReleaseName:   strings.TrimSpace(getenv(HelmReleaseEnvironmentVar)),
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
