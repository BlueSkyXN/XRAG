package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BlueSkyXN/XRAG/internal/maintenance"
	"github.com/BlueSkyXN/XRAG/internal/store"
)

func TestPGVectorBindingsCheckedBeforeCreatingWorkspace(t *testing.T) {
	for _, args := range [][]string{
		{"pgvector-sync"},
		{"pgvector-sync", "--pgvector", "demo=write", "--pgvector", "other=write"},
		{"serve", "--pgvector", "demo=read", "--pgvector", "demo=alias"},
		{"worker", "--pgvector", "demo=invalid-private-input host=elsewhere"},
		{"pgvector-sync", "--pgvector", "demo=writer", "--confirm"},
	} {
		dir := filepath.Join(t.TempDir(), "missing")
		err := run(append(append([]string{"xrag-server"}, args...), "--data", dir))
		if err == nil || strings.Contains(err.Error(), "invalid-private-input") {
			t.Fatalf("unexpected binding error: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("invalid invocation created a workspace")
		}
	}
}

func TestHelpAndUnknownCommandsLeaveDataDirectoryUntouched(t *testing.T) {
	dir := t.TempDir()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}, {"version"}, {"serve", "-h"}, {"init", "--help"}} {
		if err := run(append([]string{"xrag-server"}, args...)); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
	}
	for _, args := range [][]string{{"serv"}, {"--data", ".xrag"}} {
		if err := run(append([]string{"xrag-server"}, args...)); err == nil {
			t.Fatalf("%v: unknown command accepted", args)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, ".xrag")); !os.IsNotExist(err) {
		t.Fatalf("help or unknown command created the default data directory: %v", err)
	}
}

func TestPGVectorSyncAlongsideServer(t *testing.T) {
	dir := t.TempDir()
	unlock, err := maintenance.RuntimeLock(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	s, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.CreateKB(context.Background(), "demo", "Demo"); err != nil {
		t.Fatal(err)
	}
	// Keep a normal server's shared lock and SQLite connection open while
	// previewing and confirming the replacement of an empty projection.
	capture := filepath.Join(dir, "request")
	t.Setenv("PG_CAPTURE", capture)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(dir, "psql"), []byte(`#!/bin/sh
printf '%s\n' "$*" > "$PG_CAPTURE"
cat >> "$PG_CAPTURE"
echo 0
`), 0700); err != nil {
		t.Fatal(err)
	}
	args := []string{"xrag-server", "pgvector-sync", "--data", dir, "--pgvector", "demo=writer"}
	if err := run(args); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(capture); !os.IsNotExist(err) {
		t.Fatal("preview contacted the writer")
	}
	if err := run(append(args, "--confirm")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "service=writer") || !strings.Contains(string(raw), "DELETE FROM xrag.vector_chunk WHERE origin_id='"+s.Origin+"' AND kb='demo'") {
		t.Fatal("wrong replacement scope")
	}
}
