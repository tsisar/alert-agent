// Package jsoncheck guards against silent overwrites during JSON decoding.
package jsoncheck

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

// Unique requires one complete value. Use fold for structures whose fields
// encoding/json matches case-insensitively. MCP data keys are case-sensitive.
func Unique(raw []byte, fold bool) bool {
	if !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if !value(d, fold, 0) {
		return false
	}
	_, err := d.Token()
	return err == io.EOF
}

func value(d *json.Decoder, fold bool, depth int) bool {
	if depth > 128 {
		return false
	}
	tok, err := d.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return true
	}
	seen := map[string]struct{}{}
	for d.More() {
		if delim == '{' {
			k, err := d.Token()
			key, ok := k.(string)
			if err != nil || !ok {
				return false
			}
			if fold {
				key = strings.ToUpper(key)
			}
			if _, dup := seen[key]; dup {
				return false
			}
			seen[key] = struct{}{}
		}
		if !value(d, fold, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}
