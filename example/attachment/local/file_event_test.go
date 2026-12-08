package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSafeSavePath(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"../../etc/passwd", `..\evil.jpg`, "sub/dir.jpg", "..", ""} {
		if _, _, err := safeSavePath(root, "12345678901", name); err == nil {
			t.Fatalf("safeSavePath name %q: expected error", name)
		}
	}
	if _, _, err := safeSavePath(root, "../escape", "a.jpg"); err == nil {
		t.Fatal("expected unsafe phone to be rejected")
	}

	dir, savePath, err := safeSavePath(root, "12345678901", "ok.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(savePath, []byte("hello"), 0o640); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(root, "12345678901", "ok.jpg"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "passwd")); !os.IsNotExist(err) {
		t.Fatal("traversal file should not exist")
	}
}
