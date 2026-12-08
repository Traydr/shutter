// Package adminapi is the `/v1/admin` JSON surface the admin application
// calls: Spaces, resolvers, API tokens, Capability Keys, and the deployment overview.
package adminapi

import (
	"shutter/internal/addressguard"
	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
)

// Runtime is what the admin routes run against. A function field returns ""
// (or nil) when the deployment does not configure the value.
type Runtime struct {
	// Token returns the ADMIN_API_TOKEN; every route answers 401 while it is unset or short.
	Token func() string
	// Registry is nil when the Space Registry is not configured.
	Registry               registry.Registry
	Now                    clock.Clock
	ImgproxyAllowedSources func() string
	// MediaStoreSource returns the Media Store prefix imgproxy reads Master Previews from.
	MediaStoreSource func() string
	// EdgeRefresh is nil when no Edge refresh is tracked.
	EdgeRefresh *control.EdgeRefreshTracker
	EdgeBaseURL func() string

	// Resolvers resolves references for the resolver test; nil when the registry is not configured.
	Resolvers resolvers.Service
	// ProbeLocation probes a resolved location; nil means a pinned HTTPS request.
	ProbeLocation addressguard.ProbeLocation
	// AddressLookup resolves a hostname for the private-address guard; nil means DNS.
	AddressLookup addressguard.Lookup
}

// Register adds the admin routes to the router.
func Register(router *control.Router, runtime Runtime) {
	register(router, runtime)
}
