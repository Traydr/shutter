package protocol

import "shutter/internal/schema"

// JobStatus is a Preview Job's state as the API reports it.
type JobStatus string

const (
	JobPending    JobStatus = "pending"
	JobProcessing JobStatus = "processing"
	JobReady      JobStatus = "ready"
	JobFailed     JobStatus = "failed"
)

// MasterPreviewFormat is the one format a Master Preview is stored in.
const MasterPreviewFormat = "webp"

// failureActions says what an application should do about each failure code.
var failureActions = map[FailureCode]string{
	FailureSourceExpired:        "renew_capability",
	FailureAttemptsExhausted:    "retry",
	FailureSourceMissing:        "replace_source",
	FailureUnsupportedMedia:     "replace_source",
	FailureSourceTooLarge:       "replace_source",
	FailureSourceCorrupt:        "replace_source",
	FailurePDFPasswordProtected: "replace_source",
	FailureConfigurationError:   "contact_operator",
	FailureInternalInvariant:    "contact_operator",
}

// FailureAction returns what an application should do about a failure code, and
// false for a code that is not a Preview Job failure code.
func FailureAction(code FailureCode) (string, bool) {
	action, known := failureActions[code]

	return action, known
}

// IsJobFailureCode reports a stable Preview Job failure code.
func IsJobFailureCode(code string) bool {
	_, known := failureActions[FailureCode(code)]

	return known
}

// JobRepresentation is a Preview Job as the API answers with it. Build one with
// ActiveJob, ReadyJob, or FailedJob.
type JobRepresentation struct {
	Status JobStatus

	// SourceID through Height describe the Master Preview of a ready job.
	SourceID string
	Kind     PreviewKind
	Width    int64
	Height   int64

	// FailureCode is set for a failed job.
	FailureCode FailureCode
}

// ActiveJob represents a pending or processing job.
func ActiveJob(status JobStatus) JobRepresentation {
	return JobRepresentation{Status: status}
}

// ReadyJob represents a job whose Master Preview is stored.
func ReadyJob(sourceID string, kind PreviewKind, width int64, height int64) JobRepresentation {
	return JobRepresentation{Status: JobReady, SourceID: sourceID, Kind: kind, Width: width, Height: height}
}

// FailedJob represents a failed job. A code that is not a Preview Job failure
// code is reported as internal_invariant.
func FailedJob(code FailureCode) JobRepresentation {
	if _, known := failureActions[code]; !known {
		code = FailureInternalInvariant
	}

	return JobRepresentation{Status: JobFailed, FailureCode: code}
}

// Active reports a job that has not settled yet.
func (job JobRepresentation) Active() bool {
	return job.Status == JobPending || job.Status == JobProcessing
}

// MarshalJSON writes the representation's wire object for its status.
func (job JobRepresentation) MarshalJSON() ([]byte, error) {
	type master struct {
		SourceID string      `json:"sourceId"`
		Kind     PreviewKind `json:"kind"`
		Width    int64       `json:"width"`
		Height   int64       `json:"height"`
		Format   string      `json:"format"`
	}
	type failure struct {
		Code   FailureCode `json:"code"`
		Action string      `json:"action"`
	}

	switch job.Status {
	case JobReady:
		return MarshalJS(struct {
			Status JobStatus `json:"status"`
			Master master    `json:"master"`
		}{job.Status, master{job.SourceID, job.Kind, job.Width, job.Height, MasterPreviewFormat}})
	case JobFailed:
		return MarshalJS(struct {
			Status  JobStatus `json:"status"`
			Failure failure   `json:"failure"`
		}{job.Status, failure{job.FailureCode, failureActions[job.FailureCode]}})
	default:
		return MarshalJS(struct {
			Status JobStatus `json:"status"`
		}{job.Status})
	}
}

// wireError builds the protocol error for the first issue of a wire document.
func wireError(parse *schema.Parse, code ErrorCode, label string) error {
	if issue := parse.Issue(); issue != nil {
		return Refuse(code, label+": "+issue.Message)
	}

	return nil
}

func readNonEmpty(parse *schema.Parse, value schema.Value, path schema.Path) string {
	text := parse.String(value, path, "")
	parse.MinLength(text, path, 1, "")

	return text
}

func readPreviewKind(parse *schema.Parse, value schema.Value, path schema.Path, custom string) PreviewKind {
	return PreviewKind(parse.Enum(value, path, []string{string(KindVideo), string(KindPDF)}, custom))
}

// ParsePreviewJobSubmission reads a v1 submission and returns its Source Capability.
func ParsePreviewJobSubmission(value schema.Value) (string, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")
	sourceCapability := readNonEmpty(parse, fields.Get("sourceCapability"), fields.At("sourceCapability"))
	fields.Strict()

	return sourceCapability, wireError(parse, CodeSubmissionInvalid, "job submission")
}

// ParsePreviewJobSubmissionV2 reads a v2 submission, which names its resolver
// source in the URL and carries nothing in the body.
func ParsePreviewJobSubmissionV2(value schema.Value) error {
	parse := &schema.Parse{}
	parse.Object(value, nil, "").Strict()

	return wireError(parse, CodeSubmissionInvalid, "v2 submission")
}

// ParseExecutorHeartbeatRequest reads a heartbeat and returns its processing token.
func ParseExecutorHeartbeatRequest(value schema.Value) (string, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")
	processingToken := readNonEmpty(parse, fields.Get("processingToken"), fields.At("processingToken"))
	fields.Strict()

	return processingToken, wireError(parse, CodeRequestInvalid, "executor heartbeat")
}

// ExecutorCompleteRequest is what an Executor reports for a finished attempt.
type ExecutorCompleteRequest struct {
	ProcessingToken string
	MasterKey       string
	Width           int64
	Height          int64
	ObjectETag      string
}

// ParseExecutorCompleteRequest reads a completion report.
func ParseExecutorCompleteRequest(value schema.Value) (ExecutorCompleteRequest, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	request := ExecutorCompleteRequest{}
	request.ProcessingToken = readNonEmpty(parse, fields.Get("processingToken"), fields.At("processingToken"))
	request.MasterKey = readNonEmpty(parse, fields.Get("masterKey"), fields.At("masterKey"))
	request.Width = parse.Int(fields.Get("width"), fields.At("width"), "")
	request.Height = parse.Int(fields.Get("height"), fields.At("height"), "")
	parse.Literal(fields.Get("format"), fields.At("format"), MasterPreviewFormat, "format must be webp")
	request.ObjectETag = parse.String(fields.Get("objectEtag"), fields.At("objectEtag"), "")
	fields.Strict()

	if err := wireError(parse, CodeRequestInvalid, "executor completion"); err != nil {
		return ExecutorCompleteRequest{}, err
	}

	return request, nil
}

// ExecutorFailRequest is what an Executor reports for a failed attempt.
type ExecutorFailRequest struct {
	ProcessingToken string
	Retryable       bool
	// Code is empty when the Executor named none.
	Code FailureCode
}

// ParseExecutorFailRequest reads a failure report.
func ParseExecutorFailRequest(value schema.Value) (ExecutorFailRequest, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")

	request := ExecutorFailRequest{}
	request.ProcessingToken = readNonEmpty(parse, fields.Get("processingToken"), fields.At("processingToken"))
	request.Retryable = parse.Bool(fields.Get("retryable"), fields.At("retryable"), "")
	if code, present := parse.OptionalString(fields.Get("code"), fields.At("code"), ""); present {
		if !IsJobFailureCode(code) {
			parse.Custom(fields.At("code"), "failure code is not recognized")
		}
		request.Code = FailureCode(code)
	}
	fields.Strict()

	if err := wireError(parse, CodeRequestInvalid, "executor failure"); err != nil {
		return ExecutorFailRequest{}, err
	}

	return request, nil
}

// ParseExecutorWakeReply reads the body of a 200 answer to an Executor wake.
// Unknown fields are ignored, so an Executor may add to its reply.
func ParseExecutorWakeReply(value schema.Value) (InvocationResult, error) {
	parse := &schema.Parse{}
	fields := parse.Object(value, nil, "")
	result := parse.Enum(fields.Get("result"), fields.At("result"), []string{string(ResultProcessed), string(ResultIdle)}, "")

	return InvocationResult(result), wireError(parse, CodeRequestInvalid, "executor wake reply")
}
