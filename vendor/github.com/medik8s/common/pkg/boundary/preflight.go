package boundary

import (
	"context"
	"fmt"
	"reflect"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Lister is the subset of controller-runtime's client used by Preflight. A
// full client.Client satisfies it. Listing requires cluster-wide list
// permissions on the gated kinds (operators already watch them cluster-wide
// today).
type Lister interface {
	List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error
}

// IgnoredObject describes one existing object that the boundary is about to
// start ignoring.
type IgnoredObject struct {
	// Kind is derived from the Go type of the listed items, e.g.
	// "SelfNodeRemediation".
	Kind string
	// Name and Namespace identify the object.
	Name string
	// Namespace is the untrusted namespace the object lives in.
	Namespace string
	// Terminating is true when the object has a deletion timestamp.
	Terminating bool
	// Finalizers are the finalizers present on the object, so operators can
	// see which terminating CRs need attention.
	Finalizers []string
}

// PreflightResult summarizes the objects a startup scan found outside the
// trusted namespaces.
type PreflightResult struct {
	Ignored []IgnoredObject
}

// HasIgnored reports whether any object will be ignored.
func (r *PreflightResult) HasIgnored() bool {
	return len(r.Ignored) > 0
}

// String renders the result as one operator-friendly log line. It is empty
// when nothing is ignored.
func (r *PreflightResult) String() string {
	if !r.HasIgnored() {
		return ""
	}
	parts := make([]string, 0, len(r.Ignored))
	for _, o := range r.Ignored {
		parts = append(parts, fmt.Sprintf("%s %s/%s", o.Kind, o.Namespace, o.Name))
	}
	return fmt.Sprintf("%d object(s) outside the trusted namespaces will be ignored: %s",
		len(parts), strings.Join(parts, ", "))
}

// Preflight lists the given object kinds across all namespaces and reports
// the ones outside the trusted namespaces. Run it once at startup, before
// (or right after) the controllers start, and log the result loudly.
// Pass the API reader (mgr.GetAPIReader()), not a cache-backed client: at
// that point the manager's cache is not started yet, so a cache-backed list
// would fail with ErrCacheNotStarted.
//
//	result, err := boundary.Preflight(ctx, mgr.GetAPIReader(), trust,
//		&v1alpha1.SelfNodeRemediationList{})
//	if err != nil {
//		return err
//	}
//	if result.HasIgnored() {
//		setupLog.Info(result.String())
//	}
//
// Each argument must be a pointer to a fresh, empty list object (e.g.
// &v1alpha1.SelfNodeRemediationList{}). The lists are deep-copied before
// use, so passing package-level prototypes is safe.
//
// The purpose is upgrade visibility: without it, CRs that were honored
// before the boundary existed simply stop working, and the only symptom is
// remediation timing out. With it, the operator says so on day one.
func Preflight(ctx context.Context, lister Lister, trust *Trust, lists ...client.ObjectList) (PreflightResult, error) {
	result := PreflightResult{}
	if lister == nil {
		return result, fmt.Errorf("boundary: Preflight requires a non-nil Lister (fail closed)")
	}
	if trust == nil {
		return result, fmt.Errorf("boundary: Preflight requires a non-nil Trust (fail closed)")
	}

	for _, prototype := range lists {
		if prototype == nil {
			return result, fmt.Errorf("boundary: Preflight requires non-nil list prototypes (fail closed)")
		}
		list, ok := prototype.DeepCopyObject().(client.ObjectList)
		if !ok {
			return result, fmt.Errorf("boundary: Preflight list prototype %T does not implement client.ObjectList", prototype)
		}
		if err := lister.List(ctx, list); err != nil {
			return result, fmt.Errorf("boundary: preflight failed to list %T: %w", prototype, err)
		}
		if err := meta.EachListItem(list, func(item runtime.Object) error {
			obj, ok := item.(client.Object)
			if !ok {
				return fmt.Errorf("list item %T is not a client.Object", item)
			}
			if trust.IsTrusted(obj.GetNamespace()) {
				return nil
			}
			result.Ignored = append(result.Ignored, IgnoredObject{
				Kind:        kindOf(item),
				Name:        obj.GetName(),
				Namespace:   obj.GetNamespace(),
				Terminating: !obj.GetDeletionTimestamp().IsZero(),
				Finalizers:  append([]string(nil), obj.GetFinalizers()...),
			})
			return nil
		}); err != nil {
			return result, fmt.Errorf("boundary: preflight failed to inspect %T: %w", prototype, err)
		}
	}
	return result, nil
}

// kindOf derives a human-readable kind from an item's Go type.
func kindOf(item runtime.Object) string {
	t := reflect.TypeOf(item)
	if t == nil {
		return "object"
	}
	if t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	if name := t.Name(); name != "" {
		return name
	}
	return t.String()
}
