package protocol

import (
	"time"

	"shutter/internal/clock"
	"shutter/internal/schema"
)

// OptimizeInputType names what Control should optimize.
type OptimizeInputType string

const (
	// OptimizeResolved is a resolver source Control resolves itself.
	OptimizeResolved OptimizeInputType = "resolved"
	// OptimizeLocated is a source whose locator the Edge already verified (the v1 routes).
	OptimizeLocated OptimizeInputType = "located"
	// OptimizeMaster is a stored Master Preview.
	OptimizeMaster OptimizeInputType = "master"
)

// OptimizeInput is the input of one Image Optimization. Type says which fields apply.
type OptimizeInput struct {
	Type OptimizeInputType

	// ResolverID and Reference describe a resolved input.
	ResolverID string
	Reference  []string

	// SourceURL describes a located input.
	SourceURL string

	// SourceID and Kind describe a master input.
	SourceID string
	Kind     PreviewKind
}

// OptimizeRequest is the Edge asking Control for one Image Optimization.
type OptimizeRequest struct {
	SpaceID string
	Input   OptimizeInput
	Width   int64
	Quality int64
}

// ResolveRequest is a resolver reference the Edge wants presigned for Source Delivery.
type ResolveRequest struct {
	SpaceID    string
	ResolverID string
	Reference  []string
}

func readReference(parse *schema.Parse, value schema.Value, path schema.Path) []string {
	items := parse.Array(value, path, "")
	reference := make([]string, 0, len(items))
	for index, item := range items {
		reference = append(reference, readNonEmpty(parse, item, path.At(index)))
	}
	parse.MinItems(len(items), path, 1, "")

	return reference
}

func readOptimizeInput(parse *schema.Parse, value schema.Value, path schema.Path) OptimizeInput {
	kind := parse.Discriminator(
		value, path, "type",
		[]string{string(OptimizeResolved), string(OptimizeLocated), string(OptimizeMaster)},
		"",
	)
	if parse.Failed() {
		return OptimizeInput{}
	}

	fields := parse.Object(value, path, "")
	fields.Get("type")

	input := OptimizeInput{Type: OptimizeInputType(kind)}
	switch input.Type {
	case OptimizeResolved:
		input.ResolverID = readNonEmpty(parse, fields.Get("resolverId"), fields.At("resolverId"))
		input.Reference = readReference(parse, fields.Get("reference"), fields.At("reference"))
	case OptimizeLocated:
		input.SourceURL = readNonEmpty(parse, fields.Get("sourceUrl"), fields.At("sourceUrl"))
	default:
		input.SourceID = readNonEmpty(parse, fields.Get("sourceId"), fields.At("sourceId"))
		input.Kind = readPreviewKind(parse, fields.Get("kind"), fields.At("kind"), "")
	}
	fields.Strict()

	return input
}

// ParseOptimizeRequest reads the body of an internal optimize request.
func ParseOptimizeRequest(value schema.Value) (OptimizeRequest, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	request := OptimizeRequest{}
	request.SpaceID = readNonEmpty(parse, fields.Get("spaceId"), fields.At("spaceId"))
	request.Input = readOptimizeInput(parse, fields.Get("input"), fields.At("input"))
	request.Width = parse.Int(fields.Get("width"), fields.At("width"), "")
	parse.Above(request.Width, fields.At("width"), 0, "")
	request.Quality = parse.Int(fields.Get("quality"), fields.At("quality"), "")
	parse.AtLeast(request.Quality, fields.At("quality"), 1, "")
	parse.AtMost(request.Quality, fields.At("quality"), 100, "")
	fields.Strict()

	if err := wireError(parse, CodeRequestInvalid, "optimize request"); err != nil {
		return OptimizeRequest{}, err
	}

	return request, nil
}

// ParseResolveRequest reads the body of an internal resolve request.
func ParseResolveRequest(value schema.Value) (ResolveRequest, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	request := ResolveRequest{}
	request.SpaceID = readNonEmpty(parse, fields.Get("spaceId"), fields.At("spaceId"))
	request.ResolverID = readNonEmpty(parse, fields.Get("resolverId"), fields.At("resolverId"))
	request.Reference = readReference(parse, fields.Get("reference"), fields.At("reference"))
	fields.Strict()

	if err := wireError(parse, CodeRequestInvalid, "resolve request"); err != nil {
		return ResolveRequest{}, err
	}

	return request, nil
}

// MarshalResolveResponse writes the answer to a resolve request: the locator
// and the instant after which it must not be used.
func MarshalResolveResponse(locator string, expiresAt time.Time) ([]byte, error) {
	return MarshalJS(struct {
		Locator   string `json:"locator"`
		ExpiresAt string `json:"expiresAt"`
	}{locator, clock.ISO(expiresAt)})
}

// ExecutorClaimResponse is the claim Control hands an Executor.
type ExecutorClaimResponse struct {
	SpaceID              string
	SourceID             string
	Kind                 PreviewKind
	Locator              string
	OutputKey            string
	ProcessingToken      string
	ExecutionCycle       int64
	AttemptNumber        int64
	AllowedSourceOrigins []SourceOriginRule
}

// MarshalJSON writes the claim's wire object, which ParseExecutorClaim reads.
func (claim ExecutorClaimResponse) MarshalJSON() ([]byte, error) {
	origins := claim.AllowedSourceOrigins
	if origins == nil {
		origins = []SourceOriginRule{}
	}

	return MarshalJS(struct {
		SpaceID              string             `json:"spaceId"`
		SourceID             string             `json:"sourceId"`
		Kind                 PreviewKind        `json:"kind"`
		Locator              string             `json:"locator"`
		OutputKey            string             `json:"outputKey"`
		ProcessingToken      string             `json:"processingToken"`
		ExecutionCycle       int64              `json:"executionCycle"`
		AttemptNumber        int64              `json:"attemptNumber"`
		AllowedSourceOrigins []SourceOriginRule `json:"allowedSourceOrigins"`
	}{
		claim.SpaceID, claim.SourceID, claim.Kind, claim.Locator, claim.OutputKey,
		claim.ProcessingToken, claim.ExecutionCycle, claim.AttemptNumber, origins,
	})
}

// OperationalErrorType names a failure for the log without any of its detail:
// one of a small set of class names, never an error's message. It is the Go
// counterpart of the TypeScript services logging an error's constructor name.
func OperationalErrorType(err error) string {
	return operationalErrorType(err)
}
