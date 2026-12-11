// Package events provides an event recorder that stores every event emitted
// by the operator in the operator's own namespace.
//
// By default, Kubernetes records events about cluster-scoped objects
// (ManagedNamespace, ManagedNamespaceConfiguration) in the "default"
// namespace: client-go derives the namespace of an event from the namespace
// of the involved object and falls back to "default" when it is empty.
// The recorder returned by NewRecorder forces every event into a fixed
// namespace instead: the operator's, which the manifests expose to the
// manager through the POD_NAMESPACE environment variable (downward API).
package events

import (
	"context"
	"os"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// NamespaceFromEnv returns the operator namespace: the POD_NAMESPACE
// environment variable, or the "default" namespace when it is unset (e.g.
// when the manager runs locally via make run).
func NamespaceFromEnv() string {
	if ns := os.Getenv("POD_NAMESPACE"); ns != "" {
		return ns
	}
	return metav1.NamespaceDefault
}

// namespaceSink stores every event in a fixed namespace, whatever the
// namespace of the object the event is about.
type namespaceSink struct {
	client    client.Client
	namespace string
}

var _ record.EventSink = (*namespaceSink)(nil)

// force pins the event and its involvedObject reference to the operator
// namespace: the API server rejects an event whose involvedObject.namespace
// does not match the namespace of the event itself, so both must agree.
func (s *namespaceSink) force(event *corev1.Event) {
	event.Namespace = s.namespace
	event.InvolvedObject.Namespace = s.namespace
}

func (s *namespaceSink) Create(event *corev1.Event) (*corev1.Event, error) {
	s.force(event)
	return event, s.client.Create(context.Background(), event)
}

func (s *namespaceSink) Update(event *corev1.Event) (*corev1.Event, error) {
	s.force(event)
	return event, s.client.Update(context.Background(), event)
}

func (s *namespaceSink) Patch(oldEvent *corev1.Event, data []byte) (*corev1.Event, error) {
	s.force(oldEvent)
	return oldEvent, s.client.Patch(context.Background(), oldEvent, client.RawPatch(types.StrategicMergePatchType, data))
}

// NewRecorder returns an event recorder that stores every event it emits in
// the given namespace. Unlike the recorder provided by the manager, the
// namespace of the involved object does not drive where the event is stored:
// events about cluster-scoped objects would otherwise be recorded in the
// "default" namespace.
func NewRecorder(c client.Client, scheme *runtime.Scheme, component, namespace string) record.EventRecorder {
	broadcaster := record.NewBroadcaster()
	broadcaster.StartRecordingToSink(&namespaceSink{client: c, namespace: namespace})
	return broadcaster.NewRecorder(scheme, corev1.EventSource{Component: component})
}
