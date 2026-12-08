//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"trpc.group/trpc-go/trpc-agent-go/agent/cliagent/engine"
)

// Option customizes a HostTool constructed by Define.
type Option func(*defineConfig)

type defineConfig struct {
	timeout time.Duration
	schema  json.RawMessage
}

// WithTimeout bounds execution time of the tool. Pass 0 for long-running wait
// tools (SSE keepalive enabled, cancelled when the active Turn terminates).
func WithTimeout(d time.Duration) Option {
	return func(c *defineConfig) {
		c.timeout = d
	}
}

// WithInputSchema overrides the auto-derived JSON Schema for the tool input.
func WithInputSchema(schema json.RawMessage) Option {
	return func(c *defineConfig) {
		c.schema = append(json.RawMessage(nil), schema...)
	}
}

// RejectionError marks a structured business rejection returned to the model as
// a tool error rather than an unexpected infrastructure failure.
type RejectionError struct {
	Reason string
}

func (e *RejectionError) Error() string {
	return e.Reason
}

// Reject creates a structured RejectionError with a clear message for the model.
func Reject(format string, args ...any) error {
	return &RejectionError{Reason: fmt.Sprintf(format, args...)}
}

// IsRejection reports whether err is a RejectionError.
func IsRejection(err error) bool {
	var rej *RejectionError
	return errors.As(err, &rej)
}

// Define builds a strongly-typed engine.HostTool from a Go function
// `func(ctx context.Context, in In) (Out, error)`, automatically deriving an
// input JSON Schema from In's struct tags unless overridden via WithInputSchema.
func Define[In any, Out any](
	name string,
	description string,
	fn func(ctx context.Context, in In) (Out, error),
	opts ...Option,
) engine.HostTool {
	cfg := defineConfig{
		timeout: 30 * time.Second,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	schema := cfg.schema
	if len(schema) == 0 {
		var zero In
		schema = deriveSchema(reflect.TypeOf(zero))
	}

	return engine.HostTool{
		Name:        name,
		Description: description,
		InputSchema: schema,
		Timeout:     cfg.timeout,
		Invoke: func(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
			var in In
			if len(raw) > 0 && string(raw) != "null" {
				if err := json.Unmarshal(raw, &in); err != nil {
					return nil, fmt.Errorf("invalid arguments for tool %q: %w", name, err)
				}
			}
			out, err := fn(ctx, in)
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("marshal output for tool %q: %w", name, err)
			}
			return encoded, nil
		},
	}
}

func deriveSchema(t reflect.Type) json.RawMessage {
	obj := schemaForType(t)
	if obj == nil {
		obj = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	raw, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return raw
}

func schemaForType(t reflect.Type) map[string]any {
	if t == nil {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return map[string]any{"type": "integer"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	case reflect.Slice, reflect.Array:
		return map[string]any{
			"type":  "array",
			"items": schemaForType(t.Elem()),
		}
	case reflect.Map:
		return map[string]any{
			"type":                 "object",
			"additionalProperties": schemaForType(t.Elem()),
		}
	case reflect.Struct:
		props := make(map[string]any)
		var required []string
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			jsonTag := f.Tag.Get("json")
			if jsonTag == "-" {
				continue
			}
			fieldName := f.Name
			omitEmpty := false
			if jsonTag != "" {
				parts := strings.Split(jsonTag, ",")
				if parts[0] != "" {
					fieldName = parts[0]
				}
				for _, opt := range parts[1:] {
					if opt == "omitempty" {
						omitEmpty = true
					}
				}
			}
			prop := schemaForType(f.Type)
			if desc := f.Tag.Get("description"); desc != "" {
				prop["description"] = desc
			}
			props[fieldName] = prop
			if !omitEmpty && f.Type.Kind() != reflect.Ptr {
				required = append(required, fieldName)
			}
		}
		res := map[string]any{
			"type":       "object",
			"properties": props,
		}
		if len(required) > 0 {
			res["required"] = required
		}
		return res
	default:
		return map[string]any{"type": "object"}
	}
}
