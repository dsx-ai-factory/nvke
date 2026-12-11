// SPDX-License-Identifier: Apache-2.0

// Package publicapi hosts the tenant and operator APIs and selects their resources.
// Generated registrations bind public types to datastore resources.
// Tenant and Operator choose which registrations each server mounts.
package publicapi

import (
	v1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

// tenantSurface and operatorSurface name the two public APIs.
const (
	tenantSurface   = "tenant"
	operatorSurface = "operator"
)

// Surface is one public API and the resource registrations it exposes.
type Surface struct {
	Name          string
	Registrations []resource.Registration
}

// Tenant exposes workload cluster operations and read-only catalog choices.
func Tenant() Surface {
	return Surface{
		Name: tenantSurface,
		Registrations: []resource.Registration{
			NVKECluster(resource.AllOps()...),
			resource.NewReadRegistration[v1.ControlPlaneClass](
				"/v1/control-plane-classes", "ControlPlaneClass", resource.ResourceInfo{
					GVK: v1.SchemeGroupVersion.WithKind("ControlPlaneClass"), Resource: "controlplaneclasses",
					Scope: resource.ClusterScoped, Verbs: resource.ReadOps(),
				}),
			resource.NewDependentReadRegistration[v1.ClusterReleaseChannel](
				"/v1/cluster-release-channels", "ClusterReleaseChannel", resource.ResourceInfo{
					GVK: v1.SchemeGroupVersion.WithKind("ClusterReleaseChannel"), Resource: "clusterreleasechannels",
					Scope: resource.ClusterScoped, Verbs: resource.ReadOps(),
				}, prepareCatalogDependencies("ClusterRelease", "clusterreleases", (*v1.ClusterRelease).GetName)),
			resource.NewDependentReadRegistration[v1.NodeProfile]("/v1/node-profiles", "NodeProfile", resource.ResourceInfo{
				GVK: v1.SchemeGroupVersion.WithKind("NodeProfile"), Resource: "nodeprofiles",
				Scope: resource.ClusterScoped, Verbs: resource.ReadOps(),
			}, prepareCatalogDependencies("MachineImage", "machineimages", (*v1.MachineImage).GetName),
				"spec.profile", "spec.tag"),
		},
	}
}

// Operator exposes create, get, list, update, and delete operations for images, releases, channels, and classes.
func Operator() Surface {
	return Surface{
		Name: operatorSurface,
		Registrations: []resource.Registration{
			ClusterRelease(resource.AllOps()...),
			MachineImage(resource.AllOps()...),
			ControlPlaneClass(resource.AllOps()...),
			ClusterReleaseChannel(resource.AllOps()...),
			NodeProfile(resource.AllOps()...),
		},
	}
}
