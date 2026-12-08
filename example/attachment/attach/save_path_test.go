package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSafeSavePath(t *testing.T) {
	root := t.TempDir()
	if _, _, err := safeSavePath(root, "12345678901", "../../outside-marker"); err == nil {
		t.Fatal("expected traversal name to be rejected")
	}
	if _, _, err := safeSavePath(root, "..", "a.jpg"); err == nil {
		t.Fatal("expected traversal phone to be rejected")
	}

	dir, savePath, err := safeSavePath(root, "12345678901", "ok.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(savePath, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "12345678901", "ok.jpg")); err != nil {
		t.Fatal(err)
	}
}
