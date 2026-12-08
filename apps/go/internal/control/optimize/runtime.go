// Package optimize is the origin side of Image Optimization and resolver
// resolution: the routes the Edge calls on a cache miss, which authorize the
// source and delegate the transform to imgproxy.
package optimize

import (
	"context"

	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/imgproxy"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

// Fetch sends one signed request to imgproxy.
type Fetch func(ctx context.Context, request imgproxy.Request) (*imgproxy.Response, error)

// Runtime is what the optimize and resolve routes run against. A nil field is
// a feature the deployment does not configure.
type Runtime struct {
	Logger telemetry.Logger
	Now    clock.Clock
	// OriginAuthToken returns the token the Edge authenticates with, "" when unset.
	OriginAuthToken func() string
	// Imgproxy is the imgproxy configuration decoded at boot; nil when unset.
	Imgproxy *imgproxy.Endpoint
	// ImgproxyFetch is the imgproxy transport.
	ImgproxyFetch Fetch
	MasterStore   resolvers.MasterStore
	Registry      registry.Registry
	Resolvers     resolvers.Service
}

// Register adds the optimize and resolve routes to the router.
func Register(router *control.Router, runtime Runtime) {
	register(router, runtime)
}
