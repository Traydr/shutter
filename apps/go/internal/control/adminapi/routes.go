package adminapi

import (
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"shutter/internal/adminwire"
	"shutter/internal/control"
	"shutter/internal/protocol"
	"shutter/internal/registry"
)

// The `/v1/admin` JSON routes: what the admin application (and any operator
// script) uses to manage the Space Registry. One machine credential guards
// them; the operator login lives in the admin application, not here.
//
// Two rules carry over from the HTML admin these routes replaced. A
// credential's secret is answered from the mutation result alone, with no
// registry read after the commit, so a failing read can never lose a token that
// was already stored. And a resolver test reports the resolved location by host only.

// maxBodyBytes is the longest request body an admin route accepts.
const maxBodyBytes = 32 * 1024

// tokenIDPattern is an API token identifier as a route carries it.
var tokenIDPattern = regexp.MustCompile(`^[1-9]\d{0,15}$`)

// api is the admin routes bound to their runtime.
type api struct {
	runtime Runtime
}

// respond answers 2xx with a body an adminwire marshaller wrote. The bytes are
// sent as written, so the response is exactly what the wire package pins.
func respond(status int, body []byte, err error) (control.Response, error) {
	if err != nil {
		return control.Response{}, err
	}

	return control.Response{
		Status: status,
		Header: http.Header{"Content-Type": {"application/json"}},
		Body:   body,
	}.NoStore(), nil
}

// optional calls a runtime function that may be nil; "" means not configured.
func optional(read func() string) string {
	if read == nil {
		return ""
	}

	return read()
}

// problemFor is the one mapping from a rejected operation to a problem.
// Anything it does not name is a defect and is answered 500 by the router,
// never with a retryable status.
func problemFor(request *control.Request, cause error) (control.Response, bool) {
	var wire *adminwire.Error
	if errors.As(cause, &wire) {
		return request.ProblemDetail(control.ProblemRequestInvalid, wire.Message), true
	}

	var policy *protocol.PolicyError
	if errors.As(cause, &policy) {
		return request.ProblemDetail(control.ProblemRequestInvalid, policy.Message), true
	}

	// The body errors' messages describe the request's form and repeat none of it.
	if errors.Is(cause, control.ErrContentType) {
		return request.ProblemDetail(control.ProblemRequestInvalid, control.ErrContentType.Error()), true
	}
	if errors.Is(cause, control.ErrBodyInvalid) {
		return request.ProblemDetail(control.ProblemRequestInvalid, control.ErrBodyInvalid.Error()), true
	}

	var refused *registry.Error
	if errors.As(cause, &refused) {
		switch refused.Code {
		case registry.CodeConflict:
			return request.ProblemDetail(control.ProblemConflict, refused.Message), true
		case registry.CodeInvalid:
			return request.ProblemDetail(control.ProblemRequestInvalid, refused.Message), true
		case registry.CodeNotFound:
			return request.ProblemDetail(control.ProblemNotFound, refused.Message), true
		case registry.CodeUnavailable:
			return request.Problem(control.ProblemServiceUnavailable), true
		}
	}

	return control.Response{}, false
}

func notFound(message string) error {
	return &registry.Error{Code: registry.CodeNotFound, Message: message}
}

// existingSpace reads a Space of any status, or refuses with the not-found problem.
func (admin api) existingSpace(request *control.Request, spaceID string) (registry.SpaceRecord, error) {
	space, err := admin.runtime.Registry.Space(request.Context(), spaceID)
	if err != nil {
		return registry.SpaceRecord{}, err
	}
	if space == nil {
		return registry.SpaceRecord{}, notFound("the Space does not exist")
	}

	return *space, nil
}

// tokenIDParam reads the token identifier of a route. The value is read as
// JavaScript reads a number, so both services name the same token for the
// same path.
func tokenIDParam(value string) (int64, error) {
	if !tokenIDPattern.MatchString(value) {
		return 0, &adminwire.Error{Message: "the token identifier must be a positive integer"}
	}

	return jsInteger(value), nil
}

// jsInteger reads a run of at most sixteen digits as JavaScript's Number does:
// through a double, which rounds the few values above 2^53.
func jsInteger(digits string) int64 {
	number, _ := strconv.ParseFloat(digits, 64)

	return int64(number)
}

func coverageSpaces(spaces []registry.SpaceRecord) []control.CoverageSpace {
	covered := make([]control.CoverageSpace, len(spaces))
	for index, space := range spaces {
		covered[index] = control.CoverageSpace{
			Active:               space.Status == registry.StatusActive,
			AllowedSourceOrigins: space.Policy.AllowedSourceOrigins,
		}
	}

	return covered
}

func coverageWire(coverage control.DeploymentCoverage) adminwire.DeploymentCoverage {
	return adminwire.DeploymentCoverage{
		DerivedValue:     coverage.DerivedValue,
		Uncovered:        coverage.Uncovered,
		MediaStoreSource: coverage.MediaStoreSource,
	}
}

func (admin api) overview(request *control.Request) (control.Response, error) {
	ctx := request.Context()

	spaces, err := admin.runtime.Registry.ListSpaces(ctx)
	if err != nil {
		return control.Response{}, err
	}
	generation, err := admin.runtime.Registry.Generation(ctx)
	if err != nil {
		return control.Response{}, err
	}

	overview := adminwire.Overview{
		Generation: generation,
		Spaces:     spaces,
		Coverage: coverageWire(control.Coverage(
			coverageSpaces(spaces),
			optional(admin.runtime.ImgproxyAllowedSources),
			optional(admin.runtime.MediaStoreSource),
		)),
		EdgeBaseURL: optional(admin.runtime.EdgeBaseURL),
	}
	if admin.runtime.EdgeRefresh != nil {
		if refresh, reported := admin.runtime.EdgeRefresh.Latest(); reported {
			overview.EdgeRefresh = &adminwire.EdgeRefresh{Generation: refresh.Generation, RefreshedAt: refresh.RefreshedAt}
		}
	}

	body, err := adminwire.MarshalOverview(overview)

	return respond(http.StatusOK, body, err)
}

func (admin api) spaceMutation(status int, mutation registry.Mutation[registry.SpaceRecord], err error) (control.Response, error) {
	if err != nil {
		return control.Response{}, err
	}

	body, err := adminwire.MarshalSpaceMutation(mutation)

	return respond(status, body, err)
}

func (admin api) createSpace(request *control.Request) (control.Response, error) {
	document, err := request.JSON()
	if err != nil {
		return control.Response{}, err
	}
	policy, err := adminwire.ParseCreateSpaceRequest(document)
	if err != nil {
		return control.Response{}, err
	}

	created, err := admin.runtime.Registry.CreateSpace(request.Context(), policy, nil)

	return admin.spaceMutation(http.StatusCreated, created, err)
}

func (admin api) space(request *control.Request) (control.Response, error) {
	ctx := request.Context()
	spaceID := request.Param("spaceId")
	stored := admin.runtime.Registry

	space, err := admin.existingSpace(request, spaceID)
	if err != nil {
		return control.Response{}, err
	}
	generation, err := stored.Generation(ctx)
	if err != nil {
		return control.Response{}, err
	}
	apiTokens, err := stored.ListAPITokens(ctx, spaceID)
	if err != nil {
		return control.Response{}, err
	}
	capabilityKeys, err := stored.ListCapabilityKeys(ctx, spaceID)
	if err != nil {
		return control.Response{}, err
	}
	resolverCredentials, err := stored.ListResolverCredentials(ctx, spaceID)
	if err != nil {
		return control.Response{}, err
	}

	body, err := adminwire.MarshalSpaceDetail(adminwire.SpaceDetail{
		Generation:          generation.Generation,
		Space:               space,
		APITokens:           apiTokens,
		CapabilityKeys:      capabilityKeys,
		ResolverCredentials: resolverCredentials,
		// One Space's coverage counts its own origins, never the Media Store prefix.
		Coverage: coverageWire(control.Coverage(
			coverageSpaces([]registry.SpaceRecord{space}),
			optional(admin.runtime.ImgproxyAllowedSources),
			"",
		)),
		EdgeBaseURL: optional(admin.runtime.EdgeBaseURL),
	})

	return respond(http.StatusOK, body, err)
}

func (admin api) updatePolicy(request *control.Request) (control.Response, error) {
	document, err := request.JSON()
	if err != nil {
		return control.Response{}, err
	}
	// Resolvers are absent on purpose: the registry keeps the stored list under its lock.
	update, err := adminwire.ParseUpdateSpacePolicyRequest(document)
	if err != nil {
		return control.Response{}, err
	}

	edited, err := admin.runtime.Registry.EditSpace(request.Context(), request.Param("spaceId"), update)

	return admin.spaceMutation(http.StatusOK, edited, err)
}

func (admin api) decommission(request *control.Request) (control.Response, error) {
	decommissioned, err := admin.runtime.Registry.DecommissionSpace(request.Context(), request.Param("spaceId"))

	return admin.spaceMutation(http.StatusOK, decommissioned, err)
}

// resolverChange is the registry change a resolver request asks for. The
// credential names the resolver in the body; the registry refuses a body whose
// resolver differs from the route's.
func resolverChange(resolverID string, request adminwire.ResolverRequest, create bool) registry.ResolverChange {
	resolver := request.Resolver
	change := registry.ResolverChange{ResolverID: resolverID, Resolver: &resolver, Create: create}
	if request.Credential != nil {
		change.Credential = &registry.ResolverCredentialInput{
			ResolverID:      request.Resolver.ID,
			AccessKeyID:     request.Credential.AccessKeyID,
			SecretAccessKey: request.Credential.SecretAccessKey,
		}
	}

	return change
}

func (admin api) resolverRequest(request *control.Request) (adminwire.ResolverRequest, error) {
	document, err := request.JSON()
	if err != nil {
		return adminwire.ResolverRequest{}, err
	}

	return adminwire.ParseResolverRequest(document)
}

func (admin api) createResolver(request *control.Request) (control.Response, error) {
	parsed, err := admin.resolverRequest(request)
	if err != nil {
		return control.Response{}, err
	}

	change := resolverChange(parsed.Resolver.ID, parsed, true)
	edited, err := admin.runtime.Registry.EditResolver(request.Context(), request.Param("spaceId"), change)

	return admin.spaceMutation(http.StatusCreated, edited, err)
}

func (admin api) replaceResolver(request *control.Request) (control.Response, error) {
	parsed, err := admin.resolverRequest(request)
	if err != nil {
		return control.Response{}, err
	}

	change := resolverChange(request.Param("resolverId"), parsed, false)
	edited, err := admin.runtime.Registry.EditResolver(request.Context(), request.Param("spaceId"), change)

	return admin.spaceMutation(http.StatusOK, edited, err)
}

func (admin api) removeResolver(request *control.Request) (control.Response, error) {
	change := registry.ResolverChange{ResolverID: request.Param("resolverId")}
	edited, err := admin.runtime.Registry.EditResolver(request.Context(), request.Param("spaceId"), change)

	return admin.spaceMutation(http.StatusOK, edited, err)
}

func (admin api) resolverTest(request *control.Request) (control.Response, error) {
	document, err := request.JSON()
	if err != nil {
		return control.Response{}, err
	}
	reference, err := adminwire.ParseTestResolverRequest(document)
	if err != nil {
		return control.Response{}, err
	}

	resolverID := request.Param("resolverId")
	space, err := admin.existingSpace(request, request.Param("spaceId"))
	if err != nil {
		return control.Response{}, err
	}
	if _, found := space.Policy.ResolverNamed(resolverID); !found {
		return control.Response{}, notFound("the resolver does not exist")
	}

	result, err := admin.runtime.testResolver(request.Context(), space, resolverID, reference)
	if err != nil {
		return control.Response{}, err
	}
	body, err := adminwire.MarshalResolverTestResult(result)

	return respond(http.StatusOK, body, err)
}

func (admin api) issueAPIToken(request *control.Request) (control.Response, error) {
	document, err := request.JSON()
	if err != nil {
		return control.Response{}, err
	}
	label, err := adminwire.ParseIssueAPITokenRequest(document)
	if err != nil {
		return control.Response{}, err
	}

	issued, err := admin.runtime.Registry.IssueAPIToken(request.Context(), request.Param("spaceId"), label, nil)
	if err != nil {
		return control.Response{}, err
	}
	// The secret is answered from the mutation alone: no read follows the commit.
	body, err := adminwire.MarshalIssuedAPIToken(issued)

	return respond(http.StatusCreated, body, err)
}

func (admin api) revokeAPIToken(request *control.Request) (control.Response, error) {
	tokenID, err := tokenIDParam(request.Param("tokenId"))
	if err != nil {
		return control.Response{}, err
	}

	revoked, err := admin.runtime.Registry.RevokeAPIToken(request.Context(), request.Param("spaceId"), tokenID)
	if err != nil {
		return control.Response{}, err
	}
	body, err := adminwire.MarshalAPITokenMutation(revoked)

	return respond(http.StatusOK, body, err)
}

func (admin api) addCapabilityKey(request *control.Request) (control.Response, error) {
	document, err := request.JSON()
	if err != nil {
		return control.Response{}, err
	}
	keyID, err := adminwire.ParseAddCapabilityKeyRequest(document)
	if err != nil {
		return control.Response{}, err
	}

	issued, err := admin.runtime.Registry.AddCapabilityKey(request.Context(), request.Param("spaceId"), keyID, nil)
	if err != nil {
		return control.Response{}, err
	}
	// The secret is answered from the mutation alone: no read follows the commit.
	body, err := adminwire.MarshalIssuedCapabilityKey(issued)

	return respond(http.StatusCreated, body, err)
}

func (admin api) disableCapabilityKey(request *control.Request) (control.Response, error) {
	disabled, err := admin.runtime.Registry.DisableCapabilityKey(request.Context(), request.Param("spaceId"), request.Param("keyId"))
	if err != nil {
		return control.Response{}, err
	}
	body, err := adminwire.MarshalCapabilityKeyMutation(disabled)

	return respond(http.StatusOK, body, err)
}

// register adds the admin routes as one group: every request at or under
// `/v1/admin` passes the token check, then the registry check, then the body
// limit, before any handler or the not-found answer.
func register(router *control.Router, runtime Runtime) {
	admin := api{runtime: runtime}
	prefix := protocol.RouteAdminOverview[:strings.LastIndex(protocol.RouteAdminOverview, "/")]

	group := router.Group(prefix)
	group.Guard(func(request *control.Request) (control.Response, bool) {
		if !request.BearerMatches(optional(runtime.Token)) {
			return request.Problem(control.ProblemUnauthorized), true
		}
		if runtime.Registry == nil {
			return request.Problem(control.ProblemServiceUnavailable), true
		}

		return control.Response{}, false
	})
	group.LimitBody(maxBodyBytes, func(request *control.Request) control.Response {
		return request.Problem(control.ProblemPayloadTooLarge)
	})
	// Every handler may return an error; the mapping from cause to problem
	// happens once here.
	group.OnError(problemFor)

	group.Handle(http.MethodGet, protocol.RouteAdminOverview, admin.overview)
	group.Handle(http.MethodPost, protocol.RouteAdminSpaces, admin.createSpace)
	group.Handle(http.MethodGet, protocol.RouteAdminSpace, admin.space)
	group.Handle(http.MethodPut, protocol.RouteAdminSpacePolicy, admin.updatePolicy)
	group.Handle(http.MethodPost, protocol.RouteAdminSpaceDecommission, admin.decommission)
	group.Handle(http.MethodPost, protocol.RouteAdminResolvers, admin.createResolver)
	group.Handle(http.MethodPut, protocol.RouteAdminResolver, admin.replaceResolver)
	group.Handle(http.MethodDelete, protocol.RouteAdminResolver, admin.removeResolver)
	group.Handle(http.MethodPost, protocol.RouteAdminResolverTest, admin.resolverTest)
	group.Handle(http.MethodPost, protocol.RouteAdminAPITokens, admin.issueAPIToken)
	group.Handle(http.MethodPost, protocol.RouteAdminAPITokenRevoke, admin.revokeAPIToken)
	group.Handle(http.MethodPost, protocol.RouteAdminCapabilityKeys, admin.addCapabilityKey)
	group.Handle(http.MethodPost, protocol.RouteAdminCapabilityKeyDisable, admin.disableCapabilityKey)
	group.Fallback(func(request *control.Request) (control.Response, error) {
		return request.Problem(control.ProblemNotFound), nil
	})
}
