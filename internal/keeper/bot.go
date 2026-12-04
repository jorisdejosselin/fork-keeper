package keeper

import (
	"context"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Bot starts the fix bot: one Kubernetes Job per issue, in a namespace of its
// own with no Kubernetes access and a token for that one fork.
type Bot struct {
	Kube      kubernetes.Interface
	Namespace string
	Image     string
	// AgentConfig is the ConfigMap with entrypoint.sh, AGENTS.md and opencode.json.
	AgentConfig string
	// LLMSecret holds LITELLM_API_KEY.
	LLMSecret string
	LLMBase   string
}

const botLabel = "fork-keeper/bot"

// JobName is stable per fork and issue, so a second start for the same issue
// finds the first instead of running twice.
func JobName(repo string, issue int) string {
	n := fmt.Sprintf("fix-%s-%d", slug(repo), issue)
	if len(n) > 52 {
		n = n[:52]
	}
	return strings.TrimRight(n, "-")
}

// Start runs the bot for one issue. token may only touch that repository.
func (b *Bot) Start(ctx context.Context, org, repo, upstream, kind string, issue int, token string) error {
	name := JobName(repo, issue)
	labels := map[string]string{botLabel: "fix", "fork-keeper/repo": slug(repo)}
	sec, err := b.Kube.CoreV1().Secrets(b.Namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		StringData: map[string]string{"GH_TOKEN": token},
	}, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("secret: %w", err)
	}
	f, t := false, true
	uid, gid := int64(993), int64(985)
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, Annotations: map[string]string{"fork-keeper/issue": fmt.Sprintf("https://github.com/%s/%s/issues/%d", org, repo, issue)}},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(int64(2400)),
			TTLSecondsAfterFinished: ptr(int32(86400)),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					AutomountServiceAccountToken: &f,
					EnableServiceLinks:           &f,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &t, RunAsUser: &uid, RunAsGroup: &gid, FSGroup: &gid,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:    "fix",
						Image:   b.Image,
						Command: []string{"/bin/bash", "/agent/entrypoint.sh"},
						Env: []corev1.EnvVar{
							{Name: "REPO", Value: org + "/" + repo},
							{Name: "UPSTREAM", Value: upstream},
							{Name: "ISSUE", Value: fmt.Sprint(issue)},
							{Name: "KIND", Value: kind},
							{Name: "LITELLM_BASE_URL", Value: b.LLMBase},
							{Name: "HOME", Value: "/work/home"},
							{Name: "GH_TOKEN", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "GH_TOKEN"}}},
							{Name: "LITELLM_API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: b.LLMSecret}, Key: "LITELLM_API_KEY"}}},
						},
						SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &f, Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("512Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("3Gi")},
						},
						VolumeMounts: []corev1.VolumeMount{{Name: "agent", MountPath: "/agent", ReadOnly: true}, {Name: "work", MountPath: "/work"}},
					}},
					Volumes: []corev1.Volume{
						{Name: "agent", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: b.AgentConfig}}}},
						{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: ptr(resource.MustParse("10Gi"))}}},
					},
				},
			},
		},
	}
	created, err := b.Kube.BatchV1().Jobs(b.Namespace).Create(ctx, job, metav1.CreateOptions{})
	if err != nil {
		_ = b.Kube.CoreV1().Secrets(b.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
		return fmt.Errorf("job: %w", err)
	}
	// The token goes with the Job when its TTL removes it.
	sec.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: created.Name, UID: created.UID}}
	_, err = b.Kube.CoreV1().Secrets(b.Namespace).Update(ctx, sec, metav1.UpdateOptions{})
	return err
}

// Exists reports whether a Job for this issue is already there.
func (b *Bot) Exists(ctx context.Context, repo string, issue int) bool {
	_, err := b.Kube.BatchV1().Jobs(b.Namespace).Get(ctx, JobName(repo, issue), metav1.GetOptions{})
	return err == nil
}

// FinishedJob is a bot run that ended and has not been reported.
type FinishedJob struct {
	Name, Issue string
	Failed      bool
}

// Finished lists bot Jobs that ended without being reported yet, and marks them reported.
func (b *Bot) Finished(ctx context.Context) ([]FinishedJob, error) {
	jobs, err := b.Kube.BatchV1().Jobs(b.Namespace).List(ctx, metav1.ListOptions{LabelSelector: botLabel})
	if err != nil {
		return nil, err
	}
	var out []FinishedJob
	for _, j := range jobs.Items {
		if j.Annotations["fork-keeper/reported"] != "" {
			continue
		}
		failed, done := false, false
		for _, c := range j.Status.Conditions {
			if c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed) {
				done, failed = true, c.Type == batchv1.JobFailed
			}
		}
		if !done {
			continue
		}
		if j.Annotations == nil {
			j.Annotations = map[string]string{}
		}
		j.Annotations["fork-keeper/reported"] = "true"
		if _, err := b.Kube.BatchV1().Jobs(b.Namespace).Update(ctx, &j, metav1.UpdateOptions{}); err != nil {
			return out, err
		}
		out = append(out, FinishedJob{Name: j.Name, Issue: j.Annotations["fork-keeper/issue"], Failed: failed})
	}
	return out, nil
}

func ptr[T any](v T) *T { return &v }
