package ports

import (
	"maps"
	"strconv"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// Labels karga puts on every runtime object. ListManaged selects on LabelManaged and LabelRelease.
const (
	LabelManaged   = "io.karga.managed"
	LabelRelease   = "io.karga.release"
	LabelKind      = "io.karga.kind"
	LabelName      = "io.karga.name"
	LabelRevision  = "io.karga.revision"
	LabelRetention = "io.karga.retention"
	// LabelDigest on a workload container is the digest of the spec it was created from, so a
	// container changed outside karga is told apart.
	LabelDigest = "io.karga.digest"
	// LabelComponent on what belongs to no release (the gateway, the edge network) says which part of
	// karga it is.
	LabelComponent = "io.karga.component"
	// LabelHome is the KARGA_HOME of the karga-agent that created an object (SI-04): another
	// karga-agent on the same Docker does not take its objects for its own.
	LabelHome = "io.karga.home"
)

// WithHome returns labels with LabelHome set to home, for an object karga creates: a copy, when
// home is set and labels are karga's (LabelManaged) without one.
func WithHome(home string, labels map[string]string) map[string]string {
	if _, ok := labels[LabelHome]; home == "" || ok || labels[LabelManaged] != "true" {
		return labels
	}
	out := maps.Clone(labels)
	out[LabelHome] = home
	return out
}

// OfHome reports whether an object with labels belongs to the karga-agent of home: it has no
// LabelHome (created before the label, Docker cannot add one later), or home's. With home unset,
// every object does.
func OfHome(home string, labels map[string]string) bool {
	h := labels[LabelHome]
	return home == "" || h == "" || h == home
}

// ManagedLabels are the labels karga puts on what it creates for a resource of a release's revision.
func ManagedLabels(releaseName string, revision int, kind resource.Kind, name string) map[string]string {
	return map[string]string{
		LabelManaged:  "true",
		LabelRelease:  releaseName,
		LabelKind:     string(kind),
		LabelName:     name,
		LabelRevision: strconv.Itoa(revision),
	}
}
