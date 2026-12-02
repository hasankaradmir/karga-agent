package release

import (
	"slices"

	"github.com/hasankaradmir/karga-sdk/resource"
)

// RepairNeed is a resource applied but gone from the runtime. Recreate: the plan recreates it.
// LostVolume: a volume gone with its files, whose repair waits for the user.
type RepairNeed struct {
	Key                  RepairKey
	Kind                 resource.Kind
	Name                 string
	Recreate, LostVolume bool
}

// MissingRepairs are the repairs of what release name has applied but present lacks: the plan
// recreates each, except a lost volume, whose workloads (gone with it: Docker keeps a volume in use)
// wait for the user unless emptyVolumes; then only the lost volumes are returned. Each backs off on
// its own.
func MissingRepairs(name string, applied, present []AppliedResource, emptyVolumes bool) []RepairNeed {
	var create, lost []RepairNeed
	for _, a := range applied {
		if slices.ContainsFunc(present, func(p AppliedResource) bool { return p.Kind == a.Kind && p.Name == a.Name }) {
			continue
		}
		key := RepairKey{Release: name, What: string(a.Kind) + "/" + a.Name}
		if a.Kind == resource.KindVolume && !emptyVolumes {
			lost = append(lost, RepairNeed{Key: key, Kind: a.Kind, Name: a.Name, LostVolume: true})
		}
		create = append(create, RepairNeed{Key: key, Kind: a.Kind, Name: a.Name, Recreate: true})
	}
	if len(lost) > 0 {
		return lost
	}
	return create
}

// Exposes reports whether a Service of present exposes something on the gateway.
func Exposes(present []AppliedResource) bool {
	for _, a := range present {
		if a.Kind != resource.KindService {
			continue
		}
		if r, err := resource.DecodeStored(a.Spec); err == nil && len(r.Spec.(*resource.ServiceSpec).Expose) > 0 {
			return true
		}
	}
	return false
}
