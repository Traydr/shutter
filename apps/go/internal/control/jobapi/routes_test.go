package jobapi_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"shutter/internal/control"
	"shutter/internal/control/jobapi"
	"shutter/internal/jobs"
	"shutter/internal/protocol"
	"shutter/internal/purge"
	"shutter/internal/registry"
	"shutter/internal/resolvers"
	"shutter/internal/telemetry"
)

var privateVideo = jobs.Identity{SpaceID: privateSpace, SourceID: "source-1", Kind: protocol.KindVideo}

func TestSubmitsPollsClaimsAndCompletesOneCanonicalVideoJob(t *testing.T) {
	test := newHarness(t)

	submitted := test.put(v1Job, spaceToken, submission(t))
	submitted.wantStatus(t, http.StatusAccepted)
	submitted.wantBody(t, `{"status":"pending"}`)
	submitted.wantHeader(t, "Retry-After", "5")
	submitted.wantHeader(t, "Location", v1Job)
	submitted.wantHeader(t, "Content-Type", "application/json")
	submitted.wantHeader(t, "Cache-Control", "")
	if !reflect.DeepEqual(test.dispatch.drains, []protocol.PreviewKind{protocol.KindVideo}) {
		t.Fatalf("drains requested: %v", test.dispatch.drains)
	}

	claimed := test.post(claim, videoToken, "")
	claimed.wantHeader(t, "Content-Type", "application/json")
	claimed.wantHeader(t, "Cache-Control", "")
	if strings.Contains(string(claimed.body), "sourceCapability") {
		t.Fatalf("the claim carries the capability: %s", claimed.body)
	}
	job := claimed.work(t)
	outputKey := protocol.MasterPreviewKey(privateSpace, "source-1", protocol.KindVideo)
	claimed.wantBody(t, `{"spaceId":"example-private","sourceId":"source-1","kind":"video",`+
		`"locator":"https://sources.example.com/private/originals/source-1.mp4",`+
		`"outputKey":"`+outputKey+`","processingToken":"`+job.ProcessingToken+`",`+
		`"executionCycle":0,"attemptNumber":1,`+
		`"allowedSourceOrigins":[{"origin":"https://sources.example.com","pathPrefix":"/private"}]}`)

	processing := test.get(v1Job, spaceToken)
	processing.wantStatus(t, http.StatusAccepted)
	processing.wantBody(t, `{"status":"processing"}`)

	completed := test.post(executorRoute(privateSpace, "source-1", "complete"), videoToken, completion(job))
	completed.wantStatus(t, http.StatusNoContent)
	if len(completed.body) != 0 || completed.header.Get("Cache-Control") != "" || completed.header.Get("Content-Type") != "" {
		t.Fatalf("the 204 carries more than a status: %v %q", completed.header, completed.body)
	}

	stale := test.post(executorRoute(privateSpace, "source-1", "heartbeat"), videoToken, `{"processingToken":"`+job.ProcessingToken+`"}`)
	stale.wantFailure(t, http.StatusConflict, "stale_attempt")

	ready := test.get(v1Job, spaceToken)
	ready.wantStatus(t, http.StatusOK)
	ready.wantBody(t, `{"status":"ready","master":{"sourceId":"source-1","kind":"video","width":1920,"height":1080,"format":"webp"}}`)
	ready.wantHeader(t, "Location", "")
	ready.wantHeader(t, "Retry-After", "")
}

func TestLogsAJobByFingerprintsOnly(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	job := test.post(claim, videoToken, "").work(t)
	test.post(executorRoute(privateSpace, "source-1", "complete"), videoToken, completion(job)).wantStatus(t, http.StatusNoContent)

	sourceHash := protocol.SourceFingerprint(privateSpace, "source-1")
	executionCycle, attemptNumber := int64(0), int64(0)

	submitted := test.logger.named("control.job.submitted")
	if len(submitted) != 1 {
		t.Fatalf("%d submitted events", len(submitted))
	}
	wantSubmitted := protocol.Event{
		Event:          "control.job.submitted",
		SourceHash:     sourceHash,
		Kind:           "video",
		ExecutionCycle: &executionCycle,
		AttemptNumber:  &attemptNumber,
		Outcome:        "accepted",
	}
	if submitted[0].level != telemetry.Info || !reflect.DeepEqual(submitted[0].event, wantSubmitted) {
		t.Fatalf("submitted event: %s %+v", submitted[0].level, submitted[0].event)
	}

	completed := test.logger.named("control.job.completed")
	if len(completed) != 1 {
		t.Fatalf("%d completed events", len(completed))
	}
	wantCompleted := protocol.Event{
		Event:               "control.job.completed",
		SourceHash:          sourceHash,
		ProcessingTokenHash: protocol.ProcessingTokenFingerprint(job.ProcessingToken),
		Kind:                "video",
		Outcome:             "ready",
	}
	if completed[0].level != telemetry.Info || !reflect.DeepEqual(completed[0].event, wantCompleted) {
		t.Fatalf("completed event: %s %+v", completed[0].level, completed[0].event)
	}
}

func TestDrainsForANewJobButNotForARepeatedSubmissionOfAPendingOne(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)

	if !reflect.DeepEqual(test.dispatch.drains, []protocol.PreviewKind{protocol.KindVideo}) {
		t.Fatalf("drains requested: %v", test.dispatch.drains)
	}
}

func TestSchedulesAWakeForTheRetryAFailedAttemptWasGiven(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	job := test.post(claim, videoToken, "").work(t)

	failed := test.post(executorRoute(privateSpace, "source-1", "fail"), videoToken,
		`{"processingToken":"`+job.ProcessingToken+`","retryable":true}`)
	failed.wantStatus(t, http.StatusNoContent)

	want := []scheduled{{protocol.KindVideo, now.Add(time.Minute)}}
	if len(test.dispatch.scheduled) != 1 || test.dispatch.scheduled[0].kind != want[0].kind || !test.dispatch.scheduled[0].at.Equal(want[0].at) {
		t.Fatalf("scheduled wakes: %v", test.dispatch.scheduled)
	}

	events := test.logger.named("control.job.failed")
	if len(events) != 1 || events[0].level != telemetry.Info || events[0].event.FailureCode != "" || events[0].event.Outcome != "failed" {
		t.Fatalf("failure events: %+v", events)
	}
}

func TestRunsAV2ResolverSourceJobWithNoCapabilityAndALocatorResolvedAtClaim(t *testing.T) {
	test := newHarness(t)
	const resource = "/v2/spaces/example-public/sources/media%2Ftour.mp4/previews/video"

	submitted := test.put(resource, publicToken, "{}")
	submitted.wantStatus(t, http.StatusAccepted)
	submitted.wantBody(t, `{"status":"pending"}`)
	submitted.wantHeader(t, "Location", resource)
	submitted.wantHeader(t, "Retry-After", "5")
	if !reflect.DeepEqual(test.dispatch.drains, []protocol.PreviewKind{protocol.KindVideo}) {
		t.Fatalf("drains requested: %v", test.dispatch.drains)
	}

	test.get(resource, publicToken).wantStatus(t, http.StatusAccepted)

	job := test.post(claim, videoToken, "").work(t)
	if job.SourceID != "media/tour.mp4" {
		t.Fatalf("claimed source %q", job.SourceID)
	}
	wantLocator := "https://objects.example.test/example-bucket/originals/tour.mp4?X-Amz-Expires=3600&X-Amz-Signature=sealed"
	if job.Locator != wantLocator || int64(jobapi.ClaimLocatorLifetime/time.Second) != 3600 {
		t.Fatalf("claimed locator %q", job.Locator)
	}

	test.post(executorRoute(publicSpace, "media%2Ftour.mp4", "complete"), videoToken, completion(job)).wantStatus(t, http.StatusNoContent)

	ready := test.get(resource, publicToken)
	ready.wantStatus(t, http.StatusOK)
	ready.wantBody(t, `{"status":"ready","master":{"sourceId":"media/tour.mp4","kind":"video","width":1920,"height":1080,"format":"webp"}}`)
}

// wantProblem checks a v2 answer byte for byte. The request ID in the body is
// the one the response carries in its header.
func (response answer) wantProblem(t *testing.T, code string, status int, title string) {
	t.Helper()

	response.wantStatus(t, status)
	response.wantHeader(t, "Content-Type", "application/problem+json")
	response.wantHeader(t, "Cache-Control", "private, no-store")

	requestID := response.header.Get("X-Request-Id")
	if requestID == "" {
		t.Fatal("the problem response carries no request ID")
	}
	response.wantBody(t, `{"type":"https://shutter.traydr.dev/problems/`+code+`","title":"`+title+`","status":`+
		statusText(status)+`,"code":"`+code+`","requestId":"`+requestID+`"}`)

	challenge := ""
	if status == http.StatusUnauthorized {
		challenge = "Bearer"
	}
	response.wantHeader(t, "Www-Authenticate", challenge)
}

func statusText(status int) string {
	return map[int]string{400: "400", 401: "401", 404: "404", 503: "503"}[status]
}

func TestAnswersV2RequestErrorsAsProblemDetailsAndRefusesNonResolverSources(t *testing.T) {
	test := newHarness(t)

	test.put("/v2/spaces/example-public/sources/plain-source/previews/video", publicToken, "{}").
		wantProblem(t, "not_found", 404, "Not Found")
	test.put("/v2/spaces/example-public/sources/nope%2Fx/previews/video", publicToken, "{}").
		wantProblem(t, "not_found", 404, "Not Found")
	test.put("/v2/spaces/example-public/sources/media%2Fx/previews/video", publicToken, `{"sourceCapability":"v1.k.iv.ct"}`).
		wantProblem(t, "request_invalid", 400, "Bad Request")
	test.put("/v2/spaces/example-public/sources/media%2Fx/previews/video", "", "{}").
		wantProblem(t, "unauthorized", 401, "Unauthorized")
	test.get("/v2/spaces/example-public/sources/plain-source/previews/video", publicToken).
		wantProblem(t, "not_found", 404, "Not Found")
	test.post("/v2/spaces/example-public/sources/plain/purge", publicToken, "").
		wantProblem(t, "not_found", 404, "Not Found")
	// No Source Purge is configured.
	test.post("/v2/spaces/example-public/sources/media%2Fx/purge", publicToken, "").
		wantProblem(t, "service_unavailable", 503, "Service Unavailable")
}

func TestAnswersTheRestOfTheV2Ladder(t *testing.T) {
	test := newHarness(t)
	const resource = "/v2/spaces/example-public/sources/media%2Fx/previews/video"

	// A kind Shutter does not have is not found before anything is read.
	test.put("/v2/spaces/example-public/sources/media%2Fx/previews/audio", "", "{}").wantProblem(t, "not_found", 404, "Not Found")
	test.get("/v2/spaces/example-public/sources/media%2Fx/previews/audio", "").wantProblem(t, "not_found", 404, "Not Found")
	if test.registry.plainReads != 0 {
		t.Fatalf("an unknown kind cost %d registry reads", test.registry.plainReads)
	}

	test.get("/v2/spaces/unknown/sources/media%2Fx/previews/video", publicToken).wantProblem(t, "not_found", 404, "Not Found")
	test.get(resource, spaceToken).wantProblem(t, "unauthorized", 401, "Unauthorized")
	test.post("/v2/spaces/example-public/sources/media%2Fx/purge", "", "").wantProblem(t, "unauthorized", 401, "Unauthorized")
	// A resolver source that was never submitted.
	test.get(resource, publicToken).wantProblem(t, "not_found", 404, "Not Found")

	// A submission must be an empty JSON object, declared as JSON.
	test.do(call{method: http.MethodPut, target: resource, token: publicToken, body: "{}", contentType: "text/plain"}).
		wantProblem(t, "request_invalid", 400, "Bad Request")
	test.put(resource, publicToken, "{").wantProblem(t, "request_invalid", 400, "Bad Request")
	test.put(resource, publicToken, "").wantProblem(t, "request_invalid", 400, "Bad Request")
	test.put(resource, publicToken, "[]").wantProblem(t, "request_invalid", 400, "Bad Request")

	test.registry.failAuthorize = true
	test.get(resource, publicToken).wantProblem(t, "service_unavailable", 503, "Service Unavailable")
	test.registry.failAuthorize = false

	test.lifecycle.failSubmit = true
	test.put(resource, publicToken, "{}").wantProblem(t, "service_unavailable", 503, "Service Unavailable")
	test.lifecycle.failSubmit = false
	failures := test.logger.named("control.service.failed")
	want := protocol.Event{Event: "control.service.failed", Outcome: "failed", FailureCode: "service_unavailable", ErrorType: "Error"}
	if len(failures) != 1 || failures[0].level != telemetry.Error || !reflect.DeepEqual(failures[0].event, want) {
		t.Fatalf("service failures: %+v", failures)
	}

	test.put(resource, publicToken, "{}").wantStatus(t, http.StatusAccepted)
	test.lifecycle.failRead = true
	test.get(resource, publicToken).wantProblem(t, "service_unavailable", 503, "Service Unavailable")
}

func TestReleasesAClaimWhoseResolutionFailsTemporarilyItsAttemptUnspent(t *testing.T) {
	failing := resolveFunc(func(context.Context, resolvers.Input) (resolvers.Resolution, error) {
		return resolvers.Resolution{}, errors.New("registry unavailable")
	})
	test := newHarness(t, withResolvers(failing))
	const resource = "/v2/spaces/example-public/sources/media%2Fflaky.mp4/previews/video"

	test.put(resource, publicToken, "{}").wantStatus(t, http.StatusAccepted)
	test.post(claim, videoToken, "").wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")

	polled := test.get(resource, publicToken)
	polled.wantStatus(t, http.StatusAccepted)
	polled.wantBody(t, `{"status":"pending"}`)

	job := test.read(jobs.Identity{SpaceID: publicSpace, SourceID: "media/flaky.mp4", Kind: protocol.KindVideo})
	if job.Status != jobs.StatusPending || job.AttemptNumber != 0 {
		t.Fatalf("the released job: %+v", job)
	}
	if len(test.dispatch.scheduled) != 1 || test.dispatch.scheduled[0].kind != protocol.KindVideo ||
		!test.dispatch.scheduled[0].at.Equal(now.Add(time.Minute)) {
		t.Fatalf("scheduled wakes: %v", test.dispatch.scheduled)
	}
}

func TestFailsAResolverJobAtClaimWhenItsResolverHasGone(t *testing.T) {
	test := newHarness(t)
	const resource = "/v2/spaces/example-public/sources/media%2Fgone.mp4/previews/video"

	test.put(resource, publicToken, "{}").wantStatus(t, http.StatusAccepted)
	if _, err := test.postgres.EditResolver(context.Background(), publicSpace, registry.ResolverChange{ResolverID: "media"}); err != nil {
		t.Fatalf("remove the resolver: %v", err)
	}

	test.post(claim, videoToken, "").wantFailure(t, http.StatusConflict, "configuration_error")

	events := test.logger.named("control.job.failed")
	if len(events) != 1 {
		t.Fatalf("%d failure events", len(events))
	}
	event := events[0].event
	if events[0].level != telemetry.Info || event.Kind != "video" || event.Outcome != "failed" || event.FailureCode != "configuration_error" ||
		event.SourceHash != protocol.SourceFingerprint(publicSpace, "media/gone.mp4") || event.ProcessingTokenHash == "" {
		t.Fatalf("failure event: %s %+v", events[0].level, event)
	}

	failed := test.get(resource, publicToken)
	failed.wantStatus(t, http.StatusOK)
	failed.wantBody(t, `{"status":"failed","failure":{"code":"configuration_error","action":"contact_operator"}}`)
}

func TestFailsAResolverJobAtClaimWhenNoResolverServiceIsConfigured(t *testing.T) {
	test := newHarness(t, withResolvers(nil))
	const resource = "/v2/spaces/example-public/sources/media%2Fclip.mp4/previews/video"

	test.put(resource, publicToken, "{}").wantStatus(t, http.StatusAccepted)
	test.post(claim, videoToken, "").wantFailure(t, http.StatusConflict, "configuration_error")
}

func TestSettlesAResolverJobByWhatItsResolutionFound(t *testing.T) {
	for outcome, code := range map[resolvers.Outcome]string{
		resolvers.NotAllowed:         "internal_invariant",
		resolvers.NotFound:           "configuration_error",
		resolvers.ConfigurationError: "configuration_error",
	} {
		resolved := resolveFunc(func(context.Context, resolvers.Input) (resolvers.Resolution, error) {
			return resolvers.Resolution{Outcome: outcome}, nil
		})
		test := newHarness(t, withResolvers(resolved))

		test.put("/v2/spaces/example-public/sources/media%2Fclip.mp4/previews/video", publicToken, "{}").wantStatus(t, http.StatusAccepted)
		test.post(claim, videoToken, "").wantFailure(t, http.StatusConflict, code)
	}
}

func TestResolvesAClaimWithTheClaimLifetimeAndAnUnreadCredential(t *testing.T) {
	var seen resolvers.Input
	resolved := resolveFunc(func(_ context.Context, input resolvers.Input) (resolvers.Resolution, error) {
		seen = input

		return resolvers.Resolution{Outcome: resolvers.Resolved, Locator: "https://objects.example.test/example-bucket/a"}, nil
	})
	test := newHarness(t, withResolvers(resolved))

	test.put("/v2/spaces/example-public/sources/media%2Fclip.mp4/previews/video", publicToken, "{}").wantStatus(t, http.StatusAccepted)
	test.post(claim, videoToken, "").work(t)

	if seen.Policy.ID != publicSpace || seen.ResolverID != "media" || !reflect.DeepEqual(seen.Reference, []string{"clip.mp4"}) ||
		seen.Lifetime != time.Hour || !seen.Now.Equal(now) || seen.Credential.Outcome != registry.CredentialUnread {
		t.Fatalf("resolution input: %+v", seen)
	}
}

func TestRejectsCrossKindExecutorCredentialsAndMalformedSubmissions(t *testing.T) {
	test := newHarness(t)

	// The video token on the PDF Executor's route, which has no token here.
	test.post("/internal/v1/executors/pdf/claim", videoToken, "").wantFailure(t, http.StatusUnauthorized, "unauthorized")

	malformed := test.put(v1Job, spaceToken, `{"sourceCapability":"`+capability(t)+`","extra":true}`)
	malformed.wantFailure(t, http.StatusBadRequest, "submission_invalid")
}

func TestRefusesExecutorRequestsWithoutTheKindsToken(t *testing.T) {
	test := newHarness(t)

	for _, target := range []string{
		claim,
		executorRoute(privateSpace, "source-1", "heartbeat"),
		executorRoute(privateSpace, "source-1", "complete"),
		executorRoute(privateSpace, "source-1", "fail"),
		"/internal/v1/executors/audio/claim",
		"/internal/v1/executors/audio/jobs/example-private/source-1/heartbeat",
		"/internal/v1/executors/pdf/jobs/example-private/source-1/complete",
	} {
		for _, token := range []string{"", spaceToken, "short", videoToken + "x"} {
			if strings.Contains(target, "/video/") && token == videoToken {
				continue
			}
			refused := test.post(target, token, `{"processingToken":"t"}`)
			refused.wantFailure(t, http.StatusUnauthorized, "unauthorized")
			// A service route names no scheme; only the Edge-facing routes challenge.
			refused.wantHeader(t, "Www-Authenticate", "")
		}
	}

	// The kind's own token on a kind Shutter does not have is refused too.
	test.post("/internal/v1/executors/audio/claim", videoToken, "").wantFailure(t, http.StatusUnauthorized, "unauthorized")
}

func TestAnswersAnIdleClaimWithABare204(t *testing.T) {
	test := newHarness(t)

	idle := test.post(claim, videoToken, "")
	idle.wantStatus(t, http.StatusNoContent)
	if len(idle.body) != 0 || idle.header.Get("Cache-Control") != "" {
		t.Fatalf("the idle claim carries more than a status: %v %q", idle.header, idle.body)
	}
}

func TestRefusesMalformedExecutorReports(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	job := test.post(claim, videoToken, "").work(t)
	token := `"processingToken":"` + job.ProcessingToken + `"`

	for _, action := range []string{"heartbeat", "complete", "fail"} {
		target := executorRoute(privateSpace, "source-1", action)

		test.post(target, videoToken, "").wantFailure(t, http.StatusBadRequest, "request_invalid")
		test.post(target, videoToken, "{").wantFailure(t, http.StatusBadRequest, "request_invalid")
		test.post(target, videoToken, `{}`).wantFailure(t, http.StatusBadRequest, "request_invalid")
		test.post(target, videoToken, `{`+token+`,"extra":1}`).wantFailure(t, http.StatusBadRequest, "request_invalid")
		test.do(call{method: http.MethodPost, target: target, token: videoToken, body: `{` + token + `}`, contentType: "text/plain"}).
			wantFailure(t, http.StatusBadRequest, "request_invalid")
	}

	// A completion must name the key this job's Master Preview is stored under.
	elsewhere := job
	elsewhere.OutputKey = protocol.MasterPreviewKey(privateSpace, "source-2", protocol.KindVideo)
	test.post(executorRoute(privateSpace, "source-1", "complete"), videoToken, completion(elsewhere)).
		wantFailure(t, http.StatusBadRequest, "request_invalid")
	test.post(executorRoute(privateSpace, "source-1", "complete"), videoToken,
		strings.Replace(completion(job), `"webp"`, `"png"`, 1)).wantFailure(t, http.StatusBadRequest, "request_invalid")
	test.post(executorRoute(privateSpace, "source-1", "fail"), videoToken, `{`+token+`,"retryable":false,"code":"made_up"}`).
		wantFailure(t, http.StatusBadRequest, "request_invalid")

	// None of that touched the attempt.
	test.post(executorRoute(privateSpace, "source-1", "heartbeat"), videoToken, `{`+token+`}`).wantStatus(t, http.StatusNoContent)
	if events := test.logger.named("control.job.failed"); len(events) != 0 {
		t.Fatalf("a refused report was logged as a failure: %+v", events)
	}
}

func TestSettlesAFailedAttemptAndRefusesAStaleOne(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	job := test.post(claim, videoToken, "").work(t)
	fail := executorRoute(privateSpace, "source-1", "fail")
	tokenHash := protocol.ProcessingTokenFingerprint(job.ProcessingToken)

	test.post(fail, videoToken, `{"processingToken":"`+job.ProcessingToken+`","retryable":false,"code":"source_corrupt"}`).
		wantStatus(t, http.StatusNoContent)
	if len(test.dispatch.scheduled) != 0 {
		t.Fatalf("a terminal failure scheduled a wake: %v", test.dispatch.scheduled)
	}

	failed := test.get(v1Job, spaceToken)
	failed.wantStatus(t, http.StatusOK)
	failed.wantBody(t, `{"status":"failed","failure":{"code":"source_corrupt","action":"replace_source"}}`)

	// The attempt is over; a second report for it is stale, and so is a completion.
	test.post(fail, videoToken, `{"processingToken":"`+job.ProcessingToken+`","retryable":true,"code":"source_missing"}`).
		wantFailure(t, http.StatusConflict, "stale_attempt")
	test.post(executorRoute(privateSpace, "source-1", "complete"), videoToken, completion(job)).
		wantFailure(t, http.StatusConflict, "stale_attempt")

	failures := test.logger.named("control.job.failed")
	if len(failures) != 2 {
		t.Fatalf("%d failure events", len(failures))
	}
	wantTerminal := protocol.Event{
		Event:               "control.job.failed",
		SourceHash:          protocol.SourceFingerprint(privateSpace, "source-1"),
		ProcessingTokenHash: tokenHash,
		Kind:                "video",
		Outcome:             "failed",
		FailureCode:         "source_corrupt",
	}
	if failures[0].level != telemetry.Info || !reflect.DeepEqual(failures[0].event, wantTerminal) {
		t.Fatalf("terminal failure event: %s %+v", failures[0].level, failures[0].event)
	}
	if failures[1].level != telemetry.Error || failures[1].event.FailureCode != "source_missing" {
		t.Fatalf("stale failure event: %s %+v", failures[1].level, failures[1].event)
	}

	stale := test.logger.named("executor.stale_completion")
	wantStale := protocol.Event{
		Event:               "executor.stale_completion",
		SourceHash:          protocol.SourceFingerprint(privateSpace, "source-1"),
		ProcessingTokenHash: tokenHash,
		Kind:                "video",
		Outcome:             "failed",
		FailureCode:         "stale_attempt",
	}
	if len(stale) != 1 || stale[0].level != telemetry.Error || !reflect.DeepEqual(stale[0].event, wantStale) {
		t.Fatalf("stale completion events: %+v", stale)
	}
}

func TestLetsAnAcceptedJobFinishAfterItsSpaceIsDecommissioned(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	if _, err := test.postgres.DecommissionSpace(context.Background(), privateSpace); err != nil {
		t.Fatalf("decommission the Space: %v", err)
	}

	job := test.post(claim, videoToken, "").work(t)
	if job.SpaceID != privateSpace || job.SourceID != "source-1" || job.Locator != "https://sources.example.com/private/originals/source-1.mp4" {
		t.Fatalf("the claim: %+v", job)
	}
	test.get(v1Job, "").wantFailure(t, http.StatusNotFound, "not_found")
}

func TestAuthenticatesRepeatsAndSanitizesSourcePurge(t *testing.T) {
	var purged []purge.Source
	var failure error
	purger := purgeFunc(func(ctx context.Context, source purge.Source) error {
		// A purge runs to its end even when its caller goes away.
		if ctx.Done() != nil {
			t.Error("the purge ends with the request")
		}
		purged = append(purged, source)

		return failure
	})
	test := newHarness(t, withPurge(purger))
	expiresAt := now.Add(time.Hour)
	if _, err := test.ledger.Submit(context.Background(), jobs.Submission{
		Identity: privateVideo, SourceCapability: "opaque", CapabilityExpiresAt: &expiresAt,
	}, now); err != nil {
		t.Fatalf("submit a job: %v", err)
	}
	const target = "/v1/spaces/example-private/sources/source-1/purge"

	unauthenticated := test.post(target, "", "")
	unauthenticated.wantFailure(t, http.StatusUnauthorized, "unauthorized")
	unauthenticated.wantHeader(t, "Www-Authenticate", "")
	// Another Space's token.
	test.post("/v1/spaces/example-public/sources/source-1/purge", spaceToken, "").wantFailure(t, http.StatusUnauthorized, "unauthorized")
	test.post("/v1/spaces/unknown/sources/source-1/purge", spaceToken, "").wantFailure(t, http.StatusNotFound, "not_found")
	if len(purged) != 0 {
		t.Fatalf("a refused request purged: %v", purged)
	}

	for range 2 {
		done := test.post(target, spaceToken, "")
		done.wantStatus(t, http.StatusNoContent)
		if len(done.body) != 0 {
			t.Fatalf("a purge answered with a body: %q", done.body)
		}
	}
	// The purge lists only the cache prefix of the Space's own route class.
	want := purge.Source{SpaceID: privateSpace, SourceID: "source-1", RouteClass: protocol.RoutePrivate}
	if !reflect.DeepEqual(purged, []purge.Source{want, want}) {
		t.Fatalf("purged: %v", purged)
	}

	failure = errors.New("secret detail")
	failed := test.post(target, spaceToken, "")
	failed.wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")

	// The v2 route purges a resolver source the same way, and answers in problems.
	failure = nil
	test.post("/v2/spaces/example-public/sources/media%2Fa%2Fb.mp4/purge", publicToken, "").wantStatus(t, http.StatusNoContent)
	if last := purged[len(purged)-1]; last != (purge.Source{SpaceID: publicSpace, SourceID: "media/a/b.mp4", RouteClass: protocol.RoutePublic}) {
		t.Fatalf("v2 purged: %+v", last)
	}
	failure = errors.New("secret detail")
	test.post("/v2/spaces/example-public/sources/media%2Fx/purge", publicToken, "").wantProblem(t, "service_unavailable", 503, "Service Unavailable")
}

func TestAnswersAV1PurgeWith503WhenSourcePurgeIsNotConfigured(t *testing.T) {
	test := newHarness(t)

	// The ladder still runs first.
	test.post("/v1/spaces/example-private/sources/source-1/purge", "", "").wantFailure(t, http.StatusUnauthorized, "unauthorized")
	test.post("/v1/spaces/example-private/sources/source-1/purge", spaceToken, "").wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")
}

func TestAnswersAV1PollWith503WhenTheJobLedgerIsUnavailable(t *testing.T) {
	test := newHarness(t)

	test.lifecycle.failRead = true
	test.get(v1Job, spaceToken).wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")
}

func TestOpensCapabilityKeysOnlyForTheSubmissionThatVerifiesACapability(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	if test.registry.keyedReads != 1 || test.registry.plainReads != 0 {
		t.Fatalf("a submission read keys %d times and the policy alone %d times", test.registry.keyedReads, test.registry.plainReads)
	}

	test.get(v1Job, spaceToken).wantStatus(t, http.StatusAccepted)
	if test.registry.keyedReads != 1 || test.registry.plainReads != 1 {
		t.Fatalf("a poll left the counts at %d keyed, %d plain", test.registry.keyedReads, test.registry.plainReads)
	}
}

func TestDistinguishesAMissingActiveSpaceFromRegistryUnavailability(t *testing.T) {
	test := newHarness(t)

	test.get("/v1/spaces/unknown/sources/source-1/previews/video", spaceToken).wantFailure(t, http.StatusNotFound, "not_found")
	// A kind Shutter does not have is not found before the registry is read.
	test.get("/v1/spaces/example-private/sources/source-1/previews/audio", "").wantFailure(t, http.StatusNotFound, "not_found")
	test.put("/v1/spaces/example-private/sources/source-1/previews/audio", "", "{}").wantFailure(t, http.StatusNotFound, "not_found")
	test.get(v1Job, publicToken).wantFailure(t, http.StatusUnauthorized, "unauthorized")
	test.get(v1Job, spaceToken).wantFailure(t, http.StatusNotFound, "not_found")

	test.registry.failAuthorize = true
	test.get(v1Job, spaceToken).wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")
}

func TestRefusesAV1SubmissionForTheReasonItsCapabilityFails(t *testing.T) {
	test := newHarness(t)
	submit := func(sourceCapability string) answer {
		return test.put(v1Job, spaceToken, `{"sourceCapability":"`+sourceCapability+`"}`)
	}
	valid := capability(t)

	test.put(v1Job, "", submission(t)).wantFailure(t, http.StatusUnauthorized, "unauthorized")
	test.do(call{method: http.MethodPut, target: v1Job, token: spaceToken, body: submission(t), contentType: "text/plain"}).
		wantFailure(t, http.StatusBadRequest, "submission_invalid")
	test.put(v1Job, spaceToken, `{}`).wantFailure(t, http.StatusBadRequest, "submission_invalid")
	test.put(v1Job, spaceToken, `[]`).wantFailure(t, http.StatusBadRequest, "submission_invalid")
	// A body past the size cap is refused for good, not answered as a fault
	// the caller would retry.
	test.put(v1Job, spaceToken, `{"sourceCapability":"`+strings.Repeat("a", control.MaxBodyBytes)+`"}`).
		wantFailure(t, http.StatusBadRequest, "submission_invalid")

	submit("not-a-capability").wantFailure(t, http.StatusBadRequest, "capability_malformed")
	submit("v9"+strings.TrimPrefix(valid, "v1")).wantFailure(t, http.StatusBadRequest, "unknown_version")
	submit(strings.Replace(valid, "."+keyID+".", ".other-key.", 1)).wantFailure(t, http.StatusBadRequest, "unknown_key")
	submit(valid[:len(valid)-4]+"AAAA").wantFailure(t, http.StatusBadRequest, "authentication_failed")
	submit(issue(t, privateSpace, "source-1", "https://sources.example.com/private/a.mp4", now.Unix()-1)).
		wantFailure(t, http.StatusBadRequest, "capability_expired")
	submit(issue(t, privateSpace, "source-2", "https://sources.example.com/private/a.mp4", now.Unix()+60)).
		wantFailure(t, http.StatusBadRequest, "source_mismatch")
	submit(issue(t, privateSpace, "source-1", "https://sources.example.com/elsewhere/a.mp4", now.Unix()+60)).
		wantFailure(t, http.StatusBadRequest, "locator_not_allowed")
	test.put("/v1/spaces/example-private/sources/source-1/previews/pdf", spaceToken, submission(t)).
		wantFailure(t, http.StatusBadRequest, "kind_mismatch")

	if len(test.dispatch.drains) != 0 || len(test.logger.named("control.job.submitted")) != 0 {
		t.Fatal("a refused submission was accepted")
	}
	if failures := test.logger.named("control.service.failed"); len(failures) != 0 {
		t.Fatalf("a refused submission was logged as a fault: %+v", failures)
	}
}

func TestSettlesAReportFromAnExecutorWhoseConnectionIsGone(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()

	// The work the report describes is done, so it is recorded although
	// nobody is left to read the answer, as the Node service recorded it.
	test := newHarness(t)
	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	job := test.post(claim, videoToken, "").work(t)
	test.do(call{method: http.MethodPost, target: executorRoute(privateSpace, "source-1", "complete"), token: videoToken, body: completion(job), ctx: gone}).
		wantStatus(t, http.StatusNoContent)
	if view := test.read(privateVideo); view.Status != jobs.StatusReady {
		t.Errorf("the completed job: %+v", view)
	}

	test = newHarness(t)
	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
	job = test.post(claim, videoToken, "").work(t)
	failed := `{"processingToken":"` + job.ProcessingToken + `","retryable":false,"code":"source_corrupt"}`
	test.do(call{method: http.MethodPost, target: executorRoute(privateSpace, "source-1", "fail"), token: videoToken, body: failed, ctx: gone}).
		wantStatus(t, http.StatusNoContent)
	if view := test.read(privateVideo); view.Status != jobs.StatusFailed {
		t.Errorf("the failed job: %+v", view)
	}
}

func TestAnswersAV1SubmissionItCannotStoreOrReadAsUnavailable(t *testing.T) {
	test := newHarness(t)
	want := func(errorType string) protocol.Event {
		return protocol.Event{Event: "control.service.failed", Outcome: "failed", FailureCode: "service_unavailable", ErrorType: errorType}
	}

	// The Node service answers a body that is not JSON as a fault, by the name
	// of the error its JSON parser throws. This port answers the same.
	test.put(v1Job, spaceToken, "{").wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")
	test.do(call{method: http.MethodPut, target: v1Job, token: spaceToken, contentType: "application/json"}).
		wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")

	test.lifecycle.failSubmit = true
	test.put(v1Job, spaceToken, submission(t)).wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")

	failures := test.logger.named("control.service.failed")
	if len(failures) != 3 {
		t.Fatalf("%d service failures", len(failures))
	}
	for index, errorType := range []string{"SyntaxError", "SyntaxError", "Error"} {
		if failures[index].level != telemetry.Error || !reflect.DeepEqual(failures[index].event, want(errorType)) {
			t.Fatalf("service failure %d: %s %+v", index, failures[index].level, failures[index].event)
		}
	}
}

func TestAnswersAnExecutorClaimWith503AndReleasesItWhenTheRegistryIsUnavailable(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)

	test.registry.failAuthorization = true
	test.post(claim, videoToken, "").wantFailure(t, http.StatusServiceUnavailable, "service_unavailable")
	test.registry.failAuthorization = false

	job := test.read(privateVideo)
	if job.Status != jobs.StatusPending || job.AttemptNumber != 0 {
		t.Fatalf("the released job: %+v", job)
	}
	if len(test.dispatch.scheduled) != 1 || test.dispatch.scheduled[0].kind != protocol.KindVideo ||
		!test.dispatch.scheduled[0].at.Equal(now.Add(time.Minute)) {
		t.Fatalf("scheduled wakes: %v", test.dispatch.scheduled)
	}

	// Once it is claimable again, the same job is served with its attempt intact.
	test.at = now.Add(time.Minute)
	retried := test.post(claim, videoToken, "").work(t)
	if retried.AttemptNumber != 1 || retried.SourceID != "source-1" {
		t.Fatalf("the retried claim: %+v", retried)
	}
}

func TestSettlesAClaimWhoseSpaceNoLongerExistsWith409(t *testing.T) {
	test := newHarness(t)

	test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)

	test.registry.spaceAuthorization = func() (*registry.Authorization, error) { return nil, nil }
	test.post(claim, videoToken, "").wantFailure(t, http.StatusConflict, "configuration_error")
	test.registry.spaceAuthorization = nil

	job := test.read(privateVideo)
	if job.Status != jobs.StatusFailed || job.FailureCode != protocol.FailureConfigurationError {
		t.Fatalf("the settled job: %+v", job)
	}
}

func TestSettlesACapabilityJobItCanNoLongerVerifyAtClaim(t *testing.T) {
	t.Run("a capability that no longer opens is an invariant failure", func(t *testing.T) {
		test := newHarness(t)

		test.put(v1Job, spaceToken, submission(t)).wantStatus(t, http.StatusAccepted)
		// The Space as the claim finds it: its policy, and no accepted key.
		test.registry.spaceAuthorization = func() (*registry.Authorization, error) {
			return &registry.Authorization{Policy: privatePolicy()}, nil
		}

		test.post(claim, videoToken, "").wantFailure(t, http.StatusConflict, "internal_invariant")
		failed := test.get(v1Job, spaceToken)
		failed.wantBody(t, `{"status":"failed","failure":{"code":"internal_invariant","action":"contact_operator"}}`)
	})

	t.Run("a capability that expired is a source expiry", func(t *testing.T) {
		test := newHarness(t)
		expiresAt := now.Add(time.Hour)
		// A job whose stored capability has run out although its retry window has not.
		if _, err := test.ledger.Submit(context.Background(), jobs.Submission{
			Identity:            privateVideo,
			SourceCapability:    issue(t, privateSpace, "source-1", "https://sources.example.com/private/a.mp4", now.Unix()-1),
			CapabilityExpiresAt: &expiresAt,
		}, now); err != nil {
			t.Fatalf("submit a job: %v", err)
		}

		test.post(claim, videoToken, "").wantFailure(t, http.StatusConflict, "source_expired")
		failed := test.get(v1Job, spaceToken)
		failed.wantBody(t, `{"status":"failed","failure":{"code":"source_expired","action":"renew_capability"}}`)

		events := test.logger.named("control.job.failed")
		if len(events) != 1 || events[0].level != telemetry.Info || events[0].event.FailureCode != "source_expired" {
			t.Fatalf("failure events: %+v", events)
		}
	})
}

func TestAnswersAFaultInTheLedgerDuringAnExecutorCallAsAGeneric500(t *testing.T) {
	test := newHarness(t)

	test.lifecycle.failClaim = true
	failed := test.post(claim, videoToken, "")
	failed.wantFailure(t, http.StatusInternalServerError, "internal_error")
}

// emptyStore is a media store with nothing under any prefix.
type emptyStore struct{}

func (emptyStore) List(context.Context, string, string) (purge.ObjectPage, error) {
	return purge.ObjectPage{}, nil
}

func (emptyStore) Delete(context.Context, []string) error { return nil }

// purgedEdge answers both edge purge requests as done.
type purgedEdge struct{}

func (purgedEdge) Do(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"success":true}`)),
	}, nil
}

func withLedgerPurge(t *testing.T) option {
	return func(test *harness) {
		sourcePurge, err := purge.New(purge.Config{
			Logger:             test.logger,
			Lifecycle:          test.ledger,
			Store:              emptyStore{},
			CloudflareZoneID:   "zone",
			CloudflareAPIToken: "token",
			EdgeBaseURL:        "https://edge.example.test",
			EdgeAuthToken:      videoToken,
			HTTP:               purgedEdge{},
		})
		if err != nil {
			t.Fatalf("build the purge: %v", err)
		}
		test.runtime.Purge = sourcePurge
	}
}

// Pins how many statements each job route sends Postgres, through the real
// registry and ledger on one recorded pool. A registry read is one statement;
// the rest is the job ledger's own transaction.
func TestSendsOneRegistryStatementPerRequest(t *testing.T) {
	test := newHarness(t, withLedgerPurge(t))
	ctx := context.Background()

	// The public Space takes v1 submissions here too, so it needs a key.
	if _, err := test.postgres.AddCapabilityKey(ctx, publicSpace, "key-1", capabilityKey()); err != nil {
		t.Fatalf("add a capability key: %v", err)
	}
	sourceCapability, err := protocol.IssueSourceCapability(protocol.SourceCapabilityClaims{
		SpaceID:   publicSpace,
		SourceID:  "source-1",
		Purpose:   protocol.PurposePreviewJob,
		Kind:      protocol.KindVideo,
		Locator:   "https://sources.example.com/source-1.mp4",
		IssuedAt:  now.Unix() - 60,
		ExpiresAt: now.Unix() + 3_600,
	}, "key-1", capabilityKey())
	if err != nil {
		t.Fatalf("issue a capability: %v", err)
	}

	const (
		v2Resource = "/v2/spaces/example-public/sources/media%2Fclip.mp4/previews/video"
		v1Resource = "/v1/spaces/example-public/sources/source-1/previews/video"
	)
	statements := map[string]int{}
	measure := func(route string, request func() answer) answer {
		t.Helper()

		test.queries.reset()
		response := request()
		if response.status < 200 || response.status > 299 {
			t.Fatalf("%s answered %d: %s", route, response.status, response.body)
		}
		// A token's usage write is sent after the response; let it land.
		test.postgres.Wait()
		statements[route] = test.queries.count()

		return response
	}

	measure("v2 submit, first use of the token", func() answer { return test.put(v2Resource, publicToken, "{}") })
	measure("v2 poll", func() answer { return test.get(v2Resource, publicToken) })
	measure("v1 submit", func() answer {
		return test.put(v1Resource, publicToken, `{"sourceCapability":"`+sourceCapability+`"}`)
	})
	measure("v1 poll", func() answer { return test.get(v1Resource, publicToken) })
	for range 2 {
		test.queries.reset()
		job := test.post(claim, videoToken, "").work(t)
		route := "claim, capability job"
		if job.SourceID == "media/clip.mp4" {
			route = "claim, s3 resolver job"
		}
		statements[route] = test.queries.count()
	}
	measure("v2 purge", func() answer {
		return test.post("/v2/spaces/example-public/sources/media%2Fclip.mp4/purge", publicToken, "")
	})

	want := map[string]int{
		// The authorization, the throttled usage write, and the ledger's transaction.
		"v2 submit, first use of the token": 6,
		"v2 poll":                           2,
		"v1 submit":                         5,
		"v1 poll":                           2,
		// The claim transaction (4), the Space read, and the resolver credential read.
		"claim, s3 resolver job": 6,
		"claim, capability job":  5,
		// The authorization, then the purge's lock, job deletion, and unlock.
		"v2 purge": 6,
	}
	if !reflect.DeepEqual(statements, want) {
		t.Fatalf("statements per route: %v, want %v", statements, want)
	}
}
