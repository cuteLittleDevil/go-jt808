package custom

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSafeFilePath(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"../../etc/passwd", `..\evil.jpg`, "a/b.jpg", "..", ""} {
		if _, err := safeFilePath(root, name); err == nil {
			t.Fatalf("safeFilePath %q: expected error", name)
		}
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
	if !isSafePathSegment("12345678901") || isSafePathSegment("../x") {
		t.Fatal("phone segment check mismatch")
	}
}
