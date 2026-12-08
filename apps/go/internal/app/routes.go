package app

import (
	"net/http"

	"shutter/internal/control"
	"shutter/internal/control/adminapi"
	"shutter/internal/control/jobapi"
	"shutter/internal/control/optimize"
	"shutter/internal/protocol"
	"shutter/internal/registry"
)

const serviceUnavailable = "service_unavailable"

func unavailable() control.Response {
	return control.Failure(http.StatusServiceUnavailable, serviceUnavailable)
}

// edgeSnapshot is the registry's snapshot in the form the protocol serializes.
func edgeSnapshot(snapshot *registry.EdgeSnapshot) protocol.EdgeConfigSnapshot {
	keys := make(map[string][]protocol.EdgeCapabilityKey, len(snapshot.CapabilityKeys))
	for spaceID, accepted := range snapshot.CapabilityKeys {
		converted := make([]protocol.EdgeCapabilityKey, len(accepted))
		for index, key := range accepted {
			converted[index] = protocol.EdgeCapabilityKey{KeyID: key.KeyID, Key: key.Key}
		}
		keys[spaceID] = converted
	}

	return protocol.EdgeConfigSnapshot{Generation: snapshot.Generation, Spaces: snapshot.Spaces, CapabilityKeys: keys}
}

// readEdgeConfig serves the Edge its configuration snapshot: every active
// Space's policy and accepted Capability Keys, at one registry generation.
func (runtime *Runtime) readEdgeConfig(request *control.Request) (control.Response, error) {
	if !request.BearerMatches(runtime.edgeConfigToken) {
		return control.Unauthorized(), nil
	}

	// An Edge isolate that already serves a snapshot names its generation on
	// the read, which is the refresh report: no separate request needed.
	if header, present := request.Header(protocol.EdgeServingGenerationHeader); present {
		if serving, wellFormed := protocol.ParseEdgeServingGeneration(header); wellFormed {
			runtime.EdgeRefresh.Report(serving)
		}
	}
	if runtime.Registry == nil {
		return unavailable(), nil
	}

	snapshot, err := runtime.Registry.LoadEdgeSnapshot(request.Context())
	if err != nil {
		return unavailable(), nil
	}
	body, err := protocol.SerializeEdgeConfigSnapshot(edgeSnapshot(snapshot), runtime.Now())
	if err != nil {
		return unavailable(), nil
	}

	response := control.Response{
		Status: http.StatusOK,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   body,
	}

	return response.NoStore().With(
		protocol.EdgeRefreshReportHeader, string(runtime.EdgeRefresh.DirectiveFor(snapshot.Generation)),
	), nil
}

// reportEdgeRefresh records the registry generation the Edge says it now serves.
func (runtime *Runtime) reportEdgeRefresh(request *control.Request) (control.Response, error) {
	if !request.BearerMatches(runtime.edgeConfigToken) {
		return control.Unauthorized(), nil
	}

	body, err := request.JSON()
	if err != nil {
		return control.Failure(http.StatusBadRequest, "request_invalid"), nil
	}
	generation, err := protocol.ParseEdgeConfigRefreshReport(body)
	if err != nil {
		return control.Failure(http.StatusBadRequest, "request_invalid"), nil
	}
	runtime.EdgeRefresh.Report(generation)

	return control.NoContent().NoStore(), nil
}

// The job routes, by error-body family. Without the Job API each still answers,
// with a retryable 503, so a caller can tell "not configured" from "no such route".
var (
	jobRoutes = []string{
		protocol.RouteSourcePurge,
		protocol.RoutePreviewJob,
		protocol.RouteExecutorClaim,
		protocol.RouteExecutorHeartbeat,
		protocol.RouteExecutorComplete,
		protocol.RouteExecutorFail,
	}
	jobRoutesV2 = []string{protocol.RouteSourcePurgeV2, protocol.RoutePreviewJobV2}
)

// Handler is Control's HTTP surface. Routes are registered in the order the
// Node service registered them, because the first registered route that
// matches a request serves it.
func (runtime *Runtime) Handler() http.Handler {
	router := control.NewRouter(runtime.Logger)

	control.RegisterStatic(router)
	router.Handle(http.MethodGet, protocol.RouteEdgeConfig, runtime.readEdgeConfig)
	router.Handle(http.MethodPost, protocol.RouteEdgeConfigRefresh, runtime.reportEdgeRefresh)

	adminapi.Register(router, runtime.Admin)

	if runtime.Jobs != nil {
		jobapi.Register(router, *runtime.Jobs)
	} else {
		for _, route := range jobRoutes {
			router.All(route, func(*control.Request) (control.Response, error) {
				return unavailable(), nil
			})
		}
		for _, route := range jobRoutesV2 {
			router.All(route, func(request *control.Request) (control.Response, error) {
				return request.Problem(control.ProblemServiceUnavailable), nil
			})
		}
	}

	optimize.Register(router, runtime.Optimize)

	return router
}
