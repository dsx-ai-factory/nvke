// SPDX-License-Identifier: Apache-2.0

package v1

import "github.com/dsx-ai-factory/nvke/management-engine/pkg/projection"

// CatalogView projects the class using source-field opt-ins.
func (in ControlPlaneClass) CatalogView() (CatalogEntry[CatalogControlPlaneClassSpec], error) {
	return projection.JSON[CatalogEntry[CatalogControlPlaneClassSpec]](in)
}

// CatalogVisible reports list discoverability. Control-plane classes have no hidden state, so every class is listed.
func (in ControlPlaneClass) CatalogVisible() bool { return true }
