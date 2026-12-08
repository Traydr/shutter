package jobapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"shutter/internal/control"
	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/purge"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/schema"
	"shutter/internal/telemetry"
)

// The codes the job routes answer with in the internal and v1 error body.
const (
	codeUnauthorized       = "unauthorized"
	codeNotFound           = "not_found"
	codeRequestInvalid     = "request_invalid"
	codeServiceUnavailable = "service_unavailable"
	codeStaleAttempt       = "stale_attempt"
)

// errorTypeSyntax is the error type logged for a body that is not JSON, the
// name the Node service logs for the same request.
const errorTypeSyntax = "SyntaxError"

// previewKind reads the `:kind` path parameter.
func previewKind(value string) (protocol.PreviewKind, bool) {
	switch protocol.PreviewKind(value) {
	case protocol.KindVideo:
		return protocol.KindVideo, true
	case protocol.KindPDF:
		return protocol.KindPDF, true
	default:
		return "", false
	}
}

// identityFromRoute reads the job a route names. It reports false for a kind
// Shutter does not have.
func identityFromRoute(request *control.Request) (jobs.Identity, bool) {
	kind, known := previewKind(request.Param("kind"))
	if !known {
		return jobs.Identity{}, false
	}

	return jobs.Identity{SpaceID: request.Param("spaceId"), SourceID: request.Param("sourceId"), Kind: kind}, true
}

// refusal builds a route family's error response for a problem code: the
// internal and v1 body, or a v2 problem document.
type refusal func(code control.ProblemCode) control.Response

func v1Failure(code control.ProblemCode) control.Response {
	return control.Failure(code.Status(), string(code))
}

func spaceRequest(request *control.Request, spaceID string) registry.SpaceRequest {
	token, present := request.BearerToken()

	return registry.SpaceRequest{SpaceID: spaceID, Token: token, HasToken: present}
}

// settle is the Space authorization ladder of the application-facing routes:
// 404 only after a successful query confirmed no active Space, 401 for a bad or
// missing API token, 503 when the registry itself failed. It reports false with
// the response to send when the request may not proceed.
func settle(access registry.Access, err error, failure refusal) (control.Response, bool) {
	if err != nil {
		return failure(control.ProblemServiceUnavailable), false
	}

	switch access {
	case registry.AccessAuthorized:
		return control.Response{}, true
	case registry.AccessUnauthorized:
		return failure(control.ProblemUnauthorized), false
	default:
		return failure(control.ProblemNotFound), false
	}
}

// spaceAccess is the ladder for a route that acts on the Space's policy alone;
// no Capability Key is opened.
func (api *api) spaceAccess(request *control.Request, spaceID string, failure refusal) (protocol.SpacePolicy, control.Response, bool) {
	access, grant, err := api.runtime.Registry.AuthorizeSpaceRequest(request.Context(), spaceRequest(request, spaceID))
	response, authorized := settle(access, err, failure)
	if !authorized {
		return protocol.SpacePolicy{}, response, false
	}
	if grant == nil {
		return protocol.SpacePolicy{}, failure(control.ProblemServiceUnavailable), false
	}

	return grant.Policy, control.Response{}, true
}

// keyedSpaceAccess is the ladder for the one route that verifies a Source
// Capability, so it needs the keys.
func (api *api) keyedSpaceAccess(request *control.Request, spaceID string) (*registry.Authorization, control.Response, bool) {
	access, authorization, err := api.runtime.Registry.AuthorizeSpaceRequestWithKeys(request.Context(), spaceRequest(request, spaceID))
	response, authorized := settle(access, err, v1Failure)
	if !authorized {
		return nil, response, false
	}
	if authorization == nil {
		return nil, v1Failure(control.ProblemServiceUnavailable), false
	}

	return authorization, control.Response{}, true
}

// isResolverSourceID reports whether a Source ID has the `{resolver}/{reference}`
// shape a v2 route accepts. Reads and purges use this rather than
// resolverSource, so a job whose resolver has since been removed can still be
// polled and cleaned up.
func isResolverSourceID(sourceID string) bool {
	separator := strings.IndexByte(sourceID, '/')

	return separator > 0 && protocol.IsIdentifier(sourceID[:separator]) && len(sourceID) > separator+1
}

// resolverSource splits a resolver Source ID back into its resolver and
// reference, accepted only when the Space has that resolver and the reference
// fits it. A v2 submission names nothing else.
func resolverSource(policy protocol.SpacePolicy, sourceID string) (resolverID string, reference []string, accepted bool) {
	parts := strings.Split(sourceID, "/")
	if len(parts) < 2 {
		return "", nil, false
	}

	resolver, found := policy.ResolverNamed(parts[0])
	if !found {
		return "", nil, false
	}
	if _, fits := protocol.ParseSourceReference(resolver, parts[1:]); !fits {
		return "", nil, false
	}

	return parts[0], parts[1:], true
}

// representation is a job as the API answers with it.
func representation(view jobs.View) protocol.JobRepresentation {
	switch {
	case view.FailureCode != "":
		return protocol.FailedJob(view.FailureCode)
	case view.Master != nil:
		return protocol.ReadyJob(view.SourceID, view.Kind, view.Master.Width, view.Master.Height)
	default:
		return protocol.ActiveJob(protocol.JobStatus(view.Status))
	}
}

// jobResponse answers with a job: 202 with where and when to poll while it is
// active, 200 once it has settled.
func jobResponse(request *control.Request, view jobs.View) control.Response {
	body := representation(view)
	if body.Active() {
		return control.JSON(http.StatusAccepted, body).With("Location", request.Pathname).With("Retry-After", "5")
	}

	return control.JSON(http.StatusOK, body)
}

type api struct {
	runtime Runtime
}

func (api *api) emit(level telemetry.Level, event protocol.Event) {
	api.runtime.Logger.Emit(level, event)
}

func (api *api) emitServiceFailed(errorType string) {
	api.emit(telemetry.Error, protocol.Event{
		Event:       "control.service.failed",
		Outcome:     "failed",
		FailureCode: codeServiceUnavailable,
		ErrorType:   errorType,
	})
}

func (api *api) emitSubmitted(view jobs.View) {
	executionCycle, attemptNumber := view.ExecutionCycle, view.AttemptNumber
	api.emit(telemetry.Info, protocol.Event{
		Event:          "control.job.submitted",
		SourceHash:     protocol.SourceFingerprint(view.SpaceID, view.SourceID),
		Kind:           string(view.Kind),
		ExecutionCycle: &executionCycle,
		AttemptNumber:  &attemptNumber,
		Outcome:        "accepted",
	})
}

// attemptEvent is an event about one attempt at a job: it names the source and
// the attempt by fingerprint only.
func attemptEvent(name string, identity jobs.Identity, processingToken string) protocol.Event {
	return protocol.Event{
		Event:               name,
		SourceHash:          protocol.SourceFingerprint(identity.SpaceID, identity.SourceID),
		ProcessingTokenHash: protocol.ProcessingTokenFingerprint(processingToken),
		Kind:                string(identity.Kind),
	}
}

// dispatchSubmitted asks for a drain when this submission made a job runnable.
// Repeating the PUT of a job that is already pending wakes nothing: that job is
// either covered by a drain already or waiting for its retry time, and a wake
// that finds no work still costs the Executor a cold start.
func (api *api) dispatchSubmitted(submission jobs.SubmissionResult) {
	if submission.Disposition == jobs.Existing || submission.Job.Status != jobs.StatusPending {
		return
	}

	api.runtime.Dispatch.Dispatch(submission.Job.Kind)
}

func (api *api) executorToken(kind protocol.PreviewKind) string {
	if api.runtime.ExecutorToken == nil {
		return ""
	}

	return api.runtime.ExecutorToken(kind)
}

// authorizedExecutor reads the job an Executor route names and checks the
// kind's token. An unknown kind has no token, so it is unauthorized too.
func (api *api) authorizedExecutor(request *control.Request) (jobs.Identity, bool) {
	identity, known := identityFromRoute(request)
	if !known || !request.BearerMatches(api.executorToken(identity.Kind)) {
		return jobs.Identity{}, false
	}

	return identity, true
}

func unauthorizedExecutor() control.Response {
	return control.Failure(http.StatusUnauthorized, codeUnauthorized)
}

func staleAttempt() control.Response {
	return control.Failure(http.StatusConflict, codeStaleAttempt)
}

// purgeSource runs a Source Purge to its end. The Node service kept purging
// after its caller disconnected, and a purge half done helps nobody, so the
// purge does not end with the request; its own step timeouts bound it.
func (api *api) purgeSource(request *control.Request, spaceID string, sourceID string, policy protocol.SpacePolicy) error {
	return api.runtime.Purge.Purge(context.WithoutCancel(request.Context()), purge.Source{
		SpaceID:    spaceID,
		SourceID:   sourceID,
		RouteClass: policy.RouteClass,
	})
}

// v2: resolver sources, no capability, problem-details errors.

func (api *api) purgeSourceV2(request *control.Request) (control.Response, error) {
	problem := refusal(request.Problem)
	spaceID, sourceID := request.Param("spaceId"), request.Param("sourceId")

	policy, response, authorized := api.spaceAccess(request, spaceID, problem)
	if !authorized {
		return response, nil
	}
	if !isResolverSourceID(sourceID) {
		return problem(control.ProblemNotFound), nil
	}
	if api.runtime.Purge == nil {
		return problem(control.ProblemServiceUnavailable), nil
	}
	if err := api.purgeSource(request, spaceID, sourceID, policy); err != nil {
		return problem(control.ProblemServiceUnavailable), nil
	}

	return control.NoContent(), nil
}

func (api *api) submitV2(request *control.Request) (control.Response, error) {
	problem := refusal(request.Problem)
	identity, known := identityFromRoute(request)
	if !known {
		return problem(control.ProblemNotFound), nil
	}

	policy, response, authorized := api.spaceAccess(request, identity.SpaceID, problem)
	if !authorized {
		return response, nil
	}
	if _, _, accepted := resolverSource(policy, identity.SourceID); !accepted {
		return problem(control.ProblemNotFound), nil
	}

	body, err := request.JSON()
	if err != nil {
		return problem(control.ProblemRequestInvalid), nil
	}
	if err := protocol.ParsePreviewJobSubmissionV2(body); err != nil {
		return problem(control.ProblemRequestInvalid), nil
	}

	submission, err := api.runtime.Lifecycle.Submit(request.Context(), jobs.Submission{Identity: identity}, api.runtime.Now())
	if err != nil {
		api.emitServiceFailed(protocol.OperationalErrorType(err))

		return problem(control.ProblemServiceUnavailable), nil
	}
	api.emitSubmitted(submission.Job)
	api.dispatchSubmitted(submission)

	return jobResponse(request, submission.Job), nil
}

func (api *api) readV2(request *control.Request) (control.Response, error) {
	problem := refusal(request.Problem)
	identity, known := identityFromRoute(request)
	if !known {
		return problem(control.ProblemNotFound), nil
	}

	if _, response, authorized := api.spaceAccess(request, identity.SpaceID, problem); !authorized {
		return response, nil
	}
	if !isResolverSourceID(identity.SourceID) {
		return problem(control.ProblemNotFound), nil
	}

	view, err := api.runtime.Lifecycle.Read(request.Context(), identity)
	if err != nil {
		return problem(control.ProblemServiceUnavailable), nil
	}
	if view == nil {
		return problem(control.ProblemNotFound), nil
	}

	return jobResponse(request, *view), nil
}

// v1: capability sources, the `{"error":{"code"}}` body.

func (api *api) purgeSourceV1(request *control.Request) (control.Response, error) {
	spaceID, sourceID := request.Param("spaceId"), request.Param("sourceId")

	policy, response, authorized := api.spaceAccess(request, spaceID, v1Failure)
	if !authorized {
		return response, nil
	}
	if api.runtime.Purge == nil {
		return v1Failure(control.ProblemServiceUnavailable), nil
	}
	if err := api.purgeSource(request, spaceID, sourceID, policy); err != nil {
		return v1Failure(control.ProblemServiceUnavailable), nil
	}

	return control.NoContent(), nil
}

// submissionFault answers a v1 submission that could not be accepted. A
// protocol refusal is the caller's to fix and names its code; anything else is
// logged by type and answered as unavailable.
func (api *api) submissionFault(err error, errorType string) control.Response {
	if code, refused := protocol.CodeOf(err); refused {
		return control.Failure(http.StatusBadRequest, string(code))
	}
	api.emitServiceFailed(errorType)

	return v1Failure(control.ProblemServiceUnavailable)
}

// submissionBody reads a v1 submission's JSON. A body that does not declare
// JSON is a refused submission, and so is one past the size cap, which the
// Node service did not have: sending it again cannot help, so it is not
// answered as a fault. One that is not JSON is answered as the Node service
// answers it, as a fault of type SyntaxError.
func (api *api) submissionBody(request *control.Request) (schema.Value, control.Response, bool) {
	body, err := request.JSON()
	switch {
	case err == nil:
		return body, control.Response{}, true
	case errors.Is(err, control.ErrContentType), errors.Is(err, control.ErrBodyTooLarge):
		return schema.Value{}, control.Failure(http.StatusBadRequest, string(protocol.CodeSubmissionInvalid)), false
	default:
		api.emitServiceFailed(errorTypeSyntax)

		return schema.Value{}, v1Failure(control.ProblemServiceUnavailable), false
	}
}

func (api *api) submitV1(request *control.Request) (control.Response, error) {
	identity, known := identityFromRoute(request)
	if !known {
		return control.Failure(http.StatusNotFound, codeNotFound), nil
	}

	authorization, response, authorized := api.keyedSpaceAccess(request, identity.SpaceID)
	if !authorized {
		return response, nil
	}

	body, response, read := api.submissionBody(request)
	if !read {
		return response, nil
	}
	sourceCapability, err := protocol.ParsePreviewJobSubmission(body)
	if err != nil {
		return api.submissionFault(err, protocol.OperationalErrorType(err)), nil
	}

	now := api.runtime.Now()
	claims, err := protocol.VerifySourceCapability(sourceCapability, protocol.VerifyCapabilityOptions{
		SpaceID:              identity.SpaceID,
		ExpectedPurpose:      protocol.PurposePreviewJob,
		ExpectedSourceID:     &identity.SourceID,
		ExpectedKind:         identity.Kind,
		Keys:                 authorization.CapabilityKeys,
		Now:                  now.Unix(),
		AllowedSourceOrigins: authorization.Policy.AllowedSourceOrigins,
	})
	if err != nil {
		return api.submissionFault(err, protocol.OperationalErrorType(err)), nil
	}

	expiresAt := time.Unix(claims.ExpiresAt, 0).UTC()
	submission, err := api.runtime.Lifecycle.Submit(request.Context(), jobs.Submission{
		Identity:            identity,
		SourceCapability:    sourceCapability,
		CapabilityExpiresAt: &expiresAt,
	}, now)
	if err != nil {
		api.emitServiceFailed(protocol.OperationalErrorType(err))

		return v1Failure(control.ProblemServiceUnavailable), nil
	}
	api.emitSubmitted(submission.Job)
	api.dispatchSubmitted(submission)

	return jobResponse(request, submission.Job), nil
}

func (api *api) readV1(request *control.Request) (control.Response, error) {
	identity, known := identityFromRoute(request)
	if !known {
		return control.Failure(http.StatusNotFound, codeNotFound), nil
	}

	if _, response, authorized := api.spaceAccess(request, identity.SpaceID, v1Failure); !authorized {
		return response, nil
	}

	view, err := api.runtime.Lifecycle.Read(request.Context(), identity)
	if err != nil {
		return v1Failure(control.ProblemServiceUnavailable), nil
	}
	if view == nil {
		return control.Failure(http.StatusNotFound, codeNotFound), nil
	}

	return jobResponse(request, *view), nil
}

// The Executor routes.

// claimFault is why Control cannot serve a claim it already made.
type claimFault struct {
	// code is the failure the job is settled with; it is empty for a temporary
	// fault, where the claim is released with its attempt unspent.
	code protocol.FailureCode
}

func (fault *claimFault) temporary() bool { return fault.code == "" }

// capabilityLocator is the locator of a v1 job: the one its capability carries,
// verified again against the Space as it is now.
func capabilityLocator(claim jobs.Claimed, authorization *registry.Authorization, now time.Time) (string, *claimFault) {
	claims, err := protocol.VerifySourceCapability(claim.SourceCapability, protocol.VerifyCapabilityOptions{
		SpaceID:              claim.SpaceID,
		ExpectedPurpose:      protocol.PurposePreviewJob,
		ExpectedSourceID:     &claim.SourceID,
		ExpectedKind:         claim.Kind,
		Keys:                 authorization.CapabilityKeys,
		Now:                  now.Unix(),
		AllowedSourceOrigins: authorization.Policy.AllowedSourceOrigins,
	})
	if err == nil {
		return claims.Locator, nil
	}
	if code, refused := protocol.CodeOf(err); refused && code == protocol.CodeCapabilityExpired {
		return "", &claimFault{code: protocol.FailureSourceExpired}
	}

	return "", &claimFault{code: protocol.FailureInternalInvariant}
}

// resolverLocator is the locator of a resolver source: a fresh expansion or
// presign for this attempt.
func (api *api) resolverLocator(ctx context.Context, claim jobs.Claimed, authorization *registry.Authorization, now time.Time) (string, *claimFault) {
	resolverID, reference, accepted := resolverSource(authorization.Policy, claim.SourceID)
	if api.runtime.Resolvers == nil || !accepted {
		return "", &claimFault{code: protocol.FailureConfigurationError}
	}

	resolution, err := api.runtime.Resolvers.Resolve(ctx, resolvers.Input{
		Policy:     authorization.Policy,
		ResolverID: resolverID,
		Reference:  reference,
		Lifetime:   ClaimLocatorLifetime,
		Now:        now,
	})
	if err != nil {
		// A registry or presign fault is temporary: the claim is released back
		// to pending with its attempt unspent.
		return "", &claimFault{}
	}

	switch resolution.Outcome {
	case resolvers.Resolved:
		return resolution.Locator, nil
	case resolvers.NotAllowed:
		return "", &claimFault{code: protocol.FailureInternalInvariant}
	default:
		return "", &claimFault{code: protocol.FailureConfigurationError}
	}
}

// claimLocator is the locator an Executor fetches from for this attempt: the
// capability's for a v1 job, a fresh expansion or presign for a resolver
// source. Neither touches the retry budget (ADR 0027).
func (api *api) claimLocator(ctx context.Context, claim jobs.Claimed, authorization *registry.Authorization, now time.Time) (string, *claimFault) {
	if claim.SourceCapability != "" {
		return capabilityLocator(claim, authorization, now)
	}

	return api.resolverLocator(ctx, claim, authorization, now)
}

// releaseClaim hands a claim Control could not serve back to pending with its
// attempt unspent, and has the retry timer wake the Executor when it is
// claimable again. If even the release fails, the job is left to its lease:
// recovery returns it to pending once that expires.
func (api *api) releaseClaim(ctx context.Context, claim jobs.Claimed, now time.Time) control.Response {
	nextAttemptAt, released, err := api.runtime.Lifecycle.Release(ctx, claim.Identity, claim.ProcessingToken, now)
	if err == nil && released {
		api.runtime.Dispatch.ScheduleDispatch(claim.Kind, nextAttemptAt)
	}

	return control.Failure(http.StatusServiceUnavailable, codeServiceUnavailable)
}

// settleClaim fails a claimed job for good at claim time, and logs it as any
// other job failure.
func (api *api) settleClaim(ctx context.Context, claim jobs.Claimed, code protocol.FailureCode, now time.Time) (control.Response, error) {
	if _, err := api.runtime.Lifecycle.Fail(ctx, claim.Identity, claim.ProcessingToken, jobs.Failure{Code: code}, now); err != nil {
		return control.Response{}, err
	}

	event := attemptEvent("control.job.failed", claim.Identity, claim.ProcessingToken)
	event.Outcome = "failed"
	event.FailureCode = string(code)
	api.emit(telemetry.Info, event)

	return control.Failure(http.StatusConflict, string(code)), nil
}

func (api *api) claim(request *control.Request) (control.Response, error) {
	kind, known := previewKind(request.Param("kind"))
	if !known || !request.BearerMatches(api.executorToken(kind)) {
		return unauthorizedExecutor(), nil
	}

	now := api.runtime.Now()
	claimed, err := api.runtime.Lifecycle.Claim(request.Context(), kind, now)
	if err != nil {
		return control.Response{}, err
	}
	if claimed == nil {
		return control.NoContent(), nil
	}
	claim := *claimed

	// The job is this request's now. Whatever happens to the caller, it has to
	// be served, released, or settled, so the rest does not end with the request.
	ctx := context.WithoutCancel(request.Context())

	authorization, err := api.runtime.Registry.SpaceAuthorization(ctx, claim.SpaceID)
	if err != nil {
		return api.releaseClaim(ctx, claim, now), nil
	}
	if authorization == nil {
		return api.settleClaim(ctx, claim, protocol.FailureConfigurationError, now)
	}

	locator, fault := api.claimLocator(ctx, claim, authorization, now)
	if fault != nil {
		if fault.temporary() {
			return api.releaseClaim(ctx, claim, now), nil
		}

		return api.settleClaim(ctx, claim, fault.code, now)
	}

	return control.JSON(http.StatusOK, protocol.ExecutorClaimResponse{
		SpaceID:              claim.SpaceID,
		SourceID:             claim.SourceID,
		Kind:                 claim.Kind,
		Locator:              locator,
		OutputKey:            protocol.MasterPreviewKey(claim.SpaceID, claim.SourceID, claim.Kind),
		ProcessingToken:      claim.ProcessingToken,
		ExecutionCycle:       claim.ExecutionCycle,
		AttemptNumber:        claim.AttemptNumber,
		AllowedSourceOrigins: authorization.Policy.AllowedSourceOrigins,
	}), nil
}

func (api *api) heartbeat(request *control.Request) (control.Response, error) {
	identity, authorized := api.authorizedExecutor(request)
	if !authorized {
		return unauthorizedExecutor(), nil
	}

	body, err := request.JSON()
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}
	processingToken, err := protocol.ParseExecutorHeartbeatRequest(body)
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}

	accepted, err := api.runtime.Lifecycle.Heartbeat(request.Context(), identity, processingToken, api.runtime.Now())
	if err != nil {
		return control.Response{}, err
	}
	if !accepted {
		return staleAttempt(), nil
	}

	return control.NoContent(), nil
}

func (api *api) complete(request *control.Request) (control.Response, error) {
	identity, authorized := api.authorizedExecutor(request)
	if !authorized {
		return unauthorizedExecutor(), nil
	}

	body, err := request.JSON()
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}
	report, err := protocol.ParseExecutorCompleteRequest(body)
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}
	if report.MasterKey != protocol.MasterPreviewKey(identity.SpaceID, identity.SourceID, identity.Kind) {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}

	// A report is settled even if the Executor's connection ends while it
	// waits, as the Node service settled it: the work it reports is done.
	accepted, err := api.runtime.Lifecycle.Complete(context.WithoutCancel(request.Context()), identity, report.ProcessingToken, jobs.Completion{
		MasterKey:  report.MasterKey,
		Width:      report.Width,
		Height:     report.Height,
		ObjectETag: report.ObjectETag,
	}, api.runtime.Now())
	if err != nil {
		return control.Response{}, err
	}

	if !accepted {
		event := attemptEvent("executor.stale_completion", identity, report.ProcessingToken)
		event.Outcome = "failed"
		event.FailureCode = codeStaleAttempt
		api.emit(telemetry.Error, event)

		return staleAttempt(), nil
	}

	event := attemptEvent("control.job.completed", identity, report.ProcessingToken)
	event.Outcome = "ready"
	api.emit(telemetry.Info, event)

	return control.NoContent(), nil
}

func (api *api) fail(request *control.Request) (control.Response, error) {
	identity, authorized := api.authorizedExecutor(request)
	if !authorized {
		return unauthorizedExecutor(), nil
	}

	body, err := request.JSON()
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}
	report, err := protocol.ParseExecutorFailRequest(body)
	if err != nil {
		return control.Failure(http.StatusBadRequest, codeRequestInvalid), nil
	}

	result, err := api.runtime.Lifecycle.Fail(context.WithoutCancel(request.Context()), identity, report.ProcessingToken, jobs.Failure{
		Retryable: report.Retryable,
		Code:      report.Code,
	}, api.runtime.Now())
	if err != nil {
		return control.Response{}, err
	}
	if result.Outcome == jobs.FailureRetryScheduled {
		api.runtime.Dispatch.ScheduleDispatch(identity.Kind, result.NextAttemptAt)
	}

	event := attemptEvent("control.job.failed", identity, report.ProcessingToken)
	event.Outcome = "failed"
	event.FailureCode = string(report.Code)
	if result.Outcome == jobs.FailureStale {
		api.emit(telemetry.Error, event)

		return staleAttempt(), nil
	}
	api.emit(telemetry.Info, event)

	return control.NoContent(), nil
}

func register(router *control.Router, runtime Runtime) {
	api := &api{runtime: runtime}

	router.Handle(http.MethodPost, protocol.RouteSourcePurgeV2, api.purgeSourceV2)
	router.Handle(http.MethodPut, protocol.RoutePreviewJobV2, api.submitV2)
	router.Handle(http.MethodGet, protocol.RoutePreviewJobV2, api.readV2)

	router.Handle(http.MethodPost, protocol.RouteSourcePurge, api.purgeSourceV1)
	router.Handle(http.MethodPut, protocol.RoutePreviewJob, api.submitV1)
	router.Handle(http.MethodGet, protocol.RoutePreviewJob, api.readV1)

	router.Handle(http.MethodPost, protocol.RouteExecutorClaim, api.claim)
	router.Handle(http.MethodPost, protocol.RouteExecutorHeartbeat, api.heartbeat)
	router.Handle(http.MethodPost, protocol.RouteExecutorComplete, api.complete)
	router.Handle(http.MethodPost, protocol.RouteExecutorFail, api.fail)
}
