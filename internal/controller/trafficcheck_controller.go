package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	networkv1alpha1 "github.com/djkormo/traffic-operator/api/v1alpha1"
	operatorconfig "github.com/djkormo/traffic-operator/internal/config"
)

const (
	strTrue                       = "true"
	strFalse                      = "false"
	strYes                        = "yes"
	probeErrorReason              = "ProbeError"
	probeErrorMessage             = "One or more targets could not be probed reliably"
	invalidTargetMessage          = "Invalid target configuration; no probe was run"
	invalidTargetConditionMessage = "Target validation failed; no probe job was created"
	probeJobNamePrefix            = "traffic-probe-"
	maxProbeJobNameLength         = 63
)

const probeActiveDeadlineSeconds int64 = 600
const probeLogLimitBytes int64 = 1 << 20

var probePathPattern = regexp.MustCompile(`^/[A-Za-z0-9._~/%-]*$`)

type TrafficCheckReconciler struct {
	client.Client
	Scheme                  *runtime.Scheme
	Clientset               kubernetes.Interface
	DefaultProbeImage       string
	ProbeJobSettings        *operatorconfig.ProbeJobSettings
	ProbeConfigMapName      string
	ProbeConfigMapNamespace string
	// LogReader overrides pod log fetching in tests. If nil, Clientset is used.
	LogReader func(ctx context.Context, namespace, podName string) (string, error)
}

// +kubebuilder:rbac:groups=network.djkormo.github.io,resources=trafficchecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=network.djkormo.github.io,resources=trafficchecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods/log,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

func (r *TrafficCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tc networkv1alpha1.TrafficCheck
	if err := r.Get(ctx, req.NamespacedName, &tc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if stopped, err := r.handlePausedReconciliation(ctx, &tc); stopped || err != nil {
		return ctrl.Result{}, err
	}

	if validationErr := validateProbeTargets(tc.Spec.Targets, tc.Namespace); validationErr != nil {
		if err := r.recordInvalidProbeTargets(ctx, &tc, validationErr); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	if err := r.syncNonCompliantTargets(ctx, &tc); err != nil {
		return ctrl.Result{}, err
	}

	jobName := probeJobName(tc.Name, tc.Generation)
	existingJob, handled, err := r.getOrCreateProbeJob(ctx, &tc, jobName)
	if err != nil {
		return ctrl.Result{}, err
	}
	if handled {
		return ctrl.Result{}, nil
	}

	// If the existing Job is in the process of being deleted, wait for it to be fully removed.
	if existingJob.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}

	// 3. Wait until the Job finishes (Succeeded or Failed).
	if existingJob.Status.Succeeded == 0 && existingJob.Status.Failed == 0 {
		return ctrl.Result{}, nil
	}

	// If results for this Job have already been collected, wait for TTL cleanup or deletion.
	if existingJob.Annotations != nil && existingJob.Annotations[networkv1alpha1.AnnotationJobCollected] == strTrue {
		return ctrl.Result{}, nil
	}

	if existingJob.Status.Failed > 0 {
		results := make([]networkv1alpha1.TargetResult, 0, len(tc.Spec.Targets))
		nonCompliantTargets := make([]string, 0, len(tc.Spec.Targets))
		now := metav1.Now()
		for _, target := range tc.Spec.Targets {
			results = append(results, networkv1alpha1.TargetResult{
				Name:        target.Name,
				Protocol:    targetProtocol(target),
				Address:     targetAddress(target, tc.Namespace),
				Outcome:     networkv1alpha1.ProbeOutcomeError,
				Message:     "Probe Job failed before results were collected",
				LastChecked: now,
			})
			nonCompliantTargets = append(nonCompliantTargets, target.Name)
		}
		tc.Status.ObservedGeneration = tc.Generation
		tc.Status.Results = results
		tc.Status.NonCompliantTargets = nonCompliantTargets
		r.setReconciledCondition(&tc, metav1.ConditionTrue, "ProbeJobFailed", "Probe Job failed before producing reliable results")
		r.setCondition(&tc, metav1.ConditionFalse, "ProbeJobFailed", "Probe Job failed before producing reliable results")
		if err := r.Status().Update(ctx, &tc); err != nil {
			return ctrl.Result{}, err
		}
		r.markJobCollected(ctx, existingJob, jobName)
		return ctrl.Result{}, nil
	}

	// 4. Find the Pod created by this Job and read its logs.
	probePod, err := r.findJobPod(ctx, existingJob)
	if err != nil {
		return ctrl.Result{}, err
	}

	results, nonCompliantTargets, allPassed, err := r.collectResults(ctx, probePod, tc.Spec.Targets, tc.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	tc.Status.ObservedGeneration = tc.Generation
	tc.Status.Results = results
	tc.Status.NonCompliantTargets = nonCompliantTargets
	r.setReconciledCondition(&tc, metav1.ConditionTrue, "ProbeCompleted", "Probe results collected for the current generation")
	if allPassed {
		r.setCondition(&tc, metav1.ConditionTrue, "AllTargetsMatched", "All configured access expectations matched")
	} else {
		reason := "AccessExpectationFailed"
		message := "One or more targets did not match the expected access"
		for _, result := range results {
			if result.Outcome == networkv1alpha1.ProbeOutcomeError {
				reason = probeErrorReason
				message = probeErrorMessage
				break
			}
			if result.Outcome == networkv1alpha1.ProbeOutcomeInconclusive {
				reason = "ProbeInconclusive"
				message = "One or more target outcomes could not be determined"
			}
		}
		r.setCondition(&tc, metav1.ConditionFalse, reason, message)
	}

	if err := r.Status().Update(ctx, &tc); err != nil {
		return ctrl.Result{}, err
	}

	r.markJobCollected(ctx, existingJob, jobName)

	// Kubernetes TTL controller deletes the Job and its Pod after TTLSecondsAfterFinished.
	return ctrl.Result{}, nil
}

func (r *TrafficCheckReconciler) handlePausedReconciliation(ctx context.Context, tc *networkv1alpha1.TrafficCheck) (bool, error) {
	if !isReconciliationStopped(tc) {
		return false, nil
	}
	log.FromContext(ctx).Info("Reconciliation is stopped via annotation", "trafficcheck", tc.Name)
	reconciledCondition := meta.FindStatusCondition(tc.Status.Conditions, "Reconciled")
	if tc.Status.ObservedGeneration != tc.Generation &&
		(reconciledCondition == nil ||
			reconciledCondition.Status != metav1.ConditionFalse ||
			reconciledCondition.ObservedGeneration != tc.Generation ||
			reconciledCondition.Reason != "ReconciliationPaused") {
		r.setReconciledCondition(tc, metav1.ConditionFalse, "ReconciliationPaused", "Reconciliation is paused for the current generation")
		if err := r.Status().Update(ctx, tc); err != nil {
			return true, err
		}
	}
	return true, nil
}

func probeJobName(trafficCheckName string, generation int64) string {
	generationSuffix := fmt.Sprintf("-g%d", generation)
	name := probeJobNamePrefix + trafficCheckName + generationSuffix
	if len(name) <= maxProbeJobNameLength {
		return name
	}

	hash := sha256.Sum256([]byte(trafficCheckName))
	hashSuffix := fmt.Sprintf("-%x", hash[:8])
	maxTrafficCheckNameLength := maxProbeJobNameLength - len(probeJobNamePrefix) - len(hashSuffix) - len(generationSuffix)
	shortName := strings.TrimRight(trafficCheckName[:maxTrafficCheckNameLength], "-.")
	return probeJobNamePrefix + shortName + hashSuffix + generationSuffix
}

func (r *TrafficCheckReconciler) recordInvalidProbeTargets(ctx context.Context, tc *networkv1alpha1.TrafficCheck, validationErr error) error {
	previousStatus := tc.Status.DeepCopy()
	now := metav1.Now()
	targets := tc.Spec.Targets
	if len(targets) > networkv1alpha1.MaxTrafficCheckTargets {
		targets = targets[:networkv1alpha1.MaxTrafficCheckTargets]
	}
	results := make([]networkv1alpha1.TargetResult, 0, len(targets))
	nonCompliantTargets := make([]string, 0, len(targets))
	for _, target := range targets {
		checkedAt := now
		if previousStatus.ObservedGeneration == tc.Generation {
			for _, previousResult := range previousStatus.Results {
				if previousResult.Name == target.Name &&
					previousResult.Protocol == targetProtocol(target) &&
					previousResult.Outcome == networkv1alpha1.ProbeOutcomeError &&
					previousResult.Message == invalidTargetMessage {
					checkedAt = previousResult.LastChecked
					break
				}
			}
		}
		results = append(results, networkv1alpha1.TargetResult{
			Name:        target.Name,
			Protocol:    targetProtocol(target),
			Outcome:     networkv1alpha1.ProbeOutcomeError,
			Message:     invalidTargetMessage,
			LastChecked: checkedAt,
		})
		nonCompliantTargets = append(nonCompliantTargets, target.Name)
	}
	tc.Status.ObservedGeneration = tc.Generation
	tc.Status.Results = results
	tc.Status.NonCompliantTargets = nonCompliantTargets
	r.setReconciledCondition(tc, metav1.ConditionTrue, "InvalidProbeTarget", invalidTargetConditionMessage)
	r.setCondition(tc, metav1.ConditionFalse, probeErrorReason, invalidTargetConditionMessage)
	if equality.Semantic.DeepEqual(previousStatus, &tc.Status) {
		return nil
	}
	if err := r.Status().Update(ctx, tc); err != nil {
		return err
	}
	log.FromContext(ctx).Error(validationErr, "Rejected invalid TrafficCheck target configuration")
	return nil
}

func (r *TrafficCheckReconciler) markJobCollected(ctx context.Context, job *batchv1.Job, jobName string) {
	if job.Annotations == nil {
		job.Annotations = make(map[string]string)
	}
	job.Annotations[networkv1alpha1.AnnotationJobCollected] = strTrue
	if err := r.Update(ctx, job); err != nil && !apierrors.IsNotFound(err) {
		log.FromContext(ctx).V(1).Info("Could not mark job as collected", "job", jobName, "error", err)
	}
}

func (r *TrafficCheckReconciler) syncNonCompliantTargets(ctx context.Context, tc *networkv1alpha1.TrafficCheck) error {
	if tc.Status.ObservedGeneration != tc.Generation {
		return nil
	}

	hasUDP, udpResultsChanged, hasProbeErrors := normalizeUDPResults(tc)
	readyCondition := meta.FindStatusCondition(tc.Status.Conditions, "Ready")
	changed := udpResultsChanged
	nonCompliantTargets := nonCompliantTargetsFromStatus(tc)
	if !slices.Equal(tc.Status.NonCompliantTargets, nonCompliantTargets) {
		tc.Status.NonCompliantTargets = nonCompliantTargets
		changed = true
	}

	readyStatus := metav1.ConditionFalse
	reason := "AccessExpectationFailed"
	message := "One or more targets did not match the expected access"
	if hasUDP {
		reason = "ProbeInconclusive"
		message = "One or more UDP target outcomes could not be determined"
		if hasProbeErrors {
			reason = probeErrorReason
			message = probeErrorMessage
		}
	} else if hasProbeErrors {
		reason = probeErrorReason
		message = probeErrorMessage
	} else if len(nonCompliantTargets) == 0 && len(tc.Spec.Targets) > 0 {
		readyStatus = metav1.ConditionTrue
		reason = "AllTargetsMatched"
		message = "All configured access expectations matched"
	}
	if readyCondition == nil || readyCondition.Status != readyStatus ||
		readyCondition.ObservedGeneration != tc.Generation ||
		readyCondition.Reason != reason || readyCondition.Message != message {
		r.setCondition(tc, readyStatus, reason, message)
		changed = true
	}
	if !changed {
		return nil
	}
	return r.Status().Update(ctx, tc)
}

func normalizeUDPResults(tc *networkv1alpha1.TrafficCheck) (bool, bool, bool) {
	hasUDP := false
	changed := false
	hasProbeErrors := false
	now := metav1.Now()
	for _, target := range tc.Spec.Targets {
		if targetProtocol(target) != networkv1alpha1.ProtocolUDP {
			continue
		}
		hasUDP = true

		resultIndex := -1
		for i := range tc.Status.Results {
			if tc.Status.Results[i].Name == target.Name {
				resultIndex = i
				break
			}
		}
		if resultIndex == -1 {
			tc.Status.Results = append(tc.Status.Results, probeErrorResult(
				target, tc.Namespace, "No valid probe result was emitted for this target", now,
			))
			hasProbeErrors = true
			changed = true
			continue
		}

		result := &tc.Status.Results[resultIndex]
		if result.Outcome == networkv1alpha1.ProbeOutcomeError {
			hasProbeErrors = true
			continue
		}
		if result.Outcome != networkv1alpha1.ProbeOutcomeInconclusive || result.Reachable ||
			result.Protocol != networkv1alpha1.ProtocolUDP {
			result.Outcome = networkv1alpha1.ProbeOutcomeInconclusive
			result.Protocol = networkv1alpha1.ProtocolUDP
			result.Reachable = false
			result.Message = "UDP delivery cannot be confirmed without an application response"
			changed = true
		}
	}
	if !hasProbeErrors {
		for _, result := range tc.Status.Results {
			if result.Outcome == networkv1alpha1.ProbeOutcomeError {
				hasProbeErrors = true
				break
			}
		}
	}
	return hasUDP, changed, hasProbeErrors
}

func validateProbeTargets(targets []networkv1alpha1.TargetEndpoint, defaultNS string) error {
	if len(targets) == 0 {
		return fmt.Errorf("at least one target is required")
	}
	if len(targets) > networkv1alpha1.MaxTrafficCheckTargets {
		return fmt.Errorf("at most %d targets are supported", networkv1alpha1.MaxTrafficCheckTargets)
	}
	for _, target := range targets {
		if problems := validation.IsDNS1123Label(target.Name); len(problems) > 0 {
			return fmt.Errorf("target name %q is invalid: %s", target.Name, strings.Join(problems, ", "))
		}
		if net.ParseIP(target.Host) == nil {
			host := strings.TrimSuffix(strings.ToLower(target.Host), ".")
			if problems := validation.IsDNS1123Subdomain(host); len(problems) > 0 {
				return fmt.Errorf("target %q host must be a hostname or IP address", target.Name)
			}
		}
		if target.Namespace != "" {
			if problems := validation.IsDNS1123Label(target.Namespace); len(problems) > 0 {
				return fmt.Errorf("target %q namespace is invalid: %s", target.Name, strings.Join(problems, ", "))
			}
		} else if target.Type == networkv1alpha1.TargetTypeService {
			if problems := validation.IsDNS1123Label(defaultNS); len(problems) > 0 {
				return fmt.Errorf("TrafficCheck namespace is invalid: %s", strings.Join(problems, ", "))
			}
		}
		if target.Path != "" && !probePathPattern.MatchString(target.Path) {
			return fmt.Errorf("target %q path contains unsupported characters", target.Name)
		}
	}
	return nil
}

func (r *TrafficCheckReconciler) getOrCreateProbeJob(ctx context.Context, tc *networkv1alpha1.TrafficCheck, jobName string) (*batchv1.Job, bool, error) {
	logger := log.FromContext(ctx)
	var existingJob batchv1.Job
	err := r.Get(ctx, client.ObjectKey{Namespace: tc.Namespace, Name: jobName}, &existingJob)

	// Check if an on-demand re-run was requested via annotation.
	rerunRequested := isReRunRequested(tc)
	if rerunRequested {
		if err == nil {
			logger.Info("Re-run requested via annotation; deleting existing probe job", "job", jobName)
			r.setReconciledCondition(tc, metav1.ConditionFalse, "ProbeRunning", "A probe rerun is in progress")
			if updateErr := r.Status().Update(ctx, tc); updateErr != nil {
				return nil, false, updateErr
			}
			if delErr := r.Delete(ctx, &existingJob, client.PropagationPolicy(metav1.DeletePropagationBackground)); delErr != nil && !apierrors.IsNotFound(delErr) {
				return nil, false, delErr
			}
			return nil, true, nil
		}
		// Clear the one-shot re-run request once the previous job is gone.
		if tc.Annotations != nil {
			if _, hasReRunAnnotation := tc.Annotations[networkv1alpha1.AnnotationReRun]; hasReRunAnnotation {
				tc.Annotations[networkv1alpha1.AnnotationReRun] = strFalse
			}
			if val := strings.ToLower(tc.Annotations[networkv1alpha1.AnnotationReconcile]); val == "now" || val == "force" {
				delete(tc.Annotations, networkv1alpha1.AnnotationReconcile)
			}
			if updateErr := r.Update(ctx, tc); updateErr != nil {
				return nil, false, updateErr
			}
		}
	}

	// 2. Create the probe Job if it does not exist (initial run or after previous job was deleted).
	if apierrors.IsNotFound(err) {
		if !rerunRequested && (tc.Status.JobGeneration == tc.Generation || (tc.Status.ObservedGeneration == tc.Generation && len(tc.Status.Results) > 0)) {
			log.FromContext(ctx).Info("Probe Job for this generation is already gone; not recreating it", "job", jobName)
			return nil, true, nil
		}

		probeSettings, err := r.loadProbeJobSettings(ctx)
		if err != nil {
			return nil, false, err
		}
		job := r.buildProbeJobWithSettings(tc, jobName, probeSettings)
		if err := ctrl.SetControllerReference(tc, job, r.Scheme); err != nil {
			return nil, false, err
		}

		log.FromContext(ctx).Info("Creating probe job", "job", jobName, "ttl", *job.Spec.TTLSecondsAfterFinished)
		if err := r.Create(ctx, job); err != nil {
			if apierrors.IsAlreadyExists(err) {
				return nil, true, nil
			}
			return nil, false, err
		}
		tc.Status.JobGeneration = tc.Generation
		r.setReconciledCondition(tc, metav1.ConditionFalse, "ProbeRunning", "Probe is running for the current generation")
		if err := r.Status().Update(ctx, tc); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	} else if err != nil {
		return nil, false, err
	}

	return &existingJob, false, nil
}

func isReconciliationStopped(tc *networkv1alpha1.TrafficCheck) bool {
	if tc.Annotations == nil {
		return false
	}
	if val, ok := tc.Annotations[networkv1alpha1.AnnotationStopReconcile]; ok {
		if strings.ToLower(val) == strTrue || val == "1" || strings.ToLower(val) == strYes {
			return true
		}
	}
	if val, ok := tc.Annotations[networkv1alpha1.AnnotationPaused]; ok {
		if strings.ToLower(val) == strTrue || val == "1" || strings.ToLower(val) == strYes {
			return true
		}
	}
	if val, ok := tc.Annotations[networkv1alpha1.AnnotationK8sPaused]; ok {
		if strings.ToLower(val) == strTrue || val == "1" || strings.ToLower(val) == strYes {
			return true
		}
	}
	if val, ok := tc.Annotations[networkv1alpha1.AnnotationReconcile]; ok {
		lower := strings.ToLower(val)
		if lower == "disabled" || lower == strFalse || lower == "stop" || lower == "paused" {
			return true
		}
	}
	return false
}

func isReRunRequested(tc *networkv1alpha1.TrafficCheck) bool {
	if tc.Annotations == nil {
		return false
	}
	if val, ok := tc.Annotations[networkv1alpha1.AnnotationReRun]; ok {
		if strings.ToLower(val) == strTrue || val == "1" || strings.ToLower(val) == strYes {
			return true
		}
	}
	if val, ok := tc.Annotations[networkv1alpha1.AnnotationReconcile]; ok {
		lower := strings.ToLower(val)
		if lower == "now" || lower == "force" {
			return true
		}
	}
	return false
}

func (r *TrafficCheckReconciler) buildProbeJob(tc *networkv1alpha1.TrafficCheck, name string) *batchv1.Job {
	return r.buildProbeJobWithSettings(tc, name, r.defaultProbeJobSettings())
}

func (r *TrafficCheckReconciler) buildProbeJobWithSettings(
	tc *networkv1alpha1.TrafficCheck,
	name string,
	probeSettings operatorconfig.ProbeJobSettings,
) *batchv1.Job {

	labels := make(map[string]string, len(tc.Spec.PodLabels)+1)
	for k, v := range tc.Spec.PodLabels {
		labels[k] = v
	}
	labels["traffic-operator/probe"] = strTrue

	scriptLines := make([]string, 0, len(tc.Spec.Targets))
	for _, t := range tc.Spec.Targets {
		scriptLines = append(scriptLines, buildTargetCommand(t, tc.Namespace))
	}

	image := probeSettings.DefaultProbeImage
	if tc.Spec.ProbeImage != "" {
		image = tc.Spec.ProbeImage
	}
	if image == "" {
		image = r.DefaultProbeImage
	}

	ttl := int32(60)
	if tc.Spec.TTLSecondsAfterFinished != nil {
		ttl = *tc.Spec.TTLSecondsAfterFinished
	}

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: tc.Namespace,
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: ptr.To(ttl),
			BackoffLimit:            ptr.To(int32(0)),
			ActiveDeadlineSeconds:   ptr.To(probeActiveDeadlineSeconds),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
				},
				Spec: corev1.PodSpec{
					ServiceAccountName:           tc.Spec.ServiceAccountName,
					AutomountServiceAccountToken: ptr.To(false),
					RestartPolicy:                corev1.RestartPolicyNever,
					ActiveDeadlineSeconds:        ptr.To(probeActiveDeadlineSeconds),
					SecurityContext:              &probeSettings.PodSecurityContext,
					Containers: []corev1.Container{
						{
							Name:            "probe",
							Image:           image,
							Command:         []string{"/bin/sh", "-c", strings.Join(scriptLines, "; ")},
							Resources:       probeSettings.Resources,
							SecurityContext: &probeSettings.ContainerSecurityContext,
						},
					},
				},
			},
		},
	}
}

func (r *TrafficCheckReconciler) loadProbeJobSettings(ctx context.Context) (operatorconfig.ProbeJobSettings, error) {
	if r.ProbeConfigMapName == "" && r.ProbeConfigMapNamespace == "" {
		return r.defaultProbeJobSettings(), nil
	}
	if r.ProbeConfigMapName == "" || r.ProbeConfigMapNamespace == "" || r.Clientset == nil {
		return operatorconfig.ProbeJobSettings{}, fmt.Errorf("probe ConfigMap lookup is not fully configured")
	}

	configMap, err := operatorconfig.GetOrCreateProbeConfigMap(
		ctx,
		r.Clientset,
		r.ProbeConfigMapNamespace,
		r.ProbeConfigMapName,
		r.DefaultProbeImage,
	)
	if err != nil {
		return operatorconfig.ProbeJobSettings{}, fmt.Errorf(
			"load or create probe ConfigMap %s/%s before creating a Job: %w",
			r.ProbeConfigMapNamespace,
			r.ProbeConfigMapName,
			err,
		)
	}
	settings, err := operatorconfig.LoadProbeJobSettings(configMap.Data)
	if err != nil {
		return operatorconfig.ProbeJobSettings{}, fmt.Errorf(
			"invalid probe ConfigMap %s/%s: %w",
			r.ProbeConfigMapNamespace,
			r.ProbeConfigMapName,
			err,
		)
	}
	return settings, nil
}

func (r *TrafficCheckReconciler) defaultProbeJobSettings() operatorconfig.ProbeJobSettings {
	settings := operatorconfig.DefaultProbeJobSettings()
	if r.ProbeJobSettings != nil {
		settings = *r.ProbeJobSettings
	}
	if settings.DefaultProbeImage == "" && r.DefaultProbeImage != "" {
		settings.DefaultProbeImage = r.DefaultProbeImage
	}
	return settings
}

func buildTargetCommand(t networkv1alpha1.TargetEndpoint, defaultNS string) string {
	host := resolveHost(t, defaultNS)
	timeout := t.TimeoutSeconds
	if timeout == 0 {
		timeout = 5
	}
	proto := targetProtocol(t)
	expectedAccess := true
	if t.Access != nil {
		expectedAccess = *t.Access
	}

	switch proto {
	case networkv1alpha1.ProtocolHTTP, networkv1alpha1.ProtocolHTTPS:
		scheme := strings.ToLower(string(proto))
		path := t.Path
		if path == "" {
			path = "/"
		}
		url := fmt.Sprintf("%s://%s%s", scheme, net.JoinHostPort(host, strconv.Itoa(int(t.Port))), path)
		insecureFlag := ""
		if proto == networkv1alpha1.ProtocolHTTPS && t.InsecureSkipVerify {
			insecureFlag = "-k "
		}
		condition := `[ "$code" -ge 200 ] && [ "$code" -lt 400 ]`
		if t.ExpectedStatusCode > 0 {
			condition = fmt.Sprintf(`[ "$code" -eq %d ]`, t.ExpectedStatusCode)
		}
		expected := strFalse
		if expectedAccess {
			expected = strTrue
		}
		return fmt.Sprintf(
			`if ! command -v curl >/dev/null 2>&1; then outcome=error; reachable=false; check=FAIL; message="curl not found"; `+
				`else code=$(curl -sS -o /dev/null -w "%%{http_code}" --max-time %d %s%s 2>/dev/null); curl_status=$?; `+
				`if [ "$curl_status" -eq 0 ]; then outcome=allowed; reachable=true; message="HTTP $code"; `+
				`if [ "%s" = "true" ] && %s; then check=PASS; else check=FAIL; fi; `+
				`else reachable=false; case "$curl_status" in 6) outcome=error; message="DNS resolution failed";; 7|28) outcome=blocked; message="HTTP connection timed out or refused";; *) outcome=error; message="curl failed";; esac; `+
				`if [ "$outcome" = "blocked" ] && [ "%s" = "false" ]; then check=PASS; else check=FAIL; fi; fi; fi; `+
				`%s`,
			timeout, insecureFlag, shellQuote(url), expected, condition, expected, resultLine(t, proto, url),
		)
	default: // TCP or UDP
		addr := net.JoinHostPort(host, strconv.Itoa(int(t.Port)))
		if proto == networkv1alpha1.ProtocolUDP {
			return fmt.Sprintf(
				`if ! command -v nc >/dev/null 2>&1; then outcome=error; message="netcat not found"; `+
					`else udp_output=$(nc -z -u -w %d %s %d 2>&1); udp_status=$?; `+
					`case "$udp_status" in 126|127|128|129|130|137|139) outcome=error; message="netcat failed to execute";; `+
					`*) case "$udp_output" in *"Name or service not known"*|*"Temporary failure in name resolution"*|*"bad address"*|*"nodename nor servname provided"*|*getaddrinfo*) outcome=error; message="DNS resolution failed";; `+
					`*"invalid option"*|*"illegal option"*|*"unknown option"*) outcome=error; message="netcat does not support UDP probes";; `+
					`*) outcome=inconclusive; message="UDP delivery cannot be confirmed without an application response";; esac;; esac; fi; `+
					`reachable=false; check=FAIL; %s`,
				timeout, shellQuote(host), t.Port, resultLine(t, proto, addr),
			)
		}
		expected := strFalse
		if expectedAccess {
			expected = strTrue
		}
		return fmt.Sprintf(
			`if ! command -v nc >/dev/null 2>&1; then outcome=error; reachable=false; check=FAIL; message="netcat not found"; `+
				`else output=$(nc -z -w %d %s %d 2>&1); nc_status=$?; `+
				`if [ "$nc_status" -eq 0 ]; then outcome=allowed; reachable=true; message="TCP connection succeeded"; `+
				`else reachable=false; case "$nc_status" in 126|127|128|129|130|137|139) outcome=error; message="netcat failed to execute";; `+
				`*) case "$output" in *"Name or service not known"*|*"Temporary failure in name resolution"*|*"bad address"*|*"nodename nor servname provided"*|*getaddrinfo*) outcome=error; message="DNS resolution failed";; `+
				`*"invalid option"*|*"illegal option"*|*"unknown option"*) outcome=error; message="netcat does not support TCP probes";; `+
				`*) outcome=blocked; message="TCP connection timed out or refused";; esac;; esac; fi; `+
				`if [ "$outcome" = "allowed" ] && [ "%s" = "true" ] || [ "$outcome" = "blocked" ] && [ "%s" = "false" ]; then check=PASS; else check=FAIL; fi; fi; `+
				`%s`,
			timeout, shellQuote(host), t.Port, expected, expected, resultLine(t, proto, addr),
		)
	}
}

func resultLine(t networkv1alpha1.TargetEndpoint, proto networkv1alpha1.ProtocolType, address string) string {
	return fmt.Sprintf(
		`printf 'RESULT|%%s|%%s|%%s|%%s|%%s|%%s|%%s\n' %s %s %s "$outcome" "$check" "$reachable" "$message"`,
		shellQuote(t.Name), shellQuote(string(proto)), shellQuote(address),
	)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func targetProtocol(t networkv1alpha1.TargetEndpoint) networkv1alpha1.ProtocolType {
	if t.Protocol == "" {
		return networkv1alpha1.ProtocolTCP
	}
	return t.Protocol
}

func targetAddress(t networkv1alpha1.TargetEndpoint, defaultNS string) string {
	host := resolveHost(t, defaultNS)
	proto := targetProtocol(t)
	hostPort := net.JoinHostPort(host, strconv.Itoa(int(t.Port)))
	if proto == networkv1alpha1.ProtocolHTTP || proto == networkv1alpha1.ProtocolHTTPS {
		path := t.Path
		if path == "" {
			path = "/"
		}
		return fmt.Sprintf("%s://%s%s", strings.ToLower(string(proto)), hostPort, path)
	}
	return hostPort
}

func resolveHost(t networkv1alpha1.TargetEndpoint, defaultNS string) string {
	if t.Type == networkv1alpha1.TargetTypeService {
		ns := t.Namespace
		if ns == "" {
			ns = defaultNS
		}
		return fmt.Sprintf("%s.%s.svc", t.Host, ns)
	}
	return t.Host
}

func (r *TrafficCheckReconciler) findJobPod(ctx context.Context, job *batchv1.Job) (*corev1.Pod, error) {
	if job == nil || job.UID == "" {
		return nil, fmt.Errorf("job has no UID; cannot identify its pod")
	}

	var pods corev1.PodList
	if err := r.List(
		ctx,
		&pods,
		client.InNamespace(job.Namespace),
		client.MatchingLabels{"job-name": job.Name},
	); err != nil {
		return nil, err
	}
	var latestPod *corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !podOwnedByJob(pod, job) {
			continue
		}
		if latestPod == nil || pod.CreationTimestamp.After(latestPod.CreationTimestamp.Time) {
			latestPod = pod
		}
	}
	if latestPod == nil {
		return nil, fmt.Errorf("no pod owned by job %s/%s found", job.Namespace, job.Name)
	}
	return latestPod, nil
}

func podOwnedByJob(pod *corev1.Pod, job *batchv1.Job) bool {
	for _, owner := range pod.OwnerReferences {
		if owner.APIVersion == batchv1.SchemeGroupVersion.String() &&
			owner.Kind == "Job" &&
			owner.Name == job.Name &&
			owner.UID == job.UID &&
			owner.Controller != nil && *owner.Controller {
			return true
		}
	}
	return false
}

func (r *TrafficCheckReconciler) readPodLogs(ctx context.Context, pod *corev1.Pod) (logs string, err error) {
	if r.LogReader != nil {
		return r.LogReader(ctx, pod.Namespace, pod.Name)
	}
	req := r.Clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		LimitBytes: ptr.To(probeLogLimitBytes),
	})
	stream, err := req.Stream(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		if closeErr := stream.Close(); err == nil {
			err = closeErr
		}
	}()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, io.LimitReader(stream, probeLogLimitBytes)); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func (r *TrafficCheckReconciler) collectResults(ctx context.Context, pod *corev1.Pod, targets []networkv1alpha1.TargetEndpoint, defaultNS string) ([]networkv1alpha1.TargetResult, []string, bool, error) {
	logs, err := r.readPodLogs(ctx, pod)
	if err != nil {
		return nil, nil, false, err
	}

	results, nonCompliantTargets, allPassed := parseProbeResults(logs, targets, defaultNS)
	return results, nonCompliantTargets, allPassed, nil
}

func parseProbeResults(logs string, targets []networkv1alpha1.TargetEndpoint, defaultNS string) ([]networkv1alpha1.TargetResult, []string, bool) {
	now := metav1.Now()
	results := make([]networkv1alpha1.TargetResult, len(targets))
	if len(targets) == 0 {
		return results, nil, false
	}

	targetIndexes, uniqueNames := indexTargets(targets)
	if !uniqueNames {
		for i, target := range targets {
			results[i] = probeErrorResult(target, defaultNS, "Duplicate target names cannot be correlated with probe results", now)
		}
		return results, targetNames(targets), false
	}

	seen := make(map[string]bool, len(targets))
	reportedPass := make(map[string]bool, len(targets))
	invalidOutput := false
	for _, line := range strings.Split(logs, "\n") {
		if !strings.HasPrefix(line, "RESULT|") {
			continue
		}
		parts := strings.SplitN(line, "|", 8)
		if len(parts) != 8 {
			invalidOutput = true
			continue
		}
		index, exists := targetIndexes[parts[1]]
		if !exists {
			invalidOutput = true
			continue
		}
		target := targets[index]
		if seen[target.Name] {
			results[index] = probeErrorResult(target, defaultNS, "Duplicate probe result", now)
			invalidOutput = true
			continue
		}
		seen[target.Name] = true

		result, pass, valid := parseProbeResult(parts, target, defaultNS, now)
		if !valid {
			results[index] = probeErrorResult(target, defaultNS, "Invalid probe result", now)
			invalidOutput = true
			continue
		}
		results[index] = result
		reportedPass[target.Name] = pass
	}

	if invalidOutput {
		for i, target := range targets {
			results[i] = probeErrorResult(target, defaultNS, "Probe output contained invalid or unexpected records", now)
		}
	}
	for i, target := range targets {
		if !seen[target.Name] {
			results[i] = probeErrorResult(target, defaultNS, "No valid probe result was emitted for this target", now)
		}
	}
	nonCompliantTargets := nonCompliantTargetNames(targets, results, reportedPass)
	return results, nonCompliantTargets, len(nonCompliantTargets) == 0 && !invalidOutput
}

func indexTargets(targets []networkv1alpha1.TargetEndpoint) (map[string]int, bool) {
	indexes := make(map[string]int, len(targets))
	for i, target := range targets {
		if _, exists := indexes[target.Name]; exists {
			return nil, false
		}
		indexes[target.Name] = i
	}
	return indexes, true
}

func parseProbeResult(parts []string, target networkv1alpha1.TargetEndpoint, defaultNS string, checked metav1.Time) (networkv1alpha1.TargetResult, bool, bool) {
	proto := targetProtocol(target)
	outcome := networkv1alpha1.ProbeOutcome(parts[4])
	reachable := parts[6] == strTrue
	if parts[2] != string(proto) || parts[3] != targetAddress(target, defaultNS) ||
		!validProbeOutcome(proto, outcome) ||
		(parts[5] != "PASS" && parts[5] != "FAIL") ||
		(parts[6] != strTrue && parts[6] != strFalse) ||
		(outcome == networkv1alpha1.ProbeOutcomeAllowed && !reachable) ||
		(outcome != networkv1alpha1.ProbeOutcomeAllowed && reachable) {
		return networkv1alpha1.TargetResult{}, false, false
	}
	return networkv1alpha1.TargetResult{
		Name:        target.Name,
		Protocol:    proto,
		Address:     parts[3],
		Outcome:     outcome,
		Reachable:   reachable,
		Message:     parts[7],
		LastChecked: checked,
	}, parts[5] == "PASS", true
}

func validProbeOutcome(proto networkv1alpha1.ProtocolType, outcome networkv1alpha1.ProbeOutcome) bool {
	switch outcome {
	case networkv1alpha1.ProbeOutcomeAllowed, networkv1alpha1.ProbeOutcomeBlocked:
		return proto != networkv1alpha1.ProtocolUDP
	case networkv1alpha1.ProbeOutcomeError:
		return true
	case networkv1alpha1.ProbeOutcomeInconclusive:
		return proto == networkv1alpha1.ProtocolUDP
	default:
		return false
	}
}

func targetCheckPassed(target networkv1alpha1.TargetEndpoint, result networkv1alpha1.TargetResult, reportedPass bool) bool {
	if !reportedPass || targetProtocol(target) == networkv1alpha1.ProtocolUDP {
		return false
	}
	switch result.Outcome {
	case networkv1alpha1.ProbeOutcomeAllowed:
		if target.Access != nil && !*target.Access {
			return false
		}
		return httpStatusMatches(target, result)
	case networkv1alpha1.ProbeOutcomeBlocked:
		return target.Access != nil && !*target.Access
	default:
		return false
	}
}

func httpStatusMatches(target networkv1alpha1.TargetEndpoint, result networkv1alpha1.TargetResult) bool {
	if result.Protocol != networkv1alpha1.ProtocolHTTP && result.Protocol != networkv1alpha1.ProtocolHTTPS {
		return true
	}
	status, err := strconv.Atoi(strings.TrimPrefix(result.Message, "HTTP "))
	if err != nil {
		return false
	}
	if target.ExpectedStatusCode > 0 {
		return status == int(target.ExpectedStatusCode)
	}
	return status >= 200 && status < 400
}

func nonCompliantTargetNames(targets []networkv1alpha1.TargetEndpoint, results []networkv1alpha1.TargetResult, reportedPass map[string]bool) []string {
	names := make([]string, 0)
	for i, target := range targets {
		if i >= len(results) || !targetCheckPassed(target, results[i], reportedPass[target.Name]) {
			names = append(names, target.Name)
		}
	}
	return names
}

func nonCompliantTargetsFromStatus(tc *networkv1alpha1.TrafficCheck) []string {
	resultsByName := make(map[string]networkv1alpha1.TargetResult, len(tc.Status.Results))
	for _, result := range tc.Status.Results {
		resultsByName[result.Name] = result
	}
	reportedPass := make(map[string]bool, len(tc.Spec.Targets))
	for _, target := range tc.Spec.Targets {
		reportedPass[target.Name] = true
	}
	results := make([]networkv1alpha1.TargetResult, len(tc.Spec.Targets))
	for i, target := range tc.Spec.Targets {
		result, exists := resultsByName[target.Name]
		if exists {
			results[i] = result
		}
	}
	return nonCompliantTargetNames(tc.Spec.Targets, results, reportedPass)
}

func targetNames(targets []networkv1alpha1.TargetEndpoint) []string {
	names := make([]string, 0, len(targets))
	for _, target := range targets {
		names = append(names, target.Name)
	}
	return names
}

func probeErrorResult(target networkv1alpha1.TargetEndpoint, defaultNS, message string, checked metav1.Time) networkv1alpha1.TargetResult {
	return networkv1alpha1.TargetResult{
		Name:        target.Name,
		Protocol:    targetProtocol(target),
		Address:     targetAddress(target, defaultNS),
		Outcome:     networkv1alpha1.ProbeOutcomeError,
		Reachable:   false,
		Message:     message,
		LastChecked: checked,
	}
}

func (r *TrafficCheckReconciler) setCondition(tc *networkv1alpha1.TrafficCheck, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             status,
		ObservedGeneration: tc.Generation,
		Reason:             reason,
		Message:            msg,
	})
}

func (r *TrafficCheckReconciler) setReconciledCondition(tc *networkv1alpha1.TrafficCheck, status metav1.ConditionStatus, reason, msg string) {
	meta.SetStatusCondition(&tc.Status.Conditions, metav1.Condition{
		Type:               "Reconciled",
		Status:             status,
		ObservedGeneration: tc.Generation,
		Reason:             reason,
		Message:            msg,
	})
}

func (r *TrafficCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&networkv1alpha1.TrafficCheck{}).
		Owns(&batchv1.Job{}).
		Complete(r)
}
