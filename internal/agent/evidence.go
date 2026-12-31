package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tsisar/alert-agent/internal/jsoncheck"
	"github.com/tsisar/alert-agent/internal/llm"
)

// One evidence store per investigation. Keep duplicate matches: identical
// numbers in separate rows or calls may describe unrelated resources.
type evidence struct {
	scope   queryScope
	window  sampleWindow
	now     func() time.Time
	sources []*observation
	numbers map[string][]origin
	bytes   int
	count   int
	fields  int
}

// The original payload preserves the context of every field (including labels,
// units and measurement timestamps) without imposing a particular tool schema.
// Never serialize this object into notifications or telemetry.
type observation struct {
	percentage *bool
	call       llm.ToolCall
	request    queryID
	receivedAt time.Time
	content    string
	// Only leaves admitted by collect are addressable by a report.
	truncated bool               // upstream omitted rows
	visible   map[selection]bool // nil when the entire result was shown
	leaves    map[string]leaf
	paths     []string // Stable paging order, including numeric array order.
}

type leaf struct {
	value        string
	isString     bool
	arraySize    int    // Nonzero only for direct array elements.
	column       string // resolved column of a tabular cell
	resourcePath string // physical identity column from the same table row
	timestamp    string // sample time from that same row
}

type origin struct {
	source *observation
	path   string // JSON Pointer, empty for the root or plain text
	offset int    // byte offset within the decoded scalar
}

// Bound the input retained after context trimming and the number of indexed
// matches. Drop an oversized observation as a unit, never accept a partial index.
const (
	maxEvidenceBytes   = 8 << 20
	maxEvidenceNumbers = 65536
	maxEvidenceFields  = 65536
)

var (
	ErrNoEvidence       = errors.New("no usable tool results")
	ErrUnverifiedNumber = errors.New("unsupported numeric claim")
	ErrIncompleteReport = errors.New("incomplete model response")
)

func (e *evidence) record(call llm.ToolCall, result *llm.ToolResult) string {
	if result.ImageCapture || len(result.Images) > 0 {
		return "image"
	}
	size := len(result.Content) + len(call.Arguments)
	if size > maxEvidenceBytes-e.bytes {
		return "limit"
	}
	source := &observation{call: call, request: requestKey(call), receivedAt: time.Now().UTC(), content: result.Content, leaves: make(map[string]leaf)}
	var data any = result.Content
	raw := []byte(result.Content)
	if json.Valid(raw) {
		if !jsoncheck.Unique(raw, false) {
			return "invalid"
		}
		dec := json.NewDecoder(strings.NewReader(result.Content))
		dec.UseNumber()
		if err := dec.Decode(&data); err != nil {
			return "invalid"
		}
	} else if looksStructured.MatchString(result.Content) {
		// A broken envelope must never become a citable plain-text result.
		return "invalid"
	}
	if isPrometheus(call.Name) && e.scope.conflicts(data) {
		return "scope_mismatch"
	}
	batch := evidence{bytes: e.bytes + size, count: e.count, fields: e.fields}
	found := batch.collect(origin{source: source}, data, 0)
	if batch.overLimit() {
		return "limit"
	}
	if !found {
		return "empty"
	}
	if e.numbers == nil {
		e.numbers = make(map[string][]origin)
	}
	for number, refs := range batch.numbers {
		e.numbers[number] = append(e.numbers[number], refs...)
	}
	e.sources = append(e.sources, source)
	e.bytes, e.count, e.fields = batch.bytes, batch.count, batch.fields
	return "recorded"
}

func (e *evidence) overLimit() bool {
	return e.bytes > maxEvidenceBytes || e.count > maxEvidenceNumbers || e.fields > maxEvidenceFields
}

// Keep text such as "[WARN] ..." usable.
var looksStructured = regexp.MustCompile(`^\s*(?:\{|\[\s*(?:[{"\[0-9-]|true\b|false\b|null\b))`)

var escapePointer = strings.NewReplacer("~", "~0", "/", "~1")

func (o origin) child(token string) origin {
	o.path += "/" + escapePointer.Replace(token)
	return o
}

func failedResult(v map[string]any) bool {
	failure := v["error"]
	return v["isError"] == true || v["success"] == false || v["status"] == "error" ||
		(failure != nil && failure != "" && failure != false)
}

// Walk JSON values, never keys. For common result envelopes, inspect the
// payload rather than status codes, request metadata, or pagination counts.
func (e *evidence) collect(ref origin, data any, arraySize int) bool {
	if e.overLimit() {
		return false
	}
	if len(ref.path) > 4096 {
		e.bytes = maxEvidenceBytes + 1
		return false
	}
	switch v := data.(type) {
	case map[string]any:
		if failedResult(v) {
			return false
		}
		for _, key := range []string{"result", "results", "data", "items"} {
			if payload, ok := v[key]; ok {
				return e.collect(ref.child(key), payload, 0)
			}
		}
		if tables, ok := v["tables"].([]any); ok && isTableResult(v, tables) {
			if v["truncated"] == true {
				ref.source.truncated = true
			}
			return e.collectTables(ref.child("tables"), tables)
		}
		found := false
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if e.overLimit() {
				return false
			}
			if e.collect(ref.child(key), v[key], 0) {
				found = true
			}
		}
		return found
	case []any:
		found := false
		for i, item := range v {
			if e.overLimit() {
				return false
			}
			if e.collect(ref.child(strconv.Itoa(i)), item, len(v)) {
				found = true
			}
		}
		return found
	case string:
		text := strings.TrimSpace(v)
		switch strings.ToLower(text) {
		case "", "no data", "no results", "null", "[]", "{}", "nan", "+inf", "-inf":
			return false
		}
		if strings.HasPrefix(strings.ToLower(text), "error:") {
			return false
		}
		e.addNumbers(ref, v)
	case json.Number:
		e.addNumbers(ref, string(v))
	case bool:
	default:
		return false
	}
	e.fields++
	e.bytes += len(ref.path)
	ref.source.paths = append(ref.source.paths, ref.path)
	_, isString := data.(string)
	ref.source.leaves[ref.path] = leaf{value: fmt.Sprint(data), isString: isString, arraySize: arraySize}
	return true
}

const decimal = `[+-]?(?:[0-9]+(?:\.[0-9]+)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?`

var (
	// Keep grouped thousands together. Splitting "1,234" would let unrelated
	// observations of 1 and 234 support a claim of 1234.
	numberPattern = regexp.MustCompile(`[+-]?[0-9]{1,3}(?:,[0-9]{3})+(?:\.[0-9]+)?|` + decimal)
	decimalValue  = regexp.MustCompile("^" + decimal + "$")
)

func (e *evidence) addNumbers(ref origin, text string) {
	if e.numbers == nil {
		e.numbers = make(map[string][]origin)
	}
	for _, match := range numberPattern.FindAllStringIndex(text, maxEvidenceNumbers-e.count+1) {
		e.count++
		e.bytes += len(ref.path)
		if e.overLimit() {
			return
		}
		ref.offset = match[0]
		value := strings.ReplaceAll(text[match[0]:match[1]], ",", "")
		e.numbers[value] = append(e.numbers[value], ref)
	}
}

func (e *evidence) checkNumbers(text string) error {
	for _, n := range numberPattern.FindAllString(text, -1) {
		if _, ok := e.numbers[strings.ReplaceAll(n, ",", "")]; !ok {
			return fmt.Errorf("%w: %s", ErrUnverifiedNumber, truncate(n, 48))
		}
	}
	return nil
}

func operand(n string) (*big.Rat, error) {
	if len(n) > 64 || !decimalValue.MatchString(n) {
		return nil, ErrUnverifiedNumber
	}
	if i := strings.IndexAny(n, "Ee"); i >= 0 {
		exp, err := strconv.Atoi(n[i+1:])
		if err != nil || exp < -308 || exp > 308 {
			return nil, ErrUnverifiedNumber
		}
	}
	v, ok := new(big.Rat).SetString(n)
	if !ok {
		return nil, ErrUnverifiedNumber
	}
	return v, nil
}

func calculate(op, left, right string, places int) (string, error) {
	if places < 0 || places > 9 {
		return "", ErrUnverifiedNumber
	}
	a, err := operand(left)
	if err != nil {
		return "", err
	}
	if op == "round" {
		if right != "" {
			return "", ErrUnverifiedNumber
		}
		return a.FloatString(places), nil
	}
	b, err := operand(right)
	if err != nil {
		return "", err
	}
	switch op {
	case "div", "percent":
		if b.Sign() == 0 {
			return "", ErrUnverifiedNumber
		}
		a.Quo(a, b)
		if op == "percent" {
			a.Mul(a, big.NewRat(100, 1))
		}
	case "mul":
		a.Mul(a, b)
	case "add":
		a.Add(a, b)
	case "sub":
		a.Sub(a, b)
	default:
		return "", ErrUnverifiedNumber
	}
	return a.FloatString(places), nil
}
