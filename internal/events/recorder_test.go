package events

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const testNS = "operator-ns"

func TestNamespaceFromEnv(t *testing.T) {
	t.Setenv("POD_NAMESPACE", testNS)
	if got := NamespaceFromEnv(); got != testNS {
		t.Fatalf("NamespaceFromEnv() = %q, want %q", got, testNS)
	}

	t.Setenv("POD_NAMESPACE", "")
	if got := NamespaceFromEnv(); got != "default" {
		t.Fatalf("NamespaceFromEnv() = %q, want %q", got, "default")
	}
}

func TestNewRecorderStoresEventsInOperatorNamespace(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
	recorder := NewRecorder(c, scheme.Scheme, "test-controller", testNS)

	// The involved object lives in another namespace; the event—and its
	// involvedObject reference—must still be stored in the operator
	// namespace (the API server requires both to agree).
	involved := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Namespace: "other-ns"}}
	recorder.Eventf(involved, corev1.EventTypeWarning, "ResourceIgnored", "ignored %s", "widget")

	var stored *corev1.Event
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) && stored == nil {
		list := &corev1.EventList{}
		if err := c.List(context.Background(), list, client.InNamespace(testNS)); err != nil {
			t.Fatalf("could not list events: %v", err)
		}
		for i := range list.Items {
			if list.Items[i].Reason == "ResourceIgnored" {
				stored = &list.Items[i]
				break
			}
		}
		if stored == nil {
			time.Sleep(100 * time.Millisecond)
		}
	}
	if stored == nil {
		t.Fatal("no ResourceIgnored event stored in the operator namespace")
	}
	if stored.Namespace != testNS {
		t.Fatalf("event namespace = %q, want %q", stored.Namespace, testNS)
	}
	if stored.Type != corev1.EventTypeWarning {
		t.Fatalf("event type = %q, want %q", stored.Type, corev1.EventTypeWarning)
	}
	if stored.InvolvedObject.Name != "cm" || stored.InvolvedObject.Namespace != testNS {
		t.Fatalf("involvedObject = %+v, want the cm object pinned to the operator namespace", stored.InvolvedObject)
	}
}
