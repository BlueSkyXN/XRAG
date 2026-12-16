package main

import (
	"os"
	"path/filepath"
	"testing"
)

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
