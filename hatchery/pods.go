package hatchery

import (
	"context"
	_ "embed" // Required for go:embed
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	k8sv1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	corev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/homedir"

	// AWS modules
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/google/uuid"

	"sigs.k8s.io/aws-iam-authenticator/pkg/token"
)

// Compile-time embedding of the script files
//
//go:embed scripts/squashfs_sidecar_script.sh
var squashFSSidecarScript string

//go:embed scripts/squashfs_wrapper_script.sh
var squashFSWrapperScript string

const (
	// squashFSTerminationGracePeriod is the minimum grace period for pods running
	// the squashfs mounter. The countdown covers the preStop hooks as well as the
	// container stops, and the Kubernetes default of 30s is tight enough that a
	// slow unmount can be SIGKILLed part way through -- which leaks the mount to
	// the host and wedges the pod in Terminating.
	squashFSTerminationGracePeriod = 60

	// squashFSUnmountDrainSeconds is how long the workspace container lingers in
	// preStop so the mounter can unmount /apps before the workspace container --
	// which also holds that mount -- goes away.
	squashFSUnmountDrainSeconds = 5

	// The mounter's startup probe holds back the workspace container until /apps
	// is mounted. Copying the image into the local cache can take a while for a
	// large library, so the probe allows up to 30 minutes before giving up.
	squashFSStartupProbePeriodSeconds    = 2
	squashFSStartupProbeFailureThreshold = 900

	// finishedPodDeleteTimeout bounds how long a relaunch waits for the user's
	// finished pod to be removed before giving up.
	finishedPodDeleteTimeout = 60 * time.Second
)

var (
	trueVal  = true
	falseVal = false

	containerRestartAlways = k8sv1.ContainerRestartPolicyAlways
)

// addSidecar adds a sidecar container to the pod. As a native sidecar (a
// restartable init container) kubelet starts it before the main containers and
// stops it only after they have all exited, so anything it mounts is in place
// for the workspace's whole life. With native sidecars disabled it falls back to
// a regular container at the front of the list, which gets no such ordering.
func addSidecar(pod *k8sv1.Pod, sidecar k8sv1.Container, native bool) {
	if native {
		sidecar.RestartPolicy = &containerRestartAlways
		pod.Spec.InitContainers = append(pod.Spec.InitContainers, sidecar)
		return
	}
	pod.Spec.Containers = append([]k8sv1.Container{sidecar}, pod.Spec.Containers...)
}

const ambassadorYaml = `---
apiVersion: ambassador/v1
kind:  Mapping
name:  %s
prefix: /
headers:
  remote_user: %s
service: %s.%s.svc.cluster.local:80
bypass_auth: true
timeout_ms: 300000
use_websocket: true
rewrite: %s
tls: %s
`

type PodConditions struct {
	Type   string `json:"type"`
	Status string `json:"status"`
}

type ContainerStates struct {
	Name  string               `json:"name"`
	State k8sv1.ContainerState `json:"state"`
	Ready bool                 `json:"ready"`
}

type WorkspaceStatus struct {
	Status           string            `json:"status"`
	Conditions       []PodConditions   `json:"conditions"`
	ContainerStates  []ContainerStates `json:"containerStates"`
	IdleTimeLimit    int               `json:"idleTimeLimit"`
	LastActivityTime int64             `json:"lastActivityTime"`
	WorkspaceType    string            `json:"workspaceType"`
}

func getPodClient(ctx context.Context, userName string, payModelPtr *PayModel) (corev1.CoreV1Interface, bool, error) {
	if payModelPtr != nil && !(*payModelPtr).Local {
		podClient, err := NewEKSClientset(ctx, userName, *payModelPtr)
		if err != nil {
			Config.Logger.Printf("Error fetching EKS kubeconfig: %v", err)
			return nil, true, err
		} else {
			return podClient, true, nil
		}
	} else {
		podClient, err := getLocalPodClient()
		if err != nil {
			Config.Logger.Printf("Error fetching local kubeconfig: %v", err)
			return nil, true, err
		}
		return podClient, false, nil
	}
}

// Use in-cluster if available; otherwise fall back to kubeconfig.
// Honors $KUBECONFIG (or ~/.kube/config) and optional $KUBE_CONTEXT.
func getLocalPodClient() (corev1.CoreV1Interface, error) {
	// 1) In-cluster (works when running inside a pod)
	if cfg, err := rest.InClusterConfig(); err == nil {
		cs, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return nil, fmt.Errorf("in-cluster clientset: %w", err)
		}
		return cs.CoreV1(), nil
	}

	// 2) Kubeconfig (local dev)
	var precedence []string
	if kc := os.Getenv("KUBECONFIG"); kc != "" {
		// Split on OS-specific list separator (":" on *nix, ";" on Windows).
		precedence = filepath.SplitList(kc)
	} else {
		// Default to ~/.kube/config
		precedence = []string{filepath.Join(homedir.HomeDir(), ".kube", "config")}
	}

	kubeContext := os.Getenv("KUBE_CONTEXT") // optional

	loading := &clientcmd.ClientConfigLoadingRules{
		Precedence: precedence, // <-- multiple files supported & merged
		// Note: leave ExplicitPath empty to allow Precedence merging.
	}
	overrides := &clientcmd.ConfigOverrides{}
	if kubeContext != "" {
		overrides.CurrentContext = kubeContext
	}

	cfg, err := clientcmd.
		NewNonInteractiveDeferredLoadingClientConfig(loading, overrides).
		ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("kubeconfig load (files=%v): %w", precedence, err)
	}

	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		Config.Logger.Printf("Error fetching kubeconfig clientset: %v", err)
		return nil, fmt.Errorf("kubeconfig clientset: %w", err)
	}
	return cs.CoreV1(), nil
}

// Generate EKS kubeconfig using AWS role
func NewEKSClientset(ctx context.Context, userName string, payModel PayModel) (corev1.CoreV1Interface, error) {
	roleARN := "arn:aws:iam::" + payModel.AWSAccountId + ":role/csoc_adminvm"
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(payModel.Region))
	if err != nil {
		return nil, err
	}

	creds := aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN))
	eksSvc := eks.NewFromConfig(cfg, func(o *eks.Options) {
		o.Credentials = creds
	})
	input := &eks.DescribeClusterInput{
		Name: aws.String(payModel.Name),
	}
	result, err := eksSvc.DescribeCluster(ctx, input)
	if err != nil {
		Config.Logger.Printf("Error calling DescribeCluster: %v", err)
		return nil, err
	}
	cluster := result.Cluster
	gen, err := token.NewGenerator(true, false)

	if err != nil {
		return nil, err
	}
	opts := &token.GetTokenOptions{
		ClusterID:     aws.ToString(result.Cluster.Name),
		AssumeRoleARN: roleARN,
	}
	tok, err := gen.GetWithOptions(ctx, opts)
	if err != nil {
		return nil, err
	}
	ca, err := base64.StdEncoding.DecodeString(aws.ToString(cluster.CertificateAuthority.Data))
	if err != nil {
		return nil, err
	}
	clientset, err := kubernetes.NewForConfig(
		&rest.Config{
			Host:        aws.ToString(cluster.Endpoint),
			BearerToken: tok.Token,
			TLSClientConfig: rest.TLSClientConfig{
				CAData: ca,
			},
		},
	)
	if err != nil {
		return nil, err
	}
	return clientset.CoreV1(), nil
}

func checkPodReadiness(pod *k8sv1.Pod) bool {
	if pod.Status.Phase == "Pending" {
		return false
	}
	for _, v := range pod.Status.Conditions {
		if (v.Type == "Ready" || v.Type == "PodScheduled") && v.Status != "True" {
			return false
		}
	}
	return true
}

func podStatus(ctx context.Context, userName string, accessToken string, payModelPtr *PayModel) (*WorkspaceStatus, error) {
	status := WorkspaceStatus{}
	status.WorkspaceType = "Kubernetes"
	podClient, isExternalClient, err := getPodClient(ctx, userName, payModelPtr)
	if err != nil {
		// Config.Logger.Panic("Error trying to fetch kubeConfig: %v", err)
		status.Status = fmt.Sprintf("%v", err)
		return &status, err
	}

	podName := userToResourceName(userName, "pod")

	serviceName := userToResourceName(userName, "service")

	pod, err := podClient.Pods(Config.Config.UserNamespace).Get(ctx, podName, metav1.GetOptions{})
	_, serviceErr := podClient.Services(Config.Config.UserNamespace).Get(ctx, serviceName, metav1.GetOptions{})
	if err != nil {
		if isExternalClient && serviceErr == nil {
			// only worry about service if podClient is external EKS
			policy := metav1.DeletePropagationBackground
			deleteOptions := metav1.DeleteOptions{
				PropagationPolicy: &policy,
			}
			err := podClient.Services(Config.Config.UserNamespace).Delete(ctx, serviceName, deleteOptions)
			if err != nil {
				Config.Logger.Printf("Error deleting service. %s", err)
			}
			Config.Logger.Printf("Pod has been terminated, but service is still being terminated. Wait for service to be killed.")
			// Pod has been terminated, but service is still being terminated. Wait for service to be killed
			status.Status = "Terminating"
			return &status, nil
		} else {
			// not found
			status.Status = "Not Found"
			return &status, nil
		}
	}

	if pod.DeletionTimestamp != nil {
		status.Status = "Terminating"
		return &status, nil
	}

	switch pod.Status.Phase {
	case "Failed":
		fallthrough
	case "Succeeded":
		fallthrough
	case "Unknown":
		status.Status = "Stopped"
	case "Pending":
		fallthrough
	case "Running":
		allReady := checkPodReadiness(pod)
		if allReady {
			status.Status = "Running"
			for _, container := range pod.Spec.Containers {
				for _, arg := range container.Args {
					if strings.Contains(arg, "shutdown_no_activity_timeout=") {
						argSplit := strings.Split(arg, "=")
						idleTimeLimit, err := strconv.Atoi(argSplit[len(argSplit)-1])
						if err == nil {
							status.IdleTimeLimit = idleTimeLimit * 1000
							lastActivityTime, err := getKernelIdleTimeWithContext(ctx, accessToken)
							status.LastActivityTime = lastActivityTime
							if err != nil {
								log.Println(err.Error())
							}
						} else {
							log.Println(err.Error())
						}
						break
					}
				}
			}
		} else {
			status.Status = "Launching"
			conditions := make([]PodConditions, len(pod.Status.Conditions))
			for i, cond := range pod.Status.Conditions {
				conditions[i].Status = string(cond.Status)
				conditions[i].Type = string(cond.Type)
			}
			status.Conditions = conditions
			// Native sidecars report under InitContainerStatuses, and they are
			// usually what a launching pod is waiting on.
			statuses := append(append([]k8sv1.ContainerStatus{}, pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
			containerStates := make([]ContainerStates, len(statuses))
			for i, cs := range statuses {
				containerStates[i].State = cs.State
				containerStates[i].Name = cs.Name
				containerStates[i].Ready = cs.Ready
			}
			status.ContainerStates = containerStates
		}
	default:
		fmt.Printf("Unknown pod status for %s: %s\n", podName, string(pod.Status.Phase))
	}

	return &status, nil
}

var statusK8sPod = func(ctx context.Context, userName string, accessToken string, payModelPtr *PayModel) (*WorkspaceStatus, error) {
	status, err := podStatus(ctx, userName, accessToken, payModelPtr)
	if err != nil {
		status.Status = fmt.Sprintf("%v", err)
		Config.Logger.Printf("Error getting status: %v", err)
	}
	return status, nil
}

// deleteMountedAPIKey revokes the API key hatchery minted for the pod's
// workspace container, if it has one.
func deleteMountedAPIKey(ctx context.Context, pod *k8sv1.Pod, userName string, accessToken string) {
	containers := pod.Spec.Containers
	var mountedAPIKeyID string
	for i := range containers {
		if containers[i].Name == "hatchery-container" {
			for j := range containers[i].Env {
				if containers[i].Env[j].Name == "API_KEY_ID" {
					mountedAPIKeyID = containers[i].Env[j].Value
					break
				}
			}
			break
		}
	}
	if mountedAPIKeyID != "" {
		fmt.Printf("Found mounted API key. Attempting to delete API Key with ID %s for user %s\n", mountedAPIKeyID, userName)
		err := deleteAPIKeyWithContext(ctx, accessToken, mountedAPIKeyID)
		if err != nil {
			fmt.Printf("Error occurred when deleting API Key with ID %s for user %s: %s\n", mountedAPIKeyID, userName, err.Error())
		} else {
			fmt.Printf("API Key with ID %s for user %s has been deleted\n", mountedAPIKeyID, userName)
		}
	}
}

// removeFinishedPod clears the way for a relaunch when the user's previous pod
// has already finished. Once the workspace container exits (for example on its
// idle timeout) the pod ends as Succeeded or Failed, which frees its resources
// but keeps the object, and its name would otherwise block the new pod. A pod
// that is still running is left alone so the conflict surfaces as before.
func removeFinishedPod(ctx context.Context, podClient corev1.CoreV1Interface, podName string, userName string, accessToken string) error {
	pods := podClient.Pods(Config.Config.UserNamespace)
	existing, err := pods.Get(ctx, podName, metav1.GetOptions{})
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to check for an existing pod %s: %w", podName, err)
	}
	if existing.Status.Phase != k8sv1.PodSucceeded && existing.Status.Phase != k8sv1.PodFailed {
		return nil
	}

	Config.Logger.Printf("Removing finished pod %s (phase %s) for user %s before relaunching", podName, existing.Status.Phase, userName)
	deleteMountedAPIKey(ctx, existing, userName, accessToken)
	if err := pods.Delete(ctx, podName, metav1.DeleteOptions{}); err != nil && !k8serrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete finished pod %s: %w", podName, err)
	}

	// The containers have already exited, so this only waits on kubelet tearing
	// down the volumes. The same name cannot be reused until the object is gone.
	err = wait.PollUntilContextTimeout(ctx, time.Second, finishedPodDeleteTimeout, true, func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, podName, metav1.GetOptions{})
		if k8serrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	if err != nil {
		return fmt.Errorf("finished pod %s was not removed: %w", podName, err)
	}
	return nil
}

var deleteK8sPod = func(ctx context.Context, userName string, accessToken string, payModelPtr *PayModel) error {
	podClient, _, err := getPodClient(ctx, userName, payModelPtr)
	if err != nil {
		return err
	}

	policy := metav1.DeletePropagationBackground
	var grace int64 = 20
	deleteOptions := metav1.DeleteOptions{
		PropagationPolicy:  &policy,
		GracePeriodSeconds: &grace,
	}

	podName := userToResourceName(userName, "pod")
	pod, err := podClient.Pods(Config.Config.UserNamespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("a workspace pod was not found: %s", err)
	}
	deleteMountedAPIKey(ctx, pod, userName, accessToken)

	fmt.Printf("Attempting to delete pod %s for user %s\n", podName, userName)
	err = podClient.Pods(Config.Config.UserNamespace).Delete(ctx, podName, deleteOptions)
	if err != nil {
		fmt.Printf("Error occurred when deleting pod: %s", err)
	}

	serviceName := userToResourceName(userName, "service")
	_, err = podClient.Services(Config.Config.UserNamespace).Get(ctx, serviceName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("a workspace service was not found: %s", err)
	}
	fmt.Printf("Attempting to delete service %s for user %s\n", serviceName, userName)
	err = podClient.Services(Config.Config.UserNamespace).Delete(ctx, serviceName, deleteOptions)
	if err != nil {
		fmt.Printf("Error occurred when deleting service: %s", err)
	}

	return nil
}

// userToResourceName is a helper for generating names for
// different types of kubernetes resources given a user name
// and a resource type
func userToResourceName(userName string, resourceType string) string {
	safeUserName := escapism(userName)

	if Config.Config.HashedUsernames {
		safeUserName = hashUserName32(userName)
	}

	if resourceType == "pod" {
		return fmt.Sprintf("hatchery-%s", safeUserName)
	}
	if resourceType == "service" {
		return fmt.Sprintf("h-%s-s", safeUserName)
	}
	if resourceType == "mapping" { // ambassador mapping
		return fmt.Sprintf("%s-mapping", safeUserName)
	}

	return fmt.Sprintf("%s-%s", resourceType, safeUserName)
}

// func s3NamesForUser(userName string, namespace string) (pvName, pvcName, volumeHandle string) {
// 	base := userToResourceName(userName, "s3")                                   // e.g. john-doe-s3
// 	return base + "-" + namespace + "-pv", base + "-pvc", base + "-" + namespace // unique handle
// }

// func s3PrefixForUser(userName string) string {
// 	// If you prefer purely the username: return fmt.Sprintf("%s/", userName)
// 	// Using resource-safe version tends to be nicer:
// 	return fmt.Sprintf("%s/", userToResourceName(userName, ""))
// }

// func ensureS3PVandPVC(
// 	ctx context.Context,
// 	podClient corev1.CoreV1Interface,
// 	namespace string,
// 	userName string,
// 	bucket string,
// 	region string,
// ) (pvcName string, err error) {

// 	pvName, pvcName, volumeHandle := s3NamesForUser(userName, namespace)
// 	// Commented out for now as we don't need a prefix, this bucket will be mounted at / for all users, but read only.
// 	// This will be used for the "software-repository" feature
// 	// prefix := s3PrefixForUser(userName)
// 	// prefix := "/"

// 	// ----- Ensure PV exists (cluster-scoped) -----
// 	// Try GET; if not found, create.
// 	if _, errGet := podClient.PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{}); errGet != nil {
// 		pv := &k8sv1.PersistentVolume{
// 			ObjectMeta: metav1.ObjectMeta{
// 				Name: pvName,
// 			},
// 			Spec: k8sv1.PersistentVolumeSpec{
// 				Capacity: k8sv1.ResourceList{
// 					k8sv1.ResourceStorage: resource.MustParse("1200Gi"), // ignored by S3 CSI, but required
// 				},
// 				AccessModes:      []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteMany},
// 				StorageClassName: "", // static provisioning
// 				ClaimRef: &k8sv1.ObjectReference{
// 					Namespace: namespace,
// 					Name:      pvcName,
// 				},
// 				MountOptions: []string{
// 					"allow-delete",
// 					"allow-other",
// 					"gid=100",
// 					"file-mode=555",
// 					"dir-mode=555",
// 					fmt.Sprintf("region %s", region),
// 					// fmt.Sprintf("prefix %s", prefix),
// 					// Caches directory listings and file stats for 1 hour (fixes the 77x walk/stat slowdown)
// 					"metadata-ttl=3600",
// 				},
// 				PersistentVolumeSource: k8sv1.PersistentVolumeSource{
// 					CSI: &k8sv1.CSIPersistentVolumeSource{
// 						Driver:       "s3.csi.aws.com",
// 						VolumeHandle: volumeHandle, // must be unique
// 						VolumeAttributes: map[string]string{
// 							"bucketName": bucket,
// 							// Enables safe file caching using an ephemeral emptyDir on the K8s node
// 							// and hard-caps the cache at 10 Gigabytes to prevent disk pressure
// 							"cacheEmptyDirSizeLimit": "10Gi",
// 						},
// 					},
// 				},
// 			},
// 		}
// 		if _, errCreatePV := podClient.PersistentVolumes().Create(ctx, pv, metav1.CreateOptions{}); errCreatePV != nil {
// 			return "", fmt.Errorf("failed to create S3 PV %s: %w", pvName, errCreatePV)
// 		}
// 	}

// 	// ----- Ensure PVC exists (namespaced) -----
// 	if _, errGet := podClient.PersistentVolumeClaims(namespace).Get(ctx, pvcName, metav1.GetOptions{}); errGet != nil {
// 		empty := "" // PVC.StorageClassName is *string
// 		pvc := &k8sv1.PersistentVolumeClaim{
// 			ObjectMeta: metav1.ObjectMeta{
// 				Name:      pvcName,
// 				Namespace: namespace,
// 			},
// 			Spec: k8sv1.PersistentVolumeClaimSpec{
// 				AccessModes:      []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteMany},
// 				StorageClassName: &empty,
// 				Resources: k8sv1.VolumeResourceRequirements{
// 					Requests: k8sv1.ResourceList{
// 						k8sv1.ResourceStorage: resource.MustParse("1200Gi"),
// 					},
// 				},
// 				VolumeName: pvName,
// 			},
// 		}
// 		if _, errCreatePVC := podClient.PersistentVolumeClaims(namespace).Create(ctx, pvc, metav1.CreateOptions{}); errCreatePVC != nil {
// 			return "", fmt.Errorf("failed to create S3 PVC %s: %w", pvcName, errCreatePVC)
// 		}
// 	}

// 	return pvcName, nil
// }

// // Adds the S3 volume + mount to the pod in-place.
// // Call this after buildPod(), before creating it.
// func addS3VolumeToPod(pod *k8sv1.Pod, pvcName string) {
// 	// 1) Add Volume
// 	hasVolume := false
// 	for _, v := range pod.Spec.Volumes {
// 		if v.Name == "s3-volume" {
// 			hasVolume = true
// 			break
// 		}
// 	}
// 	if !hasVolume {
// 		pod.Spec.Volumes = append(pod.Spec.Volumes, k8sv1.Volume{
// 			Name: "s3-volume",
// 			VolumeSource: k8sv1.VolumeSource{
// 				PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
// 					ClaimName: pvcName,
// 					// ReadOnly: false, // optional
// 				},
// 			},
// 		})
// 	}

// 	// 2) Add VolumeMount (/apps) to every container (or just the main one)
// 	for ci := range pod.Spec.Containers {
// 		c := &pod.Spec.Containers[ci]
// 		alreadyMounted := false
// 		for _, m := range c.VolumeMounts {
// 			if m.Name == "s3-volume" {
// 				alreadyMounted = true
// 				break
// 			}
// 		}
// 		if !alreadyMounted {
// 			c.VolumeMounts = append(c.VolumeMounts, k8sv1.VolumeMount{
// 				Name: "s3-volume",
// 				// TODO: Read this path from config
// 				MountPath: "/apps",
// 			})
// 		}
// 	}
// }

// buildPod returns a pod ready to pass to the k8s API given
// a hatchery Container instance, and the name of the user
// launching the app
func buildPod(hatchConfig *FullHatcheryConfig, hatchApp *Container, userName string, extraVars []k8sv1.EnvVar, payModelId ...string) (pod *k8sv1.Pod, err error) {
	// Create one if not provided
	payModelIdValue := uuid.New().String()
	if len(payModelId) > 0 && payModelId[0] != "" {
		payModelIdValue = payModelId[0]
	}

	podName := userToResourceName(userName, "pod")
	labels := make(map[string]string)
	labels["app"] = podName
	annotations := make(map[string]string)
	annotations["gen3username"] = userName
	annotations["bmh_workspace_id"] = payModelIdValue
	var sideCarRunAsUser int64
	var sideCarRunAsGroup int64
	var hostToContainer = k8sv1.MountPropagationHostToContainer
	var bidirectional = k8sv1.MountPropagationBidirectional
	var envVars []k8sv1.EnvVar
	// a null image indicates a dockstore app - always mount user volume
	mountUserVolume := hatchApp.UserVolumeLocation != ""
	hatchConfig.Logger.Printf("building pod '%v' for user '%v'", hatchApp.Name, userName)

	for key, value := range hatchApp.Env {
		envVar := k8sv1.EnvVar{
			Name:  key,
			Value: value,
		}
		envVars = append(envVars, envVar)
	}

	//hatchConfig.Logger.Printf("environment configured")

	var sidecarEnvVars []k8sv1.EnvVar
	for key, value := range hatchConfig.Config.Sidecar.Env {
		envVar := k8sv1.EnvVar{
			Name:  key,
			Value: value,
		}
		sidecarEnvVars = append(sidecarEnvVars, envVar)
	}
	for _, value := range extraVars {
		sidecarEnvVars = append(sidecarEnvVars, value)
		envVars = append(envVars, value)
	}

	sidecarEnvVars = append(sidecarEnvVars, k8sv1.EnvVar{
		Name:  "GEN3_ENDPOINT",
		Value: os.Getenv("GEN3_ENDPOINT"),
	})
	envVars = append(envVars, k8sv1.EnvVar{
		Name:  "GEN3_ENDPOINT",
		Value: os.Getenv("GEN3_ENDPOINT"),
	})

	//hatchConfig.Logger.Printf("sidecar configured")

	var lifeCycle = k8sv1.Lifecycle{}
	if len(hatchApp.LifecyclePreStop) > 0 {
		lifeCycle.PreStop = &k8sv1.LifecycleHandler{
			Exec: &k8sv1.ExecAction{
				Command: hatchApp.LifecyclePreStop,
			},
		}
	}
	if len(hatchApp.LifecyclePostStart) > 0 {
		lifeCycle.PostStart = &k8sv1.LifecycleHandler{
			Exec: &k8sv1.ExecAction{
				Command: hatchApp.LifecyclePostStart,
			},
		}
	}

	//hatchConfig.Logger.Printf("lifecycle configured")

	var securityContext = k8sv1.PodSecurityContext{}

	if hatchApp.UserUID != 0 {
		securityContext.RunAsUser = &hatchApp.UserUID
	}
	if hatchApp.GroupUID != 0 {
		securityContext.RunAsGroup = &hatchApp.GroupUID
	}
	if hatchApp.FSGID != 0 {
		securityContext.FSGroup = &hatchApp.FSGID
	}

	var mountSharedMemory = hatchApp.UseSharedMemory == "true"
	var volumes = []k8sv1.Volume{
		{
			Name:         "shared-data",
			VolumeSource: k8sv1.VolumeSource{},
		},
		{
			Name:         "gen3",
			VolumeSource: k8sv1.VolumeSource{},
		},
	}

	if mountSharedMemory {
		volumes = append(volumes, k8sv1.Volume{
			Name: "dshm",
			VolumeSource: k8sv1.VolumeSource{
				EmptyDir: &k8sv1.EmptyDirVolumeSource{
					Medium: "Memory",
				},
			},
		})
	}

	if mountUserVolume {
		claimName := userToResourceName(userName, "claim")
		volumes = append(volumes, k8sv1.Volume{
			Name: "user-data",
			VolumeSource: k8sv1.VolumeSource{
				PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
					ClaimName: claimName,
				},
			},
		})
	}

	//hatchConfig.Logger.Printf("volumes configured")

	var pullPolicy k8sv1.PullPolicy
	switch hatchApp.PullPolicy {
	case "IfNotPresent":
		pullPolicy = k8sv1.PullPolicy(k8sv1.PullIfNotPresent)
	case "Always":
		pullPolicy = k8sv1.PullPolicy(k8sv1.PullAlways)
	case "Never":
		pullPolicy = k8sv1.PullPolicy(k8sv1.PullNever)
	default:
		pullPolicy = k8sv1.PullPolicy(k8sv1.PullIfNotPresent)
	}

	var volumeMounts = []k8sv1.VolumeMount{
		{
			MountPath:        "/data",
			Name:             "shared-data",
			MountPropagation: &bidirectional,
		},
		{
			MountPath: "/.gen3",
			Name:      "gen3",
		},
	}

	if mountSharedMemory {
		volumeMounts = append(volumeMounts, k8sv1.VolumeMount{
			MountPath: "/dev/shm",
			Name:      "dshm",
		})
	}

	tolerations := []k8sv1.Toleration{}
	nodeSelector := map[string]string{}

	if !Config.Config.SkipNodeSelector {
		// default (jupyter) placement
		nodeSelector = map[string]string{
			"role": "jupyter",
		}
		tolerations = []k8sv1.Toleration{
			{Key: "role", Operator: "Equal", Value: "jupyter", Effect: "NoSchedule"},
		}
	}

	// If GPU requested, override with GPU settings
	if hatchApp.GPU {
		nodeSelector = map[string]string{
			"role": "gpu",
		}

		tolerations = []k8sv1.Toleration{
			{Key: "role", Operator: "Equal", Value: "gpu", Effect: "NoSchedule"},
			{Key: "nvidia.com/gpu", Operator: "Exists", Effect: "NoSchedule"},
		}
	}

	fuseSidecar := k8sv1.Container{
		Name:  "fuse-container",
		Image: hatchConfig.Config.Sidecar.Image,
		SecurityContext: &k8sv1.SecurityContext{
			Privileged: &trueVal,
			RunAsUser:  &sideCarRunAsUser,
			RunAsGroup: &sideCarRunAsGroup,
		},
		ImagePullPolicy: k8sv1.PullPolicy(k8sv1.PullAlways),
		Env:             sidecarEnvVars,
		Command:         hatchConfig.Config.Sidecar.Command,
		Args:            hatchConfig.Config.Sidecar.Args,
		VolumeMounts:    volumeMounts,
		Resources: k8sv1.ResourceRequirements{
			Limits: k8sv1.ResourceList{
				k8sv1.ResourceCPU:    resource.MustParse(hatchConfig.Config.Sidecar.CPULimit),
				k8sv1.ResourceMemory: resource.MustParse(hatchConfig.Config.Sidecar.MemoryLimit),
			},
			Requests: k8sv1.ResourceList{
				k8sv1.ResourceCPU:    resource.MustParse(hatchConfig.Config.Sidecar.CPULimit),
				k8sv1.ResourceMemory: resource.MustParse(hatchConfig.Config.Sidecar.MemoryLimit),
			},
		},
		Lifecycle: &k8sv1.Lifecycle{
			PreStop: &k8sv1.LifecycleHandler{
				Exec: &k8sv1.ExecAction{
					Command: hatchConfig.Config.Sidecar.LifecyclePreStop,
				},
			},
		},
	}

	pod = &k8sv1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   hatchConfig.Config.UserNamespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: k8sv1.PodSpec{
			SecurityContext:    &securityContext,
			InitContainers:     []k8sv1.Container{},
			EnableServiceLinks: &falseVal,
			Containers:         []k8sv1.Container{},
			RestartPolicy:      k8sv1.RestartPolicyNever,
			ImagePullSecrets:   []k8sv1.LocalObjectReference{},
			NodeSelector:       nodeSelector,
			Tolerations:        tolerations,
			Volumes:            volumes,
		},
	}

	nativeSidecars := !hatchConfig.Config.DisableNativeSidecars
	if nativeSidecars && len(fuseSidecar.Command) > 0 {
		// The sidecar image runs bash as PID 1, which ignores SIGTERM, so once the
		// workspace exits the pod would sit in Running until the grace period runs
		// out and the sidecar is SIGKILLed. Exiting on SIGTERM lets the pod finish
		// as soon as the workspace does. The preStop hook still runs before the
		// signal, so the sidecar's own cleanup is unaffected.
		fuseSidecar.Args = append(append([]string{}, fuseSidecar.Command...), fuseSidecar.Args...)
		fuseSidecar.Command = []string{"/bin/sh", "-c", `"$@" & child=$!; trap 'kill -TERM $child 2>/dev/null; exit 0' TERM INT; wait $child`, "fuse-sidecar"}
	}
	addSidecar(pod, fuseSidecar, nativeSidecars)

	// some pods (ex - dockstore apps) only have "Friend" containers
	if hatchApp.Image != "" {
		var volumeMounts = []k8sv1.VolumeMount{
			{
				MountPath:        "/data",
				Name:             "shared-data",
				MountPropagation: &hostToContainer,
			},
		}

		if hatchApp.Gen3VolumeLocation != "" {
			volumeMounts = append(volumeMounts, k8sv1.VolumeMount{
				MountPath: hatchApp.Gen3VolumeLocation,
				Name:      "gen3",
			})
		} else {
			volumeMounts = append(volumeMounts, k8sv1.VolumeMount{
				MountPath: "/.gen3",
				Name:      "gen3",
			})
		}

		if hatchApp.UserVolumeLocation != "" {
			volumeMounts = append(volumeMounts, k8sv1.VolumeMount{
				MountPath: hatchApp.UserVolumeLocation,
				Name:      "user-data",
			})
		}

		// Build resource lists
		resourceLimits := k8sv1.ResourceList{
			k8sv1.ResourceCPU:    resource.MustParse(hatchApp.CPULimit),
			k8sv1.ResourceMemory: resource.MustParse(hatchApp.MemoryLimit),
		}
		resourceRequests := k8sv1.ResourceList{
			k8sv1.ResourceCPU:    resource.MustParse(hatchApp.CPULimit),
			k8sv1.ResourceMemory: resource.MustParse(hatchApp.MemoryLimit),
		}

		// Add GPU resources if requested
		if hatchApp.GPU {
			resourceLimits["nvidia.com/gpu"] = resource.MustParse("1")
			resourceRequests["nvidia.com/gpu"] = resource.MustParse("1")
		}

		pod.Spec.Containers = append(pod.Spec.Containers, k8sv1.Container{
			Name:  "hatchery-container",
			Image: hatchApp.Image,
			SecurityContext: &k8sv1.SecurityContext{
				Privileged: &falseVal,
			},
			ImagePullPolicy: pullPolicy,
			Env:             envVars,
			Command:         hatchApp.Command,
			Args:            hatchApp.Args,
			VolumeMounts:    volumeMounts,
			Resources: k8sv1.ResourceRequirements{
				Limits:   resourceLimits,
				Requests: resourceRequests,
			},
			Lifecycle: &lifeCycle,
			ReadinessProbe: &k8sv1.Probe{
				ProbeHandler: k8sv1.ProbeHandler{
					HTTPGet: &k8sv1.HTTPGetAction{
						Path: hatchApp.ReadyProbe,
						Port: intstr.FromInt(int(hatchApp.TargetPort)),
					},
				},
			},
		})
	}

	pod.Spec.Containers = append(pod.Spec.Containers, hatchApp.Friends...)
	//hatchConfig.Logger.Printf("friends added")
	return pod, nil
}

// ensureWorkspaceIdentity resolves the per-user IAM role and ServiceAccount that
// the Mountpoint-S3 CSI driver needs to authenticate, covering the shared
// workspace prefixes and the squashfs software library with a single role. It sets
// pod.Spec.ServiceAccountName when an identity is required, and returns the shared
// workspace prefixes so the caller can create the matching PV/PVCs.
//
// Both features mount via authenticationSource=pod, so they must share one
// ServiceAccount: the pod spec has only one such field, and the last writer would
// otherwise silently break the other feature's mount.
//
// All failures are logged as warnings; the pod launch continues regardless.
func ensureWorkspaceIdentity(ctx context.Context, podClient corev1.CoreV1Interface, pod *k8sv1.Pod, userName, accessToken string, squashFS SquashFSMountConfig) []SharedWorkspacePrefix {
	var library *softwareLibraryAccess
	if squashFS.Enabled {
		bucket, err := resolveSoftwareLibraryBucket(squashFS)
		if err != nil {
			// applySquashFSMounter fails the launch on its own for this, so here we
			// only skip granting access we cannot describe.
			Config.Logger.Printf("Warning: cannot grant software library access for user %s: %v", userName, err)
		} else {
			library = &softwareLibraryAccess{
				BucketName: bucket.Name,
				Prefix:     bucket.Prefix,
				KMSKeyARN:  bucket.KMSKeyARN,
			}
		}
	}

	var prefixes []SharedWorkspacePrefix
	if Config.Config.SharedWorkspace.Enabled {
		Config.Logger.Printf("Setting up shared workspaces for user %s", userName)

		Config.Logger.Printf("Cleaning up old shared workspaces resources")
		if err := cleanupUserSharedWorkspaces(ctx, podClient, userName, Config.Config.UserNamespace); err != nil {
			Config.Logger.Printf("Warning: failed to clean up old shared workspaces for user %s: %v (continuing)", userName, err)
		}

		Config.Logger.Printf("Getting prefixes for user %s", userName)
		fetched, prefixErr := getSharedWorkspacePrefixes(ctx, accessToken)
		if prefixErr != nil {
			// Not fatal: the software library may still need the service account.
			Config.Logger.Printf("Warning: failed to get shared workspace prefixes for user %s: %v (launching without shared workspaces)", userName, prefixErr)
		} else {
			prefixes = fetched
		}

		if len(prefixes) > 0 {
			if err := ensureKeepFiles(prefixes); err != nil {
				Config.Logger.Printf("Failed to create .keep files: %v", err)
			}
		}
	}

	if len(prefixes) == 0 && library == nil {
		return nil
	}

	oidcProviderARN := resolveOIDCProviderARN()
	if oidcProviderARN == "" {
		Config.Logger.Printf("Warning: no OIDC provider configured for user %s: set \"oidc-provider-arn\" in the hatchery config (skipping S3 mounts)", userName)
		return nil
	}

	Config.Logger.Printf("Creating roles for user %s", userName)
	roleARN, roleErr := ensureWorkspaceIAMRole(userName, Config.Config.UserNamespace, oidcProviderARN, prefixes, library)
	if roleErr != nil {
		Config.Logger.Printf("Warning: failed to ensure IAM role for user %s: %v (skipping S3 mounts)", userName, roleErr)
		return nil
	}

	Config.Logger.Printf("Creating serviceAccount for user %s", userName)
	if err := ensureWorkspaceServiceAccount(ctx, podClient, Config.Config.UserNamespace, userName, roleARN); err != nil {
		Config.Logger.Printf("Warning: failed to ensure service account for user %s: %v (skipping S3 mounts)", userName, err)
		return nil
	}

	pod.Spec.ServiceAccountName = workspaceSAName(userName)
	return prefixes
}

// setupSharedWorkspaceVolumes creates the PV/PVC pair for each shared workspace
// prefix and attaches the resulting volumes to the pod. The pod's ServiceAccount
// must already be set by ensureWorkspaceIdentity.
func setupSharedWorkspaceVolumes(ctx context.Context, podClient corev1.CoreV1Interface, pod *k8sv1.Pod, userName string, prefixes []SharedWorkspacePrefix) {
	var successPrefixes []SharedWorkspacePrefix
	for _, prefix := range prefixes {
		Config.Logger.Printf("Creating PV/PVC")
		if err := createSharedWorkspacePVAndPVC(ctx, podClient, userName, Config.Config.UserNamespace, prefix); err != nil {
			Config.Logger.Printf("Warning: failed to create shared workspace for prefix %s, user %s: %v (skipping)", prefix.Name, userName, err)
			continue
		}
		successPrefixes = append(successPrefixes, prefix)
	}
	if len(successPrefixes) > 0 {
		addSharedWorkspaceVolumesToPod(pod, userName, successPrefixes, Config.Config.SharedWorkspace.MountBasePath)
	}
}

func applySquashFSMounter(ctx context.Context, podClient corev1.CoreV1Interface, namespace string, pod *k8sv1.Pod, opts SquashFSMountConfig) error {
	if !opts.Enabled {
		return nil
	}

	mounterImage := opts.MounterImage
	if mounterImage == "" {
		mounterImage = "quay.io/cdis/ecs-ws-sidecar:master"
	}
	sourceSqsh := opts.SourceSqsh
	if sourceSqsh == "" {
		sourceSqsh = "/image/apps-current.sqsh"
	}
	cacheSizeStr := opts.CacheSizeLimit
	if cacheSizeStr == "" {
		cacheSizeStr = "20Gi"
	}
	cacheSize, err := resource.ParseQuantity(cacheSizeStr)
	if err != nil {
		return fmt.Errorf("invalid squashfs cache size limit %q: %v", cacheSizeStr, err)
	}
	pvcName := opts.PVCClaimName
	if pvcName == "" {
		pvcName = "software-library-pvc"
	}

	// The pod would otherwise sit in Pending with a "persistentvolumeclaim not
	// found" event, so provision the claim before referencing it below.
	if err := ensureSoftwareLibraryPVAndPVC(ctx, podClient, namespace, pvcName, opts); err != nil {
		return fmt.Errorf("failed to ensure software library PVC %s: %w", pvcName, err)
	}

	extraVolumes := []k8sv1.Volume{
		{
			Name: "apps-mount",
			VolumeSource: k8sv1.VolumeSource{
				EmptyDir: &k8sv1.EmptyDirVolumeSource{
					Medium: k8sv1.StorageMediumMemory,
				},
			},
		},
		{
			Name: "sqsh-cache",
			VolumeSource: k8sv1.VolumeSource{
				EmptyDir: &k8sv1.EmptyDirVolumeSource{
					SizeLimit: &cacheSize,
				},
			},
		},
		{
			Name: "software-library",
			VolumeSource: k8sv1.VolumeSource{
				PersistentVolumeClaim: &k8sv1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
					ReadOnly:  true,
				},
			},
		},
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, extraVolumes...)

	propBidirectional := k8sv1.MountPropagationBidirectional
	propHostToContainer := k8sv1.MountPropagationHostToContainer

	// Construct the apps-mounter sidecar container
	privileged := true
	rootID := int64(0)

	sidecar := k8sv1.Container{
		Name:            "apps-mounter",
		Image:           mounterImage,
		ImagePullPolicy: k8sv1.PullIfNotPresent,
		SecurityContext: &k8sv1.SecurityContext{
			Privileged: &privileged,
			RunAsUser:  &rootID,
			RunAsGroup: &rootID,
		},
		Env: []k8sv1.EnvVar{
			{Name: "SOURCE_SQSH", Value: sourceSqsh},
			{Name: "EXPECTED_SHA256", Value: opts.ExpectedSha256},
		},
		Command: []string{"/bin/sh", "-ceu"},
		Args:    []string{squashFSSidecarScript}, // Used embedded variable
		VolumeMounts: []k8sv1.VolumeMount{
			{Name: "software-library", MountPath: "/image", ReadOnly: true},
			{Name: "sqsh-cache", MountPath: "/sqsh-cache"},
			{Name: "apps-mount", MountPath: "/apps", MountPropagation: &propBidirectional},
		},
		// Kubelet waits for preStop before sending SIGTERM, so this unmounts while
		// the container is still healthy rather than racing its own signal handler.
		// The mount propagates to the host, and kubelet cannot reclaim the emptyDir
		// underneath it while a filesystem is still mounted, which leaves the pod
		// stuck in Terminating.
		//
		// As a native sidecar this only runs once the workspace container has
		// exited, so the plain umount normally succeeds. Without native sidecars
		// Kubernetes does not order termination across containers and the
		// workspace may still hold /apps, hence the lazy fallback. A failing
		// preStop hook kills the container, so this must not report an error when
		// there is simply nothing mounted.
		Lifecycle: &k8sv1.Lifecycle{
			PreStop: &k8sv1.LifecycleHandler{
				Exec: &k8sv1.ExecAction{
					Command: []string{"/bin/sh", "-c", "umount /apps 2>/dev/null || umount -l /apps 2>/dev/null || true"},
				},
			},
		},
	}
	native := !Config.Config.DisableNativeSidecars
	if native {
		// Kubelet holds back the main containers until a native sidecar's startup
		// probe passes, so the workspace only starts once /apps is mounted.
		sidecar.StartupProbe = &k8sv1.Probe{
			ProbeHandler: k8sv1.ProbeHandler{
				Exec: &k8sv1.ExecAction{
					Command: []string{"/bin/sh", "-c", `awk '$5 == "/apps" && / - squashfs / { found = 1 } END { exit !found }' /proc/self/mountinfo`},
				},
			},
			PeriodSeconds:    squashFSStartupProbePeriodSeconds,
			FailureThreshold: squashFSStartupProbeFailureThreshold,
		}
	}
	addSidecar(pod, sidecar, native)

	// The countdown starts before preStop runs, so the unmount, the hook on the
	// workspace container and the container stops all have to fit inside it. The
	// 30s default is tight enough that a slow unmount can be SIGKILLed part way,
	// which is exactly how the mount leaks.
	if pod.Spec.TerminationGracePeriodSeconds == nil || *pod.Spec.TerminationGracePeriodSeconds < squashFSTerminationGracePeriod {
		grace := int64(squashFSTerminationGracePeriod)
		pod.Spec.TerminationGracePeriodSeconds = &grace
	}

	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "hatchery-container" {

			container := &pod.Spec.Containers[i]

			container.VolumeMounts = append(container.VolumeMounts,
				k8sv1.VolumeMount{Name: "apps-mount", MountPath: "/apps", MountPropagation: &propHostToContainer},
			)

			// A native sidecar already starts before this container and stops after
			// it, so neither the wait-for-mount wrapper nor the drain is needed.
			if native {
				break
			}

			origCommand := container.Command
			origArgs := container.Args

			if len(origCommand) == 0 {
				origCommand = []string{"/bin/sh", "-c"}
			}

			container.Command = []string{"/bin/sh", "-ceu"}

			// Pass "hatchery-wrapper" as a dummy argument.
			// This becomes $0 inside the shell script, ensuring that following command (/jupyterlab-start.sh) becomes $1 and is included in "$@".
			newArgs := []string{squashFSWrapperScript, "hatchery-wrapper"} // Used embedded variable
			newArgs = append(newArgs, origCommand...)
			newArgs = append(newArgs, origArgs...)
			container.Args = newArgs

			// Hold this container open briefly so the mounter's own preStop can
			// unmount /apps before this one exits. Without the delay both are
			// signalled at once and the unmount hits EBUSY on a mount this
			// container is still holding.
			//
			// Only added when the container has no preStop of its own, since an
			// existing one is likely doing something more important (unmounting
			// FUSE, flushing state) and a container has just one preStop.
			if container.Lifecycle == nil {
				container.Lifecycle = &k8sv1.Lifecycle{}
			}
			if container.Lifecycle.PreStop == nil {
				container.Lifecycle.PreStop = &k8sv1.LifecycleHandler{
					Exec: &k8sv1.ExecAction{
						Command: []string{"/bin/sh", "-c", fmt.Sprintf("sleep %d", squashFSUnmountDrainSeconds)},
					},
				}
			}
			break
		}
	}

	return nil
}

var createLocalK8sPod = func(ctx context.Context, hash string, userName string, accessToken string, envVars []k8sv1.EnvVar, payModelId ...string) error {
	// Set default if not provided
	payModelIdValue := ""
	if len(payModelId) > 0 && payModelId[0] != "" {
		payModelIdValue = payModelId[0]
	}

	hatchApp := Config.ContainersMap[hash]
	Config.Logger.Printf("Creating a Local K8s Pod")

	apiKey, err := getAPIKeyWithContext(ctx, accessToken)
	if err != nil {
		Config.Logger.Printf("Failed to get API key for user '%v', Error: %v", userName, err)
		return err
	}
	Config.Logger.Printf("Created API key for user %v, key ID: %v", userName, apiKey.KeyID)

	var extraVars []k8sv1.EnvVar
	extraVars = append(extraVars, envVars...)

	extraVars = append(extraVars, k8sv1.EnvVar{
		Name:  "API_KEY",
		Value: apiKey.APIKey,
	})
	extraVars = append(extraVars, k8sv1.EnvVar{
		Name:  "API_KEY_ID",
		Value: apiKey.KeyID,
	})

	pod, err := buildPod(Config, &hatchApp, userName, extraVars, payModelIdValue)
	if err != nil {
		Config.Logger.Printf("Failed to configure pod for launch for user %v, Error: %v", userName, err)
		return err
	}
	podName := userToResourceName(userName, "pod")
	podClient, _, err := getPodClient(ctx, userName, nil)
	if err != nil {
		Config.Logger.Panicf("Error in createLocalK8sPod: %v", err)
		return err
	}

	// Resolve the IRSA role and service account before either feature wires up its
	// volumes: both mount with authenticationSource=pod and share one service
	// account, and the role's policy has to cover both at once.
	sharedPrefixes := ensureWorkspaceIdentity(ctx, podClient, pod, userName, accessToken, hatchApp.SquashFSMount)

	if hatchApp.SquashFSMount.Enabled {
		Config.Logger.Printf("Applying SquashFS mounter setup for container: %s", hatchApp.Name)

		err := applySquashFSMounter(ctx, podClient, Config.Config.UserNamespace, pod, hatchApp.SquashFSMount)
		if err != nil {
			Config.Logger.Printf("failed to apply squashfs sidecar for container %s: %v", hatchApp.Name, err)
			return err
		}
	}
	// else {
	// 	// ensure S3 PV/PVC (dynamic per user) and wire into pod
	// 	if Config.Config.S3Config.BucketName != "" && Config.Config.S3Config.Region != "" {
	// 		Config.Logger.Print("Mounting S3 bucket as well..")
	// 		s3PVCName, err := ensureS3PVandPVC(
	// 			ctx,
	// 			podClient,
	// 			Config.Config.UserNamespace,
	// 			userName,
	// 			Config.Config.S3Config.BucketName,
	// 			Config.Config.S3Config.Region,
	// 		)
	// 		if err != nil {
	// 			Config.Logger.Printf("Failed ensuring S3 PV/PVC for user %s: %v", userName, err)
	// 			return err
	// 		}
	// 		addS3VolumeToPod(pod, s3PVCName)
	// 	}
	// }

	// a null image indicates a dockstore app - always mount user volume
	mountUserVolume := hatchApp.UserVolumeLocation != ""
	if mountUserVolume {
		claimName := userToResourceName(userName, "claim")

		_, err := podClient.PersistentVolumeClaims(Config.Config.UserNamespace).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			Config.Logger.Printf("Creating PersistentVolumeClaim %s.\n", claimName)
			pvc := &k8sv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:        claimName,
					Annotations: pod.Annotations,
					Labels:      pod.Labels,
				},
				Spec: k8sv1.PersistentVolumeClaimSpec{
					AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce},
					Resources: k8sv1.VolumeResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceStorage: resource.MustParse(Config.Config.UserVolumeSize),
						},
					},
				},
			}
			_, err := podClient.PersistentVolumeClaims(Config.Config.UserNamespace).Create(ctx, pvc, metav1.CreateOptions{})
			if err != nil {
				Config.Logger.Printf("Failed to create PVC %s. Error: %s\n", claimName, err)
				return err
			}
		}
	}

	setupSharedWorkspaceVolumes(ctx, podClient, pod, userName, sharedPrefixes)

	if err := removeFinishedPod(ctx, podClient, podName, userName, accessToken); err != nil {
		Config.Logger.Printf("Failed to launch pod %s for user %s: %v", hatchApp.Name, userName, err)
		return err
	}

	_, err = podClient.Pods(Config.Config.UserNamespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		Config.Logger.Printf("Failed to launch pod %s for user %s. Image: %s, CPU %s, Memory %s. Error: %s\n", hatchApp.Name, userName, hatchApp.Image, hatchApp.CPULimit, hatchApp.MemoryLimit, err)
		return err
	}

	Config.Logger.Printf("Launched pod %s for user %s. Image: %s, CPU %s, Memory %s\n", hatchApp.Name, userName, hatchApp.Image, hatchApp.CPULimit, hatchApp.MemoryLimit)

	serviceName := userToResourceName(userName, "service")
	labelsService := make(map[string]string)
	labelsService["app"] = podName
	annotationsService := make(map[string]string)
	annotationsService["getambassador.io/config"] = fmt.Sprintf(ambassadorYaml, userToResourceName(userName, "mapping"), userName, serviceName, Config.Config.UserNamespace, hatchApp.PathRewrite, hatchApp.UseTLS)

	_, err = podClient.Services(Config.Config.UserNamespace).Get(ctx, serviceName, metav1.GetOptions{})
	if err == nil {
		policy := metav1.DeletePropagationBackground
		deleteOptions := metav1.DeleteOptions{
			PropagationPolicy: &policy,
		}
		err = podClient.Services(Config.Config.UserNamespace).Delete(ctx, serviceName, deleteOptions)
		if err != nil {
			fmt.Printf("Error occurred when deleting service: %s", err)
		}
	}

	service := &k8sv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        serviceName,
			Namespace:   Config.Config.UserNamespace,
			Labels:      labelsService,
			Annotations: annotationsService,
		},
		Spec: k8sv1.ServiceSpec{
			Type:     k8sv1.ServiceTypeClusterIP,
			Selector: map[string]string{"app": podName},
			Ports: []k8sv1.ServicePort{
				{
					Name:     podName,
					Protocol: k8sv1.ProtocolTCP,
					Port:     80,
					TargetPort: intstr.IntOrString{
						Type:   intstr.Int,
						IntVal: hatchApp.TargetPort,
					},
				},
			},
		},
	}

	_, err = podClient.Services(Config.Config.UserNamespace).Create(ctx, service, metav1.CreateOptions{})
	if err != nil {
		fmt.Printf("Failed to launch service %s for user %s forwarding port %d. Error: %s\n", serviceName, userName, hatchApp.TargetPort, err)
		return err
	}

	fmt.Printf("Launched service %s for user %s forwarding port %d\n", serviceName, userName, hatchApp.TargetPort)

	return nil
}

var createExternalK8sPod = func(ctx context.Context, hash string, userName string, accessToken string, payModel PayModel, envVars []k8sv1.EnvVar, payModelId ...string) error {
	payModelIdValue := uuid.New().String()
	if len(payModelId) > 0 && payModelId[0] != "" {
		payModelIdValue = payModelId[0]
	}
	hatchApp := Config.ContainersMap[hash]
	Config.Logger.Printf("Creating a External K8s Pod")
	podClient, err := NewEKSClientset(ctx, userName, payModel)
	if err != nil {
		Config.Logger.Printf("Failed to create pod client for user %v, Error: %v", userName, err)
		return err
	}

	apiKey, err := getAPIKeyWithContext(ctx, accessToken)
	if err != nil {
		Config.Logger.Printf("Failed to get API key for user '%v', Error: %v", userName, err)
		return err
	}
	Config.Logger.Printf("Created API key for user %v, key ID: %v", userName, apiKey.KeyID)

	// Check if NS exists in external cluster, if not create it.
	ns, err := podClient.Namespaces().Get(ctx, Config.Config.UserNamespace, metav1.GetOptions{})
	if err != nil {
		nsName := &k8sv1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: Config.Config.UserNamespace,
			},
		}
		_, err = podClient.Namespaces().Create(ctx, nsName, metav1.CreateOptions{})
		if err != nil {
			Config.Logger.Printf("Error occurred when creating namespace: %s", err)
		} else {
			Config.Logger.Printf("Namespace created: %v", ns)
		}
	}

	var extraVars []k8sv1.EnvVar
	extraVars = append(extraVars, envVars...)

	extraVars = append(extraVars, k8sv1.EnvVar{
		Name:  "WTS_OVERRIDE_URL",
		Value: "https://" + os.Getenv("GEN3_ENDPOINT") + "/wts",
	})
	extraVars = append(extraVars, k8sv1.EnvVar{
		Name:  "API_KEY",
		Value: apiKey.APIKey,
	})
	extraVars = append(extraVars, k8sv1.EnvVar{
		Name:  "API_KEY_ID",
		Value: apiKey.KeyID,
	})
	// TODO: still mounting access token for now, remove this when fully switched to use API key
	extraVars = append(extraVars, k8sv1.EnvVar{
		Name:  "ACCESS_TOKEN",
		Value: accessToken,
	})

	pod, err := buildPod(Config, &hatchApp, userName, extraVars, payModelIdValue)
	if err != nil {
		Config.Logger.Printf("Failed to configure pod for launch for user %v, Error: %v", userName, err)
		return err
	}
	podName := userToResourceName(userName, "pod")
	// a null image indicates a dockstore app - always mount user volume
	mountUserVolume := hatchApp.UserVolumeLocation != ""
	if mountUserVolume {
		claimName := userToResourceName(userName, "claim")

		_, err := podClient.PersistentVolumeClaims(Config.Config.UserNamespace).Get(ctx, claimName, metav1.GetOptions{})
		if err != nil {
			Config.Logger.Printf("Creating PersistentVolumeClaim %s.\n", claimName)
			pvc := &k8sv1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:        claimName,
					Annotations: pod.Annotations,
					Labels:      pod.Labels,
				},
				Spec: k8sv1.PersistentVolumeClaimSpec{
					AccessModes: []k8sv1.PersistentVolumeAccessMode{k8sv1.ReadWriteOnce},
					Resources: k8sv1.VolumeResourceRequirements{
						Requests: k8sv1.ResourceList{
							k8sv1.ResourceStorage: resource.MustParse(Config.Config.UserVolumeSize),
						},
					},
				},
			}

			_, err := podClient.PersistentVolumeClaims(Config.Config.UserNamespace).Create(ctx, pvc, metav1.CreateOptions{})
			if err != nil {
				Config.Logger.Printf("Failed to create PVC %s. Error: %s\n", claimName, err)
				return err
			}
		}
	}

	if err := removeFinishedPod(ctx, podClient, podName, userName, accessToken); err != nil {
		Config.Logger.Printf("Failed to launch pod %s for user %s: %v", hatchApp.Name, userName, err)
		return err
	}

	_, err = podClient.Pods(Config.Config.UserNamespace).Create(ctx, pod, metav1.CreateOptions{})
	if err != nil {
		Config.Logger.Printf("Failed to launch pod %s for user %s. Image: %s, CPU %s, Memory %s. Error: %s\n", hatchApp.Name, userName, hatchApp.Image, hatchApp.CPULimit, hatchApp.MemoryLimit, err)
		return err
	}

	Config.Logger.Printf("Launched pod %s for user %s. Image: %s, CPU %s, Memory %s\n", hatchApp.Name, userName, hatchApp.Image, hatchApp.CPULimit, hatchApp.MemoryLimit)

	serviceName := userToResourceName(userName, "service")
	labelsService := make(map[string]string)
	labelsService["app"] = podName
	annotationsService := make(map[string]string)
	annotationsService["getambassador.io/config"] = fmt.Sprintf(ambassadorYaml, userToResourceName(userName, "mapping"), userName, serviceName, Config.Config.UserNamespace, hatchApp.PathRewrite, hatchApp.UseTLS)
	annotationsService["service.beta.kubernetes.io/aws-load-balancer-internal"] = "true"
	_, err = podClient.Services(Config.Config.UserNamespace).Get(ctx, serviceName, metav1.GetOptions{})
	if err == nil {
		// This probably happened as the result of some error... there was no pod but was a service
		// Lets just clean it up and proceed
		policy := metav1.DeletePropagationBackground
		deleteOptions := metav1.DeleteOptions{
			PropagationPolicy: &policy,
		}
		err = podClient.Services(Config.Config.UserNamespace).Delete(ctx, serviceName, deleteOptions)
		if err != nil {
			fmt.Printf("Error occurred when deleting service: %s", err)
		}
	}

	service := &k8sv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        serviceName,
			Namespace:   Config.Config.UserNamespace,
			Labels:      labelsService,
			Annotations: annotationsService,
		},
		Spec: k8sv1.ServiceSpec{
			Type:     k8sv1.ServiceTypeNodePort,
			Selector: map[string]string{"app": podName},
			Ports: []k8sv1.ServicePort{
				{
					Name:     podName,
					Protocol: k8sv1.ProtocolTCP,
					Port:     80,
					TargetPort: intstr.IntOrString{
						Type:   intstr.Int,
						IntVal: hatchApp.TargetPort,
					},
				},
			},
		},
	}

	_, err = podClient.Services(Config.Config.UserNamespace).Create(ctx, service, metav1.CreateOptions{})
	if err != nil {
		fmt.Printf("Failed to launch service %s for user %s forwarding port %d. Error: %s\n", serviceName, userName, hatchApp.TargetPort, err)
		return err
	}

	Config.Logger.Printf("Launched service %s for user %s forwarding port %d\n", serviceName, userName, hatchApp.TargetPort)

	nodes, _ := podClient.Nodes().List(context.TODO(), metav1.ListOptions{
		LabelSelector: "role=jupyter",
	})
	NodeIP := nodes.Items[0].Status.Addresses[0].Address

	err = createLocalService(ctx, userName, hash, NodeIP, payModel)
	if err != nil {
		fmt.Println(err.Error())
		return err
	}

	return nil
}

// Creates a local service that portal can reach
// and route traffic to pod in external cluster.
func createLocalService(ctx context.Context, userName string, hash string, serviceURL string, payModel PayModel) error {
	const localAmbassadorYaml = `---
apiVersion: ambassador/v1
kind:  Mapping
name:  %s
prefix: /
headers:
  remote_user: %s
service: %s:%d
bypass_auth: true
timeout_ms: 300000
use_websocket: true
rewrite: %s
tls: %s
`
	hatchApp := Config.ContainersMap[hash]

	serviceName := userToResourceName(userName, "service")
	NodePort := int32(80)
	if !payModel.Ecs {
		externalPodClient, err := NewEKSClientset(ctx, userName, payModel)
		if err != nil {
			return err
		}
		service, err := externalPodClient.Services(Config.Config.UserNamespace).Get(ctx, serviceName, metav1.GetOptions{})
		NodePort = service.Spec.Ports[0].NodePort
		if err != nil {
			return err
		}
	}
	podName := userToResourceName(userName, "pod")

	labelsService := make(map[string]string)
	labelsService["app"] = podName
	annotationsService := make(map[string]string)
	annotationsService["getambassador.io/config"] = fmt.Sprintf(localAmbassadorYaml, userToResourceName(userName, "mapping"), userName, serviceURL, NodePort, hatchApp.PathRewrite, hatchApp.UseTLS)

	localPodClient, err := getLocalPodClient()
	if err == nil {
		Config.Logger.Printf("Error fetching local kubeconfig: %v", err)
	}
	_, err = localPodClient.Services(Config.Config.UserNamespace).Get(ctx, serviceName, metav1.GetOptions{})
	if err == nil {
		// This probably happened as the result of some error... there was no pod but was a service
		// Lets just clean it up and proceed
		policy := metav1.DeletePropagationBackground
		deleteOptions := metav1.DeleteOptions{
			PropagationPolicy: &policy,
		}
		err = localPodClient.Services(Config.Config.UserNamespace).Delete(ctx, serviceName, deleteOptions)
		if err != nil {
			fmt.Printf("Error occurred when deleting service: %s", err)
		}
	}

	localService := &k8sv1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        serviceName,
			Namespace:   Config.Config.UserNamespace,
			Labels:      labelsService,
			Annotations: annotationsService,
		},
		Spec: k8sv1.ServiceSpec{
			Type:     k8sv1.ServiceTypeClusterIP,
			Selector: map[string]string{"app": podName},
			Ports: []k8sv1.ServicePort{
				{
					Name:     podName,
					Protocol: k8sv1.ProtocolTCP,
					Port:     80,
					TargetPort: intstr.IntOrString{
						Type:   intstr.Int,
						IntVal: hatchApp.TargetPort,
					},
				},
			},
		},
	}

	_, err = localPodClient.Services(Config.Config.UserNamespace).Create(ctx, localService, metav1.CreateOptions{})
	if err != nil {
		fmt.Printf("Failed to launch local service %s for user %s forwarding port %d. Error: %s\n", serviceName, userName, hatchApp.TargetPort, err)
		return err
	}

	Config.Logger.Printf("Launched local service %s for user %s forwarding port %d\n", serviceName, userName, hatchApp.TargetPort)
	return nil
}
