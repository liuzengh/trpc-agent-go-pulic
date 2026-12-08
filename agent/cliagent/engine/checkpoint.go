//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package engine

import (
	"encoding/json"
	"fmt"
	"time"
)

const checkpointSchemaVersion = 1

// Checkpoint is a stateless, serializable value returned when a Turn completes
// with DispositionReusable and a valid ProviderSessionID. Callers persist it
// externally and pass it back via Resume(cp) or Fork(cp).
type Checkpoint struct {
	Version           int             `json:"version"`
	DriverID          string          `json:"driver_id"`
	ProviderSessionID string          `json:"provider_session_id"`
	CompatFingerprint string          `json:"compat_fingerprint"`
	WorkDir           string          `json:"work_dir"`
	CreatedAt         time.Time       `json:"created_at"`
	Data              json.RawMessage `json:"data,omitempty"`
}

// Marshal serializes a Checkpoint into canonical JSON bytes.
func (c Checkpoint) Marshal() ([]byte, error) {
	if c.Version == 0 {
		c.Version = checkpointSchemaVersion
	}
	return json.Marshal(c)
}

// UnmarshalCheckpoint deserializes a Checkpoint from JSON bytes.
func UnmarshalCheckpoint(raw []byte) (Checkpoint, error) {
	var cp Checkpoint
	if err := json.Unmarshal(raw, &cp); err != nil {
		return Checkpoint{}, fmt.Errorf("engine: unmarshal checkpoint: %w", err)
	}
	if cp.DriverID == "" || cp.ProviderSessionID == "" {
		return Checkpoint{}, fmt.Errorf("%w: missing driver_id or provider_session_id", ErrCheckpointIncompatible)
	}
	return cp, nil
}
