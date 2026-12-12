// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

// Package connslots bounds background runs per connection, so one slow
// ClickHouse server cannot hold every run slot and stall the work of the
// other connections.
package connslots

import "sync"

const (
	// PerConnection is how many runs one connection may have in flight.
	PerConnection = 3
	// Total is how many runs may be in flight across all connections.
	Total = 12
)

// Limiter hands out run slots: at most perConn per connection and total
// overall. The zero value is not usable; call New.
type Limiter struct {
	mu      sync.Mutex
	perConn int
	total   int
	inUse   int
	byConn  map[string]int
}

// New returns a Limiter with the given caps.
func New(perConn, total int) *Limiter {
	return &Limiter{perConn: perConn, total: total, byConn: map[string]int{}}
}

// TryAcquire takes a slot for connectionID without waiting; false when that
// connection or the whole limiter is full. Runs with no connection share the
// "" bucket.
func (l *Limiter) TryAcquire(connectionID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inUse >= l.total || l.byConn[connectionID] >= l.perConn {
		return false
	}
	l.inUse++
	l.byConn[connectionID]++
	return true
}

// Release gives back a slot taken with TryAcquire for connectionID.
func (l *Limiter) Release(connectionID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byConn[connectionID] == 0 {
		return
	}
	l.inUse--
	if l.byConn[connectionID]--; l.byConn[connectionID] == 0 {
		delete(l.byConn, connectionID)
	}
}
