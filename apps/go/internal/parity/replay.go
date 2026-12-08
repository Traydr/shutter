package parity

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"shutter/internal/protocol"
)

// Harness is the Control a scenario is replayed against, and the hooks the
// replay needs into it.
type Harness struct {
	// Handlers serves each app of the scenario's config, by name. The replay
	// puts each behind its own loopback server.
	Handlers map[string]http.Handler

	// Addresses names a server that is already listening ("127.0.0.1:port")
	// for an app, instead of a handler: use it to replay against the server
	// the service itself would start, with its own limits and timeouts.
	Addresses map[string]string

	// SetTime moves the clock every app reads. It is called with a step's
	// instant before the step is sent. The scenario's answers depend on it:
	// leave it nil only for a handler that never reads a clock.
	SetTime func(time.Time)

	// Settle returns once the work a request left running after its response
	// has finished (the write that records an API token's last use, for one).
	// It is called after every step, so the next step sees the write.
	Settle func()

	// Skip names steps that are not sent, each with the reason: a deviation
	// the Go Control makes on purpose. A name that is not a step is an error,
	// so a skip cannot outlive the step it was written for.
	Skip map[string]string

	// MaxMismatches stops the replay once that many steps have differed. Zero
	// replays every step, which is the default: one early difference often
	// explains many later ones, but not always.
	MaxMismatches int

	// Timeout bounds one step, from connecting to the last byte of the
	// answer. Zero means thirty seconds.
	Timeout time.Duration
}

// Mismatch is one step whose answer differed.
type Mismatch struct {
	// Index is the step's position in the scenario, from zero.
	Index int
	// Step is the step's name.
	Step string
	// Request is the request line and the app it was sent to.
	Request string
	// Problems says each way the answer differed, one per line or block.
	Problems []string
}

func (mismatch Mismatch) String() string {
	var text strings.Builder
	fmt.Fprintf(&text, "step %d %q (%s):", mismatch.Index, mismatch.Step, mismatch.Request)
	for _, problem := range mismatch.Problems {
		text.WriteString("\n  ")
		text.WriteString(strings.ReplaceAll(problem, "\n", "\n  "))
	}

	return text.String()
}

// Report is the outcome of a replay.
type Report struct {
	// Replayed counts the steps that were sent.
	Replayed int
	// Skipped lists the steps the harness asked to skip, in scenario order.
	Skipped []string
	// Mismatches lists the steps whose answers differed, in scenario order.
	Mismatches []Mismatch
	// Stopped is true when the replay ended at [Harness.MaxMismatches] with
	// steps still unsent.
	Stopped bool
}

// TB is the part of testing.TB a replay reports through.
type TB interface {
	Helper()
	Logf(format string, arguments ...any)
	Errorf(format string, arguments ...any)
	Fatalf(format string, arguments ...any)
}

// Replay sends every step to the harness and fails the test once for each
// step whose answer differs from the recording, naming the step and showing
// where the answer differs. It keeps going after a difference, so one run
// shows every difference, unless [Harness.MaxMismatches] says otherwise.
func (scenario Scenario) Replay(t TB, harness Harness) {
	t.Helper()

	report, err := scenario.Run(harness)
	if err != nil {
		t.Fatalf("the scenario could not be replayed: %v", err)
		return
	}
	for _, name := range report.Skipped {
		t.Logf("skipped %q: %s", name, harness.Skip[name])
	}
	for _, mismatch := range report.Mismatches {
		t.Errorf("%s", mismatch)
	}
	if report.Stopped {
		t.Errorf("stopped after %d differing steps; %d of %d steps were sent",
			len(report.Mismatches), report.Replayed, len(scenario.Steps))
	}
}

// Run replays the scenario and returns what differed. The error is for a
// replay that could not be carried out at all (an app the harness does not
// serve, a skip that names no step); differences are in the report.
func (scenario Scenario) Run(harness Harness) (Report, error) {
	if err := scenario.Validate(); err != nil {
		return Report{}, err
	}

	names := map[string]bool{}
	for _, step := range scenario.Steps {
		names[step.Name] = true
	}
	for name := range harness.Skip {
		if !names[name] {
			return Report{}, fmt.Errorf("the harness skips %q, which is not a step", name)
		}
	}

	addresses := map[string]string{}
	for _, step := range scenario.Steps {
		if _, known := addresses[step.App]; known {
			continue
		}
		if address, ok := harness.Addresses[step.App]; ok {
			addresses[step.App] = address
			continue
		}
		handler, ok := harness.Handlers[step.App]
		if !ok {
			return Report{}, fmt.Errorf("the harness serves no app named %q", step.App)
		}
		server := httptest.NewServer(handler)
		defer server.Close()
		addresses[step.App] = server.Listener.Addr().String()
	}

	timeout := harness.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	run := replay{
		scenario:  scenario,
		harness:   harness,
		addresses: addresses,
		timeout:   timeout,
		ignored:   map[string]bool{},
		bound:     map[string]string{},
	}
	for _, name := range scenario.Config.IgnoredResponseHeaders {
		run.ignored[strings.ToLower(name)] = true
	}

	var report Report
	for index, step := range scenario.Steps {
		if harness.MaxMismatches > 0 && len(report.Mismatches) >= harness.MaxMismatches {
			report.Stopped = true
			break
		}
		if _, skipped := harness.Skip[step.Name]; skipped {
			report.Skipped = append(report.Skipped, step.Name)
			continue
		}

		problems := run.step(step)
		report.Replayed++
		if len(problems) > 0 {
			report.Mismatches = append(report.Mismatches, Mismatch{
				Index:    index,
				Step:     step.Name,
				Request:  fmt.Sprintf("%s %s on %s", step.Request.Method, step.Request.Target, step.App),
				Problems: problems,
			})
		}
	}

	return report, nil
}

// replay is the state one run carries from step to step.
type replay struct {
	scenario  Scenario
	harness   Harness
	addresses map[string]string
	timeout   time.Duration
	ignored   map[string]bool
	// bound holds the variables captured or minted so far.
	bound map[string]string
}

// substitute fills a template in from the bound variables.
func (run *replay) substitute(template string) (string, error) {
	var missing []string
	filled := templateVariable.ReplaceAllStringFunc(template, func(placeholder string) string {
		name := placeholder[2 : len(placeholder)-2]
		value, ok := run.bound[name]
		if !ok {
			missing = append(missing, name)
		}

		return value
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("{{%s}} is not bound: the step that captures it did not get that far", strings.Join(missing, "}}, {{"))
	}

	return filled, nil
}

// tamper changes the first character of a capability's ciphertext segment, so
// the envelope stays well-formed and its authentication tag no longer holds.
func tamper(capability string) (string, error) {
	segments := strings.Split(capability, ".")
	if len(segments) != 4 || segments[3] == "" {
		return "", errors.New("an issued capability does not have four segments")
	}
	replacement := "A"
	if strings.HasPrefix(segments[3], "A") {
		replacement = "B"
	}
	segments[3] = replacement + segments[3][1:]

	return strings.Join(segments, "."), nil
}

func (run *replay) mint(mint Mint) error {
	keyText, err := run.substitute(mint.Key)
	if err != nil {
		return err
	}
	key, err := protocol.DecodeCapabilityKey(keyText)
	if err != nil {
		return fmt.Errorf("the key is not usable: %w", err)
	}
	capability, err := protocol.IssueSourceCapability(protocol.SourceCapabilityClaims{
		SpaceID:   mint.Claims.SpaceID,
		SourceID:  mint.Claims.SourceID,
		Purpose:   protocol.CapabilityPurpose(mint.Claims.Purpose),
		IssuedAt:  mint.Claims.IssuedAt,
		ExpiresAt: mint.Claims.ExpiresAt,
		Locator:   mint.Claims.Locator,
		Kind:      protocol.PreviewKind(mint.Claims.Kind),
	}, mint.KeyID, key)
	if err != nil {
		return err
	}
	if mint.Tamper {
		if capability, err = tamper(capability); err != nil {
			return err
		}
	}
	run.bound[mint.Variable] = capability

	return nil
}

// wire renders a request exactly as it is sent.
func (run *replay) wire(request Request) ([]byte, error) {
	target, err := run.substitute(request.Target)
	if err != nil {
		return nil, err
	}

	var wire bytes.Buffer
	fmt.Fprintf(&wire, "%s %s HTTP/1.1\r\nhost: %s\r\nconnection: close\r\n", request.Method, target, run.scenario.Config.Host)
	for _, header := range request.Headers {
		value, err := run.substitute(header[1])
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&wire, "%s: %s\r\n", header[0], value)
	}
	if request.Body == nil {
		wire.WriteString("\r\n")

		return wire.Bytes(), nil
	}

	body, err := run.substitute(*request.Body)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(&wire, "content-length: %d\r\n\r\n", len(body)+request.BodyPadding)
	wire.WriteString(body)
	wire.WriteString(strings.Repeat(" ", request.BodyPadding))

	return wire.Bytes(), nil
}

// answer is what came back for a step.
type answer struct {
	status int
	// headers maps each lower-case name to its values joined with ", ".
	headers map[string]string
	body    []byte
}

// exchange sends one request on its own connection and reads the answer.
func exchange(address string, wire []byte, method string, timeout time.Duration) (answer, error) {
	connection, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		return answer{}, err
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(timeout)); err != nil {
		return answer{}, err
	}

	// A server may answer and close before it has read the whole request (a
	// refused credential on a large body). The answer is still there to be
	// read, so a failed write is not the end of the exchange.
	_, _ = connection.Write(wire)

	response, err := http.ReadResponse(bufio.NewReader(connection), &http.Request{Method: method})
	if err != nil {
		return answer{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return answer{}, err
	}

	headers := make(map[string]string, len(response.Header))
	for name, values := range response.Header {
		headers[strings.ToLower(name)] = strings.Join(values, ", ")
	}

	return answer{status: response.StatusCode, headers: headers, body: body}, nil
}

// step replays one step and returns each way its answer differed.
func (run *replay) step(step Step) []string {
	if run.harness.SetTime != nil {
		run.harness.SetTime(step.At)
	}
	for _, mint := range step.Mint {
		if err := run.mint(mint); err != nil {
			return []string{fmt.Sprintf("not sent: capability %s could not be issued: %v", mint.Variable, err)}
		}
	}
	wire, err := run.wire(step.Request)
	if err != nil {
		return []string{fmt.Sprintf("not sent: %v", err)}
	}

	got, err := exchange(run.addresses[step.App], wire, step.Request.Method, run.timeout)
	if run.harness.Settle != nil {
		run.harness.Settle()
	}
	if err != nil {
		return []string{fmt.Sprintf("no answer: %v", err)}
	}

	return run.compare(step, got)
}

// replacement is a captured value's place in the body that came back.
type replacement struct {
	scalar   scalar
	variable string
}

// compare holds an answer against the recording.
func (run *replay) compare(step Step, got answer) []string {
	var problems []string
	problem := func(format string, arguments ...any) {
		problems = append(problems, fmt.Sprintf(format, arguments...))
	}

	want := step.Response
	if got.status != want.Status {
		problem("status: want %d, got %d", want.Status, got.status)
	}

	// local holds the variables bound for this step only; seen holds what
	// each capture read in this step, whatever it was bound to before.
	local := map[string]string{}
	seen := map[string]string{}
	bind := func(capture Capture, value string, where string) {
		seen[capture.Variable] = value
		earlier, isBound := local[capture.Variable]
		if !isBound {
			earlier, isBound = run.bound[capture.Variable]
		}
		if isBound {
			if earlier != value {
				problem("%s: {{%s}} is %q here, but was %q where it was first captured", where, capture.Variable, value, earlier)
			}

			return
		}
		if capture.Pattern != "" && !regexp.MustCompile(capture.Pattern).MatchString(value) {
			problem("%s: {{%s}} is %q, which does not match %s", where, capture.Variable, value, capture.Pattern)
		}
		if capture.Local {
			local[capture.Variable] = value
		} else {
			run.bound[capture.Variable] = value
		}
	}

	wantsJSON := want.Body != nil && want.Body.Encoding == EncodingJSON
	var scalars map[string]scalar
	bodyIsJSON := false
	if wantsJSON {
		var err error
		scalars, err = scalarsByPointer(got.body)
		bodyIsJSON = err == nil
	}

	var replacements []replacement
	for _, capture := range run.scenario.capturesOf(step) {
		switch capture.From {
		case FromHeader:
			// A missing header is reported once, with the other headers.
			if value, present := got.headers[capture.Name]; present {
				bind(capture, value, "header "+capture.Name)
			}
		case FromBody:
			if !bodyIsJSON {
				continue
			}
			found, present := scalars[capture.Pointer]
			if !present {
				problem("body: no string or number at %s to capture as {{%s}}", capture.Pointer, capture.Variable)
				continue
			}
			bind(capture, found.value, "body "+capture.Pointer)
			replacements = append(replacements, replacement{scalar: found, variable: capture.Variable})
		}
	}

	problems = append(problems, run.compareHeaders(want.Headers, got.headers, seen)...)

	switch {
	case want.Body == nil:
		if len(got.body) > 0 {
			problem("body: want none, got %d bytes: %s", len(got.body), excerpt(got.body, 0))
		}
	case want.Body.Encoding == EncodingBase64:
		expected, err := base64.StdEncoding.DecodeString(want.Body.Text)
		if err != nil {
			problem("body: the recorded base64 does not decode: %v", err)
		} else if difference := diff(expected, got.body); difference != "" {
			problem("body %s", difference)
		}
	case wantsJSON && !bodyIsJSON:
		problem("body: want JSON, got %d bytes that are not: %s", len(got.body), excerpt(got.body, 0))
	default:
		actual := got.body
		if wantsJSON {
			actual = withPlaceholders(got.body, replacements)
		}
		if difference := diff([]byte(want.Body.Text), actual); difference != "" {
			problem("body %s", difference)
		}
	}

	return problems
}

// compareHeaders checks that the answer carries exactly the recorded headers,
// apart from the ignored ones.
func (run *replay) compareHeaders(want map[string]string, got map[string]string, seen map[string]string) []string {
	var problems []string

	names := make([]string, 0, len(want))
	for name := range want {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		actual, present := got[name]
		if !present {
			problems = append(problems, fmt.Sprintf("header %s: want %q, got none", name, want[name]))
			continue
		}
		// A captured value was checked where it was captured; here it stands
		// for itself, so only the text around it is compared.
		expected := templateVariable.ReplaceAllStringFunc(want[name], func(placeholder string) string {
			variable := placeholder[2 : len(placeholder)-2]
			if value, ok := seen[variable]; ok {
				return value
			}
			if value, ok := run.bound[variable]; ok {
				return value
			}

			return placeholder
		})
		if actual != expected {
			problems = append(problems, fmt.Sprintf("header %s: want %q, got %q", name, expected, actual))
		}
	}

	unexpected := make([]string, 0)
	for name := range got {
		if _, expected := want[name]; !expected && !run.ignored[name] {
			unexpected = append(unexpected, name)
		}
	}
	sort.Strings(unexpected)
	for _, name := range unexpected {
		problems = append(problems, fmt.Sprintf("header %s: want none, got %q", name, got[name]))
	}

	return problems
}

// withPlaceholders writes each captured value's placeholder over it, the way
// the recording does, leaving every other byte of the body as it was sent.
func withPlaceholders(body []byte, replacements []replacement) []byte {
	ordered := slices.Clone(replacements)
	sort.Slice(ordered, func(left, right int) bool {
		return ordered[left].scalar.start < ordered[right].scalar.start
	})

	var replaced bytes.Buffer
	offset := 0
	for _, captured := range ordered {
		replaced.Write(body[offset:captured.scalar.start])
		placeholder := "{{" + captured.variable + "}}"
		if captured.scalar.quoted {
			placeholder = `"` + placeholder + `"`
		}
		replaced.WriteString(placeholder)
		offset = captured.scalar.end
	}
	replaced.Write(body[offset:])

	return replaced.Bytes()
}

// excerptRadius is how many bytes of context a difference is shown with on each side.
const excerptRadius = 80

// excerpt quotes the bytes around an offset, marking where it cut.
func excerpt(text []byte, around int) string {
	start := max(0, around-excerptRadius)
	end := min(len(text), around+excerptRadius)

	quoted := strconv.Quote(string(text[start:end]))
	if start > 0 {
		quoted = "…" + quoted
	}
	if end < len(text) {
		quoted += "…"
	}

	return quoted
}

// diff says where two byte strings first differ, or "" when they do not.
func diff(want []byte, got []byte) string {
	if bytes.Equal(want, got) {
		return ""
	}

	first := 0
	for first < len(want) && first < len(got) && want[first] == got[first] {
		first++
	}

	return fmt.Sprintf("differs at byte %d (want %d bytes, got %d):\nwant %s\ngot  %s",
		first, len(want), len(got), excerpt(want, first), excerpt(got, first))
}
