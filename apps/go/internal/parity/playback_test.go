package parity

import (
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// A playback serves a recorded scenario back: the n-th request gets the n-th
// step's recorded answer, with a value of the playback's own making wherever
// the recording has a placeholder. Replaying the real scenario against it
// shows that the engine reads the file the recorder writes, sends each
// request as the script wrote it, and finds every captured value where the
// recording says it is, without needing a Control to answer.

// sampleFor writes a string a capture pattern accepts, different for each
// variant. It understands the shapes the recorder's patterns are made of:
// literals, \d, character classes, and counted repetition.
func sampleFor(pattern string, variant int) (string, error) {
	source := strings.TrimSuffix(strings.TrimPrefix(pattern, "^"), "$")
	var sample strings.Builder
	varied := false

	for offset := 0; offset < len(source); {
		var class string
		switch character := source[offset]; character {
		case '\\':
			offset++
			if offset == len(source) {
				return "", fmt.Errorf("%s ends in a backslash", pattern)
			}
			if source[offset] == 'd' {
				class = "0123456789"
			} else {
				class = string(source[offset])
			}
			offset++
		case '[':
			end := strings.IndexByte(source[offset:], ']')
			if end < 0 {
				return "", fmt.Errorf("%s has an open class", pattern)
			}
			members := source[offset+1 : offset+end]
			for index := 0; index < len(members); index++ {
				if index+2 < len(members) && members[index+1] == '-' {
					for member := members[index]; member <= members[index+2]; member++ {
						class += string(member)
					}
					index += 2
					continue
				}
				class += string(members[index])
			}
			offset += end + 1
		case '(', ')', '|', '*', '+', '?', '.':
			return "", fmt.Errorf("%s uses %q, which the playback cannot write a sample for", pattern, character)
		default:
			class = string(character)
			offset++
		}

		count := 1
		if offset < len(source) && source[offset] == '{' {
			end := strings.IndexByte(source[offset:], '}')
			if end < 0 {
				return "", fmt.Errorf("%s has an open repetition", pattern)
			}
			// "{m,n}" is written at its minimum.
			if _, err := fmt.Sscanf(source[offset+1:offset+end], "%d", &count); err != nil {
				return "", fmt.Errorf("%s has a repetition that is not a number", pattern)
			}
			offset += end + 1
		}

		for position := range count {
			member := class[0]
			// The first run of a class of several characters carries the
			// variant, a digit per position, so samples differ from each other.
			if !varied && len(class) > 1 && position < 4 {
				member = class[variant%len(class)]
				variant /= len(class)
			}
			sample.WriteByte(member)
		}
		if len(class) > 1 {
			varied = true
		}
	}

	if !regexp.MustCompile(pattern).MatchString(sample.String()) {
		return "", fmt.Errorf("the sample %q written for %s does not match it", sample.String(), pattern)
	}

	return sample.String(), nil
}

func TestSampleFor(t *testing.T) {
	cases := map[string][]string{
		uuidPattern:                        {"00000000-0000-4000-8000-000000000000", "10000000-0000-4000-8000-000000000000"},
		"^shutter_api_[A-Za-z0-9_-]{43}$":  {"shutter_api_" + strings.Repeat("A", 43), "shutter_api_B" + strings.Repeat("A", 42)},
		"^[1-9]\\d{0,15}$":                 {"1", "2"},
		"^\\d{4}-\\d{2}T\\d{2}\\.\\d{3}Z$": {"0000-00T00.000Z", "1000-00T00.000Z"},
		"^[A-Za-z0-9_-]{43}$":              {strings.Repeat("A", 43), "B" + strings.Repeat("A", 42)},
	}
	for pattern, want := range cases {
		for variant, expected := range want {
			got, err := sampleFor(pattern, variant)
			if err != nil || got != expected {
				t.Errorf("sampleFor(%q, %d) = %q, %v; want %q", pattern, variant, got, err, expected)
			}
		}
	}

	// Sixty-four variants of a 64-character class spill into the second position.
	if got, _ := sampleFor("^[A-Za-z0-9_-]{43}$", 64); got != "AB"+strings.Repeat("A", 41) {
		t.Errorf("variant 64 = %q", got)
	}
	for _, unsupported := range []string{"^(a|b)$", "^a+$", "^.{3}$", "^[a-f$"} {
		if _, err := sampleFor(unsupported, 0); err == nil {
			t.Errorf("sampleFor(%q) should be refused", unsupported)
		}
	}
}

type playback struct {
	t        *testing.T
	scenario Scenario

	mu sync.Mutex
	// cursor is the step the next request answers.
	cursor int
	now    time.Time
	// patterns holds, for each variable, the pattern of its first capture.
	patterns map[string]string
	// values holds the sample chosen for each variable that outlives a step.
	values  map[string]string
	samples int
}

func newPlayback(t *testing.T, scenario Scenario) *playback {
	patterns := map[string]string{}
	for _, step := range scenario.Steps {
		for _, capture := range scenario.capturesOf(step) {
			if _, seen := patterns[capture.Variable]; !seen {
				patterns[capture.Variable] = capture.Pattern
			}
		}
	}

	return &playback{t: t, scenario: scenario, patterns: patterns, values: map[string]string{}}
}

// sample makes up a fresh value for a variable.
func (player *playback) sample(variable string) string {
	pattern, captured := player.patterns[variable]
	if !captured || pattern == "" {
		player.t.Errorf("{{%s}} is first captured without a pattern to write a sample from", variable)

		return "unpatterned-" + variable
	}
	value, err := sampleFor(pattern, player.samples)
	if err != nil {
		player.t.Error(err)
	}
	player.samples++

	return value
}

// fill writes a value over every placeholder: the lasting one for a variable
// bound for the scenario, the step's own for a local one.
func (player *playback) fill(template string, local map[string]string) string {
	return templateVariable.ReplaceAllStringFunc(template, func(placeholder string) string {
		variable := placeholder[2 : len(placeholder)-2]
		if value, ok := local[variable]; ok {
			return value
		}
		if _, ok := player.values[variable]; !ok {
			player.values[variable] = player.sample(variable)
		}

		return player.values[variable]
	})
}

// known reports whether a request template uses only variables the playback
// chose the values of. A minted capability is the engine's own making.
func (player *playback) known(template string) bool {
	for _, variable := range variablesIn(template) {
		if _, ok := player.values[variable]; !ok {
			return false
		}
	}

	return true
}

func (player *playback) handler(app string) http.Handler {
	return http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		player.mu.Lock()
		defer player.mu.Unlock()

		if player.cursor >= len(player.scenario.Steps) {
			player.t.Errorf("a request arrived after the last step: %s %s", request.Method, request.RequestURI)
			response.WriteHeader(http.StatusInternalServerError)

			return
		}
		step := player.scenario.Steps[player.cursor]
		player.cursor++
		player.checkRequest(app, step, request)

		local := map[string]string{}
		for _, capture := range player.scenario.capturesOf(step) {
			if capture.Local {
				if _, chosen := local[capture.Variable]; !chosen {
					local[capture.Variable] = player.sample(capture.Variable)
				}
			}
		}

		// No sniffed content type: the answer carries the recorded headers and nothing else.
		response.Header()["Content-Type"] = nil
		for name, value := range step.Response.Headers {
			response.Header().Set(name, player.fill(value, local))
		}
		response.WriteHeader(step.Response.Status)
		if body := step.Response.Body; body != nil {
			if body.Encoding == EncodingBase64 {
				decoded, err := base64.StdEncoding.DecodeString(body.Text)
				if err != nil {
					player.t.Errorf("step %q: %v", step.Name, err)
				}
				_, _ = response.Write(decoded)

				return
			}
			_, _ = io.WriteString(response, player.fill(body.Text, local))
		}
	})
}

// checkRequest holds the request the engine sent against the step's script.
func (player *playback) checkRequest(app string, step Step, request *http.Request) {
	fail := func(format string, arguments ...any) {
		player.t.Errorf("step %q: %s", step.Name, fmt.Sprintf(format, arguments...))
	}

	if step.App != app {
		fail("sent to %s, recorded on %s", app, step.App)
	}
	if !player.now.Equal(step.At) {
		fail("the clock is at %s, not at the step's %s", player.now, step.At)
	}
	if request.Method != step.Request.Method {
		fail("method %s, want %s", request.Method, step.Request.Method)
	}
	if request.Host != player.scenario.Config.Host {
		fail("host %q, want %q", request.Host, player.scenario.Config.Host)
	}
	if player.known(step.Request.Target) {
		if want := player.fill(step.Request.Target, nil); request.RequestURI != want {
			fail("target %q, want %q", request.RequestURI, want)
		}
	}
	for _, header := range step.Request.Headers {
		if !player.known(header[1]) {
			continue
		}
		if got, want := request.Header.Get(header[0]), player.fill(header[1], nil); got != want {
			fail("header %s is %q, want %q", header[0], got, want)
		}
	}

	body, err := io.ReadAll(request.Body)
	if err != nil {
		fail("the body could not be read: %v", err)
	}
	switch {
	case step.Request.Body == nil:
		if len(body) != 0 {
			fail("a %d-byte body where the step has none", len(body))
		}
	case player.known(*step.Request.Body):
		want := player.fill(*step.Request.Body, nil) + strings.Repeat(" ", step.Request.BodyPadding)
		if string(body) != want {
			fail("body %s", diff([]byte(want), body))
		}
	}
}

func TestTheRecordedScenarioReplaysAgainstItsOwnRecording(t *testing.T) {
	scenario, err := Load("testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}

	player := newPlayback(t, scenario)
	handlers := map[string]http.Handler{}
	for app := range scenario.Config.Apps {
		handlers[app] = player.handler(app)
	}
	report, err := scenario.Run(Harness{
		Handlers: handlers,
		SetTime: func(now time.Time) {
			player.mu.Lock()
			defer player.mu.Unlock()
			player.now = now
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, mismatch := range report.Mismatches {
		t.Errorf("%s", mismatch)
	}
	if report.Replayed != len(scenario.Steps) || player.cursor != len(scenario.Steps) {
		t.Errorf("%d steps: %d replayed, %d answered", len(scenario.Steps), report.Replayed, player.cursor)
	}
	if len(player.values) == 0 {
		t.Error("the playback chose no value: the scenario captured nothing")
	}
}

func TestAChangedAnswerInTheRecordedScenarioIsFound(t *testing.T) {
	// The same playback with one recorded body changed under the engine's
	// feet: the engine expects the original and names the step.
	scenario, err := Load("testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}
	served, err := Load("testdata/scenario.json")
	if err != nil {
		t.Fatal(err)
	}

	changed := -1
	for index, step := range served.Steps {
		if body := step.Response.Body; body != nil && body.Encoding == EncodingJSON && strings.Contains(body.Text, `"status":"pending"`) {
			body.Text = strings.Replace(body.Text, `"status":"pending"`, `"status":"processing"`, 1)
			changed = index

			break
		}
	}
	if changed < 0 {
		t.Fatal("the recorded scenario has no pending job to change")
	}

	player := newPlayback(t, served)
	handlers := map[string]http.Handler{}
	for app := range served.Config.Apps {
		handlers[app] = player.handler(app)
	}
	report, err := scenario.Run(Harness{
		Handlers: handlers,
		SetTime: func(now time.Time) {
			player.mu.Lock()
			defer player.mu.Unlock()
			player.now = now
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Mismatches) != 1 || report.Mismatches[0].Index != changed {
		t.Fatalf("want exactly step %d to differ, got %v", changed, report.Mismatches)
	}
	if got := report.Mismatches[0].String(); !strings.Contains(got, "body differs at byte") || !strings.Contains(got, "processing") {
		t.Errorf("the report does not show the changed body:\n%s", got)
	}
}
