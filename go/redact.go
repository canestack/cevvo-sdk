package cevvo

import (
	"net/url"
	"sort"
	"strings"
)

const redactedPlaceholder = "[REDACTED]"

func normalizeSecrets(secrets []string) []string {
	unique := make(map[string]struct{}, len(secrets)*2)
	for _, raw := range secrets {
		value := strings.TrimSpace(raw)
		if value == "" {
			continue
		}
		unique[value] = struct{}{}
		if enc := encodeURIComponent(value); enc != value {
			unique[enc] = struct{}{}
		}
		if qenc := url.QueryEscape(value); qenc != value {
			unique[qenc] = struct{}{}
		}
	}
	list := make([]string, 0, len(unique))
	for s := range unique {
		list = append(list, s)
	}
	sort.Slice(list, func(i, j int) bool {
		if len(list[i]) != len(list[j]) {
			return len(list[i]) > len(list[j])
		}
		return list[i] < list[j]
	})
	return list
}

// RedactSecrets replaces every supplied secret value (raw or URL-encoded) with [REDACTED].
func RedactSecrets(text string, secrets []string) string {
	return NewRedactor(secrets)(text)
}

// NewRedactor returns a function that replaces supplied secret values with [REDACTED].
func NewRedactor(secrets []string) func(string) string {
	list := normalizeSecrets(secrets)
	if len(list) == 0 {
		return func(text string) string { return text }
	}
	return func(text string) string {
		if text == "" {
			return text
		}
		result := text
		for _, secret := range list {
			if strings.Contains(result, secret) {
				result = strings.ReplaceAll(result, secret, redactedPlaceholder)
			}
		}
		return result
	}
}

// ExtendRedactor layers additional secrets on top of an existing redactor.
func ExtendRedactor(base func(string) string, extraSecrets []string) func(string) string {
	extra := NewRedactor(extraSecrets)
	if base == nil {
		return extra
	}
	return func(text string) string {
		return extra(base(text))
	}
}

// SanitizeError formats err and scrubs known secrets with redact.
func SanitizeError(err error, redact func(string) string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if redact == nil {
		return msg
	}
	return redact(msg)
}
