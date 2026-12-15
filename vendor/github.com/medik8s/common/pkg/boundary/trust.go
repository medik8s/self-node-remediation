package boundary

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	utilvalidation "k8s.io/apimachinery/pkg/util/validation"
)

const (
	// DefaultOperatorNamespaceEnv is the conventional environment variable
	// operators inject via "fieldRef: metadata.namespace" to identify their
	// own namespace. It is a naming convention only: ResolveOperatorNamespace
	// never reads it implicitly - callers pass their env-var names explicitly
	// (see the package documentation for why).
	DefaultOperatorNamespaceEnv = "DEPLOYMENT_NAMESPACE"

	// EventReasonUntrustedNamespace is the event reason emitted by a Gate for
	// an ignored object. The same reason is used by every operator so that
	// operators see one consistent signal family-wide.
	EventReasonUntrustedNamespace = "IgnoredUntrustedNamespace"
)

// DefaultTrustedPrefixes lists the namespace prefixes trusted in addition to
// the operator's own namespace when no other prefixes are configured. These
// are platform namespaces that only cluster administrators can create; on
// OpenShift regular users cannot create namespaces matching them even with
// self-provisioning enabled.
var DefaultTrustedPrefixes = []string{"openshift-workload-availability"}

// Trust decides whether a namespace is inside the trusted boundary.
//
// A Trust is immutable after construction and safe for concurrent use.
type Trust struct {
	operatorNamespace string
	prefixes          []string
	names             map[string]struct{}
}

// TrustOption customizes a Trust.
type TrustOption func(*trustConfig)

type trustConfig struct {
	prefixes   []string
	namespaces []string
}

// WithTrustedPrefixes replaces the default trusted prefixes with the given
// ones. A prefix P trusts the namespace P itself and every namespace of the
// form "P-*" (the dash prevents accidental overlaps such as "P-evil" vs
// "Pevil").
func WithTrustedPrefixes(prefixes ...string) TrustOption {
	return func(c *trustConfig) {
		c.prefixes = append([]string(nil), prefixes...)
	}
}

// WithTrustedNamespaces adds exact namespaces to the trusted set, in addition
// to the operator namespace and prefixes. Use it sparingly, e.g. for
// platform namespaces that do not share a prefix.
func WithTrustedNamespaces(namespaces ...string) TrustOption {
	return func(c *trustConfig) {
		c.namespaces = append(c.namespaces, namespaces...)
	}
}

// NewTrust builds a Trust rooted at the given operator namespace.
//
// It fails closed: an empty, blank, or invalid namespace is an error. The
// trusted set starts as the operator namespace plus DefaultTrustedPrefixes,
// unless WithTrustedPrefixes overrides the prefixes.
func NewTrust(operatorNamespace string, options ...TrustOption) (*Trust, error) {
	operatorNamespace = strings.TrimSpace(operatorNamespace)
	if operatorNamespace == "" {
		return nil, fmt.Errorf("boundary: operator namespace must not be empty: refusing to enforce an undeterminable trust boundary (fail closed)")
	}
	// Namespace names are RFC 1123 labels (no dots, max 63 chars) - the
	// API server enforces exactly this grammar - so anything else can
	// never be a real namespace and is rejected here instead of silently
	// anchoring the trust boundary at a name no object can ever have.
	if errs := utilvalidation.IsDNS1123Label(operatorNamespace); len(errs) > 0 {
		return nil, fmt.Errorf("boundary: invalid operator namespace %q: %s", operatorNamespace, strings.Join(errs, ", "))
	}

	cfg := trustConfig{
		prefixes: append([]string(nil), DefaultTrustedPrefixes...),
	}
	for _, opt := range options {
		opt(&cfg)
	}

	t := &Trust{
		operatorNamespace: operatorNamespace,
		names: map[string]struct{}{
			operatorNamespace: {},
		},
	}
	for _, ns := range cfg.namespaces {
		ns = strings.TrimSpace(ns)
		if ns == "" {
			return nil, fmt.Errorf("boundary: trusted namespace must not be empty (fail closed)")
		}
		// Namespace names are RFC 1123 labels (see above): a dotted or
		// over-long "namespace" can never exist in a cluster.
		if errs := utilvalidation.IsDNS1123Label(ns); len(errs) > 0 {
			return nil, fmt.Errorf("boundary: invalid trusted namespace %q: %s", ns, strings.Join(errs, ", "))
		}
		t.names[ns] = struct{}{}
	}
	for _, prefix := range cfg.prefixes {
		prefix = strings.TrimSpace(prefix)
		if prefix == "" {
			return nil, fmt.Errorf("boundary: trusted prefix must not be empty (fail closed)")
		}
		// Prefixes can only ever match namespaces, which are RFC 1123
		// labels (no dots): a dotted or over-long prefix would silently
		// trust nothing, so it is rejected as configuration error here.
		if errs := utilvalidation.IsDNS1123Label(prefix); len(errs) > 0 {
			return nil, fmt.Errorf("boundary: invalid trusted prefix %q: %s", prefix, strings.Join(errs, ", "))
		}
		t.prefixes = append(t.prefixes, prefix)
	}
	sort.Strings(t.prefixes)

	return t, nil
}

// IsTrusted reports whether objects in the given namespace must be honored.
//
// An empty namespace means the object is cluster-scoped; such objects are
// trusted because creating them already requires cluster-level permissions.
func (t *Trust) IsTrusted(namespace string) bool {
	if namespace == "" {
		return true
	}
	if _, ok := t.names[namespace]; ok {
		return true
	}
	for _, prefix := range t.prefixes {
		if namespace == prefix || strings.HasPrefix(namespace, prefix+"-") {
			return true
		}
	}
	return false
}

// OperatorNamespace returns the operator's own namespace.
func (t *Trust) OperatorNamespace() string {
	return t.operatorNamespace
}

// TrustedPrefixes returns a copy of the trusted namespace prefixes.
func (t *Trust) TrustedPrefixes() []string {
	return append([]string(nil), t.prefixes...)
}

// TrustedNamespaces returns a sorted copy of the exact trusted namespaces,
// including the operator namespace.
func (t *Trust) TrustedNamespaces() []string {
	out := make([]string, 0, len(t.names))
	for ns := range t.names {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out
}

// Describe returns a human-readable summary of the trusted set for use in
// events, log messages, and admission denials.
func (t *Trust) Describe() string {
	parts := []string{t.operatorNamespace}
	for _, ns := range t.TrustedNamespaces() {
		if ns != t.operatorNamespace {
			parts = append(parts, ns)
		}
	}
	for _, prefix := range t.prefixes {
		// A prefix P trusts the namespace P itself and every P-*; render
		// both forms. A bare "P*" glob would wrongly suggest that
		// Pevil (no dash) matches too - only the dash-delimited form
		// does (see IsTrusted).
		parts = append(parts, prefix, prefix+"-*")
	}
	return strings.Join(parts, ", ")
}

// ResolveOperatorNamespace determines the operator's own namespace from the
// given environment variables, failing closed when none yields a value.
//
// There are deliberately no implicit defaults - not POD_NAMESPACE, not the
// service-account namespace file - because the correct source depends on the
// operator's deployment layout: SBR agents, for example, run in the config
// CR's namespace, so pod-identity fallbacks would anchor the trust boundary
// at the wrong (possibly tenant) namespace. Callers pass their env-var names
// explicitly, e.g.:
//
//	ns, err := boundary.ResolveOperatorNamespace(boundary.DefaultOperatorNamespaceEnv)
func ResolveOperatorNamespace(envNames ...string) (string, error) {
	if len(envNames) == 0 {
		return "", errors.New("boundary: ResolveOperatorNamespace requires at least one environment variable name (fail closed)")
	}
	for _, name := range envNames {
		if value := strings.TrimSpace(os.Getenv(name)); value != "" {
			return value, nil
		}
	}
	return "", fmt.Errorf("boundary: could not determine the operator namespace from env %v: refusing to enforce an undeterminable trust boundary (fail closed)", envNames)
}
