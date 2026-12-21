package storage

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"omnishare/internal/model"
)

func TestMarkdownCleanupPreservesRecoveryAndPurgesRevisions(t *testing.T) {
	dir := t.TempDir()
	s, err := NewFolder(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePad(model.PadDocument{ID: "pad1", Title: "title", Content: "1", Version: 1}); err != nil {
		t.Fatal(err)
	}
	for v := 1; v < 5; v++ {
		if _, err := s.UpdatePad("pad1", "title", strconv.Itoa(v+1), v); err != nil {
			t.Fatal(err)
		}
	}
	files := func(want int) []string {
		t.Helper()
		paths, err := filepath.Glob(filepath.Join(dir, "documents", "pad1--*.md"))
		if err != nil || len(paths) != want {
			t.Fatalf("wanted %d Markdown files, got %v: %v", want, paths, err)
		}
		return paths
	}
	if err := s.PruneMarkdown(); err != nil {
		t.Fatal(err)
	}
	for _, path := range files(2) {
		body, err := os.ReadFile(path)
		if err != nil || (string(body) != "4" && string(body) != "5") {
			t.Fatalf("missing current or recovery version: %q, %v", body, err)
		}
	}
	if err := s.DeletePad("pad1"); err != nil {
		t.Fatal(err)
	}
	if err := s.PruneMarkdown(); err != nil {
		t.Fatal(err)
	}
	files(1)
	if _, err := s.PurgeTrash("pad", "pad1"); err != nil {
		t.Fatal(err)
	}
	files(0)
	for _, path := range []string{s.path, s.path + ".bak"} {
		raw, err := os.ReadFile(path)
		if err != nil || strings.Contains(string(raw), "pad1--") {
			t.Fatalf("purged item retained in %s: %v", path, err)
		}
	}
	again, err := NewFolder(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = again.GetPad("pad1"); !errors.Is(err, ErrNotFound) {
		t.Fatal("purged document reappeared")
	}
	files(0)
}

func TestMarkdownCleanupLeavesForeignFilesAndCanRecover(t *testing.T) {
	dir := t.TempDir()
	s, err := NewFolder(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CreateNote(model.QuickNote{ID: "n1", Content: "recover me"}); err != nil {
		t.Fatal(err)
	}
	if err = s.CreateNote(model.QuickNote{ID: "burn", Content: "read once", IsBurnAfterRead: true}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mine.md", "n1--" + strings.Repeat("0", 64) + ".md"} {
		if err = os.WriteFile(filepath.Join(dir, "notes", name), []byte("manual edit"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = s.ReadNote("burn"); err != nil {
		t.Fatal(err)
	}
	paths, err := os.ReadDir(filepath.Join(dir, "notes"))
	if err != nil || len(paths) != 3 {
		t.Fatalf("unexpected Markdown files: %v %v", paths, err)
	}
	if _, err = s.UpdateNote("n1", func(n *model.QuickNote) error { n.Content = "new"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err = s.PruneMarkdown(); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.path, []byte("bad index"), 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := NewFolder(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	n, err := recovered.GetNote("n1")
	if err != nil || n.Content != "recover me" {
		t.Fatalf("recovery failed: %q %v", n.Content, err)
	}
	if _, err = recovered.GetNote("burn"); !errors.Is(err, ErrNotFound) {
		t.Fatal("consumed note recovered")
	}
}

func TestMarkdownCleanupStopsOnUnreadableBackup(t *testing.T) {
	dir := t.TempDir()
	s, err := NewFolder(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.CreateNote(model.QuickNote{ID: "n1", Content: "old"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.UpdateNote("n1", func(n *model.QuickNote) error { n.Content = "new"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(s.path+".bak", []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.PruneMarkdown(); err == nil {
		t.Fatal("incomplete backup accepted")
	}
	paths, err := os.ReadDir(filepath.Join(dir, "notes"))
	if err != nil || len(paths) != 2 {
		t.Fatalf("cleanup without a valid recovery index: %v %v", paths, err)
	}
}
