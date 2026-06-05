package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"os/user"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

var multiAttachRe = regexp.MustCompile(`Multi-Attach error for volume "([^"]+)"`)

type stats struct {
	mu         sync.Mutex
	total      int
	podCounts  map[string]int
}

func (s *stats) record(podKey string) (newTotal int, podCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total++
	s.podCounts[podKey]++
	return s.total, s.podCounts[podKey]
}

func main() {
	kubeconfig := flag.String("kubeconfig", "", "path to kubeconfig file (defaults to in-cluster config)")
	kubeContext := flag.String("context", "", "kubeconfig context to use")
	namespace := flag.String("namespace", "", "namespace to watch (empty = all namespaces)")
	flag.Parse()

	cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		&clientcmd.ClientConfigLoadingRules{ExplicitPath: expandHome(*kubeconfig)},
		&clientcmd.ConfigOverrides{CurrentContext: *kubeContext},
	).ClientConfig()
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to load kubeconfig: %v\n", err)
		os.Exit(1)
	}

	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create kubernetes client: %v\n", err)
		os.Exit(1)
	}

	s := &stats{podCounts: make(map[string]int)}
	ctx, cancel := context.WithCancel(context.Background())

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigs
		fmt.Println("\nshutting down...")
		cancel()
	}()

	ns := *namespace
	if ns == "" {
		ns = "all namespaces"
	}
	fmt.Printf("scw-volume-detacher started — watching %s\n", ns)

	run(ctx, client, *namespace, s)

	s.mu.Lock()
	defer s.mu.Unlock()
	fmt.Printf("\n=== shutdown summary ===\n")
	fmt.Printf("total volumes detached: %d\n", s.total)
	if len(s.podCounts) > 0 {
		fmt.Println("per-pod error counts:")
		for pod, count := range s.podCounts {
			flag := ""
			if count > 1 {
				flag = "  [REPEATED]"
			}
			fmt.Printf("  %s: %d%s\n", pod, count, flag)
		}
	}
}

// run watches for FailedAttachVolume events and reconnects on channel close.
func run(ctx context.Context, client kubernetes.Interface, namespace string, s *stats) {
	for ctx.Err() == nil {
		watcher, err := client.CoreV1().Events(namespace).Watch(ctx, metav1.ListOptions{
			FieldSelector: "reason=FailedAttachVolume",
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			fmt.Printf("watch error: %v — retrying in 5s\n", err)
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
				return
			}
			continue
		}

		drain(ctx, client, watcher.ResultChan(), s)
		watcher.Stop()

		if ctx.Err() == nil {
			fmt.Println("watch channel closed — reconnecting in 5s")
			select {
			case <-time.After(5 * time.Second):
			case <-ctx.Done():
			}
		}
	}
}

// drain processes events from the watch channel until it closes or context is done.
func drain(ctx context.Context, client kubernetes.Interface, ch <-chan watch.Event, s *stats) {
	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.Type == watch.Error {
				fmt.Printf("received watch error event\n")
				return
			}
			if ev.Type != watch.Added && ev.Type != watch.Modified {
				continue
			}
			e, ok := ev.Object.(*corev1.Event)
			if !ok {
				continue
			}
			handleEvent(ctx, client, e, s)
		}
	}
}

func handleEvent(ctx context.Context, client kubernetes.Interface, e *corev1.Event, s *stats) {
	m := multiAttachRe.FindStringSubmatch(e.Message)
	if m == nil {
		return
	}
	pvName := m[1]
	podKey := fmt.Sprintf("%s/%s", e.InvolvedObject.Namespace, e.InvolvedObject.Name)
	ts := time.Now().Format(time.RFC3339)

	fmt.Printf("[%s] Multi-Attach error on pod %s for volume %q\n", ts, podKey, pvName)

	pending, err := isPodPendingWithCurrentError(ctx, client, e.InvolvedObject.Namespace, e.InvolvedObject.Name, e.LastTimestamp)
	if err != nil {
		fmt.Printf("  error checking pod %s status: %v — skipping\n", podKey, err)
		return
	}
	if !pending {
		fmt.Printf("  pod %s is not Pending or error predates pod — skipping\n", podKey)
		return
	}

	va, err := findVolumeAttachment(ctx, client, pvName)
	if err != nil {
		fmt.Printf("  error finding VolumeAttachment for %q: %v\n", pvName, err)
		return
	}
	if va == nil {
		fmt.Printf("  no VolumeAttachment found for %q — skipping\n", pvName)
		return
	}

	fmt.Printf("  deleting VolumeAttachment %q\n", va.Name)
	if err := client.StorageV1().VolumeAttachments().Delete(ctx, va.Name, metav1.DeleteOptions{}); err != nil {
		fmt.Printf("  failed to delete VolumeAttachment %q: %v\n", va.Name, err)
		return
	}

	total, count := s.record(podKey)
	fmt.Printf("  detached successfully (total detached: %d)\n", total)
	if count > 1 {
		fmt.Printf("  WARNING: pod %s has triggered %d Multi-Attach errors — check for recurring issues\n", podKey, count)
	}
}

func expandHome(path string) string {
	if !strings.HasPrefix(path, "~/") {
		return path
	}
	u, err := user.Current()
	if err != nil {
		return path
	}
	return u.HomeDir + path[1:]
}

// isPodPendingWithCurrentError returns true only if the pod is Pending AND the
// event's LastTimestamp is after the pod's creation time, meaning the Multi-Attach
// error is actually linked to this pod's current scheduling attempt and not a
// leftover event from a previous lifecycle.
func isPodPendingWithCurrentError(ctx context.Context, client kubernetes.Interface, namespace, name string, eventTime metav1.Time) (bool, error) {
	pod, err := client.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, err
	}
	if pod.Status.Phase != corev1.PodPending {
		return false, nil
	}
	if eventTime.IsZero() {
		return false, nil
	}
	return eventTime.After(pod.CreationTimestamp.Time), nil
}

func findVolumeAttachment(ctx context.Context, client kubernetes.Interface, pvName string) (*storagev1.VolumeAttachment, error) {
	list, err := client.StorageV1().VolumeAttachments().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	for i := range list.Items {
		va := &list.Items[i]
		if va.Spec.Source.PersistentVolumeName != nil && *va.Spec.Source.PersistentVolumeName == pvName {
			return va, nil
		}
	}
	return nil, nil
}
