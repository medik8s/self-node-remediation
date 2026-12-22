package boundary

import (
	"context"
	"errors"
	"fmt"

	"github.com/go-logr/logr"

	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// decoder decodes admission request payloads into typed objects.
//
// It mirrors controller-runtime's admission.Decoder (the same
// serializer.CodecFactory + runtime.DecodeInto calls) but is built directly
// on apimachinery because admission.NewDecoder changed its signature between
// controller-runtime versions (v0.14: (*Decoder, error); v0.15: *Decoder;
// newer: a value type) and this package must compile against all of them.
type decoder struct {
	codecs serializer.CodecFactory
}

func newDecoder(scheme *runtime.Scheme) *decoder {
	return &decoder{codecs: serializer.NewCodecFactory(scheme)}
}

func (d *decoder) decodeRaw(rawObj runtime.RawExtension, into runtime.Object) error {
	if len(rawObj.Raw) == 0 {
		return errors.New("there is no content to decode")
	}
	return runtime.DecodeInto(d.codecs.UniversalDeserializer(), rawObj.Raw, into)
}

// UntrustedNamespaceError is the admission denial for an object outside the
// trusted namespaces. Its message is user-facing: it is what a caller of
// kubectl sees when the create or update is rejected.
type UntrustedNamespaceError struct {
	// Kind is the object kind, e.g. "SelfNodeRemediation" (may be empty).
	Kind string
	// Name is the object name (may be empty during create).
	Name string
	// Namespace is the rejected namespace.
	Namespace string
	// Trusted describes the trusted set.
	Trusted string
}

func (e *UntrustedNamespaceError) Error() string {
	kind := e.Kind
	if kind == "" {
		kind = "object"
	}
	name := e.Name
	if name == "" {
		name = "<unknown>"
	}
	return fmt.Sprintf("%s %q is only allowed to be created in trusted namespaces: %s (got namespace %q)",
		kind, name, e.Trusted, e.Namespace)
}

// ValidateAdmission validates a CREATE or UPDATE request against the
// boundary. old must be the existing object for updates and nil for creates.
// It returns nil when the request is allowed.
//
// Terminating objects are exempt: updates to them are how finalizers are
// removed, and a terminating object can never be remediated, so the
// exemption adds no exposure.
func (t *Trust) ValidateAdmission(obj, old client.Object) error {
	if isNilObject(obj) {
		return errors.New("boundary: ValidateAdmission called with a nil object (fail closed)")
	}
	// A typed-nil old object is treated as absent (like nil, its documented
	// value for creates): the terminating-object exemption below only
	// applies to a real, present old object.
	if !isNilObject(old) && !old.GetDeletionTimestamp().IsZero() {
		return nil
	}
	if t.IsTrusted(obj.GetNamespace()) {
		return nil
	}
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	return &UntrustedNamespaceError{
		Kind:      kind,
		Name:      obj.GetName(),
		Namespace: obj.GetNamespace(),
		Trusted:   t.Describe(),
	}
}

// WebhookHandler adapts the boundary check to a controller-runtime admission
// webhook for one object type. It implements admission.Handler; wrap it in
// the adapter controller-runtime provides when registering it, since the
// webhook server takes an http.Handler:
//
//	handler, err := boundary.NewWebhookHandler(trust, scheme,
//		&v1alpha1.SelfNodeRemediation{}, "SelfNodeRemediation")
//	mgr.GetWebhookServer().Register("/validate-self-node-remediation",
//		&admission.Webhook{Handler: handler})
//
// It only ever denies: it never mutates the request. DELETE requests are
// always allowed (cleanup must keep working).
type WebhookHandler struct {
	trust   *Trust
	decoder *decoder
	object  client.Object
	kind    string
	logger  logr.Logger
}

// WebhookOption customizes a WebhookHandler.
type WebhookOption func(*WebhookHandler)

// WithWebhookLogger sets the logger used for denied requests. Defaults to a
// discarding logger.
func WithWebhookLogger(l logr.Logger) WebhookOption {
	return func(h *WebhookHandler) { h.logger = l }
}

// NewWebhookHandler builds a validating-webhook handler for the given object
// type. object must be a pointer to a (zero-valued) instance of the CRD
// type, e.g. &v1alpha1.SelfNodeRemediation{}. kind is used in denial
// messages. It fails closed on nil arguments.
func NewWebhookHandler(trust *Trust, scheme *runtime.Scheme, object client.Object, kind string, options ...WebhookOption) (*WebhookHandler, error) {
	if trust == nil {
		return nil, errors.New("boundary: NewWebhookHandler requires a non-nil Trust (fail closed)")
	}
	if isNilObject(object) {
		return nil, errors.New("boundary: NewWebhookHandler requires a non-nil object prototype (fail closed)")
	}
	if scheme == nil {
		return nil, errors.New("boundary: NewWebhookHandler requires a non-nil scheme (fail closed)")
	}
	h := &WebhookHandler{
		trust:   trust,
		decoder: newDecoder(scheme),
		object:  object,
		kind:    kind,
		logger:  logr.Discard(),
	}
	for _, opt := range options {
		opt(h)
	}
	return h, nil
}

// Handle implements admission.Handler. It fails closed: undecodable requests
// are denied.
func (h *WebhookHandler) Handle(ctx context.Context, req admission.Request) admission.Response {
	switch req.Operation {
	case admissionv1.Delete, admissionv1.Connect:
		return admission.Allowed("")
	}

	obj, ok := h.object.DeepCopyObject().(client.Object)
	if !ok {
		return admission.Denied(fmt.Sprintf("boundary: object prototype %T cannot be used for admission", h.object))
	}
	if err := h.decoder.decodeRaw(req.Object, obj); err != nil {
		return admission.Denied(fmt.Sprintf("boundary: failed to decode the request object: %v", err))
	}
	// Some API servers omit the namespace from the object body and carry it
	// on the request instead; never trust an empty namespace on a namespaced
	// kind.
	if obj.GetNamespace() == "" && req.Namespace != "" {
		obj = obj.DeepCopyObject().(client.Object)
		obj.SetNamespace(req.Namespace)
	}

	var old client.Object
	if req.Operation == admissionv1.Update && len(req.OldObject.Raw) > 0 {
		old, ok = h.object.DeepCopyObject().(client.Object)
		if !ok {
			return admission.Denied(fmt.Sprintf("boundary: object prototype %T cannot be used for admission", h.object))
		}
		if err := h.decoder.decodeRaw(req.OldObject, old); err != nil {
			return admission.Denied(fmt.Sprintf("boundary: failed to decode the old object: %v", err))
		}
	}

	if err := h.trust.ValidateAdmission(obj, old); err != nil {
		var untrusted *UntrustedNamespaceError
		if errors.As(err, &untrusted) && untrusted.Kind == "" {
			untrusted.Kind = h.kind
		}
		h.logger.Info("denied admission request outside the trusted namespaces",
			"kind", h.kind, "name", obj.GetName(), "namespace", obj.GetNamespace(), "reason", err.Error())
		return admission.Denied(err.Error())
	}
	return admission.Allowed("")
}
