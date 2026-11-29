package config

import (
	"errors"
	"strings"
	"testing"
)

func TestLoadUsesEnvironmentValuesAndDefaults(t *testing.T) {
	values := map[string]string{
		ProbeImageConfigMapKey:      " custom/probe:v1 ",
		ConfigMapNameEnvironmentVar: "",
		PodNamespaceEnvironmentVar:  " operator-system ",
		HelmReleaseEnvironmentVar:   " traffic-operator ",
	}
	settings, err := load(func(key string) string { return values[key] }, func(string) ([]byte, error) {
		t.Fatal("namespace file should not be read when POD_NAMESPACE is set")
		return nil, nil
	})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if settings.DefaultProbeImage != "custom/probe:v1" {
		t.Errorf("DefaultProbeImage = %q, want %q", settings.DefaultProbeImage, "custom/probe:v1")
	}
	if settings.ConfigMapName != DefaultProbeConfigMapName {
		t.Errorf("ConfigMapName = %q, want default %q", settings.ConfigMapName, DefaultProbeConfigMapName)
	}
	if settings.Namespace != "operator-system" {
		t.Errorf("Namespace = %q, want %q", settings.Namespace, "operator-system")
	}
	if settings.HelmReleaseName != "traffic-operator" {
		t.Errorf("HelmReleaseName = %q, want %q", settings.HelmReleaseName, "traffic-operator")
	}
}

func TestLoadUsesServiceAccountNamespaceFileAndDefaults(t *testing.T) {
	values := map[string]string{
		ProbeImageConfigMapKey:      "",
		ConfigMapNameEnvironmentVar: " custom-config ",
		PodNamespaceEnvironmentVar:  "",
		HelmReleaseEnvironmentVar:   "",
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
