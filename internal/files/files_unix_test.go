//go:build !windows

package files

import (
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRefusesHardLinksAndPipes(t *testing.T) {
	cfg, root := setup(t, "a.pdf")
	if err := os.Link(filepath.Join(root, "a.pdf"), filepath.Join(root, "b.pdf")); err != nil {
		t.Fatal(err)
	}
	index(t, cfg, root, "a.pdf")
	if got := get(t, cfg, "/Data/a.pdf").Code; got != http.StatusForbidden {
		t.Errorf("hard-linked file: %d, want 403", got)
	}

	cfg, root = setup(t, "p.pdf")
	index(t, cfg, root, "p.pdf")
	if err := os.Remove(filepath.Join(root, "p.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "p.pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- get(t, cfg, "/Data/p.pdf").Code }()
	select {
	case got := <-done:
		if got == http.StatusOK {
			t.Error("a pipe was served")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a pipe held the request")
	}
}
