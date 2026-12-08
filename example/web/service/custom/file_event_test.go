package custom

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSafeFilePath(t *testing.T) {
	root := t.TempDir()
	if _, err := safeFilePath(root, "../../outside-marker"); err == nil {
		t.Fatal("expected traversal name to be rejected")
	}
	savePath, err := safeFilePath(root, "ok.jpg")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(savePath, []byte("ok"), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "ok.jpg")); err != nil {
		t.Fatal(err)
	}
}
