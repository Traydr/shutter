package protocol

// The route templates Control serves. They are the only route names an
// operational event may carry: a raw path never reaches a log.
const (
	RouteHealthz                   = "/healthz"
	RouteEdgeConfig                = "/internal/v1/edge/config"
	RouteEdgeConfigRefresh         = "/internal/v1/edge/config/refresh"
	RouteOptimize                  = "/internal/v2/optimize"
	RouteResolve                   = "/internal/v2/resolve"
	RouteSourcePurge               = "/v1/spaces/:spaceId/sources/:sourceId/purge"
	RoutePreviewJob                = "/v1/spaces/:spaceId/sources/:sourceId/previews/:kind"
	RouteSourcePurgeV2             = "/v2/spaces/:spaceId/sources/:sourceId/purge"
	RoutePreviewJobV2              = "/v2/spaces/:spaceId/sources/:sourceId/previews/:kind"
	RouteExecutorClaim             = "/internal/v1/executors/:kind/claim"
	RouteExecutorHeartbeat         = "/internal/v1/executors/:kind/jobs/:spaceId/:sourceId/heartbeat"
	RouteExecutorComplete          = "/internal/v1/executors/:kind/jobs/:spaceId/:sourceId/complete"
	RouteExecutorFail              = "/internal/v1/executors/:kind/jobs/:spaceId/:sourceId/fail"
	RouteAdminOverview             = "/v1/admin/overview"
	RouteAdminSpaces               = "/v1/admin/spaces"
	RouteAdminSpace                = "/v1/admin/spaces/:spaceId"
	RouteAdminSpacePolicy          = "/v1/admin/spaces/:spaceId/policy"
	RouteAdminSpaceDecommission    = "/v1/admin/spaces/:spaceId/decommission"
	RouteAdminResolvers            = "/v1/admin/spaces/:spaceId/resolvers"
	RouteAdminResolver             = "/v1/admin/spaces/:spaceId/resolvers/:resolverId"
	RouteAdminResolverTest         = "/v1/admin/spaces/:spaceId/resolvers/:resolverId/test"
	RouteAdminAPITokens            = "/v1/admin/spaces/:spaceId/api-tokens"
	RouteAdminAPITokenRevoke       = "/v1/admin/spaces/:spaceId/api-tokens/:tokenId/revoke"
	RouteAdminCapabilityKeys       = "/v1/admin/spaces/:spaceId/capability-keys"
	RouteAdminCapabilityKeyDisable = "/v1/admin/spaces/:spaceId/capability-keys/:keyId/disable"
)

// ControlRoutes lists every route template Control serves.
var ControlRoutes = []string{
	RouteHealthz,
	RouteEdgeConfig,
	RouteEdgeConfigRefresh,
	RouteOptimize,
	RouteResolve,
	RouteSourcePurge,
	RoutePreviewJob,
	RouteSourcePurgeV2,
	RoutePreviewJobV2,
	RouteExecutorClaim,
	RouteExecutorHeartbeat,
	RouteExecutorComplete,
	RouteExecutorFail,
	RouteAdminOverview,
	RouteAdminSpaces,
	RouteAdminSpace,
	RouteAdminSpacePolicy,
	RouteAdminSpaceDecommission,
	RouteAdminResolvers,
	RouteAdminResolver,
	RouteAdminResolverTest,
	RouteAdminAPITokens,
	RouteAdminAPITokenRevoke,
	RouteAdminCapabilityKeys,
	RouteAdminCapabilityKeyDisable,
}

// IsControlRoute reports whether value is one of Control's route templates.
func IsControlRoute(value string) bool {
	for _, route := range ControlRoutes {
		if route == value {
			return true
		}
	}

	return false
}
