/*
Copyright 2025 Kubotal

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package tmpl

import (
	"bytes"
	"errors"
	"fmt"
	"kubocd/internal/misc"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"
	"unicode/utf8"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"
)

const (
	// maxRenderedText is the most bytes of text that one execution of a template
	// renders.
	maxRenderedText = 4 << 20
	// maxReleaseAllocBytes caps cumulative allocations across all Tier 1 parameter
	// leaves of a single Release.
	maxReleaseAllocBytes = 16 << 20
	// maxReleaseScanBytes caps cumulative hashing and scanning work across all
	// Tier 1 parameter leaves of a single Release.
	maxReleaseScanBytes = 16 << 20
	// maxReleaseOperands caps cumulative dynamic call operands across all Tier 1
	// parameter leaves of a single Release.
	maxReleaseOperands = 1024
	// maxPackageTicks caps total range iterations and template actions executed
	// across one Package render pass.
	maxPackageTicks = 50000
	// maxPackageRetainedBytes caps cumulative bytes retained by container builders
	// and allocating functions across one Package render pass.
	maxPackageRetainedBytes = 32 << 20
	// maxPackageDNSLookups caps total resolveDNS calls across one Package render pass.
	maxPackageDNSLookups = 16
	// maxShownMessageBytes caps user-authored fail and required messages even when shown.
	maxShownMessageBytes = 512
)

// defaultPackageTimeout is the retryable wall-clock deadline for one Package render pass.
var defaultPackageTimeout = 5 * time.Second

// Tmpl is a parsed template. The errors of its Render methods give the place
// and the cause of a failure, never the rendered text, which holds data.
type Tmpl interface {
	RenderToText(model map[string]interface{}) (string, error)
	RenderPrepared(prepared *PreparedModel, state *ReleaseState) (string, error)
	RenderToSingleLine(model map[string]interface{}) (string, error)
	RenderToMap(model map[string]interface{}) (map[string]interface{}, error)
	RenderToBool(model map[string]interface{}, def bool) (bool, error)
	RenderToStringList(model map[string]interface{}) ([]string, error)
	RenderToDuration(model map[string]interface{}) (metav1.Duration, error)
	RenderInto(model map[string]interface{}, target interface{}) error
}

var _ Tmpl = &tmpl{}

type tmpl struct {
	template     *template.Template
	baseFuncs    template.FuncMap
	tier         templateTier
	allowDNS     bool
	header       string
	sourceBytes  int
	hasMutator   bool
	operandCount int
}

// ParsedSourceBytes returns the total byte length (including templateHeader) parsed
// into t's Go template AST, or 0 for a zero no-op template.
func ParsedSourceBytes(t Tmpl) int {
	if tt, ok := t.(*tmpl); ok && tt != nil {
		return tt.sourceBytes
	}
	return 0
}

// ReleaseState holds the shared cumulative budgets for rendering all Tier 1
// Release parameter templates (spec.parameters leaves and connectionRef
// defaults) of a single Release.
type ReleaseState struct {
	allocBytes           int
	scanBytes            int
	operands             int
	withholdUserMessages bool
}

// NewReleaseState returns a fresh shared render state for Tier 1 Release
// parameter templates. When withholdUserMessages is true, fail and required
// messages are withheld from returned errors.
func NewReleaseState(withholdUserMessages bool) *ReleaseState {
	return &ReleaseState{withholdUserMessages: withholdUserMessages}
}

func (s *ReleaseState) chargeAlloc(name string, n int) error {
	if s == nil || n <= 0 {
		return nil
	}
	if n > maxReleaseAllocBytes-s.allocBytes {
		return &limitError{msg: fmt.Sprintf("%s: template execution exceeded the memory budget of %d bytes", name, maxReleaseAllocBytes)}
	}
	s.allocBytes += n
	return nil
}

func (s *ReleaseState) chargeScan(name string, n int) error {
	if s == nil || n <= 0 {
		return nil
	}
	if n > maxReleaseScanBytes-s.scanBytes {
		return &limitError{msg: fmt.Sprintf("%s: template execution exceeded the processing budget of %d bytes", name, maxReleaseScanBytes)}
	}
	s.scanBytes += n
	return nil
}

func (s *ReleaseState) chargeOperands(n int) error {
	if s == nil || n <= 0 {
		return nil
	}
	if n > maxReleaseOperands-s.operands {
		return &limitError{msg: fmt.Sprintf("parameters exceed the maximum of %d dynamic operands", maxReleaseOperands)}
	}
	s.operands += n
	return nil
}

// PackageState holds the shared tick count, retained-bytes counter, and
// retryable wall-clock deadline across all templates rendered in one Package
// render pass.
type PackageState struct {
	ticks         int
	retainedBytes int
	dnsLookups    int
	deadline      time.Time
}

// NewPackageState returns a fresh shared render state for Tier 2 package
// templates.
func NewPackageState() *PackageState {
	return &PackageState{deadline: time.Now().Add(defaultPackageTimeout)}
}

func (s *PackageState) checkDeadline() error {
	if s == nil || s.deadline.IsZero() {
		return nil
	}
	if time.Now().After(s.deadline) {
		return &timeoutError{msg: "template execution exceeded time limit"}
	}
	return nil
}

func (s *PackageState) tick() error {
	return s.chargeTicks(1)
}

func (s *PackageState) chargeTicks(n int) error {
	if s == nil || n <= 0 {
		return nil
	}
	if err := s.checkDeadline(); err != nil {
		return err
	}
	if n > maxPackageTicks-s.ticks {
		s.ticks = maxPackageTicks + 1
		return &limitError{msg: fmt.Sprintf("template execution exceeded the maximum of %d steps", maxPackageTicks)}
	}
	s.ticks += n
	return nil
}

func (s *PackageState) chargeRetained(name string, n int) error {
	if s == nil || n <= 0 {
		return nil
	}
	if err := s.checkDeadline(); err != nil {
		return err
	}
	if n > maxPackageRetainedBytes-s.retainedBytes {
		return &limitError{msg: fmt.Sprintf("%s: template execution exceeded the memory budget of %d bytes", name, maxPackageRetainedBytes)}
	}
	s.retainedBytes += n
	return nil
}

func (s *PackageState) chargeDNSLookup() error {
	if s == nil {
		return nil
	}
	if err := s.checkDeadline(); err != nil {
		return err
	}
	s.dnsLookups++
	if s.dnsLookups > maxPackageDNSLookups {
		return &limitError{msg: fmt.Sprintf("resolveDNS: template execution exceeded the maximum of %d DNS lookups", maxPackageDNSLookups)}
	}
	return nil
}

// PackageRenderer executes Tier 2 package templates under one shared
// PackageState without mutating cached templates.
type PackageRenderer struct {
	state *PackageState
}

// NewPackageRenderer returns a renderer backed by a fresh PackageState.
func NewPackageRenderer() *PackageRenderer {
	return &PackageRenderer{state: NewPackageState()}
}

func (r *PackageRenderer) renderToText(t Tmpl, model map[string]interface{}) (string, error) {
	if tt, ok := t.(*tmpl); ok {
		data, err := plainCopy(model)
		if err != nil {
			return "", err
		}
		return tt.executePackage(data, r.state)
	}
	return t.RenderToText(model)
}

func (r *PackageRenderer) RenderToText(t Tmpl, model map[string]interface{}) (string, error) {
	return r.renderToText(t, model)
}

func (r *PackageRenderer) RenderToSingleLine(t Tmpl, model map[string]interface{}) (string, error) {
	txt, err := r.renderToText(t, model)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(txt), nil
}

func (r *PackageRenderer) RenderToMap(t Tmpl, model map[string]interface{}) (map[string]interface{}, error) {
	txt, err := r.renderToText(t, model)
	if err != nil {
		return nil, err
	}
	return decodeYAMLToMap(txt)
}

func (r *PackageRenderer) RenderToStringList(t Tmpl, model map[string]interface{}) ([]string, error) {
	txt, err := r.renderToText(t, model)
	if err != nil {
		return nil, err
	}
	return decodeYAMLToStringList(txt)
}

func (r *PackageRenderer) RenderInto(t Tmpl, model map[string]interface{}, target interface{}) error {
	txt, err := r.renderToText(t, model)
	if err != nil {
		return err
	}
	return decodeYAML(txt, target, yaml.UnmarshalStrict, "does not have the expected structure")
}

func (r *PackageRenderer) RenderToBool(t Tmpl, model map[string]interface{}, def bool) (bool, error) {
	txt, err := r.renderToText(t, model)
	if err != nil {
		return false, err
	}
	txt = strings.TrimSpace(txt)
	if txt == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(txt)
	if err != nil {
		return false, errors.New("the rendered text is not a boolean (true or false)")
	}
	return b, nil
}

func (r *PackageRenderer) RenderToDuration(t Tmpl, model map[string]interface{}) (metav1.Duration, error) {
	txt, err := r.renderToText(t, model)
	if err != nil {
		return metav1.Duration{}, err
	}
	d, err := time.ParseDuration(strings.TrimSpace(txt))
	if err != nil {
		return metav1.Duration{}, errors.New("the rendered text is not a duration (such as 90s or 2m30s)")
	}
	return metav1.Duration{Duration: d}, nil
}

var parseErrorLine = regexp.MustCompile(`^template: [^:]*:(\d+):`)

// New parses header followed by tempText as a template, which can call the
// given functions.
func New(templateName string, tempText string, header string, functions Functions) (Tmpl, error) {
	if functions.funcs == nil || functions.tier == tierInvalid {
		return nil, errNoFunctions
	}
	var err error
	tt := &tmpl{header: header, baseFuncs: functions.funcs, tier: functions.tier, allowDNS: functions.allowDNS}
	tt.template = template.New(templateName).Option("missingkey=zero").Funcs(functions.funcs)
	tempText = fmt.Sprintf("%s%s", header, tempText)
	tt.sourceBytes = len(tempText)
	tt.template, err = tt.template.Parse(tempText)
	if err != nil {
		if place := headerPlace(err, header); place != "" {
			return nil, fmt.Errorf("%s: %w", place, err)
		}
		return nil, err
	}
	tt.operandCount, tt.hasMutator, err = validateAndInstrument(tt.template, functions)
	if err != nil {
		return nil, err
	}
	return tt, nil
}

// headerPlace tells whether a parse error lies in header, which is parsed
// followed by the template it prefixes. A parse error gives a line only: when
// header has no final newline, its last line is also the first line of the
// template, and an error there can lie in either.
func headerPlace(err error, header string) string {
	m := parseErrorLine.FindStringSubmatch(err.Error())
	if m == nil {
		return ""
	}
	line, _ := strconv.Atoi(m[1])
	lines, shared := headerLines(header)
	switch {
	case line < lines, line == lines && !shared:
		return "in templateHeader"
	case line == lines:
		return "in templateHeader or on the first line of the template"
	}
	return ""
}

// headerLines returns the number of lines of header, and whether the last one
// has no final newline, the template then starting on that line.
func headerLines(header string) (int, bool) {
	lines := strings.Count(header, "\n")
	if header != "" && !strings.HasSuffix(header, "\n") {
		return lines + 1, true
	}
	return lines, false
}

// NewFromAny is New for a template given as a string, or as a map or a list
// holding template strings.
func NewFromAny(templateName string, src interface{}, header string, functions Functions) (Tmpl, error) {
	if src == nil {
		return New(templateName, "", "", functions)
	}
	str, ok := src.(string)
	if ok {
		return New(templateName, str, header, functions)
	}
	m, ok := src.(map[string]interface{})
	if ok {
		return New(templateName, string(misc.Any2Yaml(m)), header, functions)
	}
	ia, ok := src.([]interface{})
	if ok {
		return New(templateName, string(misc.Any2Yaml(ia)), header, functions)
	}
	sa, ok := src.([]string)
	if ok {
		return New(templateName, string(misc.Any2Yaml(sa)), header, functions)
	}
	return nil, fmt.Errorf("invalid template object type %T", src)
}

// ErrLimit is matched, with errors.Is, by the error of a render that goes past
// a deterministic limit of KuboCD. Such a render fails the same way until its
// input changes.
var ErrLimit = errors.New("template limit")

// ErrRenderTimeout is matched, with errors.Is, by the error of a Tier 2 package
// render that exceeds its wall-clock deadline. Unlike ErrLimit, timeouts may
// stem from transient CPU throttling and are retryable.
var ErrRenderTimeout = errors.New("template render timeout")

// limitError is the error of a render that goes past a deterministic limit. Its
// message holds no template data.
type limitError struct {
	msg string
}

func (e *limitError) Error() string {
	return e.msg
}

func (e *limitError) Is(target error) bool {
	return target == ErrLimit
}

// timeoutError is the retryable error of a render that exceeds its wall-clock
// deadline. Its message holds no template data.
type timeoutError struct {
	msg string
}

func (e *timeoutError) Error() string {
	return e.msg
}

func (e *timeoutError) Is(target error) bool {
	return target == ErrRenderTimeout
}

var errRenderedTextTooLarge = &limitError{msg: fmt.Sprintf("the rendered text is larger than %d bytes", maxRenderedText)}

// renderedText collects the rendered text, and refuses a write that would make
// it longer than limit. It has no other write method, so that no write skips
// the check.
type renderedText struct {
	text  bytes.Buffer
	limit int
}

func (r *renderedText) Write(p []byte) (int, error) {
	if len(p) > r.limit-r.text.Len() {
		return 0, errRenderedTextTooLarge
	}
	return r.text.Write(p)
}

// RenderToText executes the template on its own copy of model, which must
// hold plain data only.
func (tt *tmpl) RenderToText(model map[string]interface{}) (string, error) {
	data, err := plainCopy(model)
	if err != nil {
		return "", err
	}
	if tt.tier == tierRelease {
		return tt.executeRelease(data, NewReleaseState(false))
	}
	return tt.executePackage(data, NewPackageState())
}

// RenderPrepared executes a Tier 1 template against a pre-validated
// PreparedModel under the shared ReleaseState without re-copying the model.
func (tt *tmpl) RenderPrepared(prepared *PreparedModel, state *ReleaseState) (string, error) {
	if state == nil {
		state = NewReleaseState(false)
	}
	var data map[string]interface{}
	if prepared != nil {
		if tt.hasMutator {
			var err error
			data, err = plainCopy(prepared.data)
			if err != nil {
				return "", err
			}
		} else {
			data = prepared.data
		}
	}
	if tt.tier == tierRelease {
		return tt.executeRelease(data, state)
	}
	return tt.executePackage(data, NewPackageState())
}

func (tt *tmpl) executeRelease(data map[string]interface{}, state *ReleaseState) (string, error) {
	if state == nil {
		state = NewReleaseState(false)
	}
	if err := state.chargeOperands(tt.operandCount); err != nil {
		return "", err
	}
	return tt.executeWithFuncs(data, releaseFuncs(tt.baseFuncs, state), state.withholdUserMessages)
}

func (tt *tmpl) executePackage(data map[string]interface{}, state *PackageState) (string, error) {
	if state == nil {
		state = NewPackageState()
	}
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	out, err := tt.executeWithFuncs(data, packageFuncs(tt.baseFuncs, state, tt.allowDNS), false)
	if err != nil {
		return "", err
	}
	if err := state.checkDeadline(); err != nil {
		return "", err
	}
	return out, nil
}

func (tt *tmpl) executeWithFuncs(data map[string]interface{}, funcs template.FuncMap, withholdUserMessages bool) (string, error) {
	cloned, err := tt.template.Clone()
	if err != nil {
		return "", fmt.Errorf("clone template: %w", err)
	}
	cloned.Funcs(funcs)
	out := &renderedText{limit: maxRenderedText}
	err = cloned.Execute(out, data)
	if errors.Is(err, errRenderedTextTooLarge) {
		// Return the exact unwrapped sentinel error without leaking template data.
		return "", errRenderedTextTooLarge
	}
	if err != nil {
		return "", tt.executionError(err, withholdUserMessages)
	}
	// Work around the issue where Go will emit "<no value>" even if Options(missing=zero)
	// is set. Since missing=error will never get here, we do not need to handle
	// the Strict case.
	return strings.ReplaceAll(out.text.String(), "<no value>", ""), nil
}

// withheld stands for a message of text/template or of a sprig function,
// which can quote the template data.
const withheld = "message withheld, as it can quote the data"

// execErrorStart matches the start of an execution error of text/template:
// the line and the byte offset in the line of the failing action.
var execErrorStart = regexp.MustCompile(`^template: [^:]*:(\d+):(\d+): `)

// calledFunction matches the end of the execution error of a function call,
// once the message of the function's own error is cut off.
var calledFunction = regexp.MustCompile(`error calling ([A-Za-z_][A-Za-z0-9_]*)$`)

// execCategories name the execution errors of text/template that do not come
// from a function, by the fixed start of their message.
var execCategories = []struct{ start, category string }{
	{"range can't iterate over ", "range over a value that is not a list or a map"},
	{"wrong type for value; ", "argument of the wrong type"},
	{"invalid value; expected ", "argument of the wrong type"},
	{"can't evaluate field ", "field of a value that is not a map"},
	{"nil pointer evaluating ", "field of a missing value"},
	{"wrong number of args for ", "wrong number of arguments"},
}

func truncateShownMessage(msg string, maxBytes int) string {
	if len(msg) <= maxBytes {
		return msg
	}
	const ellipsis = "..."
	cut := maxBytes - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(msg[cut]) {
		cut--
	}
	return strings.ToValidUTF8(msg[:cut], "") + ellipsis
}

// executionError turns an execution error of text/template into the place of
// the failing action and a category. The messages of text/template and of
// sprig functions are left out, as they can quote the data. Those of KuboCD
// functions, and those written with fail and required, are kept as written
// unless withheld. Limit and timeout errors keep their sentinel types.
func (tt *tmpl) executionError(err error, withholdUserMessages bool) error {
	reason := "execution error"
	var execErr template.ExecError
	if errors.As(err, &execErr) {
		reason = execReason(execErr.Err)
	}
	var userFail *userFailError
	var shown *shownError
	var limit *limitError
	var timeout *timeoutError
	switch {
	case errors.As(err, &userFail):
		if withholdUserMessages {
			reason += ", " + withheld
		} else {
			reason += ": " + truncateShownMessage(userFail.msg, maxShownMessageBytes)
		}
	case errors.As(err, &shown):
		reason += ": " + shown.msg
	case errors.As(err, &timeout):
		if reason == execLimitReason {
			reason = timeout.msg
		} else {
			reason += ": " + timeout.msg
		}
	case errors.As(err, &limit):
		if reason == execLimitReason {
			reason = limit.msg
		} else {
			reason += ": " + limit.msg
		}
	default:
		reason += ", " + withheld
	}
	message := reason
	if place := tt.execPlace(err.Error()); place != "" {
		message = fmt.Sprintf("%s: %s", place, reason)
	}
	if timeout != nil {
		return &timeoutError{msg: message}
	}
	if limit != nil {
		return &limitError{msg: message}
	}
	return errors.New(message)
}

const execLimitReason = "execution limit"

// execReason names what failed: the function an error comes from, read in the
// text before the message of that error, or a category of text/template.
func execReason(err error) string {
	msg := err.Error()
	if cause := errors.Unwrap(err); cause != nil {
		if head, ok := strings.CutSuffix(msg, ": "+cause.Error()); ok {
			if m := calledFunction.FindStringSubmatch(head); m != nil {
				if strings.HasPrefix(m[1], "__kcd") {
					return execLimitReason
				}
				return "error calling " + m[1]
			}
		}
		return "function error"
	}
	for _, c := range execCategories {
		if strings.Contains(msg, ">: "+c.start) {
			return c.category
		}
	}
	return "execution error"
}

// execPlace locates the failing action, from the start of an execution error:
// in the templateHeader, or in the template that follows it, each counted from
// its own first line. Columns count from 1.
func (tt *tmpl) execPlace(msg string) string {
	m := execErrorStart.FindStringSubmatch(msg)
	if m == nil {
		return ""
	}
	line, _ := strconv.Atoi(m[1])
	offset, _ := strconv.Atoi(m[2])
	lines, shared := headerLines(tt.header)
	lastLineLength := len(tt.header) - strings.LastIndex(tt.header, "\n") - 1
	switch {
	case line < lines || line == lines && (!shared || offset < lastLineLength):
		return fmt.Sprintf("in templateHeader, line %d, column %d", line, offset+1)
	case line == lines:
		return fmt.Sprintf("line 1, column %d", offset-lastLineLength+1)
	case shared:
		return fmt.Sprintf("line %d, column %d", line-lines+1, offset+1)
	}
	return fmt.Sprintf("line %d, column %d", line-lines, offset+1)
}

func (tt *tmpl) RenderToSingleLine(model map[string]interface{}) (string, error) {
	txt, err := tt.RenderToText(model)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(txt), nil
}

func (tt *tmpl) RenderToMap(model map[string]interface{}) (map[string]interface{}, error) {
	txt, err := tt.RenderToText(model)
	if err != nil {
		return nil, err
	}
	return decodeYAMLToMap(txt)
}

func (tt *tmpl) RenderToStringList(model map[string]interface{}) ([]string, error) {
	txt, err := tt.RenderToText(model)
	if err != nil {
		return nil, err
	}
	return decodeYAMLToStringList(txt)
}

func decodeYAMLToMap(txt string) (map[string]interface{}, error) {
	m := make(map[string]interface{})
	if err := decodeYAML(txt, &m, yaml.Unmarshal, "is not a YAML map"); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]interface{}{}
	}
	return m, nil
}

func decodeYAMLToStringList(txt string) ([]string, error) {
	a := make([]string, 0)
	if err := decodeYAML(txt, &a, yaml.Unmarshal, "is not a YAML list of strings"); err != nil {
		return nil, err
	}
	if a == nil {
		a = []string{}
	}
	return a, nil
}

// RenderInto renders the template and decodes the result into target,
// rejecting unknown fields.
func (tt *tmpl) RenderInto(model map[string]interface{}, target interface{}) error {
	txt, err := tt.RenderToText(model)
	if err != nil {
		return err
	}
	return decodeYAML(txt, target, yaml.UnmarshalStrict, "does not have the expected structure")
}

func (tt *tmpl) RenderToBool(model map[string]interface{}, def bool) (bool, error) {
	txt, err := tt.RenderToText(model)
	if err != nil {
		return false, err
	}
	txt = strings.TrimSpace(txt)
	if txt == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(txt)
	if err != nil {
		return false, errors.New("the rendered text is not a boolean (true or false)")
	}
	return b, nil
}

func (tt *tmpl) RenderToDuration(model map[string]interface{}) (metav1.Duration, error) {
	txt, err := tt.RenderToText(model)
	if err != nil {
		return metav1.Duration{}, err
	}
	d, err := time.ParseDuration(strings.TrimSpace(txt))
	if err != nil {
		return metav1.Duration{}, errors.New("the rendered text is not a duration (such as 90s or 2m30s)")
	}
	return metav1.Duration{Duration: d}, nil
}

var yamlDirectSyntaxError = regexp.MustCompile(`^yaml: line (\d+): `)

// decodeYAML decodes the rendered text txt into target with unmarshal, once
// its YAML AST and map keys are checked. It fails closed when CheckYAMLKeys
// returns any error so invalid or differential YAML never reaches yaml.v2.
func decodeYAML(txt string, target interface{}, unmarshal func([]byte, interface{}, ...yaml.JSONOpt) error, problem string) error {
	if err := misc.CheckYAMLKeys([]byte(txt)); err != nil {
		if errors.Is(err, misc.ErrYAMLTooDeep) || errors.Is(err, misc.ErrYAMLTooManyNodes) {
			return &limitError{msg: fmt.Sprintf("the rendered text %v", err)}
		}
		if errors.Is(err, misc.ErrYAMLKeysCollide) || errors.Is(err, misc.ErrYAMLKeyUnsupported) {
			return fmt.Errorf("the rendered text %w", err)
		}
		if m := yamlDirectSyntaxError.FindStringSubmatch(err.Error()); m != nil {
			return fmt.Errorf("the rendered text is not valid YAML (line %s)", m[1])
		}
		return errors.New("the rendered text is not valid YAML")
	}
	if err := unmarshal([]byte(txt), target); err != nil {
		return yamlError(txt, problem)
	}
	return nil
}

// yamlSyntaxError matches the start of a syntax error of the YAML parser, as
// sigs.k8s.io/yaml reports it, with its line. The other errors of the parser
// can quote the rendered text, a line number included.
var yamlSyntaxError = regexp.MustCompile(`^error converting YAML to JSON: yaml: line (\d+): `)

// yamlError reports rendered text that does not decode to the expected value,
// described by problem. The message of the parser is left out, as it can
// quote the rendered text: only the line of a syntax error is kept.
func yamlError(txt string, problem string) error {
	var anything interface{}
	err := yaml.Unmarshal([]byte(txt), &anything)
	if err == nil {
		return fmt.Errorf("the rendered text %s", problem)
	}
	if m := yamlSyntaxError.FindStringSubmatch(err.Error()); m != nil {
		return fmt.Errorf("the rendered text is not valid YAML (line %s)", m[1])
	}
	return errors.New("the rendered text is not valid YAML")
}
