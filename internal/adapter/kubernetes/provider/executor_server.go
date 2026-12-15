package provider

import (
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

const (
	executorServerPortName = "executor"
	executorHealthPortName = "health"
)

const (
	keepaliveIntervalArg = "-" + kubernetes.KeepaliveIntervalFlag + "="
	keepaliveTimeoutArg  = "-" + kubernetes.KeepaliveTimeoutFlag + "="
)

var healthListenArg = "-" + kubernetes.HealthListenFlag + "=:" +
	strconv.Itoa(kubernetes.ExecutorHealthPort)

const (
	executorImageVolume    = "mecatl"
	executorImageMountPath = "/.mecatl"
)

func executorServerCommand() []string {
	return []string{executorImageMountPath + "/mecatl-executor", "serve"}
}

// newExecutorImageVolume spells out the defaulted pull policy so the created
// Pod compares equal.
func newExecutorImageVolume(ref string) corev1.Volume {
	return corev1.Volume{Name: executorImageVolume, VolumeSource: corev1.VolumeSource{
		Image: &corev1.ImageVolumeSource{Reference: ref, PullPolicy: corev1.PullIfNotPresent},
	}}
}

const providerVersionLabel = "execution.mecatl.dev/provider-version"

// providerVersionLabelValue fits a build ID into a label value: development
// IDs (dev+<revision>) contain '+'.
func providerVersionLabelValue(buildID string) string {
	value := []byte(buildID)
	for i, b := range value {
		if !isLabelValueByte(b) {
			value[i] = '_'
		}
	}
	value = value[:min(len(value), validation.LabelValueMaxLength)]
	return strings.Trim(string(value), "-_.")
}

func isLabelValueByte(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9' ||
		b == '-' || b == '_' || b == '.'
}

func executorEnv() []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "HOME", Value: "/workspace"},
		{Name: "TMPDIR", Value: "/tmp"},
		{Name: "USER", Value: "nonroot"},
		{Name: "LOGNAME", Value: "nonroot"},
	}
}

// hasExecutorEnv ignores variables an admission webhook may inject.
func hasExecutorEnv(env []corev1.EnvVar) bool {
	for _, want := range executorEnv() {
		matches := 0
		for _, e := range env {
			if e.Name != want.Name {
				continue
			}
			if e.Value != want.Value || e.ValueFrom != nil {
				return false
			}
			matches++
		}
		if matches != 1 {
			return false
		}
	}
	return true
}

// executorServerArgs enables only the admitted services.
func executorServerArgs(
	admitted []string,
	maxFileBytes int64,
	keepalive kubernetes.ExecutorKeepalive,
) []string {
	args := []string{"-listen=:" + strconv.Itoa(kubernetes.ExecutorServerPort)}
	if slices.Contains(admitted, CapabilityFilesystem) {
		args = append(args, "-files")
	}
	if slices.Contains(admitted, CapabilityForegroundCommand) {
		args = append(args, "-commands")
	}
	return append(args,
		"-max-file-bytes="+strconv.FormatInt(maxFileBytes, 10),
		keepaliveIntervalArg+keepalive.Interval.String(),
		keepaliveTimeoutArg+keepalive.Timeout.String(),
		"-tls-dir="+serverTLSMountPath,
		"-provider-trust-dir="+providerTrustMountPath,
		healthListenArg,
	)
}

func executorServerPorts() []corev1.ContainerPort {
	return []corev1.ContainerPort{{
		Name:          executorServerPortName,
		ContainerPort: kubernetes.ExecutorServerPort,
		Protocol:      corev1.ProtocolTCP,
	}, {
		Name:          executorHealthPortName,
		ContainerPort: kubernetes.ExecutorHealthPort,
		Protocol:      corev1.ProtocolTCP,
	}}
}

// executorReadinessProbe spells out every field the API server would default,
// so the created Pod compares equal. The kubelet's gRPC probe has no TLS, so
// it calls the plaintext health server, which reports /workspace writability.
func executorReadinessProbe() *corev1.Probe {
	service := ""
	return withProbeTiming(corev1.ProbeHandler{GRPC: &corev1.GRPCAction{
		Port:    kubernetes.ExecutorHealthPort,
		Service: &service,
	}})
}

// legacyReadinessProbe only connects to the server port, as on Pods created
// before the health server.
func legacyReadinessProbe() *corev1.Probe {
	return withProbeTiming(corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
		Port: intstr.FromInt32(kubernetes.ExecutorServerPort),
	}})
}

func withProbeTiming(handler corev1.ProbeHandler) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler:     handler,
		PeriodSeconds:    2,
		TimeoutSeconds:   1,
		SuccessThreshold: 1,
		FailureThreshold: 3,
	}
}

// validExecutorServer also accepts a Pod created before the health server, so
// existing environments survive an upgrade.
func validExecutorServer(c *corev1.Container, args []string) bool {
	legacyArgs := slices.DeleteFunc(slices.Clone(args), func(arg string) bool {
		return arg == healthListenArg
	})
	return reflect.DeepEqual(c.Command, executorServerCommand()) &&
		hasExecutorEnv(c.Env) &&
		!slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.ValueFrom != nil }) &&
		len(c.EnvFrom) == 0 &&
		len(args) != 0 &&
		(serverShape(c, args, executorServerPorts(), executorReadinessProbe()) ||
			serverShape(c, legacyArgs, executorServerPorts()[:1], legacyReadinessProbe())) &&
		c.LivenessProbe == nil &&
		c.StartupProbe == nil &&
		c.Lifecycle == nil
}

func serverShape(
	c *corev1.Container,
	args []string,
	ports []corev1.ContainerPort,
	probe *corev1.Probe,
) bool {
	return reflect.DeepEqual(withoutKeepalive(c.Args), withoutKeepalive(args)) &&
		reflect.DeepEqual(c.Ports, ports) &&
		reflect.DeepEqual(c.ReadinessProbe, probe)
}

// withoutKeepalive drops one in-range value per flag, so existing Pods keep their timing.
func withoutKeepalive(args []string) []string {
	seen := map[string]bool{}
	return slices.DeleteFunc(slices.Clone(args), func(arg string) bool {
		for _, flag := range []string{keepaliveIntervalArg, keepaliveTimeoutArg} {
			value, ok := strings.CutPrefix(arg, flag)
			if !ok {
				continue
			}
			d, err := time.ParseDuration(value)
			if err != nil || seen[flag] || !kubernetes.ExecutorKeepaliveInRange(d) {
				return false
			}
			seen[flag] = true
			return true
		}
		return false
	})
}
