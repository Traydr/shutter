package parity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"
)

// Format is the scenario file format this package reads.
const Format = 1

// Scenario is a recorded conversation with the Node Control.
type Scenario struct {
	Format int    `json:"format"`
	Config Config `json:"config"`
	Steps  []Step `json:"steps"`
}

// Config is what both implementations are built with. See the package
// documentation for each field.
type Config struct {
	StartsAt               time.Time         `json:"startsAt"`
	Host                   string            `json:"host"`
	IgnoredResponseHeaders []string          `json:"ignoredResponseHeaders"`
	DatabaseVariable       string            `json:"databaseVariable"`
	DatabasePlaceholder    string            `json:"databasePlaceholder"`
	Captures               []Capture         `json:"captures"`
	Apps                   map[string]App    `json:"apps"`
	Stubs                  map[string]string `json:"stubs"`
}

// App is one Control instance the scenario talks to.
type App struct {
	Environment map[string]string `json:"environment"`
}

// Step is one request and the answer the Node Control gave.
type Step struct {
	Name     string    `json:"name"`
	App      string    `json:"app"`
	At       time.Time `json:"at"`
	Mint     []Mint    `json:"mint,omitempty"`
	Request  Request   `json:"request"`
	Response Response  `json:"response"`
	Captures []Capture `json:"captures"`
}

// Request is a request as it is put on the wire, before its templates are filled in.
type Request struct {
	Method      string      `json:"method"`
	Target      string      `json:"target"`
	Headers     [][2]string `json:"headers"`
	Body        *string     `json:"body"`
	BodyPadding int         `json:"bodyPadding,omitempty"`
}

// Response is the recorded answer.
type Response struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    *Body             `json:"body"`
}

// Body encodings.
const (
	EncodingJSON   = "json"
	EncodingText   = "text"
	EncodingBase64 = "base64"
)

// Body is a recorded response body.
type Body struct {
	Encoding string `json:"encoding"`
	Text     string `json:"text"`
}

// Capture sources.
const (
	FromHeader = "header"
	FromBody   = "body"
)

// Capture binds a value that differs from run to run to a variable.
type Capture struct {
	From     string `json:"from"`
	Name     string `json:"name,omitempty"`
	Pointer  string `json:"pointer,omitempty"`
	Variable string `json:"variable"`
	Pattern  string `json:"pattern,omitempty"`
	Local    bool   `json:"local,omitempty"`
}

// Mint issues a Source Capability before its step is sent.
type Mint struct {
	Variable string     `json:"variable"`
	KeyID    string     `json:"keyId"`
	Key      string     `json:"key"`
	Claims   MintClaims `json:"claims"`
	Tamper   bool       `json:"tamper,omitempty"`
}

// MintClaims is a capability's claim set, in the capability's own field names.
type MintClaims struct {
	SpaceID   string `json:"space_id"`
	SourceID  string `json:"source_id"`
	Purpose   string `json:"purpose"`
	IssuedAt  int64  `json:"iat"`
	ExpiresAt int64  `json:"exp"`
	Kind      string `json:"kind,omitempty"`
	Locator   string `json:"locator,omitempty"`
}

// Load reads and checks a scenario file.
func Load(path string) (Scenario, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Scenario{}, err
	}
	scenario, err := Parse(data)
	if err != nil {
		return Scenario{}, fmt.Errorf("%s: %w", path, err)
	}

	return scenario, nil
}

// Parse decodes a scenario and checks that it can be replayed: see
// [Scenario.Validate]. A field this package does not know is an error, so a
// recorder that grows a feature cannot be read by an engine that would
// silently skip it.
func Parse(data []byte) (Scenario, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()

	var scenario Scenario
	if err := decoder.Decode(&scenario); err != nil {
		return Scenario{}, fmt.Errorf("the scenario is not readable: %w", err)
	}
	if err := scenario.Validate(); err != nil {
		return Scenario{}, err
	}

	return scenario, nil
}

// Environment returns the environment the named app is built from, with the
// database placeholder replaced by databaseURL. An app that does not use a
// database comes back unchanged.
func (config Config) Environment(app string, databaseURL string) (map[string]string, error) {
	recorded, ok := config.Apps[app]
	if !ok {
		return nil, fmt.Errorf("the scenario has no app named %q", app)
	}

	environment := make(map[string]string, len(recorded.Environment))
	for name, value := range recorded.Environment {
		if name == config.DatabaseVariable && value == config.DatabasePlaceholder {
			value = databaseURL
		}
		environment[name] = value
	}

	return environment, nil
}

var templateVariable = regexp.MustCompile(`\{\{([A-Za-z][A-Za-z0-9]*)\}\}`)

// variablesIn lists the variables a template refers to.
func variablesIn(template string) []string {
	var names []string
	for _, match := range templateVariable.FindAllStringSubmatch(template, -1) {
		names = append(names, match[1])
	}

	return names
}

// Validate checks everything about a scenario that can be checked without
// sending a request: the format, that every step names a configured app, that
// time does not run backwards, and that every variable a step uses was bound
// by an earlier capture or by a mint of its own. It returns every defect it
// finds, so a stale engine or a hand-edited file fails before the first
// request rather than in the middle of a replay.
func (scenario Scenario) Validate() error {
	var defects []error
	defect := func(format string, arguments ...any) {
		defects = append(defects, fmt.Errorf(format, arguments...))
	}

	if scenario.Format != Format {
		defect("the scenario is format %d; this engine reads format %d", scenario.Format, Format)
	}
	if scenario.Config.Host == "" {
		defect("config.host is empty")
	}
	if len(scenario.Config.Apps) == 0 {
		defect("config.apps is empty")
	}
	if len(scenario.Steps) == 0 {
		defect("the scenario has no steps")
	}
	for index, capture := range scenario.Config.Captures {
		if problem := capture.defect(); problem != "" {
			defect("config.captures[%d]: %s", index, problem)
		}
	}

	bound := map[string]bool{}
	names := map[string]bool{}
	previous := scenario.Config.StartsAt
	for index, step := range scenario.Steps {
		where := fmt.Sprintf("step %d %q", index, step.Name)
		if step.Name == "" {
			defect("step %d has no name", index)
		}
		if names[step.Name] {
			defect("%s: the name is used by an earlier step", where)
		}
		names[step.Name] = true
		if _, ok := scenario.Config.Apps[step.App]; !ok {
			defect("%s: no app named %q in config.apps", where, step.App)
		}
		if step.At.Before(previous) {
			defect("%s: at %s is before the step ahead of it", where, step.At.Format(time.RFC3339Nano))
		}
		previous = step.At
		if step.Request.Method == "" || !strings.HasPrefix(step.Request.Target, "/") {
			defect("%s: the request needs a method and a target that starts with /", where)
		}
		if step.Request.BodyPadding < 0 || (step.Request.BodyPadding > 0 && step.Request.Body == nil) {
			defect("%s: bodyPadding needs a body to pad", where)
		}

		// Variables local to this step: bound by a local capture, usable only
		// in this step's own expectation.
		local := map[string]bool{}
		for _, mint := range step.Mint {
			for _, name := range variablesIn(mint.Key) {
				if !bound[name] {
					defect("%s: mint %q uses {{%s}}, which no earlier step binds", where, mint.Variable, name)
				}
			}
			if mint.Variable == "" {
				defect("%s: a mint has no variable", where)
			}
			bound[mint.Variable] = true
		}
		templates := []string{step.Request.Target}
		for _, header := range step.Request.Headers {
			templates = append(templates, header[1])
		}
		if step.Request.Body != nil {
			templates = append(templates, *step.Request.Body)
		}
		for _, template := range templates {
			for _, name := range variablesIn(template) {
				if !bound[name] {
					defect("%s: the request uses {{%s}}, which no earlier step binds", where, name)
				}
			}
		}

		if body := step.Response.Body; body != nil {
			switch body.Encoding {
			case EncodingJSON, EncodingText, EncodingBase64:
			default:
				defect("%s: unknown body encoding %q", where, body.Encoding)
			}
		}
		for _, capture := range scenario.capturesOf(step) {
			if problem := capture.defect(); problem != "" {
				defect("%s: %s", where, problem)
				continue
			}
			placeholder := "{{" + capture.Variable + "}}"
			switch capture.From {
			case FromHeader:
				if !strings.Contains(step.Response.Headers[capture.Name], placeholder) {
					defect("%s: header %s is captured but its recorded value has no %s", where, capture.Name, placeholder)
				}
			case FromBody:
				body := step.Response.Body
				if body == nil || body.Encoding != EncodingJSON {
					defect("%s: %s is captured from a body that is not JSON", where, capture.Variable)
				} else if !strings.Contains(body.Text, placeholder) {
					defect("%s: %s is captured but the recorded body has no %s", where, capture.Pointer, placeholder)
				}
			}
			if capture.Local {
				local[capture.Variable] = true
			} else {
				bound[capture.Variable] = true
			}
		}
		for name, value := range step.Response.Headers {
			for _, variable := range variablesIn(value) {
				if !bound[variable] && !local[variable] {
					defect("%s: header %s expects {{%s}}, which nothing binds", where, name, variable)
				}
			}
		}
	}

	return errors.Join(defects...)
}

// capturesOf lists the captures that apply to a step: the scenario's own for
// every step, where the step expects the header they read, then the step's.
func (scenario Scenario) capturesOf(step Step) []Capture {
	var captures []Capture
	for _, capture := range scenario.Config.Captures {
		if capture.From != FromHeader {
			continue
		}
		if _, expected := step.Response.Headers[capture.Name]; expected {
			captures = append(captures, capture)
		}
	}

	return append(captures, step.Captures...)
}

// defect says what is wrong with a capture's own fields, or "" when nothing is.
func (capture Capture) defect() string {
	if capture.Variable == "" {
		return "a capture has no variable"
	}
	switch capture.From {
	case FromHeader:
		if capture.Name == "" || capture.Name != strings.ToLower(capture.Name) {
			return fmt.Sprintf("capture %s needs a lower-case header name", capture.Variable)
		}
	case FromBody:
		if capture.Pointer != "" && !strings.HasPrefix(capture.Pointer, "/") {
			return fmt.Sprintf("capture %s: %q is not a JSON pointer", capture.Variable, capture.Pointer)
		}
	default:
		return fmt.Sprintf("capture %s reads from %q, which is neither header nor body", capture.Variable, capture.From)
	}
	if capture.Pattern != "" {
		if _, err := regexp.Compile(capture.Pattern); err != nil {
			return fmt.Sprintf("capture %s: the pattern does not compile: %v", capture.Variable, err)
		}
	}

	return ""
}
