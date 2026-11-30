package homefs

import (
	"os"
	"testing"
)

func TestStateKeyCreatedOnceUnderConcurrency(t *testing.T) {
	home := t.TempDir()
	errs := make(chan error, 8)
	for range 8 {
		go func() {
			_, err := Keys{Home: home}.Key()
			errs <- err
		}()
	}
	for range 8 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent key creation: %v", err)
		}
	}
	entries, _ := os.ReadDir(home)
	if len(entries) != 1 {
		t.Fatalf("leftover temporary files: %v", entries)
	}
}
