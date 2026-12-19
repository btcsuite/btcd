// Copyright (c) 2026 The btcsuite developers
// Use of this source code is governed by an ISC
// license that can be found in the LICENSE file.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUpgradeDBPathsPreservesOldDBOnError(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("APPDATA", "")

	// Create a legacy pre-0.2.0 database file.
	oldDbRoot := filepath.Join(oldBtcdHomeDir(), "db")
	if err := os.MkdirAll(oldDbRoot, 0700); err != nil {
		t.Fatal(err)
	}
	oldDbPath := filepath.Join(oldDbRoot, "btcd.db")
	if err := os.WriteFile(oldDbPath, []byte("legacy-db"), 0600); err != nil {
		t.Fatal(err)
	}

	// Block os.MkdirAll(newDbRoot) by placing a regular file where the
	// mainnet directory must be created.
	dataParent := filepath.Join(tmp, "data")
	if err := os.MkdirAll(dataParent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataParent, "mainnet"), []byte("blocker"), 0600); err != nil {
		t.Fatal(err)
	}

	prevCfg := cfg
	cfg = &config{DataDir: filepath.Join(dataParent, "mainnet")}
	defer func() { cfg = prevCfg }()

	if err := upgradeDBPaths(); err == nil {
		t.Fatalf("expected upgradeDBPaths to return error when migration fails, got nil")
	}

	got, err := os.ReadFile(oldDbPath)
	if err != nil {
		t.Fatalf("expected unmigrated legacy DB %s to be preserved, got error: %v", oldDbPath, err)
	}
	if string(got) != "legacy-db" {
		t.Fatalf("unexpected legacy DB contents: got %q, want %q", string(got), "legacy-db")
	}
}

func TestUpgradeDBPathsSuccess(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("APPDATA", "")

	oldDbRoot := filepath.Join(oldBtcdHomeDir(), "db")
	if err := os.MkdirAll(oldDbRoot, 0700); err != nil {
		t.Fatal(err)
	}
	oldDbPath := filepath.Join(oldDbRoot, "btcd.db")
	if err := os.WriteFile(oldDbPath, []byte("legacy-db"), 0600); err != nil {
		t.Fatal(err)
	}

	dataParent := filepath.Join(tmp, "data")
	prevCfg := cfg
	cfg = &config{DataDir: filepath.Join(dataParent, "mainnet")}
	defer func() { cfg = prevCfg }()

	if err := upgradeDBPaths(); err != nil {
		t.Fatalf("upgradeDBPaths returned unexpected error: %v", err)
	}

	newDbPath := filepath.Join(dataParent, "mainnet", blockDbNamePrefix+"_sqlite.db")
	got, err := os.ReadFile(newDbPath)
	if err != nil {
		t.Fatalf("expected migrated DB at %s, got error: %v", newDbPath, err)
	}
	if string(got) != "legacy-db" {
		t.Fatalf("unexpected migrated DB contents: got %q, want %q", string(got), "legacy-db")
	}
	if _, err := os.Stat(oldDbRoot); !os.IsNotExist(err) {
		t.Fatalf("expected old db directory %s to be removed, stat err: %v", oldDbRoot, err)
	}
}
