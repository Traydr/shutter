package optimize

import (
	"context"
	"errors"
	"io"
	"net/http"

	"shutter/internal/clock"
	"shutter/internal/control"
	"shutter/internal/imgproxy"
	"shutter/internal/protocol"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

const (
	codeRequestInvalid     = "request_invalid"
	codeServiceUnavailable = "service_unavailable"
	codeNotFound           = "not_found"
	codeLocatorNotAllowed  = "locator_not_allowed"
	codeConfigurationError = "configuration_error"
	codeOptimizationFailed = "optimization_failed"

	defaultContentType = "image/webp"
)

// routes holds the runtime the two handlers share, with its defaults filled in.
type routes struct {
	runtime Runtime
	now     clock.Clock
	fetch   Fetch
}

func register(router *control.Router, runtime Runtime) {
	served := &routes{runtime: runtime, now: runtime.Now, fetch: runtime.ImgproxyFetch}
	if served.now == nil {
		served.now = clock.System
	}
	if served.fetch == nil && runtime.Imgproxy != nil {
		// The Node service fell back to its global fetch; a deployment that
		// configures imgproxy without a transport gets the keep-alive one.
		served.fetch = imgproxy.NewTransport(0).Fetch
	}

	// v2: one POST with a tagged input; the locator, when there is one, travels
	// in the body rather than the query string.
	router.Handle(http.MethodPost, protocol.RouteOptimize, served.optimize)
	// The Edge asks for a presigned locator on a cold Source Delivery miss of an
	// s3 reference. Templates are answered too, so one wire serves any kind.
	router.Handle(http.MethodPost, protocol.RouteResolve, served.resolve)
}

func (served *routes) authorizedOrigin(request *control.Request) bool {
	if served.runtime.OriginAuthToken == nil {
		return false
	}

	return request.BearerMatches(served.runtime.OriginAuthToken())
}

// resolutionFailure is the HTTP answer for every resolution that did not
// produce a locator.
func resolutionFailure(outcome resolvers.Outcome) control.Response {
	switch outcome {
	case resolvers.NotAllowed:
		return control.Failure(http.StatusForbidden, codeLocatorNotAllowed)
	case resolvers.ConfigurationError:
		return control.Failure(http.StatusServiceUnavailable, codeConfigurationError)
	default:
		return control.Failure(http.StatusNotFound, codeNotFound)
	}
}

// readActiveSpace is the one registry read an optimization costs: the active
// policy, with the named resolver's credential in the same statement when
// there is one. It returns nil when no active Space has the identifier.
func (served *routes) readActiveSpace(ctx context.Context, optimization protocol.OptimizeRequest) (*registry.ResolverRead, error) {
	if optimization.Input.Type == protocol.OptimizeResolved {
		return served.runtime.Registry.ActiveResolverRead(ctx, optimization.SpaceID, optimization.Input.ResolverID)
	}

	policy, err := served.runtime.Registry.ActiveSpacePolicy(ctx, optimization.SpaceID)
	if err != nil || policy == nil {
		return nil, err
	}

	return &registry.ResolverRead{
		Policy:     *policy,
		Credential: registry.CredentialRead{Outcome: registry.CredentialAbsent},
	}, nil
}

// sourceURL settles the imgproxy source once the active policy is known. A
// refusal ends the request with that response (a locator outside the allowlist,
// for example); an error is an optimization failure and answers 502.
func (served *routes) sourceURL(ctx context.Context, optimization protocol.OptimizeRequest, space *registry.ResolverRead) (sourceURL string, refusal *control.Response, err error) {
	refuse := func(response control.Response) (string, *control.Response, error) {
		return "", &response, nil
	}

	input := optimization.Input
	switch input.Type {
	case protocol.OptimizeLocated:
		// The Node service refused a locator that is too long with the code
		// its capability check uses, before it looked at the allowlist.
		if len(input.SourceURL) > protocol.SourceLocatorMaxBytes {
			return refuse(control.Failure(http.StatusForbidden, string(protocol.CodeClaimsInvalid)))
		}
		if _, err := protocol.ValidateSourceLocator(input.SourceURL, space.Policy.AllowedSourceOrigins); err != nil {
			return refuse(control.Failure(http.StatusForbidden, codeLocatorNotAllowed))
		}

		return input.SourceURL, nil, nil
	case protocol.OptimizeMaster:
		if served.runtime.MasterStore == nil {
			return refuse(control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable))
		}

		presigned, err := served.runtime.MasterStore.PresignGet(
			protocol.MasterPreviewKey(optimization.SpaceID, input.SourceID, input.Kind),
		)

		return presigned, nil, err
	case protocol.OptimizeResolved:
		if served.runtime.Resolvers == nil {
			return refuse(control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable))
		}

		resolution, err := served.runtime.Resolvers.Resolve(ctx, resolvers.Input{
			Policy:     space.Policy,
			Credential: space.Credential,
			ResolverID: input.ResolverID,
			Reference:  input.Reference,
			Lifetime:   resolvers.ResolveLifetime,
			Now:        served.now(),
		})
		if err != nil {
			return "", nil, err
		}
		if resolution.Outcome != resolvers.Resolved {
			return refuse(resolutionFailure(resolution.Outcome))
		}

		return resolution.Locator, nil, nil
	default:
		return "", nil, errors.New("optimize: an input of an unknown type passed the parser")
	}
}

// exchangeBody ends the imgproxy exchange's context when the body is closed,
// so the time limit covers the body and nothing outlives the caller.
type exchangeBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (body exchangeBody) Close() error {
	err := body.ReadCloser.Close()
	body.cancel()

	return err
}

// failed records the one event a failed optimization logs and answers 502. The
// event names the kind of a master input and nothing of the source.
func (served *routes) failed(optimization protocol.OptimizeRequest) control.Response {
	event := protocol.Event{
		Event:       "control.optimize.failed",
		Outcome:     "failed",
		FailureCode: codeServiceUnavailable,
	}
	if optimization.Input.Type == protocol.OptimizeMaster {
		event.Kind = string(optimization.Input.Kind)
	}
	if served.runtime.Logger != nil {
		served.runtime.Logger.Emit(telemetry.Error, event)
	}

	return control.Failure(http.StatusBadGateway, codeOptimizationFailed)
}

func decimal(value string) bool {
	if value == "" {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}

	return true
}

// imageHeaders are the only headers of imgproxy's answer that reach the Edge.
func imageHeaders(upstream http.Header) http.Header {
	header := http.Header{}
	header.Set("Cache-Control", "private, no-store")

	if types := upstream.Values("Content-Type"); len(types) > 0 {
		header.Set("Content-Type", types[0])
	} else {
		header.Set("Content-Type", defaultContentType)
	}

	// The length describes the bytes on the wire; an encoded body has no
	// length to forward, so it stays chunked.
	if length := upstream.Get("Content-Length"); decimal(length) && len(upstream.Values("Content-Encoding")) == 0 {
		header.Set("Content-Length", length)
	}

	return header
}

// delegate is the one imgproxy delegation: active policy or 404/503, build the
// signed imgproxy request, fetch without following redirects, then stream the
// bytes or answer 502 with a `control.optimize.failed` event. A success is
// recorded by the request's own `control.http.completed` event alone, so an
// optimization costs one log line. The imgproxy exchange ends when the caller
// disconnects or after imgproxy.RequestTimeout, so an abandoned render is not
// left running.
func (served *routes) delegate(request *control.Request, optimization protocol.OptimizeRequest) control.Response {
	if served.runtime.Imgproxy == nil || served.runtime.Registry == nil {
		return control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable)
	}

	space, err := served.readActiveSpace(request.Context(), optimization)
	if err != nil {
		return control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable)
	}
	if space == nil {
		return control.Failure(http.StatusNotFound, codeNotFound)
	}
	if optimization.Input.Type == protocol.OptimizeMaster {
		request.SetPreviewKind(optimization.Input.Kind)
	}

	sourceURL, refusal, err := served.sourceURL(request.Context(), optimization, space)
	if err != nil {
		return served.failed(optimization)
	}
	if refusal != nil {
		return *refusal
	}

	signed, err := imgproxy.BuildRequest(
		imgproxy.Optimization{SourceURL: sourceURL, Width: int(optimization.Width), Quality: int(optimization.Quality)},
		*served.runtime.Imgproxy,
	)
	if err != nil {
		// The parser already bounded the width and quality, so what was refused
		// is the source. A located source that passed the allowlist and still
		// cannot be signed is one the allowlist reads by trimming or
		// normalizing; it is refused as a locator rather than sent as written.
		if optimization.Input.Type == protocol.OptimizeLocated {
			return control.Failure(http.StatusForbidden, codeLocatorNotAllowed)
		}

		return served.failed(optimization)
	}

	exchange, cancel := context.WithTimeout(request.Context(), imgproxy.RequestTimeout)
	answer, err := served.fetch(exchange, signed)
	if err != nil || answer == nil {
		cancel()

		return served.failed(optimization)
	}
	if !answer.OK() || answer.Body == nil {
		if answer.Body != nil {
			_ = answer.Body.Close()
		}
		cancel()

		return served.failed(optimization)
	}

	return control.Stream(http.StatusOK, imageHeaders(answer.Header), exchangeBody{ReadCloser: answer.Body, cancel: cancel})
}

func (served *routes) optimize(request *control.Request) (control.Response, error) {
	if !served.authorizedOrigin(request) {
		return control.Unauthorized(), nil
	}

	body, err := request.JSON()
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}
	optimization, err := protocol.ParseOptimizeRequest(body)
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}

	return served.delegate(request, optimization), nil
}

func (served *routes) resolve(request *control.Request) (control.Response, error) {
	if !served.authorizedOrigin(request) {
		return control.Unauthorized(), nil
	}

	body, err := request.JSON()
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}
	wanted, err := protocol.ParseResolveRequest(body)
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}

	if served.runtime.Resolvers == nil || served.runtime.Registry == nil {
		return control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable), nil
	}

	space, err := served.runtime.Registry.ActiveResolverRead(request.Context(), wanted.SpaceID, wanted.ResolverID)
	if err != nil {
		return control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable), nil
	}
	if space == nil {
		return control.Failure(http.StatusNotFound, codeNotFound), nil
	}

	resolution, err := served.runtime.Resolvers.Resolve(request.Context(), resolvers.Input{
		Policy:     space.Policy,
		Credential: space.Credential,
		ResolverID: wanted.ResolverID,
		Reference:  wanted.Reference,
		Lifetime:   resolvers.ResolveLifetime,
		Now:        served.now(),
	})
	if err != nil {
		return control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable), nil
	}
	if resolution.Outcome != resolvers.Resolved {
		return resolutionFailure(resolution.Outcome), nil
	}

	answer, err := protocol.MarshalResolveResponse(resolution.Locator, resolution.ExpiresAt)
	if err != nil {
		return control.Response{}, err
	}

	return control.Response{
		Status: http.StatusOK,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   answer,
	}.NoStore(), nil
}
