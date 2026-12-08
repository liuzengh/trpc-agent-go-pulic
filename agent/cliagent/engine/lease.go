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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Lease represents an exclusive ownership token for a logical session.
type Lease interface {
	Key() string
	Owner() string
	Renew(ctx context.Context, ttl time.Duration) error
	Release(ctx context.Context) error
}

// LeaseManager coordinates exclusive session ownership across goroutines or
// processes, supporting crash takeover once a lease's TTL expires.
type LeaseManager interface {
	Acquire(ctx context.Context, key, owner string, ttl time.Duration) (Lease, error)
}

// MemoryLeaseManager is an in-process LeaseManager backed by an injectable Clock.
type MemoryLeaseManager struct {
	clock  Clock
	mu     sync.Mutex
	leases map[string]*memLeaseRecord
}

type memLeaseRecord struct {
	owner     string
	expiresAt time.Time
}

// NewMemoryLeaseManager creates an in-memory LeaseManager.
func NewMemoryLeaseManager(clock Clock) *MemoryLeaseManager {
	if clock == nil {
		clock = RealClock()
	}
	return &MemoryLeaseManager{
		clock:  clock,
		leases: make(map[string]*memLeaseRecord),
	}
}

// Acquire obtains or takes over an expired lease for key.
func (m *MemoryLeaseManager) Acquire(_ context.Context, key, owner string, ttl time.Duration) (Lease, error) {
	if key == "" || owner == "" || ttl <= 0 {
		return nil, fmt.Errorf("%w: lease requires non-empty key, owner, and positive ttl", ErrInvalidSpec)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock.Now()
	if existing, ok := m.leases[key]; ok {
		if existing.owner != owner && existing.expiresAt.After(now) {
			return nil, fmt.Errorf("%w: key=%q held by %q until %s", ErrLeaseConflict, key, existing.owner, existing.expiresAt.Format(time.RFC3339Nano))
		}
	}
	m.leases[key] = &memLeaseRecord{
		owner:     owner,
		expiresAt: now.Add(ttl),
	}
	return &memLease{mgr: m, key: key, owner: owner}, nil
}

type memLease struct {
	mgr   *MemoryLeaseManager
	key   string
	owner string
}

func (l *memLease) Key() string   { return l.key }
func (l *memLease) Owner() string { return l.owner }

func (l *memLease) Renew(_ context.Context, ttl time.Duration) error {
	l.mgr.mu.Lock()
	defer l.mgr.mu.Unlock()
	rec, ok := l.mgr.leases[l.key]
	if !ok || rec.owner != l.owner {
		return ErrLeaseConflict
	}
	rec.expiresAt = l.mgr.clock.Now().Add(ttl)
	return nil
}

func (l *memLease) Release(_ context.Context) error {
	l.mgr.mu.Lock()
	defer l.mgr.mu.Unlock()
	if rec, ok := l.mgr.leases[l.key]; ok && rec.owner == l.owner {
		delete(l.mgr.leases, l.key)
	}
	return nil
}

// FileLeaseManager persists session leases as atomic JSON files inside a
// directory, enabling cross-process single-writer coordination and crash takeover.
type FileLeaseManager struct {
	dir   string
	clock Clock
	mu    sync.Mutex
}

type fileLeaseRecord struct {
	Key       string    `json:"key"`
	Owner     string    `json:"owner"`
	ExpiresAt time.Time `json:"expires_at"`
}

// NewFileLeaseManager creates a file-backed LeaseManager rooted at dir.
func NewFileLeaseManager(dir string, clock Clock) (*FileLeaseManager, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: file lease dir is required", ErrInvalidSpec)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("engine: create lease dir: %w", err)
	}
	if clock == nil {
		clock = RealClock()
	}
	return &FileLeaseManager{dir: dir, clock: clock}, nil
}

func (m *FileLeaseManager) pathFor(key string) string {
	safe := make([]byte, 0, len(key))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			safe = append(safe, c)
		} else {
			safe = append(safe, '_')
		}
	}
	return filepath.Join(m.dir, string(safe)+".lease.json")
}

// Acquire obtains a file lease or takes over an expired one.
func (m *FileLeaseManager) Acquire(_ context.Context, key, owner string, ttl time.Duration) (Lease, error) {
	if key == "" || owner == "" || ttl <= 0 {
		return nil, fmt.Errorf("%w: lease requires non-empty key, owner, and positive ttl", ErrInvalidSpec)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	p := m.pathFor(key)
	now := m.clock.Now()
	if data, err := os.ReadFile(p); err == nil {
		var rec fileLeaseRecord
		if json.Unmarshal(data, &rec) == nil {
			if rec.Owner != owner && rec.ExpiresAt.After(now) {
				return nil, fmt.Errorf("%w: key=%q held by %q", ErrLeaseConflict, key, rec.Owner)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if err := m.writeAtomic(p, fileLeaseRecord{
		Key:       key,
		Owner:     owner,
		ExpiresAt: now.Add(ttl),
	}); err != nil {
		return nil, err
	}
	return &fileLease{mgr: m, key: key, owner: owner, path: p}, nil
}

func (m *FileLeaseManager) writeAtomic(path string, rec fileLeaseRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d", path, m.clock.Now().UnixNano())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type fileLease struct {
	mgr   *FileLeaseManager
	key   string
	owner string
	path  string
}

func (l *fileLease) Key() string   { return l.key }
func (l *fileLease) Owner() string { return l.owner }

func (l *fileLease) Renew(_ context.Context, ttl time.Duration) error {
	l.mgr.mu.Lock()
	defer l.mgr.mu.Unlock()

	data, err := os.ReadFile(l.path)
	if err != nil {
		return ErrLeaseConflict
	}
	var rec fileLeaseRecord
	if err := json.Unmarshal(data, &rec); err != nil || rec.Owner != l.owner {
		return ErrLeaseConflict
	}
	rec.ExpiresAt = l.mgr.clock.Now().Add(ttl)
	return l.mgr.writeAtomic(l.path, rec)
}

func (l *fileLease) Release(_ context.Context) error {
	l.mgr.mu.Lock()
	defer l.mgr.mu.Unlock()

	data, err := os.ReadFile(l.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var rec fileLeaseRecord
	if err := json.Unmarshal(data, &rec); err == nil && rec.Owner != l.owner {
		return nil
	}
	if err := os.Remove(l.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
