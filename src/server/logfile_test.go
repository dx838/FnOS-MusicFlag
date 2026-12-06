package server

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRotatingFileKeepsOneBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "info.log")
	file, err := NewRotatingFile(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()

	if _, err := file.Write([]byte("1234567890")); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte("second")); err != nil {
		t.Fatal(err)
	}

	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatal(err)
	}
	if string(current) != "second" {
		t.Fatalf("current log = %q, want %q", current, "second")
	}
	if string(backup) != "first" {
		t.Fatalf("backup log = %q, want %q", backup, "first")
	}
}
