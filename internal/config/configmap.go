package config

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

func GetOrCreateProbeConfigMap(
	ctx context.Context,
	clientset kubernetes.Interface,
	namespace, name, defaultImage string,
) (*corev1.ConfigMap, error) {
	configMaps := clientset.CoreV1().ConfigMaps(namespace)
	configMap, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		data, dataErr := DefaultProbeConfigMapData(defaultImage)
		if dataErr != nil {
			return nil, fmt.Errorf("build default probe ConfigMap data: %w", dataErr)
		}
		configMap, err = configMaps.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "traffic-operator",
				},
			},
			Data: data,
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			configMap, err = configMaps.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return nil, fmt.Errorf("get or create probe ConfigMap %s/%s: %w", namespace, name, err)
	}
	return configMap, nil
}
