// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package connslots

import "testing"

func TestFullConnectionLeavesRoomForOthers(t *testing.T) {
	l := New(2, 3)
	if !l.TryAcquire("a") || !l.TryAcquire("a") {
		t.Fatal("a should get its two slots")
	}
	if l.TryAcquire("a") {
		t.Fatal("a is at its cap")
	}
	if !l.TryAcquire("b") {
		t.Fatal("b must not wait for a")
	}
	if l.TryAcquire("c") {
		t.Fatal("the total cap is reached")
	}
	l.Release("a")
	if !l.TryAcquire("c") {
		t.Fatal("a released slot is free for any connection")
	}
	if l.TryAcquire("a") {
		t.Fatal("the total cap is reached again")
	}
}

func TestReleaseWithoutAcquireIsIgnored(t *testing.T) {
	l := New(1, 1)
	l.Release("a")
	if !l.TryAcquire("a") || l.TryAcquire("b") {
		t.Fatal("a stray release must not free a slot that was never taken")
	}
	l.Release("a")
	if len(l.byConn) != 0 || l.inUse != 0 {
		t.Fatalf("limiter not empty: %+v", l)
	}
}
