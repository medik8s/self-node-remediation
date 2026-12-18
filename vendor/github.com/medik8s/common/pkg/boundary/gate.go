package boundary

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// isNilObject reports whether obj is nil or a typed-nil pointer: a non-nil
// client.Object interface wrapping a nil pointer. Accessing metadata on the
// latter panics (the apimachinery accessors dereference their receiver), so
// callers must treat such arguments exactly like nil.
func isNilObject(obj client.Object) bool {
	if obj == nil {
		return true
	}
	v := reflect.ValueOf(obj)
	return v.Kind() == reflect.Ptr && v.IsNil()
}

// ErrUntrustedNamespace is returned by Gate.Check for objects outside the
// trusted namespaces. Controllers should treat it as terminal for the
// current reconcile: log nothing (the Gate already emitted an event), do not
// requeue, and perform no action on the object.
var ErrUntrustedNamespace = errors.New("boundary: object is in an untrusted namespace")

// EventRecorder is the subset of client-go's event recorder used by a Gate.
// record.EventRecorder and manager.GetEventRecorderFor(...) satisfy it.
type EventRecorder interface {
	Eventf(object runtime.Object, eventtype, reason, message string, args ...interface{})
}

// Client is the subset of controller-runtime's client used by a Gate to
// clean up terminating objects. A full client.Client satisfies it.
type Client interface {
	Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error
}

// Gate is the controller-side enforcement of the trusted-namespace boundary.
//
// Call Check at the top of the reconcile, before any side effect. A Gate is
// immutable after construction and safe for concurrent use.
type Gate struct {
	trust           *Trust
	client          Client
	recorder        EventRecorder
	logger          logr.Logger
	kind            string
	ownedFinalizers []string
}

// GateOption customizes a Gate.
type GateOption func(*Gate)

// WithClient enables cleanup of terminating foreign objects: the Gate
// removes the finalizers listed in WithOwnedFinalizers so leftover CRs from
// before the fix do not stay stuck in Terminating forever. Without a client
// the Gate still ignores foreign objects; it just cannot clean them up.
func WithClient(c Client) GateOption {
	return func(g *Gate) { g.client = c }
}

// WithRecorder enables warning events on ignored objects.
func WithRecorder(r EventRecorder) GateOption {
	return func(g *Gate) { g.recorder = r }
}

// WithLogger sets the logger used for ignore messages. Defaults to a
// discarding logger.
func WithLogger(l logr.Logger) GateOption {
	return func(g *Gate) { g.logger = l }
}

// WithKind sets the object kind used in events and log messages, e.g.
// "SelfNodeRemediation". Kind names make events actionable; without one the
// messages fall back to "object".
func WithKind(kind string) GateOption {
	return func(g *Gate) { g.kind = kind }
}

// WithOwnedFinalizers lists the finalizers this operator adds to its CRs.
// The Gate removes exactly these (and no others) from terminating foreign
// objects; for all other objects it never mutates anything.
func WithOwnedFinalizers(finalizers ...string) GateOption {
	return func(g *Gate) { g.ownedFinalizers = append([]string(nil), finalizers...) }
}

// NewGate builds a Gate. It fails closed on a nil Trust.
func NewGate(trust *Trust, options ...GateOption) (*Gate, error) {
	if trust == nil {
		return nil, errors.New("boundary: NewGate requires a non-nil Trust (fail closed)")
	}
	g := &Gate{
		trust:  trust,
		logger: logr.Discard(),
	}
	for _, opt := range options {
		opt(g)
	}
	return g, nil
}

// Trust returns the Gate's trust configuration.
func (g *Gate) Trust() *Trust {
	return g.trust
}

// Check enforces the boundary for one object.
//
// It returns nil when the object is trusted. For objects in untrusted
// namespaces it emits a warning event, removes owned finalizers from a
// terminating object (so pre-existing CRs can finish deleting), and returns
// an error wrapping ErrUntrustedNamespace. If that finalizer cleanup fails,
// the underlying error is returned instead so the reconcile requeues and
// retries the cleanup.
//
// Check never mutates the referenced node/machine or anything else in the
// cluster; its only write is the finalizer removal described above.
func (g *Gate) Check(ctx context.Context, obj client.Object) error {
	if isNilObject(obj) {
		return errors.New("boundary: Gate.Check called with a nil object (fail closed)")
	}
	namespace := obj.GetNamespace()
	if g.trust.IsTrusted(namespace) {
		return nil
	}

	kind, name := g.describe(obj)
	message := fmt.Sprintf("Ignoring %s %s in namespace %q: only trusted namespaces are allowed (%s)",
		kind, name, namespace, g.trust.Describe())

	if g.recorder != nil {
		g.recorder.Eventf(obj, corev1.EventTypeWarning, EventReasonUntrustedNamespace, "%s", message)
	}
	g.logger.Info(message, "namespace", namespace, "name", obj.GetName())

	if !obj.GetDeletionTimestamp().IsZero() && len(g.ownedFinalizers) > 0 && g.client != nil {
		if err := g.removeOwnedFinalizers(ctx, obj); err != nil {
			return fmt.Errorf("boundary: failed to clean up terminating object in untrusted namespace %q: %w", namespace, err)
		}
	}

	return fmt.Errorf("%w: %s %s/%s", ErrUntrustedNamespace, kind, namespace, name)
}

// removeOwnedFinalizers strips the operator's own finalizers from a
// terminating object and persists the change with an optimistic-lock merge
// patch: the snapshot's resourceVersion travels with the patch, so a stale
// write (the object changed or was deleted and recreated between the read
// and the patch) conflicts instead of silently modifying the new object.
// Check propagates the conflict so the next reconcile rereads and retries.
func (g *Gate) removeOwnedFinalizers(ctx context.Context, obj client.Object) error {
	current := obj.GetFinalizers()
	owned := make(map[string]struct{}, len(g.ownedFinalizers))
	for _, f := range g.ownedFinalizers {
		owned[f] = struct{}{}
	}
	remaining := make([]string, 0, len(current))
	removed := false
	for _, f := range current {
		if _, ok := owned[f]; ok {
			removed = true
			continue
		}
		remaining = append(remaining, f)
	}
	if !removed {
		return nil
	}

	base, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return fmt.Errorf("deep copy of %T is not a client.Object", obj)
	}
	obj.SetFinalizers(remaining)
	return g.client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// describe returns the kind and "namespace/name" of an object for messages.
func (g *Gate) describe(obj client.Object) (kind, name string) {
	kind = g.kind
	if kind == "" {
		if gvk := obj.GetObjectKind().GroupVersionKind(); gvk.Kind != "" {
			kind = gvk.Kind
		} else {
			kind = "object"
		}
	}
	name = obj.GetName()
	if name == "" {
		name = "<unknown>"
	}
	return kind, name
}
