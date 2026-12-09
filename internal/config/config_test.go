package config

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const testCustomProbeImage = "custom/probe:v1"

func TestLoadUsesEnvironmentValuesAndDefaults(t *testing.T) {
	values := map[string]string{
		ProbeImageConfigMapKey:      " " + testCustomProbeImage + " ",
		ConfigMapNameEnvironmentVar: "",
		PodNamespaceEnvironmentVar:  " operator-system ",
	}
	settings, err := load(func(key string) string { return values[key] }, func(string) ([]byte, error) {
		t.Fatal("namespace file should not be read when POD_NAMESPACE is set")
		return nil, nil
	})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if settings.DefaultProbeImage != testCustomProbeImage {
		t.Errorf("DefaultProbeImage = %q, want %q", settings.DefaultProbeImage, testCustomProbeImage)
	}
	if settings.ConfigMapName != DefaultProbeConfigMapName {
		t.Errorf("ConfigMapName = %q, want default %q", settings.ConfigMapName, DefaultProbeConfigMapName)
	}
	if settings.Namespace != "operator-system" {
		t.Errorf("Namespace = %q, want %q", settings.Namespace, "operator-system")
	}
}

func TestLoadUsesServiceAccountNamespaceFileAndDefaults(t *testing.T) {
	values := map[string]string{
		ProbeImageConfigMapKey:      "",
		ConfigMapNameEnvironmentVar: " custom-config ",
		PodNamespaceEnvironmentVar:  "",
	}
	settings, err := load(func(key string) string { return values[key] }, func(path string) ([]byte, error) {
		if path != ServiceAccountNamespacePath {
			t.Fatalf("namespace file path = %q, want %q", path, ServiceAccountNamespacePath)
		}
		return []byte(" operator-system \n"), nil
	})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if settings.DefaultProbeImage != DefaultProbeImage {
		t.Errorf("DefaultProbeImage = %q, want default %q", settings.DefaultProbeImage, DefaultProbeImage)
	}
	if settings.ConfigMapName != "custom-config" {
		t.Errorf("ConfigMapName = %q, want %q", settings.ConfigMapName, "custom-config")
	}
	if settings.Namespace != "operator-system" {
		t.Errorf("Namespace = %q, want %q", settings.Namespace, "operator-system")
	}
}

func TestLoadReturnsNamespaceFileError(t *testing.T) {
	readErr := errors.New("permission denied")
	_, err := load(func(string) string { return "" }, func(string) ([]byte, error) {
		return nil, readErr
	})
	if !errors.Is(err, readErr) {
		t.Fatalf("load error = %v, want wrapped %v", err, readErr)
	}
	if !strings.Contains(err.Error(), PodNamespaceEnvironmentVar) ||
		!strings.Contains(err.Error(), ServiceAccountNamespacePath) {
		t.Errorf("load error %q does not identify namespace sources", err)
	}
}

func TestLoadRejectsEmptyNamespaceFile(t *testing.T) {
	_, err := load(func(string) string { return "" }, func(string) ([]byte, error) {
		return []byte(" \n\t "), nil
	})
	if err == nil || !strings.Contains(err.Error(), "operator namespace is empty") {
		t.Fatalf("load error = %v, want empty namespace error", err)
	}
}

func TestLoadProbeJobSettingsUsesDefaultsForLegacyConfigMap(t *testing.T) {
	settings, err := LoadProbeJobSettings(map[string]string{
		ProbeImageConfigMapKey: " " + testCustomProbeImage + " ",
	})
	if err != nil {
		t.Fatalf("load legacy probe ConfigMap: %v", err)
	}
	if settings.DefaultProbeImage != testCustomProbeImage {
		t.Errorf("DefaultProbeImage = %q, want %s", settings.DefaultProbeImage, testCustomProbeImage)
	}
	cpuRequest := settings.Resources.Requests[corev1.ResourceCPU]
	if cpuRequest.Cmp(resource.MustParse("10m")) != 0 {
		t.Errorf("CPU request = %s, want 10m", cpuRequest.String())
	}
	if settings.PodSecurityContext.RunAsNonRoot == nil || !*settings.PodSecurityContext.RunAsNonRoot {
		t.Error("expected non-root pod security context")
	}
	if settings.ContainerSecurityContext.ReadOnlyRootFilesystem == nil ||
		!*settings.ContainerSecurityContext.ReadOnlyRootFilesystem {
		t.Error("expected read-only root filesystem")
	}
}

func TestProbeConfigMapDefaultsRoundTrip(t *testing.T) {
	data, err := DefaultProbeConfigMapData(testCustomProbeImage)
	if err != nil {
		t.Fatalf("build default probe ConfigMap data: %v", err)
	}
	settings, err := LoadProbeJobSettings(data)
	if err != nil {
		t.Fatalf("load default probe ConfigMap data: %v", err)
	}
	if settings.DefaultProbeImage != testCustomProbeImage {
		t.Errorf("DefaultProbeImage = %q, want %s", settings.DefaultProbeImage, testCustomProbeImage)
	}
	if settings.ContainerSecurityContext.Capabilities == nil ||
		len(settings.ContainerSecurityContext.Capabilities.Drop) != 1 ||
		settings.ContainerSecurityContext.Capabilities.Drop[0] != probeAllCapabilities {
		t.Error("expected all Linux capabilities to be dropped")
	}
}

func TestLoadProbeJobSettingsAcceptsSafeOverrides(t *testing.T) {
	data, err := DefaultProbeConfigMapData(testCustomProbeImage)
	if err != nil {
		t.Fatalf("build default probe ConfigMap data: %v", err)
	}
	data[ProbeResourcesConfigMapKey] = `{"requests":{"cpu":"50m","memory":"64Mi"},"limits":{"cpu":"250m","memory":"256Mi"}}`
	data[ProbePodSecurityConfigMapKey] = `{"runAsNonRoot":true,"runAsUser":10001,"runAsGroup":10001,"seccompProfile":{"type":"RuntimeDefault"}}`

	settings, err := LoadProbeJobSettings(data)
	if err != nil {
		t.Fatalf("load safe probe configuration: %v", err)
	}
	cpuRequest := settings.Resources.Requests[corev1.ResourceCPU]
	if cpuRequest.Cmp(resource.MustParse("50m")) != 0 {
		t.Errorf("CPU request = %s, want 50m", cpuRequest.String())
	}
	if settings.PodSecurityContext.RunAsUser == nil || *settings.PodSecurityContext.RunAsUser != 10001 {
		t.Errorf("pod runAsUser = %v, want 10001", settings.PodSecurityContext.RunAsUser)
	}
}

func TestLoadProbeJobSettingsRejectsUnsafeOrInvalidSettings(t *testing.T) {
	tests := []struct {
		name string
		data map[string]string
	}{
		{
			name: "missing image",
			data: map[string]string{},
		},
		{
			name: "invalid resources",
			data: map[string]string{
				ProbeImageConfigMapKey:     testCustomProbeImage,
				ProbeResourcesConfigMapKey: `{"requests":{"cpu":"1"},"limits":{"cpu":"500m","memory":"128Mi"}}`,
			},
		},
		{
			name: "root execution",
			data: map[string]string{
				ProbeImageConfigMapKey:       testCustomProbeImage,
				ProbePodSecurityConfigMapKey: `{"runAsNonRoot":false,"runAsUser":65534,"runAsGroup":65534,"seccompProfile":{"type":"RuntimeDefault"}}`,
			},
		},
		{
			name: "privilege escalation",
			data: map[string]string{
				ProbeImageConfigMapKey:             testCustomProbeImage,
				ProbeContainerSecurityConfigMapKey: `{"allowPrivilegeEscalation":true,"readOnlyRootFilesystem":true,"capabilities":{"drop":["ALL"]}}`,
			},
		},
		{
			name: "writable root filesystem",
			data: map[string]string{
				ProbeImageConfigMapKey:             testCustomProbeImage,
				ProbeContainerSecurityConfigMapKey: `{"allowPrivilegeEscalation":false,"readOnlyRootFilesystem":false,"capabilities":{"drop":["ALL"]}}`,
			},
		},
		{
			name: "unknown security field",
			data: map[string]string{
				ProbeImageConfigMapKey:             testCustomProbeImage,
				ProbeContainerSecurityConfigMapKey: `{"privileged":true}`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := LoadProbeJobSettings(tt.data); err == nil {
				t.Fatal("expected invalid probe configuration to be rejected")
			}
		})
	}
}
