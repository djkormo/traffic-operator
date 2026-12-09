package controller

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	networkv1alpha1 "github.com/djkormo/traffic-operator/api/v1alpha1"
	operatorconfig "github.com/djkormo/traffic-operator/internal/config"
)

type failingListClient struct {
	client.Client
}

func jobOwnerReference(job *batchv1.Job) metav1.OwnerReference {
	return metav1.OwnerReference{
		APIVersion: batchv1.SchemeGroupVersion.String(),
		Kind:       "Job",
		Name:       job.Name,
		UID:        job.UID,
		Controller: ptr.To(true),
	}
}

func (f failingListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return fmt.Errorf("simulated list failure")
}

type customHookClient struct {
	client.Client
	createErr error
	deleteErr error
	statusErr error
}

func (c customHookClient) Create(ctx context.Context, obj client.Object, opts ...client.CreateOption) error {
	if c.createErr != nil {
		return c.createErr
	}
	return c.Client.Create(ctx, obj, opts...)
}

func (c customHookClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if c.deleteErr != nil {
		return c.deleteErr
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func (c customHookClient) Status() client.SubResourceWriter {
	if c.statusErr != nil {
		return failingStatusWriter{err: c.statusErr}
	}
	return c.Client.Status()
}

type failingStatusWriter struct {
	err error
}

func (f failingStatusWriter) Create(ctx context.Context, obj client.Object, subResource client.Object, opts ...client.SubResourceCreateOption) error {
	return f.err
}

func (f failingStatusWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	return f.err
}

func (f failingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	return f.err
}

func newControllerTestClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	testScheme := runtime.NewScheme()
	if err := networkv1alpha1.AddToScheme(testScheme); err != nil {
		t.Fatal(err)
	}
	if err := batchv1.AddToScheme(testScheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().
		WithScheme(testScheme).
		WithStatusSubresource(&networkv1alpha1.TrafficCheck{}).
		WithObjects(objects...).
		Build()
}

func quantityString(resources corev1.ResourceList, name corev1.ResourceName) string {
	quantity := resources[name]
	return quantity.String()
}

func TestInvalidTargetReconcileIsIdempotent(t *testing.T) {
	ctx := context.Background()
	const namespace = "default"
	tc := &networkv1alpha1.TrafficCheck{
		ObjectMeta: metav1.ObjectMeta{Name: "invalid-target", Namespace: namespace},
		Spec: networkv1alpha1.TrafficCheckSpec{
			Targets: []networkv1alpha1.TargetEndpoint{{
				Name: testTargetName, Type: networkv1alpha1.TargetTypeExternal,
				Host: "bad host", Port: 443,
			}},
		},
	}
	testClient := newControllerTestClient(t, tc)
	reconciler := &TrafficCheckReconciler{Client: testClient}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.Name, Namespace: tc.Namespace}}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	var first networkv1alpha1.TrafficCheck
	if err := testClient.Get(ctx, request.NamespacedName, &first); err != nil {
		t.Fatal(err)
	}
	if len(first.Status.Results) != 1 {
		t.Fatalf("expected one invalid-target result, got %d", len(first.Status.Results))
	}
	firstResourceVersion := first.ResourceVersion
	firstChecked := first.Status.Results[0].LastChecked

	var jobs batchv1.JobList
	if err := testClient.List(ctx, &jobs, client.InNamespace(namespace)); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 0 {
		t.Fatalf("expected no probe jobs for invalid target, got %d", len(jobs.Items))
	}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	var second networkv1alpha1.TrafficCheck
	if err := testClient.Get(ctx, request.NamespacedName, &second); err != nil {
		t.Fatal(err)
	}
	if second.ResourceVersion != firstResourceVersion {
		t.Fatalf("expected status to remain unchanged, resourceVersion changed from %q to %q", firstResourceVersion, second.ResourceVersion)
	}
	if !firstChecked.Equal(&second.Status.Results[0].LastChecked) {
		t.Fatal("expected invalid-target result timestamp to remain stable")
	}
}

func TestInvalidTargetCountProducesBoundedStatus(t *testing.T) {
	ctx := context.Background()
	const namespace = "default"
	targets := make([]networkv1alpha1.TargetEndpoint, networkv1alpha1.MaxTrafficCheckTargets+1)
	for i := range targets {
		targets[i] = networkv1alpha1.TargetEndpoint{
			Name: fmt.Sprintf("target-%03d", i), Type: networkv1alpha1.TargetTypeExternal,
			Host: testExampleHost, Port: 443,
		}
	}
	tc := &networkv1alpha1.TrafficCheck{
		ObjectMeta: metav1.ObjectMeta{Name: "too-many-targets", Namespace: namespace},
		Spec:       networkv1alpha1.TrafficCheckSpec{Targets: targets},
	}
	testClient := newControllerTestClient(t, tc)
	reconciler := &TrafficCheckReconciler{Client: testClient}
	request := ctrl.Request{NamespacedName: types.NamespacedName{Name: tc.Name, Namespace: tc.Namespace}}

	if _, err := reconciler.Reconcile(ctx, request); err != nil {
		t.Fatal(err)
	}
	var result networkv1alpha1.TrafficCheck
	if err := testClient.Get(ctx, request.NamespacedName, &result); err != nil {
		t.Fatal(err)
	}
	if got := len(result.Status.Results); got != networkv1alpha1.MaxTrafficCheckTargets {
		t.Fatalf("expected at most %d results, got %d", networkv1alpha1.MaxTrafficCheckTargets, got)
	}
	if got := len(result.Status.NonCompliantTargets); got != networkv1alpha1.MaxTrafficCheckTargets {
		t.Fatalf("expected at most %d non-compliant targets, got %d", networkv1alpha1.MaxTrafficCheckTargets, got)
	}
}

func TestReadPodLogsLimitBytes(t *testing.T) {
	const namespace = "default"

	limitQuery := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		limitQuery <- req.URL.Query().Get("limitBytes")
		_, _ = w.Write(bytes.Repeat([]byte("x"), int(probeLogLimitBytes*2)))
	}))
	defer server.Close()

	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	reconciler := &TrafficCheckReconciler{Clientset: clientset}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "probe", Namespace: namespace}}
	logs, err := reconciler.readPodLogs(context.Background(), pod)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := <-limitQuery, fmt.Sprint(probeLogLimitBytes); got != want {
		t.Fatalf("expected limitBytes query %q, got %q", want, got)
	}
	if got, want := len(logs), int(probeLogLimitBytes); got != want {
		t.Fatalf("expected at most %d log bytes, got %d", want, got)
	}
}

func TestProbeJobNameStaysWithinKubernetesLimit(t *testing.T) {
	if got, want := probeJobName("frontend", 7), "traffic-probe-frontend-g7"; got != want {
		t.Fatalf("expected short job name %q, got %q", want, got)
	}

	longName := strings.Repeat("a", 80)
	names := []string{
		probeJobName(longName, 7),
		probeJobName("name.with.dots", 42),
		probeJobName(longName, int64(1234567890123456789)),
	}
	for _, name := range names {
		if len(name) > maxProbeJobNameLength {
			t.Errorf("job name length %d exceeds %d: %q", len(name), maxProbeJobNameLength, name)
		}
		if problems := validation.IsValidLabelValue(name); len(problems) > 0 {
			t.Errorf("job name is not a valid label value %q: %v", name, problems)
		}
		if problems := validation.IsDNS1123Subdomain(name); len(problems) > 0 {
			t.Errorf("job name is not a valid DNS subdomain %q: %v", name, problems)
		}
	}

	firstLongName := strings.Repeat("a", 80) + "x"
	secondLongName := strings.Repeat("a", 80) + "y"
	if probeJobName(firstLongName, 7) == probeJobName(secondLongName, 7) {
		t.Fatal("expected long names with the same prefix to produce distinct job names")
	}
}

func TestBuildProbeJobSetsResourceAndTimeLimits(t *testing.T) {
	tc := &networkv1alpha1.TrafficCheck{
		ObjectMeta: metav1.ObjectMeta{Name: "probe-limits", Namespace: "default"},
		Spec: networkv1alpha1.TrafficCheckSpec{
			Targets: []networkv1alpha1.TargetEndpoint{{
				Name: testTargetName, Type: networkv1alpha1.TargetTypeExternal,
				Host: testExampleHost, Port: 443,
			}},
		},
	}
	job := (&TrafficCheckReconciler{}).buildProbeJob(tc, "probe-job")
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != probeActiveDeadlineSeconds {
		t.Fatalf("expected job active deadline of %d seconds", probeActiveDeadlineSeconds)
	}
	podSpec := job.Spec.Template.Spec
	if podSpec.ActiveDeadlineSeconds == nil || *podSpec.ActiveDeadlineSeconds != probeActiveDeadlineSeconds {
		t.Fatalf("expected pod active deadline of %d seconds", probeActiveDeadlineSeconds)
	}
	container := podSpec.Containers[0]
	if got := quantityString(container.Resources.Requests, corev1.ResourceCPU); got != "10m" {
		t.Fatalf("expected 10m CPU request, got %s", got)
	}
	if got := quantityString(container.Resources.Requests, corev1.ResourceMemory); got != "32Mi" {
		t.Fatalf("expected 32Mi memory request, got %s", got)
	}
	if got := quantityString(container.Resources.Limits, corev1.ResourceCPU); got != "500m" {
		t.Fatalf("expected 500m CPU limit, got %s", got)
	}
	if got := quantityString(container.Resources.Limits, corev1.ResourceMemory); got != "128Mi" {
		t.Fatalf("expected 128Mi memory limit, got %s", got)
	}
}

func TestBuildProbeJobUsesConfiguredResourcesAndSecurityContexts(t *testing.T) {
	settings := operatorconfig.DefaultProbeJobSettings()
	settings.DefaultProbeImage = "custom/probe:v2"
	settings.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("25m")
	settings.PodSecurityContext.RunAsUser = ptr.To(int64(10001))
	settings.ContainerSecurityContext.ReadOnlyRootFilesystem = ptr.To(true)
	tc := &networkv1alpha1.TrafficCheck{
		ObjectMeta: metav1.ObjectMeta{Name: "configured-probe", Namespace: "default"},
		Spec: networkv1alpha1.TrafficCheckSpec{
			Targets: []networkv1alpha1.TargetEndpoint{{
				Name: testTargetName, Type: networkv1alpha1.TargetTypeExternal,
				Host: testExampleHost, Port: 443,
			}},
		},
	}

	job := (&TrafficCheckReconciler{ProbeJobSettings: &settings}).buildProbeJob(tc, "probe-job")
	podSpec := job.Spec.Template.Spec
	container := podSpec.Containers[0]
	if container.Image != "custom/probe:v2" {
		t.Errorf("probe image = %q, want custom/probe:v2", container.Image)
	}
	if got := quantityString(container.Resources.Requests, corev1.ResourceCPU); got != "25m" {
		t.Errorf("CPU request = %s, want 25m", got)
	}
	if podSpec.SecurityContext.RunAsUser == nil || *podSpec.SecurityContext.RunAsUser != 10001 {
		t.Errorf("pod runAsUser = %v, want 10001", podSpec.SecurityContext.RunAsUser)
	}
	if container.SecurityContext.ReadOnlyRootFilesystem == nil ||
		!*container.SecurityContext.ReadOnlyRootFilesystem {
		t.Error("expected configured read-only root filesystem")
	}
}

func TestLoadProbeJobSettingsReadsCurrentConfigMap(t *testing.T) {
	const (
		configNamespace = "operator-system"
		configName      = "probe-config"
	)
	data, err := operatorconfig.DefaultProbeConfigMapData(testNetshootImg)
	if err != nil {
		t.Fatal(err)
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: configName, Namespace: configNamespace},
		Data:       data,
	}
	clientset := kubernetesfake.NewSimpleClientset(configMap)
	reconciler := &TrafficCheckReconciler{
		Clientset:               clientset,
		ProbeConfigMapName:      configName,
		ProbeConfigMapNamespace: configNamespace,
	}

	first, err := reconciler.loadProbeJobSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	updated, err := clientset.CoreV1().ConfigMaps(configNamespace).Get(
		context.Background(),
		configName,
		metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	updated.Data[operatorconfig.ProbeImageConfigMapKey] = "custom/probe:updated"
	if _, err := clientset.CoreV1().ConfigMaps(configNamespace).Update(
		context.Background(),
		updated,
		metav1.UpdateOptions{},
	); err != nil {
		t.Fatal(err)
	}

	second, err := reconciler.loadProbeJobSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if first.DefaultProbeImage == second.DefaultProbeImage ||
		second.DefaultProbeImage != "custom/probe:updated" {
		t.Fatalf("expected updated ConfigMap image, got first=%q second=%q",
			first.DefaultProbeImage, second.DefaultProbeImage)
	}
}

func TestLoadProbeJobSettingsCreatesMissingConfigMap(t *testing.T) {
	const (
		configNamespace = "operator-system"
		configName      = "probe-config"
	)
	clientset := kubernetesfake.NewSimpleClientset()
	reconciler := &TrafficCheckReconciler{
		Clientset:               clientset,
		DefaultProbeImage:       testNetshootImg,
		ProbeConfigMapName:      configName,
		ProbeConfigMapNamespace: configNamespace,
	}

	settings, err := reconciler.loadProbeJobSettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if settings.DefaultProbeImage != testNetshootImg {
		t.Errorf("default probe image = %q, want %q", settings.DefaultProbeImage, testNetshootImg)
	}
	configMap, err := clientset.CoreV1().ConfigMaps(configNamespace).Get(
		context.Background(),
		configName,
		metav1.GetOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	if configMap.Labels["app.kubernetes.io/managed-by"] != "traffic-operator" {
		t.Errorf("ConfigMap managed-by = %q, want traffic-operator", configMap.Labels["app.kubernetes.io/managed-by"])
	}
	if configMap.Data[operatorconfig.ProbeResourcesConfigMapKey] == "" ||
		configMap.Data[operatorconfig.ProbePodSecurityConfigMapKey] == "" ||
		configMap.Data[operatorconfig.ProbeContainerSecurityConfigMapKey] == "" {
		t.Fatal("expected created ConfigMap to contain probe resources and security settings")
	}
}

func TestResolveHostUsesClusterDomainIndependentServiceName(t *testing.T) {
	service := networkv1alpha1.TargetEndpoint{
		Type: networkv1alpha1.TargetTypeService, Host: "database",
	}
	if got, want := resolveHost(service, "app"), "database.app.svc"; got != want {
		t.Fatalf("expected service host %q, got %q", want, got)
	}
	service.Namespace = "data"
	if got, want := resolveHost(service, "app"), "database.data.svc"; got != want {
		t.Fatalf("expected namespaced service host %q, got %q", want, got)
	}
}

func TestPendingJobDoesNotRequestPolling(t *testing.T) {
	const namespace = "default"
	tc := &networkv1alpha1.TrafficCheck{
		ObjectMeta: metav1.ObjectMeta{Name: "pending-job", Namespace: namespace, Generation: 1},
		Spec: networkv1alpha1.TrafficCheckSpec{
			Targets: []networkv1alpha1.TargetEndpoint{{
				Name: testTargetName, Type: networkv1alpha1.TargetTypeExternal,
				Host: testExampleHost, Port: 443,
			}},
		},
	}
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      probeJobName(tc.Name, tc.Generation),
			Namespace: namespace,
		},
	}
	testClient := newControllerTestClient(t, tc, job)
	reconciler := &TrafficCheckReconciler{Client: testClient}

	result, err := reconciler.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Name: tc.Name, Namespace: namespace},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result != (ctrl.Result{}) {
		t.Fatalf("expected no scheduled requeue for pending Job, got %+v", result)
	}
}

var _ = Describe("TrafficCheck Controller Unit Tests and Edge Cases", func() {
	const (
		unitNamespace = "default"
		valOne        = "1"
	)
	ctx := context.Background()

	newReconciler := func(fakeLogs string) *TrafficCheckReconciler {
		return &TrafficCheckReconciler{
			Client:            k8sClient,
			Scheme:            k8sClient.Scheme(),
			DefaultProbeImage: testNetshootImg,
			LogReader: func(ctx context.Context, ns, podName string) (string, error) {
				return fakeLogs, nil
			},
		}
	}

	Describe("isReconciliationStopped", func() {
		It("returns false when annotations is nil", func() {
			tc := &networkv1alpha1.TrafficCheck{}
			Expect(isReconciliationStopped(tc)).To(BeFalse())
		})

		It("returns true for various stop-reconcile values", func() {
			for _, val := range []string{strTrue, "True", valOne, strYes, "YES"} {
				tc := &networkv1alpha1.TrafficCheck{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{networkv1alpha1.AnnotationStopReconcile: val},
					},
				}
				Expect(isReconciliationStopped(tc)).To(BeTrue(), "expected true for %s", val)
			}
		})

		It("returns true for paused annotations", func() {
			for _, key := range []string{networkv1alpha1.AnnotationPaused, networkv1alpha1.AnnotationK8sPaused} {
				for _, val := range []string{strTrue, valOne, strYes} {
					tc := &networkv1alpha1.TrafficCheck{
						ObjectMeta: metav1.ObjectMeta{
							Annotations: map[string]string{key: val},
						},
					}
					Expect(isReconciliationStopped(tc)).To(BeTrue(), "expected true for %s=%s", key, val)
				}
			}
		})

		It("returns true for reconcile annotation stop keywords", func() {
			for _, val := range []string{"disabled", "false", "stop", "paused", "PAUSED"} {
				tc := &networkv1alpha1.TrafficCheck{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{networkv1alpha1.AnnotationReconcile: val},
					},
				}
				Expect(isReconciliationStopped(tc)).To(BeTrue(), "expected true for reconcile=%s", val)
			}
		})

		It("returns false when annotations do not stop reconciliation", func() {
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						networkv1alpha1.AnnotationStopReconcile: "no",
						networkv1alpha1.AnnotationReconcile:     "active",
					},
				},
			}
			Expect(isReconciliationStopped(tc)).To(BeFalse())
		})
	})

	Describe("isReRunRequested", func() {
		It("returns false when annotations is nil", func() {
			tc := &networkv1alpha1.TrafficCheck{}
			Expect(isReRunRequested(tc)).To(BeFalse())
		})

		It("returns true for re-run annotation values", func() {
			for _, val := range []string{strTrue, valOne, strYes} {
				tc := &networkv1alpha1.TrafficCheck{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{networkv1alpha1.AnnotationReRun: val},
					},
				}
				Expect(isReRunRequested(tc)).To(BeTrue(), "expected true for re-run=%s", val)
			}
		})

		It("returns true for reconcile annotation re-run keywords", func() {
			for _, val := range []string{"now", "force", "NOW"} {
				tc := &networkv1alpha1.TrafficCheck{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{networkv1alpha1.AnnotationReconcile: val},
					},
				}
				Expect(isReRunRequested(tc)).To(BeTrue(), "expected true for reconcile=%s", val)
			}
		})

		It("returns false for non-rerun values", func() {
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						networkv1alpha1.AnnotationReRun:     "no",
						networkv1alpha1.AnnotationReconcile: "other",
					},
				},
			}
			Expect(isReRunRequested(tc)).To(BeFalse())
		})
	})

	Describe("buildProbeJob and command builders", func() {
		r := &TrafficCheckReconciler{DefaultProbeImage: testNetshootImg}

		It("uses default probe image and default TTL when unspecified", func() {
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: "def-job", Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{
						{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80},
					},
				},
			}
			job := r.buildProbeJob(tc, "probe-job")
			Expect(job.Spec.Template.Spec.Containers[0].Image).To(Equal(testNetshootImg))
			Expect(*job.Spec.TTLSecondsAfterFinished).To(Equal(int32(60)))
			Expect(*job.Spec.ActiveDeadlineSeconds).To(Equal(probeActiveDeadlineSeconds))
			Expect(*job.Spec.Template.Spec.ActiveDeadlineSeconds).To(Equal(probeActiveDeadlineSeconds))
			container := job.Spec.Template.Spec.Containers[0]
			Expect(quantityString(container.Resources.Requests, corev1.ResourceCPU)).To(Equal("10m"))
			Expect(quantityString(container.Resources.Requests, corev1.ResourceMemory)).To(Equal("32Mi"))
			Expect(quantityString(container.Resources.Limits, corev1.ResourceCPU)).To(Equal("500m"))
			Expect(quantityString(container.Resources.Limits, corev1.ResourceMemory)).To(Equal("128Mi"))

			tc.Spec.ProbeImage = "custom/netshoot:v1"
			job = r.buildProbeJob(tc, "probe-job-custom-image")
			Expect(job.Spec.Template.Spec.Containers[0].Image).To(Equal("custom/netshoot:v1"))
		})

		It("builds HTTP commands with default path, timeout, and without insecure flag", func() {
			t := networkv1alpha1.TargetEndpoint{
				Name:     "http-default",
				Type:     networkv1alpha1.TargetTypeExternal,
				Protocol: networkv1alpha1.ProtocolHTTPS,
				Host:     "secure.example.com",
				Port:     443,
			}
			cmd := buildTargetCommand(t, unitNamespace)
			Expect(cmd).To(ContainSubstring("--max-time 5"))
			Expect(cmd).To(ContainSubstring(`'https://secure.example.com:443/'`))
			Expect(cmd).NotTo(ContainSubstring("-k"))
			Expect(cmd).To(ContainSubstring(`[ "$code" -ge 200 ] && [ "$code" -lt 400 ]`))
		})

		It("defaults protocol to TCP when protocol is empty", func() {
			t := networkv1alpha1.TargetEndpoint{
				Name: "tcp-default",
				Type: networkv1alpha1.TargetTypeService,
				Host: "mysvc",
				Port: 8080,
			}
			cmd := buildTargetCommand(t, "custom-ns")
			Expect(cmd).To(ContainSubstring("'mysvc.custom-ns.svc' 8080"))
			Expect(cmd).To(ContainSubstring("nc -z -w 5"))
		})

		It("expects blocked connectivity when access is false", func() {
			access := false
			target := networkv1alpha1.TargetEndpoint{
				Name:   "blocked-target",
				Type:   networkv1alpha1.TargetTypeExternal,
				Host:   testExampleHost,
				Port:   443,
				Access: &access,
			}
			cmd := buildTargetCommand(target, unitNamespace)
			Expect(cmd).To(ContainSubstring("command -v nc"))
			Expect(cmd).To(ContainSubstring("nc -z -w 5 'example.com' 443"))
			Expect(cmd).To(ContainSubstring("printf 'RESULT|%s|%s|%s|%s|%s|%s|%s"))
			Expect(cmd).To(ContainSubstring("'blocked-target'"))
		})

		It("marks UDP checks inconclusive instead of treating a send as proof", func() {
			target := networkv1alpha1.TargetEndpoint{
				Name: "udp-target", Type: networkv1alpha1.TargetTypeExternal,
				Protocol: networkv1alpha1.ProtocolUDP, Host: "dns.example", Port: 53,
			}
			cmd := buildTargetCommand(target, unitNamespace)
			Expect(cmd).To(ContainSubstring("outcome=inconclusive"))
			Expect(cmd).To(ContainSubstring("netcat not found"))
			Expect(cmd).To(ContainSubstring("nc -z -u -w 5 'dns.example' 53"))
		})

		It("rejects target fields that can inject shell syntax or probe records", func() {
			const safeTargetName = "safe-target"
			const safeHost = "example.com"
			validTarget := networkv1alpha1.TargetEndpoint{
				Name: safeTargetName, Type: networkv1alpha1.TargetTypeExternal,
				Host: safeHost, Port: 443, Path: "/health",
			}
			invalidTargets := []networkv1alpha1.TargetEndpoint{
				func() networkv1alpha1.TargetEndpoint {
					target := validTarget
					target.Host = "example.invalid/$(echo INJECTED>&2)"
					return target
				}(),
				func() networkv1alpha1.TargetEndpoint {
					target := validTarget
					target.Name = "target\nRESULT|fake|TCP|fake:80|allowed|PASS|true|ok"
					return target
				}(),
				func() networkv1alpha1.TargetEndpoint {
					target := validTarget
					target.Path = "/health\nRESULT|fake|TCP|fake:80|allowed|PASS|true|ok"
					return target
				}(),
				func() networkv1alpha1.TargetEndpoint {
					target := validTarget
					target.Namespace = "default;$(id)"
					return target
				}(),
			}
			for _, target := range invalidTargets {
				Expect(validateProbeTargets([]networkv1alpha1.TargetEndpoint{target}, unitNamespace)).To(HaveOccurred())
			}
		})

		It("accepts DNS names, IP addresses, and safe HTTP paths", func() {
			target := networkv1alpha1.TargetEndpoint{
				Name: "ipv6-target", Type: networkv1alpha1.TargetTypeExternal,
				Protocol: networkv1alpha1.ProtocolHTTPS, Host: "2001:db8::1",
				Port: 443, Path: "/health/v1_2",
			}
			Expect(validateProbeTargets([]networkv1alpha1.TargetEndpoint{target}, unitNamespace)).To(Succeed())
		})

	})

	Describe("findJobPod", func() {
		It("returns error when no pods exist for job", func() {
			r := &TrafficCheckReconciler{Client: k8sClient}
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "non-existent-job-xyz",
					Namespace: unitNamespace,
					UID:       "job-uid",
				},
			}
			_, err := r.findJobPod(ctx, job)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("no pod owned by job"))
		})

		It("handles findJobPod list error and selects latest pod correctly", func() {
			const jobName = "multi-job"

			failingClient := failingListClient{Client: k8sClient}
			rFail := &TrafficCheckReconciler{Client: failingClient}
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{
					Name:      jobName,
					Namespace: unitNamespace,
					UID:       "job-uid",
				},
			}
			_, err := rFail.findJobPod(ctx, job)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(Equal("simulated list failure"))

			tOld := metav1.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
			tNew := metav1.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
			tNewest := metav1.Date(2025, 1, 3, 0, 0, 0, 0, time.UTC)
			podList := &corev1.PodList{
				Items: []corev1.Pod{
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "pod-older",
							Namespace:         unitNamespace,
							Labels:            map[string]string{testLabelJobName: jobName},
							OwnerReferences:   []metav1.OwnerReference{jobOwnerReference(job)},
							CreationTimestamp: tOld,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:              "pod-newer",
							Namespace:         unitNamespace,
							Labels:            map[string]string{testLabelJobName: jobName},
							OwnerReferences:   []metav1.OwnerReference{jobOwnerReference(job)},
							CreationTimestamp: tNew,
						},
					},
					{
						ObjectMeta: metav1.ObjectMeta{
							Name:      "pod-spoofed",
							Namespace: unitNamespace,
							Labels:    map[string]string{testLabelJobName: jobName},
							OwnerReferences: []metav1.OwnerReference{{
								APIVersion: batchv1.SchemeGroupVersion.String(),
								Kind:       "Job",
								Name:       jobName,
								UID:        "another-job-uid",
								Controller: ptr.To(true),
							}},
							CreationTimestamp: tNewest,
						},
					},
				},
			}
			fakeCl := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithLists(podList).Build()
			rFake := &TrafficCheckReconciler{Client: fakeCl}
			pod, err := rFake.findJobPod(ctx, job)
			Expect(err).NotTo(HaveOccurred())
			Expect(pod.Name).To(Equal("pod-newer"))
		})
	})

	Describe("readPodLogs and collectResults", func() {
		It("returns error from collectResults when readPodLogs fails", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "", fmt.Errorf("pod log read failure")
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: unitNamespace}}
			_, _, _, err := r.collectResults(ctx, pod, []networkv1alpha1.TargetEndpoint{
				{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: "example.com", Port: 80},
			}, unitNamespace)
			Expect(err).To(MatchError("pod log read failure"))
		})

		It("fails closed when result lines are malformed", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "invalid line\nRESULT|incomplete|parts\nRESULT|ok|TCP|addr:80|allowed|PASS|true|ok message\n", nil
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: unitNamespace}}
			targets := []networkv1alpha1.TargetEndpoint{
				{Name: "ok", Type: networkv1alpha1.TargetTypeExternal, Host: "addr", Port: 80},
			}
			results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, pod, targets, unitNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(allPassed).To(BeFalse())
			Expect(results).To(HaveLen(1))
			Expect(results[0].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeError))
			Expect(nonCompliantTargets).To(Equal([]string{"ok"}))
		})

		It("reports actual connectivity separately from the expectation result", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "RESULT|blocked|TCP|db:5432|blocked|PASS|false|TCP connection timed out\n" +
						"RESULT|unexpectedly-blocked|TCP|api:443|blocked|FAIL|false|TCP connection timed out\n" +
						"RESULT|unexpectedly-open|TCP|web:80|allowed|FAIL|true|TCP connection succeeded\n", nil
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p3", Namespace: unitNamespace}}
			blocked := false
			targets := []networkv1alpha1.TargetEndpoint{
				{Name: "blocked", Type: networkv1alpha1.TargetTypeExternal, Host: "db", Port: 5432, Access: &blocked},
				{Name: "unexpectedly-blocked", Type: networkv1alpha1.TargetTypeExternal, Host: "api", Port: 443},
				{Name: "unexpectedly-open", Type: networkv1alpha1.TargetTypeExternal, Host: testWebValue, Port: 80, Access: &blocked},
			}
			results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, pod, targets, unitNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(allPassed).To(BeFalse())
			Expect(results).To(HaveLen(3))
			Expect(results[0].Reachable).To(BeFalse())
			Expect(results[1].Reachable).To(BeFalse())
			Expect(results[0].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeBlocked))
			Expect(results[0].Message).To(ContainSubstring("timed out"))
			Expect(nonCompliantTargets).To(Equal([]string{"unexpectedly-blocked", "unexpectedly-open"}))
		})

		It("requires exactly one valid result for every target", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "", nil
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p-empty", Namespace: unitNamespace}}
			targets := []networkv1alpha1.TargetEndpoint{
				{Name: "one", Type: networkv1alpha1.TargetTypeExternal, Host: "one.example", Port: 80},
				{Name: "two", Type: networkv1alpha1.TargetTypeExternal, Host: "two.example", Port: 80},
			}
			results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, pod, targets, unitNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(allPassed).To(BeFalse())
			Expect(results).To(HaveLen(2))
			Expect(results[0].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeError))
			Expect(results[1].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeError))
			Expect(nonCompliantTargets).To(Equal([]string{"one", "two"}))
		})

		It("never accepts an inconclusive UDP result as an access assertion", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "RESULT|dns|UDP|dns.example:53|inconclusive|FAIL|false|cannot confirm UDP delivery\n", nil
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p-udp", Namespace: unitNamespace}}
			blocked := false
			targets := []networkv1alpha1.TargetEndpoint{{
				Name: "dns", Type: networkv1alpha1.TargetTypeExternal,
				Protocol: networkv1alpha1.ProtocolUDP, Host: "dns.example", Port: 53, Access: &blocked,
			}}
			results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, pod, targets, unitNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(allPassed).To(BeFalse())
			Expect(results[0].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeInconclusive))
			Expect(nonCompliantTargets).To(Equal([]string{"dns"}))
		})

		It("does not treat a probe error as proof that access was blocked", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "RESULT|target|TCP|missing.example:443|error|FAIL|false|DNS resolution failed\n", nil
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p-error", Namespace: unitNamespace}}
			blocked := false
			targets := []networkv1alpha1.TargetEndpoint{{
				Name: testTargetName, Type: networkv1alpha1.TargetTypeExternal,
				Host: "missing.example", Port: 443, Access: &blocked,
			}}
			results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, pod, targets, unitNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(allPassed).To(BeFalse())
			Expect(results[0].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeError))
			Expect(nonCompliantTargets).To(Equal([]string{testTargetName}))
		})

		It("reports HTTP status failures as non-compliant", func() {
			r := &TrafficCheckReconciler{
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "RESULT|http|HTTP|http://web:80/|allowed|FAIL|true|HTTP 503\n", nil
				},
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p-http-fail", Namespace: unitNamespace}}
			targets := []networkv1alpha1.TargetEndpoint{{
				Name: "http", Type: networkv1alpha1.TargetTypeExternal,
				Protocol: networkv1alpha1.ProtocolHTTP, Host: testWebValue, Port: 80,
				ExpectedStatusCode: 200,
			}}
			results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, pod, targets, unitNamespace)
			Expect(err).NotTo(HaveOccurred())
			Expect(allPassed).To(BeFalse())
			Expect(results[0].Outcome).To(Equal(networkv1alpha1.ProbeOutcomeAllowed))
			Expect(nonCompliantTargets).To(Equal([]string{"http"}))
		})

		It("calls Clientset GetLogs when LogReader is nil and handles errors and streams", func() {
			cs, err := kubernetes.NewForConfig(cfg)
			Expect(err).NotTo(HaveOccurred())
			r := &TrafficCheckReconciler{
				Clientset: cs,
			}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "non-existent-pod-xyz", Namespace: unitNamespace}}
			_, err = r.readPodLogs(ctx, pod)
			Expect(err).To(HaveOccurred())

			// Test successful log streaming via test server
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("RESULT|web|HTTP|http://example:80|allowed|PASS|true|HTTP 200\n"))
			}))
			defer ts.Close()
			streamCs, err := kubernetes.NewForConfig(&rest.Config{Host: ts.URL})
			Expect(err).NotTo(HaveOccurred())
			rStream := &TrafficCheckReconciler{Clientset: streamCs}
			logs, err := rStream.readPodLogs(ctx, pod)
			Expect(err).NotTo(HaveOccurred())
			Expect(logs).To(ContainSubstring("RESULT|web|HTTP"))
		})
	})

	Describe("SetupWithManager", func() {
		It("registers reconciler with manager successfully", func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:  scheme.Scheme,
				Metrics: metricsserver.Options{BindAddress: "0"},
			})
			Expect(err).NotTo(HaveOccurred())
			r := &TrafficCheckReconciler{
				Client: mgr.GetClient(),
				Scheme: mgr.GetScheme(),
			}
			Expect(r.SetupWithManager(mgr)).To(Succeed())
		})
	})

	Describe("Reconcile edge cases", func() {
		It("ignores not-found errors when TrafficCheck CR is deleted", func() {
			r := newReconciler("")
			res, err := r.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: "does-not-exist", Namespace: unitNamespace},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))
		})

		It("waits for owned Job events while the probe Job is running", func() {
			crName := "check-job-running"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			r := newReconciler("")
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}

			// 1st reconcile: creates job
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			var updated networkv1alpha1.TrafficCheck
			Expect(k8sClient.Get(ctx, req.NamespacedName, &updated)).To(Succeed())
			reconciledCond := meta.FindStatusCondition(updated.Status.Conditions, "Reconciled")
			Expect(reconciledCond).NotTo(BeNil())
			Expect(reconciledCond.Status).To(Equal(metav1.ConditionFalse))

			// 2nd reconcile: job exists with Succeeded=0 and Failed=0
			res, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))
		})

		It("does not recreate a manually deleted running job", func() {
			crName := "check-job-manual-delete"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			r := newReconciler("")
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			jobName := fmt.Sprintf("traffic-probe-%s-g1", crName)
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &job, client.PropagationPolicy(metav1.DeletePropagationBackground))).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job))
			}).Should(BeTrue())

			res, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job))).To(BeTrue())
		})

		It("requeues when probe Job is in the process of being deleted", func() {
			crName := "check-job-deleting"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			r := newReconciler("")
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}

			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			jobName := fmt.Sprintf("traffic-probe-%s-g1", crName)
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job)).To(Succeed())

			// Add a finalizer so it enters DeletionTimestamp != nil state
			job.Finalizers = []string{"test.finalizer/block-delete"}
			Expect(k8sClient.Update(ctx, &job)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &job)).To(Succeed())

			res, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))

			// Clean up finalizer so job is removed
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job)).To(Succeed())
			job.Finalizers = []string{}
			_ = k8sClient.Update(ctx, &job)
		})

		It("returns an error without a scheduled poll if the successful Job pod is missing", func() {
			crName := "check-job-no-pod"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			r := newReconciler("")
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}

			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			jobName := fmt.Sprintf("traffic-probe-%s-g1", crName)
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job)).To(Succeed())
			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())

			// Reconcile without creating the pod -> findJobPod returns error
			res, err := r.Reconcile(ctx, req)
			Expect(err).To(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))
		})

		It("returns error when collectResults fails during reconcile", func() {
			crName := "check-job-collect-err"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			r := &TrafficCheckReconciler{
				Client:            k8sClient,
				Scheme:            k8sClient.Scheme(),
				DefaultProbeImage: testNetshootImg,
				LogReader: func(ctx context.Context, ns, podName string) (string, error) {
					return "", fmt.Errorf("simulated log read failure")
				},
			}
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}

			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			jobName := fmt.Sprintf("traffic-probe-%s-g1", crName)
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job)).To(Succeed())

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      jobName + "-pod",
					Namespace: unitNamespace,
					Labels:    map[string]string{testLabelJobName: jobName},
					OwnerReferences: []metav1.OwnerReference{
						jobOwnerReference(&job),
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: testContainerProbe, Image: testNetshootImg}},
				},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()

			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())

			_, err = r.Reconcile(ctx, req)
			Expect(err).To(MatchError("simulated log read failure"))
		})

		It("does not recreate a completed job after deletion", func() {
			crName := "check-cooldown"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			tc.Status.ObservedGeneration = tc.Generation
			tc.Status.Results = []networkv1alpha1.TargetResult{
				{
					Name:        "t1",
					Protocol:    networkv1alpha1.ProtocolTCP,
					Address:     "example.com:80",
					Reachable:   true,
					LastChecked: metav1.Now(),
				},
			}
			Expect(k8sClient.Status().Update(ctx, tc)).To(Succeed())

			r := newReconciler("")
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}

			res, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.RequeueAfter).To(BeZero())

			var job batchv1.Job
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "traffic-probe-" + crName + "-g1", Namespace: unitNamespace}, &job))).To(BeTrue())
		})

		It("handles AlreadyExists and generic error on Job creation", func() {
			crName := "check-create-already-exists"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			// Test AlreadyExists branch
			hookCl := customHookClient{
				Client:    k8sClient,
				createErr: apierrors.NewAlreadyExists(schema.GroupResource{Group: "batch", Resource: "jobs"}, "probe"),
			}
			r := &TrafficCheckReconciler{Client: hookCl, Scheme: k8sClient.Scheme(), DefaultProbeImage: testNetshootImg}
			res, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}})
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(Equal(reconcile.Result{}))

			// Test generic create error branch
			hookClGeneric := customHookClient{
				Client:    k8sClient,
				createErr: fmt.Errorf("simulated create failure"),
			}
			rGeneric := &TrafficCheckReconciler{Client: hookClGeneric, Scheme: k8sClient.Scheme(), DefaultProbeImage: testNetshootImg}
			_, err = rGeneric.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}})
			Expect(err).To(MatchError("simulated create failure"))
		})

		It("handles delete error during re-run", func() {
			crName := "check-rerun-del-err"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{
					Name:      crName,
					Namespace: unitNamespace,
					Annotations: map[string]string{
						networkv1alpha1.AnnotationReRun: strTrue,
					},
				},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			jobName := fmt.Sprintf("traffic-probe-%s-g1", crName)
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: unitNamespace},
				Spec: batchv1.JobSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{
							RestartPolicy: corev1.RestartPolicyNever,
							Containers:    []corev1.Container{{Name: testContainerProbe, Image: testNetshootImg}},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, job)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, job) }()

			hookCl := customHookClient{
				Client:    k8sClient,
				deleteErr: fmt.Errorf("simulated delete failure"),
			}
			r := &TrafficCheckReconciler{Client: hookCl, Scheme: k8sClient.Scheme(), DefaultProbeImage: testNetshootImg}
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}})
			Expect(err).To(MatchError("simulated delete failure"))
		})

		It("handles status update error", func() {
			crName := "check-status-err"
			tc := &networkv1alpha1.TrafficCheck{
				ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: unitNamespace},
				Spec: networkv1alpha1.TrafficCheckSpec{
					Targets: []networkv1alpha1.TargetEndpoint{{Name: "t1", Type: networkv1alpha1.TargetTypeExternal, Host: testExampleHost, Port: 80}},
				},
			}
			Expect(k8sClient.Create(ctx, tc)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, tc) }()

			r := newReconciler("RESULT|t1|TCP|example.com:80|allowed|PASS|true|ok\n")
			req := reconcile.Request{NamespacedName: types.NamespacedName{Name: crName, Namespace: unitNamespace}}
			_, err := r.Reconcile(ctx, req)
			Expect(err).NotTo(HaveOccurred())

			jobName := fmt.Sprintf("traffic-probe-%s-g1", crName)
			var job batchv1.Job
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: jobName, Namespace: unitNamespace}, &job)).To(Succeed())

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      jobName + "-pod",
					Namespace: unitNamespace,
					Labels:    map[string]string{testLabelJobName: jobName},
					OwnerReferences: []metav1.OwnerReference{
						jobOwnerReference(&job),
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: testContainerProbe, Image: testNetshootImg}},
				},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() { _ = k8sClient.Delete(ctx, pod) }()

			job.Status.Succeeded = 1
			Expect(k8sClient.Status().Update(ctx, &job)).To(Succeed())

			hookCl := customHookClient{
				Client:    k8sClient,
				statusErr: fmt.Errorf("simulated status failure"),
			}
			r.Client = hookCl
			_, err = r.Reconcile(ctx, req)
			Expect(err).To(MatchError("simulated status failure"))
		})
	})
})
